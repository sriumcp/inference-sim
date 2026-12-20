package compose

import (
	"math"
	"testing"
)

// GIVEN random segments of device-lane and host terms, each repeated a random number of times
// WHEN one program adds every repeat as its own segment (Add, EndSegment) and another adds each
// segment once scaled (AddTimes, EndSegmentTimes)
// THEN the two step figures agree to rounding: n identical segments cost n times one.
func TestScaledSegmentsEqualRepeatedSegments(t *testing.T) {
	r := stream("times")
	for trial := 0; trial < 200; trial++ {
		var rep, sc Program
		for s := 0; s < 1+r.IntN(6); s++ {
			n := 1 + r.IntN(60)
			var ts []Term
			for k := 0; k < 1+r.IntN(5); k++ {
				ch := Device
				if r.IntN(4) == 0 {
					ch = Channel(1 + r.IntN(int(numChannels)-1))
				}
				ts = append(ts, Term{Chan: ch, Lane: uint8(r.IntN(3)), Price: r.Float64() * 1e-3})
			}
			for i := 0; i < n; i++ {
				for _, t := range ts {
					rep.Add(t)
				}
				rep.EndSegment()
			}
			for _, t := range ts {
				sc.AddTimes(t, float64(n))
			}
			sc.EndSegmentTimes(float64(n))
		}
		var c Composer
		a, an := c.Seconds(&rep)
		b, bn := c.Seconds(&sc)
		if math.Abs(a-b) > 1e-12*a || math.Abs(an-bn) > 1e-12*an {
			t.Fatalf("trial %d: repeated %g/%g, scaled %g/%g", trial, a, an, b, bn)
		}
	}
}
