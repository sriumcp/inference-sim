package allreduce_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/allreduce"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

func choose(t *testing.T, n int32, S int64, flags uint32) facts.Instance {
	t.Helper()
	q := &dispatch.Query{Row: facts.Row{Library: "flashinfer", Variant: "trtllm_allreduce_fusion", Arch: "sm_90a"},
		Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemCollective, Shape: motif.Shape{In: plan.DtypeBF16, Flags: flags | motifs.FlagGraph,
			Coll: motif.Collective{Group: n, Bytes: S}}}, Ctx: dispatch.Ctx{SMs: 132}}
	c, err := allreduce.Rule(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	return c.Instance()
}

const mib = 1 << 20

// GIVEN hidden-state all-reduces at each side of vLLM's size ceilings (sm90: fusion 64/2/0.5 MiB
// for TP 2/4/8; custom AR below min(table, 8 MiB) = 8/8/0.25 MiB; symmetric memory to 64/32/64 MiB)
// WHEN the rule chooses
// THEN the kernel changes exactly at each ceiling: fused at the fusion ceiling and the unfused backend one
// 16-byte step above it, custom below its ceiling and not at it, symm at its ceiling and NCCL past it.
func TestBackendChangesExactlyAtVLLMsCeilings(t *testing.T) {
	cases := []struct {
		n     int32
		S     int64
		flags uint32
		want  facts.KernelID
	}{
		{2, 64 * mib, coll.FlagNorm, coll.KernelFusedARNorm},
		{2, 64*mib + 16, coll.FlagNorm, coll.KernelNCCL}, // past symmetric memory too
		{4, 2 * mib, coll.FlagNorm, coll.KernelFusedARNorm},
		{4, 2*mib + 16, coll.FlagNorm, coll.KernelCustomAR},
		{8, mib / 2, coll.FlagNorm, coll.KernelFusedARNorm},
		{8, mib/2 + 16, coll.FlagNorm, coll.KernelSymmAR},
		{8, mib/4 - 16, 0, coll.KernelCustomAR},
		{8, mib / 4, 0, coll.KernelSymmAR},
		{4, 8*mib - 16, 0, coll.KernelCustomAR},
		{4, 8 * mib, 0, coll.KernelSymmAR},
		{4, 32 * mib, 0, coll.KernelSymmAR},
		{4, 32*mib + 16, 0, coll.KernelNCCL},
		{8, 64*mib + 16, 0, coll.KernelNCCL},
		{8, 1000, 0, coll.KernelSymmAR}, // not 16-byte aligned: custom AR declines
		{1, 4096, coll.FlagNorm, coll.KernelAddRMSNorm},
	}
	for _, c := range cases {
		if got := choose(t, c.n, c.S, c.flags).Kernel; got != c.want {
			t.Errorf("n %d S %d flags %#x: kernel %d, want %d", c.n, c.S, c.flags, got, c.want)
		}
	}
}

// GIVEN custom AR and symmetric-memory all-reduces
// WHEN the rule picks below the backend
// THEN custom AR runs 1-stage for 2 ranks or small messages (4 ranks < 512 KiB, 8 ranks < 256 KiB)
// and 2-stage otherwise; multimem runs ceil(numel / (n x 8192)) CTAs, at most 8.
func TestBelowTheBackend(t *testing.T) {
	if a := choose(t, 2, 4*mib, 0).Algo; a != coll.AlgoOneStage {
		t.Errorf("2 ranks 4 MiB: algo %d, want 1-stage", a)
	}
	if a := choose(t, 4, 512<<10-16, 0).Algo; a != coll.AlgoOneStage {
		t.Errorf("4 ranks below 512 KiB: algo %d, want 1-stage", a)
	}
	if a := choose(t, 4, 512<<10, 0).Algo; a != coll.AlgoTwoStage {
		t.Errorf("4 ranks 512 KiB: algo %d, want 2-stage", a)
	}
	for _, c := range []struct {
		S    int64
		ctas uint16
	}{{mib / 4, 2}, {mib/4 + 4, 3}, {64 * mib, 8}} {
		in := choose(t, 8, c.S, 0)
		if in.Kernel != coll.KernelSymmAR || in.Algo != coll.AlgoMultimem || in.Split != c.ctas {
			t.Errorf("8 ranks %d B: %+v, want multimem with %d CTAs", c.S, in, c.ctas)
		}
	}
}
