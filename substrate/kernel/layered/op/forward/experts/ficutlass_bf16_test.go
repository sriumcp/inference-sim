package experts_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
)

// fiBF16Problems lowers one FlashInfer CUTLASS experts entry over bf16 weights (Nemotron-3 Super at tp 8: top 22
// of 512, 336 per rank, latent 1024) with activation act at t tokens.
func fiBF16Problems(t *testing.T, n, act, tok int) ([]op.Problem, error) {
	t.Helper()
	return fiProblems(t, experts.BF16, n, act, tok)
}

func fiProblems(t *testing.T, weights units.QuantFormat, n, act, tok int) ([]op.Problem, error) {
	t.Helper()
	l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.FICutlass, plan.PrimMoEGroupedGEMM),
		Shape: plan.PrimitiveShape{M: 22, N: n, K: 1024, Experts: 512, Format: weights, Heads: shapeflag.ScoringSigmoidBias, HeadDim: act}}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{impl(experts.Routing, "")}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o.Counts(&p.Forward[0], &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: plan.LaunchEager}, nil)
}

// GIVEN the bf16 FlashInfer CUTLASS experts with a non-gated activation
// WHEN Layer 5 lowers them at any token count
// THEN the launch sequence is runMoe's (route, sort, expand, w13, activation, w2, finalize); every GEMM reads
// bf16; w13 is the up projection alone (N the intermediate, not twice it) and w2 its transpose; the activation
// is marked non-gated over the intermediate; and the intermediate's doubling doubles w13's N and w2's K alone.
func TestFICutlassBF16RunsTheNonGatedSequence(t *testing.T) {
	want := []dispatch.ProblemKind{dispatch.ProblemReduction, dispatch.ProblemScan, dispatch.ProblemCopy, dispatch.ProblemGroupedGEMM,
		dispatch.ProblemElementwise, dispatch.ProblemGroupedGEMM, dispatch.ProblemReduction}
	for _, tok := range []int{1, 64, 8192} {
		ps, err := fiBF16Problems(t, 336, shapeflag.ActivationNonGated, tok)
		if err != nil {
			t.Fatal(err)
		}
		if len(ps) != len(want) {
			t.Fatalf("%d problems, want %d", len(ps), len(want))
		}
		for i, p := range ps {
			if p.Desc.Kind != want[i] {
				t.Fatalf("problem %d kind %d, want %d", i, p.Desc.Kind, want[i])
			}
		}
		w13, act, w2 := ps[3].Desc.Shape, ps[4].Desc.Shape, ps[5].Desc.Shape
		if w13.In != plan.DtypeBF16 || w2.In != plan.DtypeBF16 || w13.N != 336 || w13.K != 1024 || w2.N != 1024 || w2.K != 336 ||
			w13.Flags&mm.FlagDown != 0 || w2.Flags&mm.FlagDown == 0 {
			t.Fatalf("tok %d: w13 %+v, w2 %+v", tok, w13, w2)
		}
		if act.N != 336 || act.Flags&mm.FlagNonGated == 0 {
			t.Fatalf("tok %d: activation %+v", tok, act)
		}
		dbl, err := fiBF16Problems(t, 672, shapeflag.ActivationNonGated, tok)
		if err != nil {
			t.Fatal(err)
		}
		if d13, d2 := dbl[3].Desc.Shape, dbl[5].Desc.Shape; d13.N != 2*w13.N || d13.K != w13.K || d2.K != 2*w2.K || d2.N != w2.N {
			t.Fatalf("tok %d: doubling the intermediate: w13 %+v, w2 %+v", tok, d13, d2)
		}
	}
}

// GIVEN bf16 experts with the gated activation (no lowering on this row)
// WHEN Layer 5 lowers them
// THEN it refuses rather than price a gated w13 as non-gated.
func TestFICutlassBF16RefusesTheGatedActivation(t *testing.T) {
	if _, err := fiBF16Problems(t, 336, 0, 8); err == nil {
		t.Fatal("bf16 gated experts lowered")
	}
}

