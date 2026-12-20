package forward

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

// GIVEN an entry on stream 2 up to 256 padded tokens (plan.LoweredLayer.Stream, StreamMaxTokens)
// WHEN its problems are put on their lane at 256 and at 257 padded tokens
// THEN at 256 the unstreamed problems move to stream 2 and a problem its role put on stream 3
// keeps it; at 257 none moves; an entry with no ceiling always moves; stream 0 never does.
func TestAnEntryRunsOnItsStreamUpToItsCeiling(t *testing.T) {
	var o Lowerer
	ps := func() []op.Problem { p := make([]op.Problem, 2); p[1].Stream = 3; return p }
	cases := []struct {
		stream, max int
		padded      int64
		want        [2]uint8
	}{
		{2, 256, 256, [2]uint8{2, 3}},
		{2, 256, 257, [2]uint8{0, 3}},
		{2, 0, 1 << 20, [2]uint8{2, 3}},
		{0, 0, 1, [2]uint8{0, 3}},
	}
	for _, c := range cases {
		p := ps()
		o.lane(&plan.LoweredLayer{Stream: c.stream, StreamMaxTokens: c.max}, c.padded, p)
		if got := [2]uint8{p[0].Stream, p[1].Stream}; got != c.want {
			t.Errorf("stream %d max %d at %d: %v, want %v", c.stream, c.max, c.padded, got, c.want)
		}
	}
}

// GIVEN two roles whose own class functions answer the same value
// WHEN the core asks each entry's context class
// THEN the classes differ: the core densifies classes over every role, so equal role-local classes
// of two roles must not share a class (and so a memoised context price).
func TestTwoRolesNeverShareAContextClass(t *testing.T) {
	var o Lowerer
	for _, n := range []string{"test_ctx_a", "test_ctx_b"} {
		RegisterRole(n, Role{Context: func(*Lowerer, *plan.LoweredLayer, *op.Shape, []op.Problem) ([]op.Problem, error) { return nil, nil },
			Class: func(*plan.LoweredLayer) int { return 7 }})
	}
	a := o.ContextClass(&plan.LoweredLayer{Role: "test_ctx_a"})
	b := o.ContextClass(&plan.LoweredLayer{Role: "test_ctx_b"})
	if a == b {
		t.Fatalf("both roles' class is %d", a)
	}
}
