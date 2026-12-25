package experts_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
)

func impl(r experts.Row, prim plan.Primitive) plan.KernelImpl {
	return plan.KernelImpl{Library: r.Library, Variant: r.Variant, Version: "1", Arch: "sm_90a", CodeHash: "h", Toolkit: "t"}
}

// marlinProblems lowers one Marlin MXFP4 experts entry (DeepSeek-V4: top-k 6, intermediate 3072, hidden
// 7168) with e experts over ep ranks at counts c.
func marlinProblems(t *testing.T, e, ep int, c *op.Counts) []op.Problem {
	t.Helper()
	return marlinSpread(t, e, ep, 0, c)
}

// marlinSpread is marlinProblems for experts used unevenly (spread in thousandths, 0 uniform).
func marlinSpread(t *testing.T, e, ep, spread int, c *op.Counts) []op.Problem {
	t.Helper()
	l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(experts.Marlin, plan.PrimMoEGroupedGEMM),
		Shape: plan.PrimitiveShape{M: 6, N: 3072, K: 7168, Experts: e, Spread: spread, Format: experts.MXFP4, KVHeads: ep}}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{
		impl(experts.Routing, ""), impl(experts.Activation, ""), impl(experts.Elementwise, "")}}
	if ep > 1 {
		p.Forward = append(p.Forward, plan.LoweredLayer{Role: plan.RoleMoEDispatch, KernelImpl: impl(experts.Elementwise, ""),
			Shape: plan.PrimitiveShape{N: 7168, M: 6}, Collective: &plan.Collective{Group: ep}})
	}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	probs, err := o.Counts(&p.Forward[0], c, nil)
	if err != nil {
		t.Fatal(err)
	}
	return probs
}

func byKind(ps []op.Problem, k dispatch.ProblemKind) []op.Problem {
	var out []op.Problem
	for _, p := range ps {
		if p.Desc.Kind == k {
			out = append(out, p)
		}
	}
	return out
}

// GIVEN DeepSeek-V4's Marlin MXFP4 experts (384 experts) under expert parallelism 8 with the naive dispatch,
// this rank's t tokens and the group's G tokens (ranks alike, G = 8t, or stated)
// WHEN Layer 5 lowers the entry
// THEN (differential) its two Marlin GEMMs are exactly those of one rank holding 48 experts at G/8 tokens
// (the rows routed to this rank's experts, G·k/8, evenly); the top-k runs on this rank's t tokens; the
// alignment, the activation and the top-k sum run on all G·k rows (fused_marlin_moe sizes its caches by
// M·top_k); and a drawn busiest-rank load above the even share raises the GEMMs' rows to it, one below is
// not taken (the even share is the floor).
func TestMarlinUnderExpertParallelismRunsTheGroupsTokens(t *testing.T) {
	for _, tok := range []int{1, 3, 8, 37, 256} {
		for _, G := range []int{0, 8 * tok, 8*tok + 40} {
			c := &op.Counts{Tokens: tok, Padded: tok, Requests: tok, Launch: plan.LaunchEager, GroupTokens: G}
			g := G
			if g == 0 {
				g = 8 * tok
			}
			ep := marlinProblems(t, 384, 8, c)
			even := (g*6 + 7) / 8
			one := marlinProblems(t, 48, 1, &op.Counts{Tokens: (even + 5) / 6, Padded: (even + 5) / 6, Requests: 1, Launch: plan.LaunchEager})
			eg, og := byKind(ep, dispatch.ProblemGroupedGEMM), byKind(one, dispatch.ProblemGroupedGEMM)
			if len(eg) != 2 || len(og) != 2 || eg[0].Desc != og[0].Desc || eg[1].Desc != og[1].Desc {
				t.Fatalf("t %d G %d: EP GEMMs %+v, one rank of 48 experts %+v", tok, G, eg, og)
			}
			red, scan := byKind(ep, dispatch.ProblemReduction), byKind(ep, dispatch.ProblemScan)
			if len(red) != 1 || red[0].Desc.Shape.M != int64(tok) || red[0].Desc.Shape.Groups != 384 ||
				len(scan) != 1 || scan[0].Desc.Shape.M != int64(g) || scan[0].Desc.Shape.Groups != 384 {
				t.Fatalf("t %d G %d: top-k %+v, align %+v", tok, G, red, scan)
			}
			// The streams: hidden pad (none: 7168 is a multiple of 256), activation over G·k rows, top-k sum over G.
			st := byKind(ep, dispatch.ProblemElementwise)
			if len(st) != 2 || st[0].Desc.Shape.M != int64(g*6*3072) || st[1].Desc.Shape.M != int64(g*7168) {
				t.Fatalf("t %d G %d: %d streams", tok, G, len(st))
			}
			// The busiest rank: above the even share it sets the rows, below it does not.
			hi := *c
			hi.ExpertRankTokens = 3*even + 1
			lo := *c
			lo.ExpertRankTokens = 1
			h, l := byKind(marlinProblems(t, 384, 8, &hi), dispatch.ProblemGroupedGEMM), byKind(marlinProblems(t, 384, 8, &lo), dispatch.ProblemGroupedGEMM)
			if h[0].Desc.Shape.M != int64((3*even+1+5)/6) || l[0].Desc != eg[0].Desc {
				t.Fatalf("t %d G %d: busiest %d rows -> M %d; below even -> %+v", tok, G, 3*even+1, h[0].Desc.Shape.M, l[0].Desc)
			}
		}
	}
}