// GIVEN the CUTLASS experts over MXFP4 weights with gpt-oss's clamped gated activation
// WHEN Layer 5 lowers them beside the bf16 non-gated ones of the same widths
// THEN the launches are the same but for a w13 of both halves, the packed weights and the activation's kind; and either weight
// with the other's activation is refused.
func TestFICutlassMXFP4RunsTheClampedGatedSequence(t *testing.T) {
	for _, tok := range []int{1, 64, 8192} {
		ps, err := fiProblems(t, experts.MXFP4, 384, shapeflag.ActivationClampedGLU, tok)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := fiBF16Problems(t, 384, shapeflag.ActivationNonGated, tok)
		if err != nil || len(ps) != len(plain) {
			t.Fatalf("%d launches, %d over bf16 weights (%v)", len(ps), len(plain), err)
		}
		for i := range ps {
			got, want := ps[i].Desc, plain[i].Desc
			if want.Shape.In == plan.DtypeBF16 {
				want.Shape.In = plan.DtypeMXFP4
			}
			switch i {
			case 3:
				want.Shape.N *= 2
			case 4:
				want.Shape.Flags ^= mm.FlagNonGated | mm.FlagClampedGLU
			}
			if got != want {
				t.Errorf("%d tokens, launch %d: %+v, want %+v", tok, i, got, want)
			}
		}
	}
	for _, act := range []int{0, shapeflag.ActivationNonGated} {
		if _, err := fiProblems(t, experts.MXFP4, 384, act, 8); err == nil {
			t.Errorf("MXFP4 experts lowered with activation %d", act)
		}
	}
	if _, err := fiBF16Problems(t, 384, shapeflag.ActivationClampedGLU, 8); err == nil {
		t.Error("bf16 experts lowered with the clamped activation")
	}
}

// GIVEN Nemotron-3 Super's experts whole on one of eight expert-parallel ranks, over per-tensor FP8 weights on the CUTLASS row and
// over bf16 ones on the CuTe DSL row
// WHEN Layer 5 lowers them
// THEN the FP8 entry runs the bf16 one's launches with the rows it copies and activates stored in fp8, and the CuTe DSL entry
// runs five: the choice, the sort, the two products and the sum, with no copy and no activation of its own; and each refuses
// the gated activation.
func TestExpertParallelNonGatedSequences(t *testing.T) {
	lower := func(row experts.Row, f units.QuantFormat, act, tok int) ([]op.Problem, error) {
		l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(row, plan.PrimMoEGroupedGEMM),
			Shape: plan.PrimitiveShape{M: 22, N: 2688, K: 1024, Experts: 512, Format: f, Heads: shapeflag.ScoringSigmoidBias, HeadDim: act, KVHeads: 8}}
		o, err := forward.New(&plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{impl(experts.Routing, "")}})
		if err != nil {
			t.Fatal(err)
		}
		return o.Counts(&l, &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: plan.LaunchEager, ExpertRankTokens: 8 * tok}, nil)
	}
	for _, tok := range []int{1, 192, 8192} {
		q, err := lower(experts.FICutlass, experts.FP8PerTensor, shapeflag.ActivationNonGated, tok)
		if err != nil {
			t.Fatal(err)
		}
		b, err := lower(experts.FICutlass, experts.BF16, shapeflag.ActivationNonGated, tok)
		if err != nil || len(q) != len(b) {
			t.Fatalf("%d launches, %d over bf16 (%v)", len(q), len(b), err)
		}
		for i := 1; i < len(q); i++ {
			want := b[i].Desc
			want.Shape.In = plan.DtypeFP8
			if k := want.Kind; k == dispatch.ProblemScan || k == dispatch.ProblemCopy || k == dispatch.ProblemElementwise {
				want.Shape.Out = plan.DtypeFP8
			}
			if q[i].Desc != want {
				t.Errorf("%d tokens, launch %d: %+v, want %+v", tok, i, q[i].Desc, want)
			}
		}
		c, err := lower(experts.FICuteDSL, experts.BF16, shapeflag.ActivationNonGated, tok)
		if err != nil {
			t.Fatal(err)
		}
		kinds := []dispatch.ProblemKind{dispatch.ProblemReduction, dispatch.ProblemScan, dispatch.ProblemGroupedGEMM, dispatch.ProblemGroupedGEMM, dispatch.ProblemReduction}
		if len(c) != len(kinds) {
			t.Fatalf("%d CuTe DSL launches, want %d", len(c), len(kinds))
		}
		for i := range c {
			if c[i].Desc.Kind != kinds[i] {
				t.Errorf("CuTe DSL launch %d is a %v, want %v", i, c[i].Desc.Kind, kinds[i])
			}
		}
		if up, busy := c[2].Desc.Shape, b[3].Desc.Shape.Busy; up.Busy != busy || busy <= int64(tok) {
			t.Errorf("%d tokens: the busiest rank's load is %d on the CuTe DSL row, %d on CUTLASS's", tok, up.Busy, busy)
		}
	}
	for _, x := range []struct {
		row experts.Row
		f   units.QuantFormat
	}{{experts.FICutlass, experts.FP8PerTensor}, {experts.FICuteDSL, experts.BF16}} {
		if _, err := lower(x.row, x.f, 0, 8); err == nil {
			t.Errorf("gated experts lowered on %s", x.row.Variant)
		}
	}
	if _, err := lower(experts.FICuteDSL, experts.FP8PerTensor, shapeflag.ActivationNonGated, 8); err == nil {
		t.Error("fp8 weights lowered on the CuTe DSL row")
	}
}
