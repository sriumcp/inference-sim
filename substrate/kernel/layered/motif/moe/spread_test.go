package moe

import (
	"math"
	"math/rand"
	"testing"
)

// TestSpreadMatchesDrawnRouting draws experts whose pick chances follow the spread's Beta law and
// checks the closed forms for active experts and tiles against the draws; a uniform reading fails both.
func TestSpreadMatchesDrawnRouting(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	gamma := func(a float64) float64 { // Marsaglia-Tsang, a < 1 by the boost
		boost := 1.0
		if a < 1 {
			boost = math.Pow(rng.Float64(), 1/a)
			a++
		}
		d := a - 1.0/3
		c := 1 / math.Sqrt(9*d)
		for {
			x := rng.NormFloat64()
			u := 1 + c*x
			v := u * u * u
			if v > 0 && math.Log(rng.Float64()) < 0.5*x*x+d-d*v+d*math.Log(v) {
				return boost * d * v
			}
		}
	}
	for _, r := range []Routing{{T: 16, E: 128, K: 4, Spread: 350}, {T: 200, E: 256, K: 8, Spread: 1200}} {
		a, b := r.beta()
		const experts, bm = 60000, 16
		var active, tiles float64
		for range experts {
			x, y := gamma(a), gamma(b)
			n := int64(0)
			for range r.T {
				if rng.Float64() < x/(x+y) {
					n++
				}
			}
			if n > 0 {
				active++
			}
			tiles += float64((n + bm - 1) / bm)
		}
		scale := float64(r.E) / experts
		uniform := Routing{T: r.T, E: r.E, K: r.K}
		if got, want := r.Active(), active*scale; math.Abs(got/want-1) > 0.02 {
			t.Errorf("%+v active %.2f, drawn %.2f", r, got, want)
		}
		if got, want := r.Tiles(bm), tiles*scale; math.Abs(got/want-1) > 0.02 {
			t.Errorf("%+v tiles %.2f, drawn %.2f", r, got, want)
		}
		if uniform.Active() < 1.1*r.Active() {
			t.Errorf("%+v: the spread changes nothing: uniform %.2f, spread %.2f", r, uniform.Active(), r.Active())
		}
	}
	// A wide spread is uniform routing.
	u, w := Routing{T: 64, E: 128, K: 4}, Routing{T: 64, E: 128, K: 4, Spread: 1000000}
	if math.Abs(w.Active()/u.Active()-1) > 1e-2 || math.Abs(w.Tiles(8)/u.Tiles(8)-1) > 1e-2 {
		t.Errorf("spread 1000: active %.3f tiles %.3f, uniform %.3f %.3f", w.Active(), w.Tiles(8), u.Active(), u.Tiles(8))
	}
}
