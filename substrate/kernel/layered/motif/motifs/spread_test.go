package motifs

import (
	"math"
	"math/rand"
	"testing"
)

// The rule against dealing requests out: every SM walks its blocks, the last to finish ends the launch.
func TestBusiestIsWhatDealingRequestsOutGives(t *testing.T) {
	const sms, mean, longest = 148, 4600, 8200
	for _, c := range []struct{ requests, alike int64 }{{16, 8}, {24, 8}, {64, 8}, {128, 8}, {256, 8}, {512, 1}, {200, 1}, {2048, 1}} {
		rng, blocks, sum := rand.New(rand.NewSource(1)), c.requests*c.alike, 0.0
		const trials = 400
		for range trials {
			var load [sms]float64
			for r := range c.requests {
				k := mean + (longest-mean)*(2*rng.Float64()-1)
				for a := range c.alike {
					load[(r*c.alike+a)%sms] += k
				}
			}
			m := 0.0
			for _, l := range load {
				m = max(m, l)
			}
			sum += m / float64(Cdiv(blocks, sms))
		}
		got, want := float64(Busiest(mean, longest, blocks, c.alike, sms)), sum/trials
		if math.Abs(got/want-1) > 0.06 {
			t.Errorf("%d requests of %d blocks: %.0f keys a block on the busiest SM, dealing them out gives %.0f", c.requests, c.alike, got, want)
		}
	}
}

func TestBusiestLiesBetweenTheMeanAndTheLongest(t *testing.T) {
	for blocks := int64(1); blocks < 2000; blocks += 7 {
		if k := Busiest(1000, 3000, blocks, 8, 148); k > 3000 || k < 500 {
			t.Errorf("%d blocks: %d keys a block", blocks, k)
		}
		if k := Busiest(1000, 1000, blocks, 8, 148); k != 1000 {
			t.Errorf("%d blocks of requests alike: %d keys a block, want 1000", blocks, k)
		}
	}
}
