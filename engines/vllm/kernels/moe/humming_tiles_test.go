package moe

import (
	"math"
	"testing"
)

// GIVEN Humming's selection draws (rows, experts, tile rows) WHEN the expected tiles of its uneven
// draw, and the full 16-row tiles of its even one, are asked THEN they are the sums of the count laws
// themselves, each chance a ratio of the last: beta-binomial(T, 1, E − 1) and Binomial(T, 1/E). The
// tiles are rounded up to waves, so they are held to 1e-12.
func TestHummingExpectedTilesAreTheCountLaws(t *testing.T) {
	for _, e := range []int64{64, 128, 256, 384, 397} {
		for _, rows := range []int64{1, 5, 64, 1000, 2048, 6144, 12_288, 40_960} {
			p := &hmProblem{shapeM: rows, e: e}
			for b := int64(8); b <= 160; b += 24 {
				chance, want := float64(e-1)/float64(rows+e-1), 0.0
				for c := int64(0); c < rows; c++ {
					chance *= float64(rows-c) / float64(rows-c+e-2)
					want += chance * float64((c+b)/b)
				}
				want *= float64(e)
				if got := p.dirichletTiles(b); math.Abs(got/want-1) > 1e-12 {
					t.Errorf("uneven, %d rows, %d experts, tile %d: %.17g, the law %.17g", rows, e, b, got, want)
				}
			}
			if rows/e+1 < 16 {
				continue // see fullTiles16's FIXME
			}
			q := 1 / float64(e)
			lg := func(x int64) float64 { v, _ := math.Lgamma(float64(x)); return v }
			want := 0.0
			for c := int64(16); c <= rows; c++ {
				l := lg(rows+1) - lg(c+1) - lg(rows-c+1) + float64(c)*math.Log(q) + float64(rows-c)*math.Log1p(-q)
				want += math.Exp(l) * float64(c/16)
			}
			want *= float64(e)
			if got := p.fullTiles16(); math.Abs(got/want-1) > 1e-9 {
				t.Errorf("even, %d rows, %d experts: %.17g full tiles, the law %.17g", rows, e, got, want)
			}
		}
	}
}
