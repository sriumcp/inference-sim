package experts_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
)

func trtllmProblems(t *testing.T, format units.QuantFormat, heads, tok int) []op.Problem {
	t.Helper()
	l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.TRTLLM, plan.PrimMoEGroupedGEMM),
		Shape: plan.PrimitiveShape{M: 8, N: 384, K: 3072, Experts: 256, Format: format, Heads: heads, KVHeads: 1}}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{impl(experts.Routing, ""), impl(experts.Elementwise, "")}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := o.Counts(&p.Forward[0], &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: plan.LaunchGraph}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ps
}

// GIVEN a TRT-LLM experts entry WHEN vLLM selects the experts itself THEN one top-k and the pack of the selection are launched
// ahead of an unchanged FlashInfer call, the pack is three launches in torch and one in Triton, and block FP8 alone copies the
// result after it.
func TestTheModularTRTLLMClassLaunchesItsOwnSelection(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format units.QuantFormat
		copies int
	}{{"nvfp4", experts.NVFP4, 0}, {"mxfp4", experts.MXFP4, 0}, {"fp8", experts.FP8Block128, 1}} {
		for _, tok := range []int{1, 64} {
			fused := trtllmProblems(t, tc.format, 1, tok)
			if len(fused) != 1 {
				t.Fatalf("%s: the monolithic class makes %d launches, want FlashInfer's call alone", tc.name, len(fused))
			}
			for _, pack := range []struct{ heads, launches int }{{1 | experts.SeparateSelection, 1}, {1 | experts.SeparateSelection | experts.PackInTorch, 3}} {
				ps := trtllmProblems(t, tc.format, pack.heads, tok)
				g := byKind(ps, dispatch.ProblemGroupedGEMM)
				if len(g) != 1 || g[0].Desc != fused[0].Desc {
					t.Errorf("%s: the selection changed FlashInfer's call: %+v", tc.name, g)
				}
				if ps[0].Desc.Kind != dispatch.ProblemReduction || len(byKind(ps, dispatch.ProblemElementwise)) != pack.launches+tc.copies {
					t.Errorf("%s, %d tokens, heads %d: %+v", tc.name, tok, pack.heads, ps)
				}
			}
		}
	}
}
