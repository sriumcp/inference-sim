package experts_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
)

func hummingMXFP4Problems(t *testing.T, n, headDim, tok int) ([]op.Problem, error) {
	t.Helper()
	l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.Humming, plan.PrimGEMM),
		Shape: plan.PrimitiveShape{M: 6, N: n, K: 7168, Experts: 384, Format: experts.MXFP4, HeadDim: headDim}}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{
		impl(experts.Routing, ""), impl(experts.Activation, ""), impl(experts.Elementwise, ""), impl(experts.Quant, "")}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o.Counts(&p.Forward[0], &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: plan.LaunchEager}, nil)
}

// GIVEN a Humming MXFP4 experts entry (top-6, hidden 7168, 384 experts) with bf16 activations and
// with block-FP8 activations (HeadDim 128), at an intermediate of 384 and of 360, from 1 to 256 tokens
// WHEN Layer 5 lowers it
// THEN both run the top-k and the alignment, w13 (N twice the intermediate padded to 64) and w2 (K the
// padded intermediate), the activation pass and the top-k sum; block-FP8 adds one quantization pass
// over the t·hidden input before w13, marks both GEMMs FlagActFP8 (bf16 marks neither), and its
// activation pass writes e4m3 with a scale per 128, less than the bf16 pass writes; any other
// activation group is refused.
func TestHummingMXFP4ExpertsQuantizeEachGEMMsInputUnderBlockFP8(t *testing.T) {
	for _, n := range []int{384, 360} {
		ip := int64((n + 63) / 64 * 64)
		for _, tok := range []int{1, 7, 256} {
			bf, err := hummingMXFP4Problems(t, n, 0, tok)
			if err != nil {
				t.Fatal(err)
			}
			a8, err := hummingMXFP4Problems(t, n, shapeflag.ActFP8Group, tok)
			if err != nil {
				t.Fatal(err)
			}
			for _, ps := range [][]op.Problem{bf, a8} {
				g := byKind(ps, dispatch.ProblemGroupedGEMM)
				if len(g) != 2 || g[0].Desc.Shape.N != 2*ip || g[1].Desc.Shape.K != ip || g[0].Desc.Shape.In != plan.DtypeMXFP4 ||
					len(byKind(ps, dispatch.ProblemReduction)) != 1 || len(byKind(ps, dispatch.ProblemScan)) != 1 {
					t.Fatalf("n %d t %d: %+v", n, tok, ps)
				}
			}
			gb, ga := byKind(bf, dispatch.ProblemGroupedGEMM), byKind(a8, dispatch.ProblemGroupedGEMM)
			for i := range 2 {
				if gb[i].Desc.Shape.Flags&moe.FlagActFP8 != 0 || ga[i].Desc.Shape.Flags&moe.FlagActFP8 == 0 {
					t.Errorf("n %d t %d GEMM %d: FlagActFP8 bf16 %v a8 %v", n, tok, i, gb[i].Desc.Shape.Flags, ga[i].Desc.Shape.Flags)
				}
			}
			sb, sa := byKind(bf, dispatch.ProblemElementwise), byKind(a8, dispatch.ProblemElementwise)
			if len(sb) != 2 || len(sa) != 3 || sa[0].Desc.Shape.M != int64(tok*7168) {
				t.Fatalf("n %d t %d: streams bf16 %d a8 %d (quant over %d)", n, tok, len(sb), len(sa), sa[0].Desc.Shape.M)
			}
			if act8, act16 := sa[1].Desc.Shape, sb[0].Desc.Shape; act8.M != act16.M || act8.K >= act16.K {
				t.Errorf("n %d t %d: activation pass writes %d (a8) vs %d (bf16)", n, tok, act8.K, act16.K)
			}
		}
	}
	if _, err := hummingMXFP4Problems(t, 384, 64, 8); err == nil {
		t.Error("an activation group of 64 accepted")
	}
}

// GIVEN block-FP8 Humming experts (384, top-6) over eight ranks, with the busiest rank's assignments stated
// WHEN this rank's tokens, or the group's, change
// THEN the experts' GEMMs and the sum over top-k follow the group's tokens alone, and the router's top-k this rank's alone;
// experts the ranks do not divide are refused.
func TestHummingUnderExpertParallelismServesTheGroupsTokens(t *testing.T) {
	problems := func(e, tok, group int) ([]op.Problem, error) {
		l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.Humming, plan.PrimGEMM),
			Shape: plan.PrimitiveShape{M: 6, N: 3072, K: 7168, Experts: e, Format: experts.MXFP4, HeadDim: shapeflag.ActFP8Group, KVHeads: 8}}
		p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l, {Role: plan.RoleMoEDispatch, KernelImpl: impl(experts.Elementwise, ""),
			Shape: plan.PrimitiveShape{N: 7168, M: 6}, Collective: &plan.Collective{Group: 8}}}, ForwardRows: []plan.KernelImpl{
			impl(experts.Routing, ""), impl(experts.Activation, ""), impl(experts.Elementwise, ""), impl(experts.Quant, "")}}
		o, err := forward.New(p)
		if err != nil {
			t.Fatal(err)
		}
		return o.Counts(&p.Forward[0], &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: plan.LaunchEager,
			GroupTokens: group, ExpertRankTokens: 900}, nil)
	}
	for _, group := range []int{64, 512} {
		for _, tok := range []int{4, 32} {
			ps, err := problems(384, tok, group)
			if err != nil {
				t.Fatal(err)
			}
			topk, streams := byKind(ps, dispatch.ProblemReduction), byKind(ps, dispatch.ProblemElementwise)
			if len(topk) != 1 || topk[0].Desc.Shape.M != int64(tok) {
				t.Errorf("%d tokens of %d: top-k %+v", tok, group, topk)
			}
			for _, g := range byKind(ps, dispatch.ProblemGroupedGEMM) {
				if g.Desc.Shape.M != int64(group) {
					t.Errorf("%d tokens of %d: a GEMM serves %d", tok, group, g.Desc.Shape.M)
				}
			}
			if last := streams[len(streams)-1].Desc.Shape.M; last != int64(group*7168) {
				t.Errorf("%d tokens of %d: the sum writes %d elements", tok, group, last)
			}
		}
	}
	if _, err := problems(385, 4, 64); err == nil {
		t.Error("385 experts over 8 ranks: no refusal")
	}
}
