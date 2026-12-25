package csa

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// GIVEN an entry's eager host terms, each with one condition (a token floor, a token ceiling,
// prefill rows, decode rows, a count per chunk of prefill rows)
// WHEN the counts are summed at steps on either side of each condition
// THEN a term counts exactly where its condition holds, and a per-chunk term once per started chunk.
func TestEagerHostTermsCountWhereTheirConditionsHold(t *testing.T) {
	ops := func(n float64) plan.HostCount { return plan.HostCount{Ops: n} }
	l := &plan.LoweredLayer{EagerHost: &[]plan.HostTerm{
		{Count: ops(1)},
		{Count: ops(10), MaxTokens: 16},
		{Count: ops(100), MinTokens: 17},
		{Count: ops(1000), Prefill: true},
		{Count: ops(10000), Decode: true},
		{Count: ops(100000), Prefill: true, PerChunk: 4},
	}}
	cases := []struct {
		t    int64
		g    Geometry
		want float64
	}{
		{16, Geometry{Bd: 16}, 1 + 10 + 10000},
		{17, Geometry{Bd: 17}, 1 + 100 + 10000},
		{512, Geometry{Bp: 1}, 1 + 100 + 1000 + 100000},
		{512, Geometry{Bp: 4}, 1 + 100 + 1000 + 100000},
		{512, Geometry{Bp: 5, Bd: 3}, 1 + 100 + 1000 + 10000 + 200000},
	}
	for _, c := range cases {
		if got := eagerCount(l, c.t, c.g).Ops; got != c.want {
			t.Errorf("tokens %d geometry %+v: %g actions, want %g", c.t, c.g, got, c.want)
		}
	}
}
