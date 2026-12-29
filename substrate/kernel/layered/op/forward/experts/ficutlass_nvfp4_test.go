package experts_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
)

// GIVEN Laguna-S-2.1's experts, NVFP4 behind a gated SiLU, on FlashInfer's CUTLASS row
// WHEN Layer 5 lowers them, captured and not
// THEN the launches are the bf16 sequence's with a gate-up product, no launch quantizes alone, the rows are NVFP4 from the copy
// to the second product, and in a graph every launch of the call depends on the one before it; a non-gated activation, a
// width no scale group divides and expert parallelism, which were not read, are refused.
func TestFICutlassNVFP4RunsTheGatedSequence(t *testing.T) {
	lower := func(n, act, ep, tok int, launch plan.Launch) ([]op.Problem, error) {
		l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.FICutlass, plan.PrimMoEGroupedGEMM),
			Shape: plan.PrimitiveShape{M: 10, N: n, K: 3072, Experts: 256, Format: experts.NVFP4, Heads: shapeflag.ScoringSigmoidBias, HeadDim: act, KVHeads: ep}}
		o, err := forward.New(&plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{impl(experts.Routing, "")}})
		if err != nil {
			t.Fatal(err)
		}
		return o.Counts(&l, &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: launch}, nil)
	}
	kinds := []dispatch.ProblemKind{dispatch.ProblemReduction, dispatch.ProblemScan, dispatch.ProblemCopy, dispatch.ProblemGroupedGEMM,
		dispatch.ProblemElementwise, dispatch.ProblemGroupedGEMM, dispatch.ProblemReduction}
	for _, launch := range []plan.Launch{plan.LaunchGraph, plan.LaunchEager} {
		ps, err := lower(1024, 0, 1, 16, launch)
		if err != nil || len(ps) != len(kinds) {
			t.Fatalf("%d problems (%v), want %d", len(ps), err, len(kinds))
		}
		for i := range ps {
			s := &ps[i].Desc.Shape
			if ps[i].Desc.Kind != kinds[i] {
				t.Errorf("problem %d is a %v, want %v", i, ps[i].Desc.Kind, kinds[i])
			}
			if want := launch == plan.LaunchGraph && i > 0; s.Linked != want {
				t.Errorf("%s: problem %d depends on the one before: %t", launch, i, s.Linked)
			}
			if k := kinds[i]; (k == dispatch.ProblemCopy || k == dispatch.ProblemElementwise) && s.Out != plan.DtypeNVFP4 {
				t.Errorf("problem %d writes %s rows", i, s.Out)
			}
		}
		if up, down := ps[3].Desc.Shape, ps[5].Desc.Shape; up.N != 2048 || up.K != 3072 || down.N != 3072 || down.K != 1024 || up.In != plan.DtypeNVFP4 || down.In != plan.DtypeNVFP4 {
			t.Errorf("products %+v, %+v", up, down)
		}
	}
	for name, c := range map[string][3]int{"non-gated": {1024, shapeflag.ActivationNonGated, 1}, "a width of 1000": {1000, 0, 1}, "expert parallel": {1024, 0, 2}} {
		if _, err := lower(c[0], c[1], c[2], 16, plan.LaunchGraph); err == nil {
			t.Errorf("%s: lowered", name)
		}
	}
}
