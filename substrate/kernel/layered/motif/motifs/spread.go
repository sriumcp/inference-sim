// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

package motifs

import "math"

// Busiest is the keys a block holds, on average, on the SM with the most work, where blocks of requests with mean keys on
// average and longest at most are dealt to sms in fixed order, alike neighbours to each request (its heads): longest while
// an SM has one block at most. The requests' keys are taken as evenly spread about the mean (standard deviation
// (longest-mean)/sqrt 3) and the sum of an SM's blocks as normal. The SMs that get one block more than the others compete
// among themselves, and neighbours that hold the same requests count once.
func Busiest(mean, longest, blocks, alike, sms int64) int64 {
	most := Cdiv(blocks, sms)
	if longest <= mean || most <= 1 {
		return max(mean, longest)
	}
	full := blocks - (most-1)*sms
	keys := func(each, holders int64) float64 {
		if holders <= 0 {
			return 0
		}
		spread := float64(longest-mean) * math.Sqrt(Ratio(each, 3)) * expectedMax(Cdiv(holders, max(alike, 1)))
		return min(float64(each*mean)+spread, float64(each*longest))
	}
	return int64(max(keys(most, full), keys(most-1, sms-full)) / float64(most))
}

// expectedMax is the expected largest of n standard normal draws, by Blom's formula.
func expectedMax(n int64) float64 {
	p := (float64(n) - 0.375) / (float64(n) + 0.25)
	return math.Sqrt2 * math.Erfinv(2*p-1)
}
