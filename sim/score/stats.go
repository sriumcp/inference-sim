// Package score holds the accuracy scoring of BLIS against measured benchmarks, at every level
// the invariance experiment gates (substrate/registry/experiments/invariance): end to end
// (e2e/PREREG2.md, e2e/PREREG3.md), and kernel (GATES.md amendments 4 and 7). It is the one
// implementation: the `blis score` command and the Python fit harness both call it, and no
// scoring logic lives anywhere else (DESIGN_R4.md R2).
//
// The package is pure: it reads values it is handed and returns values. It never runs a
// simulation, opens a file or terminates the process.
package score

import (
	"math"
	"sort"
)

// madScale makes a median absolute deviation a consistent estimate of a normal sigma.
const madScale = 1.4826

// FloorFactor turns a sigma into a perfect model's median |relative error| (0.674 sigma).
const FloorFactor = 0.674

// finite drops nil and non-finite values.
func finite(xs []*float64) []float64 {
	out := make([]float64, 0, len(xs))
	for _, x := range xs {
		if x != nil && !math.IsNaN(*x) && !math.IsInf(*x, 0) {
			out = append(out, *x)
		}
	}
	return out
}

// Median is Python's statistics.median: the middle value, or the mean of the two middle
// values. It returns false for an empty list.
func Median(xs []float64) (float64, bool) {
	if len(xs) == 0 {
		return 0, false
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2], true
	}
	return (s[n/2-1] + s[n/2]) / 2, true
}

// MedianOpt is Median over the finite values of xs; nil when there are none.
func MedianOpt(xs []*float64) *float64 {
	m, ok := Median(finite(xs))
	if !ok {
		return nil
	}
	return &m
}

// Percentile is linear interpolation between closest ranks, q in [0, 1] (numpy's default rule).
func Percentile(xs []float64, q float64) (float64, bool) {
	if len(xs) == 0 {
		return 0, false
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	k := float64(len(s)-1) * q
	lo := int(math.Floor(k))
	hi := lo + 1
	if hi > len(s)-1 {
		hi = len(s) - 1
	}
	return s[lo] + (s[hi]-s[lo])*(k-float64(lo)), true
}

// Sigma is the robust spread of residuals: 1.4826 times their median absolute deviation from
// their median. It needs two residuals.
func Sigma(res []float64) (float64, bool) {
	if len(res) < 2 {
		return 0, false
	}
	m, _ := Median(res)
	dev := make([]float64, len(res))
	for i, r := range res {
		dev[i] = math.Abs(r - m)
	}
	d, _ := Median(dev)
	return madScale * d, true
}

// LogResiduals are log(v / median(vals)) for every v; vals must be positive.
func LogResiduals(vals []float64) []float64 {
	m, _ := Median(vals)
	out := make([]float64, len(vals))
	for i, v := range vals {
		out[i] = math.Log(v / m)
	}
	return out
}

// RoundHalfEven rounds x to d decimals the way numpy.around does (scale, round half to even,
// unscale).
func RoundHalfEven(x float64, d int) float64 {
	p := math.Pow(10, float64(d))
	return math.RoundToEven(x*p) / p
}

// ptr returns a pointer to v.
func ptr(v float64) *float64 { return &v }
