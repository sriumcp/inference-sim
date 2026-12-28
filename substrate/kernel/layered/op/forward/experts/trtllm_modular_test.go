package experts_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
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
			fused := byKind(trtllmProblems(t, tc.format, 1, tok), dispatch.ProblemGroupedGEMM)
			before := len(byKind(trtllmProblems(t, tc.format, 1, tok), dispatch.ProblemElementwise)) // the activation quantizer
			if len(fused) != 1 {
				t.Fatalf("%s: the monolithic class makes %d calls of FlashInfer's experts", tc.name, len(fused))
			}
			for _, pack := range []struct{ heads, launches int }{{1 | shapeflag.SeparateSelection, 1}, {1 | shapeflag.SeparateSelection | shapeflag.PackInTorch, 3}} {
				ps := trtllmProblems(t, tc.format, pack.heads, tok)
				g := byKind(ps, dispatch.ProblemGroupedGEMM)
				if len(g) != 1 || g[0].Desc != fused[0].Desc {
					t.Errorf("%s: the selection changed FlashInfer's call: %+v", tc.name, g)
				}
				if len(byKind(ps, dispatch.ProblemReduction)) != 1 || len(byKind(ps, dispatch.ProblemElementwise)) != before+pack.launches+tc.copies {
					t.Errorf("%s, %d tokens, heads %d: %+v", tc.name, tok, pack.heads, ps)
				}
			}
		}
	}
}

// GIVEN a drafter whose layer has expert-parallel experts, and a step whose drawn busiest rank takes more than its share
// WHEN the drafter runs its first pass over the step's tokens and its second over one token a request
// THEN the busiest rank is loaded in the same proportion in both, never with the whole step's rows in the second.
func TestADraftersLaterPassLoadsTheBusiestRankInProportion(t *testing.T) {
	const ep, topK, tokens, reqs = 8, 6, 2400, 12
	l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.TRTLLM, plan.PrimMoEGroupedGEMM),
		Shape: plan.PrimitiveShape{M: topK, N: 3072, K: 7168, Experts: 384, Format: experts.MXFP4, Heads: shapeflag.OwnTokens, KVHeads: ep}}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, DraftLayers: []plan.LoweredLayer{l},
		Drafts: plan.DraftPolicy{Chain: 2, FirstPassRows: plan.FirstPassScheduled, PassRequests: plan.PassRequestsAll}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	share := func(pass int) float64 {
		c := &op.Counts{Tokens: tokens, Padded: tokens, Requests: reqs, DraftRequests: reqs, Pass: pass, ExpertRankTokens: tokens * topK / ep * 3 / 2}
		ps, err := o.Counts(&p.DraftLayers[0], c, nil)
		if err != nil {
			t.Fatal(err)
		}
		return float64(ps[0].Desc.Shape.Busy) / float64(ps[0].Desc.Shape.M)
	}
	if a, b := share(1), share(2); a != 1.5 || b != a {
		t.Errorf("the busiest rank takes %g of an even share in the first pass and %g in the second", a, b)
	}
}

// GIVEN an experts entry of a FlashInfer that tunes at powers of two and rounds a step down to one
// WHEN steps of every size are lowered
// THEN each states the largest power of two its tokens and the tuner's cap hold, runs its own tokens and is otherwise the
// call of a server that tunes at the step's tokens.
func TestAStepRoundsDownToATunedPowerOfTwo(t *testing.T) {
	const limit = 512
	at := func(heads, tok int) op.Problem {
		l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.TRTLLM, plan.PrimMoEGroupedGEMM),
			Shape: plan.PrimitiveShape{M: 6, N: 3072, K: 7168, Experts: 384, Format: experts.MXFP4, Heads: 1 | heads, KVHeads: 1, Window: limit}}
		p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}}
		o, err := forward.New(p)
		if err != nil {
			t.Fatal(err)
		}
		ps, err := o.Counts(&p.Forward[0], &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: plan.LaunchGraph}, nil)
		if err != nil || len(ps) != 1 {
			t.Fatalf("%d problems, %v", len(ps), err)
		}
		return ps[0]
	}
	for tok := 1; tok <= 2*limit+1; tok++ {
		own, below := at(0, tok), at(shapeflag.TunedBelow, tok)
		m := below.Desc.Shape.Wide[0]
		if m <= 0 || m&(m-1) != 0 || m > int64(min(tok, limit)) || 2*m <= int64(min(tok, limit)) {
			t.Fatalf("%d tokens run the configuration tuned at %d", tok, m)
		}
		below.Desc.Shape.Wide[0] = 0
		if below.Desc != own.Desc {
			t.Fatalf("%d tokens: %+v differs from %+v in more than its tuning", tok, below.Desc, own.Desc)
		}
	}
}
