package allreduce_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/allreduce"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

func choose(t *testing.T, n int32, S int64, flags uint32) facts.Instance {
	t.Helper()
	return chooseOn(t, "sm_90a", n, S, flags)
}

func chooseOn(t *testing.T, arch string, n int32, S int64, flags uint32) facts.Instance {
	t.Helper()
	q := &dispatch.Query{Row: facts.Row{Library: "flashinfer", Variant: "trtllm_allreduce_fusion", Arch: arch},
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

// GIVEN the same messages on compute capability 10.0 and 10.3, whose ceilings vLLM states apart (allreduce_rms_fusion.py
// and all_reduce_utils.py at v0.22.0)
// WHEN the rule chooses
// THEN the fusion reaches 32 and 64 MiB on 4 ranks and 1 and 2 on 8, two-shot above the one-shot ceilings, custom AR ends
// at 2 and 4 MiB on 4 ranks, and symmetric memory runs two-shot on 4 ranks and multimem on 8.
func TestCeilingsFollowTheArchitecture(t *testing.T) {
	fused, norm := coll.KernelFusedARNorm, coll.FlagNorm
	for _, c := range []struct {
		arch  string
		n     int32
		S     int64
		flags uint32
		want  facts.KernelID
		algo  uint8
	}{
		{"sm_90a", 2, 32 * mib, norm, fused, 0},
		{"sm_90a", 2, 32*mib + 16, norm, fused, coll.AlgoTwoShot},
		{"sm_100a", 4, 4 * mib, norm, fused, 0},
		{"sm_100a", 4, 4*mib + 16, norm, fused, coll.AlgoTwoShot},
		{"sm_100a", 4, 32*mib + 16, norm, coll.KernelNCCL, 0},
		{"sm_100a", 8, mib, norm, fused, 0},
		{"sm_100a", 8, mib + 16, norm, coll.KernelSymmAR, coll.AlgoMultimem},
		{"sm_100a", 4, 2 * mib, 0, coll.KernelSymmAR, coll.AlgoTwoShot},
		{"sm_103a", 4, 64 * mib, norm, fused, coll.AlgoTwoShot},
		{"sm_103a", 8, 2 * mib, norm, fused, 0},
		{"sm_103a", 4, 4*mib - 16, 0, coll.KernelCustomAR, coll.AlgoTwoStage},
		{"sm_103a", 8, 64 * mib, 0, coll.KernelSymmAR, coll.AlgoMultimem},
	} {
		got := chooseOn(t, c.arch, c.n, c.S, c.flags)
		if got.Kernel != c.want || c.want != coll.KernelNCCL && uint8(got.Algo) != c.algo {
			t.Errorf("%s n %d S %d flags %#x: kernel %d algo %d, want %d and %d", c.arch, c.n, c.S, c.flags, got.Kernel, got.Algo, c.want, c.algo)
		}
	}
}

// GIVEN the all-gathers and reduce-scatters vLLM runs itself over 8 ranks (custom_all_reduce.py@3b3ffc97: at most 2 MiB a
// rank gathered, 16 MiB scattered in all, 16-byte aligned a rank)
// WHEN the row's rule chooses
// THEN its own kernel runs up to each ceiling and NCCL's just above, or where a part is not aligned; and another group's size,
// another collective or two nodes are refused.
func TestVLLMsOwnExchangesEndAtTheirCeilings(t *testing.T) {
	rule := allreduce.Set().ByRow[rules.RowKey{Library: "vllm-csrc", Variant: "_C.mnnvl_lamport"}]
	if rule == nil {
		t.Fatal("the row has no rule")
	}
	on := func(n int32, S int64, flags uint32, crosses bool) (facts.KernelID, error) {
		c, err := rule(&dispatch.Query{Row: facts.Row{Library: "vllm-csrc", Variant: "_C.mnnvl_lamport", Arch: "sm_90a"},
			Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemCollective, Shape: motif.Shape{In: plan.DtypeBF16, Flags: flags,
				Coll: motif.Collective{Group: n, Bytes: S, CrossesNodes: crosses}}}, Ctx: dispatch.Ctx{SMs: 132}}, nil)
		if err != nil {
			return 0, err
		}
		return c.Instance().Kernel, nil
	}
	const g, s = coll.FlagAllGather, coll.FlagReduceScatter
	for _, x := range []struct {
		S     int64
		flags uint32
		want  facts.KernelID
	}{{16 * mib, g, coll.KernelLamport}, {16*mib + 128, g, coll.KernelNCCL}, {8 * 1000, g, coll.KernelNCCL}, {8 * 1008, g, coll.KernelLamport},
		{16 * mib, s, coll.KernelLamport}, {16*mib + 128, s, coll.KernelNCCL}} {
		if got, err := on(8, x.S, x.flags, false); err != nil || got != x.want {
			t.Errorf("%d bytes, flags %#x: kernel %d (%v), want %d", x.S, x.flags, got, err, x.want)
		}
	}
	for name, err := range map[string]error{
		"4 ranks":         func() error { _, err := on(4, mib, g, false); return err }(),
		"an all-reduce":   func() error { _, err := on(8, mib, 0, false); return err }(),
		"over the fabric": func() error { _, err := on(8, mib, g, true); return err }(),
	} {
		if err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
}
