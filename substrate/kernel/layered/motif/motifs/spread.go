// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

package motifs

import "math"

// Busiest is the keys a tile holds, on average, on the SM with the most work, where requests of mean keys on average and
// longest at most are dealt to SMs in fixed order, tiles to each: longest for one tile, and nearer the mean the more tiles
// add up. The requests' keys are taken as evenly spread about the mean (standard deviation (longest-mean)/sqrt 3), and the
// sum of an SM's tiles as normal, whose expected maximum over sms draws is the usual extreme-value approximation.
func Busiest(mean, longest, tiles, sms int64) int64 {
	if longest <= mean || tiles <= 1 || sms <= 2 {
		return max(mean, longest)
	}
	r := math.Sqrt(2 * math.Log(float64(sms)))
	z := r - (math.Log(math.Log(float64(sms)))+math.Log(4*math.Pi))/(2*r)
	return mean + int64(float64(longest-mean)*min(1, max(0, z)/math.Sqrt(3*float64(tiles))))
}
