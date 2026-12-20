package coll_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	mcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/coll"
)

var row = plan.KernelImpl{Library: "lib", Variant: "v", CodeHash: "h", Toolkit: "t", Version: "1", Arch: "sm_90a"}

func lower(t *testing.T, l plan.LoweredLayer, c *op.Counts, buckets []int) []op.Problem {
	t.Helper()
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}}
	p.Graphs.Buckets = buckets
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

// GIVEN an all-reduce+norm entry (hidden 2880) at TP 1 and 4, a graphed step of 5 tokens under
// capture buckets {1, 8}, and the same entry marked Eager
// WHEN Layer 5 lowers it
// THEN it is one collective problem over the padded 8 tokens, 8 x 2880 x 2 bytes, with the norm
// flag, the group the plan states (1 when it states none), captured unless the entry is eager.
func TestAllReduceNormIsOneProblemOverThePaddedTokens(t *testing.T) {
	c := &op.Counts{Tokens: 5, Padded: 5, Requests: 5, Launch: plan.LaunchGraph}
	for _, tc := range []struct {
		col   *plan.Collective
		eager bool
		group int32
		graph uint32
	}{{nil, false, 1, motifs.FlagGraph}, {&plan.Collective{Group: 4}, false, 4, motifs.FlagGraph}, {&plan.Collective{Group: 4}, true, 4, 0}} {
		l := plan.LoweredLayer{Role: plan.RoleAllReduceNorm, KernelImpl: row, Shape: plan.PrimitiveShape{N: 2880}, Collective: tc.col, Eager: tc.eager}
		probs := lower(t, l, c, []int{1, 8})
		if len(probs) != 1 {
			t.Fatalf("%d problems, want 1", len(probs))
		}
		d := probs[0].Desc
		if d.Kind != dispatch.ProblemCollective || d.Shape.M != 8 || d.Shape.N != 2880 || d.Shape.Coll.Bytes != 8*2880*2 ||
			d.Shape.Coll.Group != tc.group || d.Shape.Flags != mcoll.FlagNorm|tc.graph {
			t.Errorf("group %d eager %v: %+v", tc.group, tc.eager, d)
		}
	}
}

// GIVEN a logits-gather entry over vocabulary 201088 and a step of 3 requests (40 tokens)
// WHEN Layer 5 lowers it at TP 1 and TP 8
// THEN TP 1 gathers nothing, and TP 8 is one all-gather of the 3 requests' rows: 3 x 201088 x 2
// bytes of output, unpadded.
func TestLogitsGatherIsTheRequestsRows(t *testing.T) {
	c := &op.Counts{Tokens: 40, Padded: 40, Requests: 3, Launch: plan.LaunchGraph}
	l := plan.LoweredLayer{Role: plan.RoleLogitsGather, KernelImpl: row, Shape: plan.PrimitiveShape{N: 201088}}
	if probs := lower(t, l, c, []int{64}); len(probs) != 0 {
		t.Errorf("TP 1: %d problems, want none", len(probs))
	}
	l.Collective = &plan.Collective{Group: 8}
	probs := lower(t, l, c, []int{64})
	if len(probs) != 1 {
		t.Fatalf("%d problems, want 1", len(probs))
	}
	s := probs[0].Desc.Shape
	if s.Coll.Bytes != 3*201088*2 || s.Coll.Group != 8 || s.Flags != mcoll.FlagAllGather|motifs.FlagGraph {
		t.Errorf("%+v", s)
	}
}

// GIVEN the embedding's all-reduce of 16 tokens x 2880
// WHEN appended at one rank and at two
// THEN one rank appends nothing and two append one collective problem without the norm flag.
func TestEmbeddingAllReduce(t *testing.T) {
	if got := coll.AppendAllReduce(nil, 0, 16, 2880, 1, motifs.FlagGraph); len(got) != 0 {
		t.Errorf("one rank: %d problems", len(got))
	}
	got := coll.AppendAllReduce(nil, 3, 16, 2880, 2, 0)
	if len(got) != 1 || got[0].Row != 3 || got[0].Desc.Shape.Coll.Bytes != 16*2880*2 || got[0].Desc.Shape.Flags != 0 {
		t.Errorf("two ranks: %+v", got)
	}
}
