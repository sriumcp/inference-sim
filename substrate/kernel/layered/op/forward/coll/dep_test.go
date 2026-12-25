package coll_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	mcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

func dep(role string, n int) plan.LoweredLayer {
	return plan.LoweredLayer{Role: role, KernelImpl: row, Shape: plan.PrimitiveShape{N: 7168, M: 6}, Collective: &plan.Collective{Group: n}}
}

// GIVEN the naive data-parallel expert dispatch and combine of DeepSeek-V4 (hidden 7168, top-k 6) over 8
// ranks, at padded token counts 1..300 graphed (buckets 1, 8, 16, ...) and eager, with the group's tokens
// unstated (ranks alike) or stated
// WHEN Layer 5 lowers them
// THEN the dispatch is three all-gathers (hidden bf16, top-k weights fp32, top-k ids int32) and the
// combine one reduce-scatter of the hidden; all four move the group's rows, 8 x this rank's launch rows
// when unstated, else the stated count rounded up to 8 equal parts (never below 8 x nothing: a stated count
// below this rank's rows is raised to them); the bytes are those rows times the tensor widths, so the
// dispatch moves exactly rows·(2H + 8k) bytes and the combine rows·2H; captured unless eager.
func TestTheExpertDispatchAndCombineMoveTheGroupsRows(t *testing.T) {
	buckets := []int{1, 8, 16, 24, 32, 64, 128, 256, 512}
	for _, eager := range []bool{false, true} {
		for pad := 1; pad <= 300; pad++ {
			for _, group := range []int{0, 8 * pad, 8*pad + 3, 5 * pad, 1} {
				c := &op.Counts{Tokens: pad, Padded: pad, Requests: 1, Launch: plan.LaunchGraph, GroupTokens: group}
				if eager {
					c.Launch = plan.LaunchEager
				}
				d, cb := dep(plan.RoleMoEDispatch, 8), dep(plan.RoleMoECombine, 8)
				p := &plan.PoolPlan{Forward: []plan.LoweredLayer{d, cb}}
				p.Graphs.Buckets = buckets
				o, err := forward.New(p)
				if err != nil {
					t.Fatal(err)
				}
				t0 := o.Padded(c)
				want := 8 * t0
				if group > 0 {
					want = max(int64(group), t0)
					want = (want + 7) / 8 * 8
				}
				dp, err := o.Counts(&p.Forward[0], c, nil)
				if err != nil {
					t.Fatal(err)
				}
				cp, err := o.Counts(&p.Forward[1], c, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(dp) != 3 || len(cp) != 1 {
					t.Fatalf("pad %d: %d dispatch, %d combine problems", pad, len(dp), len(cp))
				}
				var graph uint32
				if !eager {
					graph = motifs.FlagGraph
				}
				var bytes int64
				for _, x := range dp {
					s := x.Desc.Shape
					if s.M != want || s.Coll.Group != 8 || s.Flags != mcoll.FlagAllGather|graph {
						t.Fatalf("pad %d group %d: dispatch %+v, want %d rows", pad, group, s, want)
					}
					bytes += s.Coll.Bytes
				}
				if bytes != want*(2*7168+8*6) {
					t.Fatalf("pad %d group %d: dispatch moves %d bytes, want %d", pad, group, bytes, want*(2*7168+8*6))
				}
				s := cp[0].Desc.Shape
				if s.M != want || s.Coll.Bytes != want*7168*2 || s.Flags != mcoll.FlagReduceScatter|graph {
					t.Fatalf("pad %d group %d: combine %+v", pad, group, s)
				}
			}
		}
	}
}

// GIVEN a dispatch entry whose activations are quantized before it (NVFP4: 4 bits and an 8-bit scale per 16 elements)
// WHEN Layer 5 lowers it beside the bf16 one
// THEN it moves the packed hidden states and their scales, 9/32 of the bf16 bytes, and the same routes.
func TestAQuantizedDispatchMovesThePackedActivations(t *testing.T) {
	plain, packed := dep(plan.RoleMoEDispatch, 8), dep(plan.RoleMoEDispatch, 8)
	packed.Shape.Format = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 16}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{plain, packed}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	moved := func(i int) (b int64) {
		ps, err := o.Counts(&p.Forward[i], &op.Counts{Tokens: 64, Padded: 64, Requests: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range ps {
			b += x.Desc.Shape.Coll.Bytes
		}
		return b
	}
	routes := int64(8 * 64 * 2 * 4 * 6)
	if a, b := moved(0)-routes, moved(1)-routes; b*32 != a*9 {
		t.Errorf("bf16 activations move %d bytes, packed ones %d", a, b)
	}
}

// GIVEN dispatch and combine entries over one rank or with no hidden size
// WHEN Layer 5 lowers them
// THEN each is refused naming Layer 5 (a group of one dispatches nothing; the plan must not state it).
func TestTheExpertDispatchRefusesAGroupOfOne(t *testing.T) {
	c := &op.Counts{Tokens: 4, Padded: 4, Requests: 4, Launch: plan.LaunchEager}
	for _, l := range []plan.LoweredLayer{dep(plan.RoleMoEDispatch, 1), dep(plan.RoleMoECombine, 1),
		{Role: plan.RoleMoECombine, KernelImpl: row, Collective: &plan.Collective{Group: 8}}} {
		p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}}
		o, err := forward.New(p)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := o.Counts(&p.Forward[0], c, nil); err == nil {
			t.Errorf("%s group %v hidden %d: no refusal", l.Role, l.Collective, l.Shape.N)
		}
	}
}

// GIVEN a forward with and without a dispatch entry
// WHEN the core asks which batch features it reads
// THEN only the dispatching forward reads the data-parallel group's tokens (any other refuses them).
func TestOnlyADispatchingForwardReadsTheGroupsTokens(t *testing.T) {
	with, err := forward.New(&plan.PoolPlan{Forward: []plan.LoweredLayer{dep(plan.RoleMoEDispatch, 8)}})
	if err != nil {
		t.Fatal(err)
	}
	without, err := forward.New(&plan.PoolPlan{Forward: []plan.LoweredLayer{dep(plan.RoleMoECombine, 8)}})
	if err != nil {
		t.Fatal(err)
	}
	if with.Handles()&op.FeatureGroupTokens == 0 || without.Handles()&op.FeatureGroupTokens != 0 {
		t.Errorf("with dispatch %b, without %b", with.Handles(), without.Handles())
	}
}
