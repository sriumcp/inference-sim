package fp8linear_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fp8linear"
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/scaledmm"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
)

// rowSMM is the sm_90a CUTLASS scaled_mm row (engines/vllm/kernel_impls_layered.json).
var rowSMM = plan.KernelImpl{Library: "vllm-csrc", Version: "3b3ffc977c2acdaebfd3b02ac61ad88584266408", Variant: "_C.cutlass_scaled_mm",
	Arch: "sm_90a", CodeHash: "a086c18427515494ffd24f8b725a838329942e5b334361ec2674a51ad468f455", Toolkit: "cuda V13.2.78"}

// lowerOn is a block-FP8 entry (n, k) naming row, lowered at m tokens in a graph, with the rows the plan lists.
func lowerOn(t *testing.T, row plan.KernelImpl, format bool, n, k, m int) ([]op.Problem, *forward.Lowerer, error) {
	t.Helper()
	l := plan.LoweredLayer{Primitive: plan.PrimGEMM, KernelImpl: row, Role: plan.RoleLinear}
	l.Shape.N, l.Shape.K = n, k
	l.Shape.Format = linear.FP8Block128
	if !format {
		l.Shape.Format = linear.FP8PerChannel(k)
	}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{rowDG, rowQ, rowSMM}}
	p.Graphs.Buckets = []int{m}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	probs, err := o.Counts(&p.Forward[0], &op.Counts{Tokens: m, Padded: m, Launch: plan.LaunchGraph}, nil)
	return probs, o, err
}

func chooseAll(t *testing.T, o *forward.Lowerer, probs []op.Problem, me *motif.Env) ([]facts.KernelID, []string, []motif.Work) {
	t.Helper()
	ch := rules.Chooser{fp8linear.Rules(), scaledmm.Set()}
	var ks []facts.KernelID
	var rows []string
	var ws []motif.Work
	for i := range probs {
		p := &probs[i]
		row := o.Rows()[p.Row]
		c, err := ch.Choose(&dispatch.Query{Row: row, Desc: p.Desc, Ctx: dispatch.Ctx{SMs: int32(me.SMs)}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		w, err := motifs.Coster{}.Cost(c.Instance(), p.Desc.Shape, p.Load, facts.KernelFacts{}, me)
		if err != nil {
			t.Fatal(err)
		}
		ks, rows, ws = append(ks, c.Instance().Kernel), append(rows, row.Variant), append(ws, w)
	}
	return ks, rows, ws
}

// GIVEN a block-FP8 linear whose entry names CUTLASS scaled_mm (CutlassFp8BlockScaledMMKernel) or
// DeepGEMM (DeepGemmFp8BlockScaledMMKernel), the kernels vLLM selects when FlashInfer's dynamic
// kernel is unsupported (kernels/linear/__init__.py:528-540@3b3ffc97)
// WHEN it is lowered at every M from 1 to 300, both sides of FlashInfer's 32-row switch
// THEN each M is two launches (DeepGEMM only where it implements N, K), vLLM's group quantization on its own row then the named kernel's GEMM
// (no switch at 32: neither kernel has a torch.cond); the quantization is the same launch on both
// (metamorphic: only the GEMM depends on the named kernel); only the CUTLASS GEMM carries the
// block-scale flag, and it runs the blockwise kernel, never the per-token one.
func TestABlockFP8EntryRunsTheNamedKernelAtEveryM(t *testing.T) {
	c0 := layeredtest.Chip(t)
	me := &motif.Env{Chip: c0, SMs: c0.SMCount}
	for _, nk := range [][2]int{{2048, 3072}, {3072, 1536}, {1000, 3072}} {
		for m := 1; m <= 300; m++ {
			var quant [2]motif.Work
			for i, tc := range []struct {
				row    plan.KernelImpl
				kernel facts.KernelID
				flag   bool
			}{{rowSMM, gemm.KernelFP8Blockwise, true}, {rowDG, gemm.KernelFP8DeepGEMM, false}} {
				if tc.row == rowDG && nk[0]%64 != 0 {
					// DeepGEMM cannot implement N % 64 != 0 (utils/deep_gemm.py:1175-1194); the engine lowering
					// names CUTLASS there, which runs any N (c3x/scaled_mm_helper.hpp:40-53).
					quant[i] = quant[0]
					continue
				}
				probs, o, err := lowerOn(t, tc.row, true, nk[0], nk[1], m)
				if err != nil {
					t.Fatal(err)
				}
				if len(probs) != 2 {
					t.Fatalf("%s M %d: %d problems", tc.row.Variant, m, len(probs))
				}
				if got := probs[1].Desc.Shape.Flags&gemm.FlagBlockScaled != 0; got != tc.flag {
					t.Fatalf("%s M %d: block-scale flag %v", tc.row.Variant, m, got)
				}
				ks, rows, ws := chooseAll(t, o, probs, me)
				if ks[0] != gemm.KernelFP8GroupQuant || rows[0] != rowQ.Variant || ks[1] != tc.kernel || rows[1] != tc.row.Variant {
					t.Fatalf("%s M %d: launches %v on %v", tc.row.Variant, m, ks, rows)
				}
				quant[i] = ws[0]
			}
			if quant[0] != quant[1] {
				t.Fatalf("N %d K %d M %d: the quantization differs between the kernels: %+v vs %+v", nk[0], nk[1], m, quant[0], quant[1])
			}
		}
	}
}

// GIVEN fp8 entries on the CUTLASS scaled_mm row
// WHEN the entry's format is per-channel, block-128, or the one size where the two are equal (depth
// 16384: 8 bits with a 32-bit scale per 16384 elements, Gemma-4's per-channel down projection)
// THEN the per-channel entry is one per-token GEMM (no quantization launch, no flag), the block entry
// is the quantization plus a block-scaled GEMM, and the equal-size entry is read as per-channel (the
// engine lowering refuses to state a block one of that depth: TestTheBlockFP8LinearKernelFollowsTheEnv).
func TestTheScaledMMRowTellsPerChannelFromBlock(t *testing.T) {
	for _, k := range []int{4096, 16384} {
		probs, _, err := lowerOn(t, rowSMM, false, 4096, k, 64)
		if err != nil || len(probs) != 1 || probs[0].Desc.Shape.Flags&gemm.FlagBlockScaled != 0 {
			t.Fatalf("per-channel K %d: %d problems, %v", k, len(probs), err)
		}
	}
	probs, _, err := lowerOn(t, rowSMM, true, 4096, 4096, 64)
	if err != nil || len(probs) != 2 || probs[1].Desc.Shape.Flags&gemm.FlagBlockScaled == 0 {
		t.Fatalf("block: %d problems, %v", len(probs), err)
	}
}
