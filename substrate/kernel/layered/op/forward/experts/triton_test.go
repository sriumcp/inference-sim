package experts_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
)

// tritonProblems lowers MiniMax-M2's Triton experts entry at TP4 (top-k 8, intermediate 384, hidden
// 3072, 256 experts, sigmoid+bias) in activation-quant mode aq at t tokens, with each problem's row.
func tritonProblems(t *testing.T, tok, aq int) ([]op.Problem, []experts.Row) {
	t.Helper()
	l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.TritonMoE, plan.PrimMoEGroupedGEMM),
		Shape: plan.PrimitiveShape{M: 8, N: 384, K: 3072, Experts: 256, Format: experts.FP8Block128,
			Heads: shapeflag.ScoringSigmoidBias, KVHeads: 1, HeadDim: aq}}
	rows := []experts.Row{experts.TritonMoE, experts.Routing, experts.Activation, experts.Quant, experts.Elementwise}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}}
	for _, r := range rows[1:] {
		p.ForwardRows = append(p.ForwardRows, impl(r, ""))
	}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	probs, err := o.Counts(&p.Forward[0], &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: plan.LaunchGraph}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var of []experts.Row
	for _, pr := range probs {
		r := o.Rows()[pr.Row]
		of = append(of, experts.Row{Library: r.Library, Variant: r.Variant})
	}
	return probs, of
}

func count(rs []experts.Row, r experts.Row) int {
	n := 0
	for _, x := range rs {
		if x == r {
			n++
		}
	}
	return n
}

// GIVEN MiniMax-M2's Triton experts (256 experts, top-k 8)
// WHEN the step's tokens cross naive block assignment's bound (tokens·top_k·4 <= experts: 8 tokens)
// THEN a naive step runs the one-element torch.full on aten in place of moe_align_block_size (the same
// number of launches, fused_moe.py:1798-1808@3b3ffc97), and an aligned step runs the alignment and no
// aten launch.
func TestNaiveBlockAssignmentFillsInPlaceOfTheAlignment(t *testing.T) {
	for _, tok := range []int{1, 2, 8, 9, 64} {
		probs, rows := tritonProblems(t, tok, 0)
		naive := tok*8*4 <= 256
		scans := len(byKind(probs, dispatch.ProblemScan))
		fills := count(rows, experts.Elementwise)
		if naive != (fills == 1) || naive == (scans == 1) || fills+scans != 1 {
			t.Errorf("tokens %d (naive %v): %d aten fills, %d alignments", tok, naive, fills, scans)
		}
		if naive {
			for i, r := range rows {
				if r == experts.Elementwise && (probs[i].Desc.Shape.M != 1 || probs[i].Desc.Shape.K != 4) {
					t.Errorf("tokens %d: fill %+v, want one 4-byte element", tok, probs[i].Desc.Shape)
				}
			}
		}
		if len(probs) != 8 {
			t.Errorf("tokens %d: %d launches, want 8", tok, len(probs))
		}
	}
}

// GIVEN the Triton experts with DeepGEMM's E8M0 scales in use (mode 0) and not (ActQuantFused)
// WHEN both lower the same step
// THEN (metamorphic) the fused mode runs one launch fewer, the second quantization (on the quant row)
// is gone, its one activation launch reads what the unfused activation read and writes what the unfused
// quantization wrote (the fp8 payload and a scale per 128), and every other launch is unchanged.
func TestTheFusedActivationQuantReplacesTwoLaunches(t *testing.T) {
	for _, tok := range []int{2, 64} {
		un, ur := tritonProblems(t, tok, 0)
		fu, fr := tritonProblems(t, tok, shapeflag.ActQuantFused)
		if len(fu) != len(un)-1 || count(ur, experts.Quant) != 2 || count(fr, experts.Quant) != 1 {
			t.Fatalf("tokens %d: %d vs %d launches, quant launches %d vs %d", tok, len(fu), len(un), count(fr, experts.Quant), count(ur, experts.Quant))
		}
		ai := -1
		for i, r := range ur {
			if r == experts.Activation {
				ai = i
			}
		}
		act, q2, f := un[ai].Desc.Shape, un[ai+1].Desc.Shape, fu[ai].Desc.Shape
		if fr[ai] != experts.Activation || f.N != act.N || f.K != q2.K || f.M != act.M || f.Batch != act.Batch+q2.Batch {
			t.Errorf("tokens %d: fused %+v, activation %+v, quant %+v", tok, f, act, q2)
		}
		for i := range fu {
			j := i
			if i > ai {
				j = i + 1
			}
			if i != ai && fu[i].Desc != un[j].Desc {
				t.Errorf("tokens %d: launch %d differs: %+v vs %+v", tok, i, fu[i].Desc, un[j].Desc)
			}
		}
	}
	l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.TritonMoE, plan.PrimMoEGroupedGEMM),
		Shape: plan.PrimitiveShape{M: 8, N: 384, K: 3072, Experts: 256, Format: experts.FP8Block128, KVHeads: 1, HeadDim: 9}}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{impl(experts.Routing, ""),
		impl(experts.Activation, ""), impl(experts.Quant, ""), impl(experts.Elementwise, "")}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Counts(&p.Forward[0], &op.Counts{Tokens: 2, Padded: 2, Requests: 2, Launch: plan.LaunchGraph}, nil); err == nil {
		t.Error("mode 9: lowered, want a refusal")
	}
}

