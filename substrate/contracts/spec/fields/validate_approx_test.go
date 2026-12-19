package fields

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/check"
)

// GIVEN an estimation with an approximation WHEN validated THEN it is accepted under rule none and
// beside a stand-in that valid_when limits, and refused beside a stand-in for every value or for a
// value the stand-in is exact for: a value is never both exact and approximated.
func TestApproximationBesideALimitedStandIn(t *testing.T) {
	a := &Approximation{Mode: map[string]any{"m": nil}, Evidence: "e", Differs: "d", When: []Clause{{ValueIn: []string{"0"}}}}
	for _, tc := range []struct {
		name string
		e    Estimation
		ok   bool
	}{
		{"rule none", Estimation{Rule: RuleNone, Approximates: a}, true},
		{"limited stand-in, disjoint", Estimation{Rule: RuleLeaveUnset, Preserves: "p", ValidWhen: []Clause{{ValueIn: []string{"3"}}}, Approximates: a}, true},
		{"stand-in for every value", Estimation{Rule: RuleLeaveUnset, Preserves: "p", Approximates: a}, false},
		{"limited stand-in, overlapping", Estimation{Rule: RuleLeaveUnset, Preserves: "p", ValidWhen: []Clause{{ValueIn: []string{"0", "3"}}}, Approximates: a}, false},
	} {
		p := &validate.Problems{}
		tc.e.validate(p)
		if p.OK() != tc.ok {
			t.Errorf("%s: problems %v, want ok=%v", tc.name, p, tc.ok)
		}
	}
}
