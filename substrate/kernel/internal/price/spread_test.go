package price

import (
	"math"
	"testing"
)

// TestExpertsTouchedUnderSpread: one token reaches top_k experts whatever the spread, more tokens reach
// fewer experts the more uneven the use, and a very wide spread is uniform routing.
func TestExpertsTouchedUnderSpread(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-3*b }
	if got := ExpertsTouched(1, 128, 4, 128, 0.35); !near(got, 4) {
		t.Errorf("one token reaches %.3f experts, want 4", got)
	}
	u, m, s := ExpertsTouched(32, 128, 4, 128, 0), ExpertsTouched(32, 128, 4, 128, 1), ExpertsTouched(32, 128, 4, 128, 0.35)
	if !(s < 0.85*m && m < 0.9*u) {
		t.Errorf("32 tokens: uniform %.1f, spread 1 %.1f, spread 0.35 %.1f; want strictly fewer", u, m, s)
	}
	if got := ExpertsTouched(32, 128, 4, 128, 1e3); math.Abs(got/u-1) > 1e-2 {
		t.Errorf("spread 1000 reaches %.2f, uniform %.2f", got, u)
	}
}