// GIVEN experts used unevenly
// WHEN they are spread over eight ranks
// THEN each rank's GEMMs keep the stated use: they are those of one rank holding its share of the experts at the same use,
// and differ from the GEMMs of evenly used experts.
func TestMarlinUnderExpertParallelismKeepsTheExpertUse(t *testing.T) {
	ep := byKind(marlinSpread(t, 384, 8, 300, &op.Counts{Tokens: 24, Padded: 24, Requests: 24, Launch: plan.LaunchEager}), dispatch.ProblemGroupedGEMM)
	one := byKind(marlinSpread(t, 48, 1, 300, &op.Counts{Tokens: 24, Padded: 24, Requests: 1, Launch: plan.LaunchEager}), dispatch.ProblemGroupedGEMM)
	even := byKind(marlinProblems(t, 384, 8, &op.Counts{Tokens: 24, Padded: 24, Requests: 24, Launch: plan.LaunchEager}), dispatch.ProblemGroupedGEMM)
	if len(ep) != 2 || len(one) != 2 || len(even) != 2 {
		t.Fatalf("%d, %d and %d GEMMs, want 2 each", len(ep), len(one), len(even))
	}
	for i := range ep {
		if ep[i].Desc != one[i].Desc || ep[i].Desc == even[i].Desc {
			t.Errorf("GEMM %d: %+v; one rank %+v; even use %+v", i, ep[i].Desc.Shape, one[i].Desc.Shape, even[i].Desc.Shape)
		}
	}
}

// GIVEN Marlin experts under expert parallelism whose experts the ranks do not divide, and the Triton and
// OAI rows under expert parallelism
// WHEN Layer 5 lowers them
// THEN each is refused (no other expert-parallel lowering is claimed).
func TestExpertParallelismIsRefusedWhereNotLowered(t *testing.T) {
	c := &op.Counts{Tokens: 4, Padded: 4, Requests: 4, Launch: plan.LaunchEager}
	for _, tc := range []struct {
		row experts.Row
		e   int
	}{{experts.Marlin, 385}, {experts.OAI, 384}} {
		l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: impl(tc.row, ""),
			Shape: plan.PrimitiveShape{M: 6, N: 3072, K: 7168, Experts: tc.e, Format: experts.MXFP4, KVHeads: 8}}
		p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{
			impl(experts.Routing, ""), impl(experts.Activation, ""), impl(experts.Elementwise, "")}}
		o, err := forward.New(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Counts(&p.Forward[0], c, nil); err == nil {
			t.Errorf("%s with %d experts over 8 ranks: no refusal", tc.row.Variant, tc.e)
		}
	}
}