// GIVEN SGLang's sequence (AlwaysAligned) at token counts where vLLM would assign blocks naively
// WHEN Layer 5 lowers the entry on one rank and over eight
// THEN the blocks are always aligned, the activation and the quantization are two launches, and over eight ranks the alignment
// is over the rank's experts and the activation over an eighth of the rows; the two GEMMs state the width.
func TestSGLangsTritonSequenceAlwaysAligns(t *testing.T) {
	at := func(tok, ep int) []op.Problem {
		l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.TritonMoE, plan.PrimMoEGroupedGEMM),
			Shape: plan.PrimitiveShape{M: 8, N: 384, K: 3072, Experts: 256, Format: experts.FP8Block128, KVHeads: ep, HeadDim: shapeflag.AlwaysAligned}}
		p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}}
		for _, r := range []experts.Row{experts.Routing, experts.Activation, experts.Quant, experts.Elementwise} {
			p.ForwardRows = append(p.ForwardRows, impl(r, ""))
		}
		o, err := forward.New(p)
		if err != nil {
			t.Fatal(err)
		}
		probs, err := o.Counts(&p.Forward[0], &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: plan.LaunchGraph}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return probs
	}
	for _, tok := range []int{1, 8, 4096} {
		one, eight := at(tok, 1), at(tok, 8)
		if len(one) != 8 || len(eight) != 8 {
			t.Fatalf("t %d: %d and %d launches, want 8", tok, len(one), len(eight))
		}
		a, b := byKind(one, dispatch.ProblemScan), byKind(eight, dispatch.ProblemScan)
		if len(a) != 1 || len(b) != 1 || a[0].Desc.Shape.Groups != 256 || b[0].Desc.Shape.Groups != 32 {
			t.Fatalf("t %d: alignments %+v, %+v", tok, a, b)
		}
		if g := byKind(eight, dispatch.ProblemGroupedGEMM); len(g) != 2 || moe.EPOf(g[0].Desc.Shape.Flags) != 8 || moe.EPOf(g[1].Desc.Shape.Flags) != 8 {
			t.Errorf("t %d: GEMMs %+v", tok, g)
		}
		if x, y := byKind(one, dispatch.ProblemElementwise)[1].Desc.Shape.M, byKind(eight, dispatch.ProblemElementwise)[1].Desc.Shape.M; x != 8*y {
			t.Errorf("t %d: the activation runs %d elements on one rank, %d on one of eight", tok, x, y)
		}
	}
}

// GIVEN SGLang's sequence with the sum over the chosen experts inside the second GEMM (SummedInDown)
// WHEN Layer 5 lowers it for two chosen experts a token and for eight
// THEN above two, no launch reads every expert's rows to sum them: one that only writes the output replaces it, before the GEMM;
// at two the sequence is the plain one; and nothing else moves.
func TestSummingInTheSecondGEMMDropsTheSum(t *testing.T) {
	at := func(chosen, mode int) []op.Problem {
		l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.TritonMoE, plan.PrimMoEGroupedGEMM),
			Shape: plan.PrimitiveShape{M: chosen, N: 384, K: 3072, Experts: 256, Format: experts.FP8Block128, KVHeads: 1, HeadDim: mode}}
		p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}}
		for _, r := range []experts.Row{experts.Routing, experts.Activation, experts.Quant, experts.Elementwise} {
			p.ForwardRows = append(p.ForwardRows, impl(r, ""))
		}
		o, err := forward.New(p)
		if err != nil {
			t.Fatal(err)
		}
		probs, err := o.Counts(&p.Forward[0], &op.Counts{Tokens: 64, Padded: 64, Requests: 64, Launch: plan.LaunchGraph}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return probs
	}
	for _, base := range []int{shapeflag.AlwaysAligned, shapeflag.AlwaysAlignedUntuned} {
		if a, b := at(2, base), at(2, base+shapeflag.SummedInDown); !reflect.DeepEqual(a, b) {
			t.Errorf("sequence %d, two experts: %+v, summed %+v", base, a, b)
		}
		a, b := at(8, base), at(8, base+shapeflag.SummedInDown)
		n := len(a)
		if len(b) != n || !reflect.DeepEqual(a[:n-2], b[:n-2]) || !reflect.DeepEqual(a[n-2], b[n-1]) {
			t.Fatalf("sequence %d, eight experts: %+v, summed %+v", base, a, b)
		}
		sum, zero := a[n-1].Desc.Shape, b[n-2].Desc.Shape
		if zero.N != 0 || sum.N == 0 || zero.K != sum.K || zero.M != sum.M {
			t.Errorf("sequence %d: the sum is %+v and the launch in its place %+v", base, sum, zero)
		}
	}
}
