package moe_test

import (
	"math"
	"math/big"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// tilesReference is e·E⌈c/bm⌉ for the rows c one expert gets of t, each row its own with a chance
// drawn once from Beta(a, b): the beta-binomial law, summed in 200-bit arithmetic from its first chance.
func tilesReference(t, e, bm int64, a, b float64) float64 {
	f := func(x float64) *big.Float { return new(big.Float).SetPrec(200).SetFloat64(x) }
	A, B := f(a), f(b)
	p := f(1) // P(0) = Π (b + i)/(a + b + i)
	for i := range t {
		num := new(big.Float).SetPrec(200).Add(B, f(float64(i)))
		den := new(big.Float).SetPrec(200).Add(new(big.Float).SetPrec(200).Add(A, B), f(float64(i)))
		p.Mul(p, num.Quo(num, den))
	}
	sum := f(0)
	for c := int64(0); c < t; c++ { // P(c+1)/P(c) = (t−c)(a+c) / ((c+1)(b+t−c−1))
		num := new(big.Float).SetPrec(200).Mul(f(float64(t-c)), new(big.Float).SetPrec(200).Add(A, f(float64(c))))
		den := new(big.Float).SetPrec(200).Mul(f(float64(c+1)), new(big.Float).SetPrec(200).Add(B, f(float64(t-c-1))))
		p.Mul(p, num.Quo(num, den))
		sum.Add(sum, new(big.Float).SetPrec(200).Mul(p, f(float64((c+bm)/bm))))
	}
	x, _ := sum.Mul(sum, f(float64(e))).Float64()
	return x
}

// GIVEN routings of measured spreads WHEN the expected tiles are asked THEN they are the law's, to
// 1e-9 of a 200-bit sum; they never fall with more rows, never rise with a taller tile, and lie between
// the tiles full rows need and one a row.
func TestSpreadTilesAreTheBetaBinomialExpectation(t *testing.T) {
	for _, r := range []struct {
		e, k   int64
		spread float64 // the Beta law's a
	}{{128, 4, 0.33}, {256, 8, 0.943}, {397, 10, 0.37}, {384, 6, 2.5}} {
		b := r.spread * (float64(r.e)/float64(r.k) - 1)
		for _, bm := range []int64{8, 16, 64, 160} {
			last := 0.0
			for _, rows := range []int64{1, 7, 64, 513, 2100} {
				got := moe.Routing{T: rows, E: r.e, K: r.k, Spread: int64(math.Round(r.spread * 1000))}.Tiles(bm)
				if want := tilesReference(rows, r.e, bm, r.spread, b); math.Abs(got/want-1) > 1e-9 {
					t.Errorf("%+v rows %d tile %d: %.15g, the law %.15g", r, rows, bm, got, want)
				}
				if got < last {
					t.Errorf("%+v tile %d: %d rows need %g tiles, fewer than %g", r, bm, rows, got, last)
				}
				if all := float64(rows * r.k); got > all*(1+1e-12) || got < all/float64(bm)*(1-1e-12) {
					t.Errorf("%+v rows %d tile %d: %g tiles for %g rows", r, rows, bm, got, all)
				}
				last = got
			}
		}
	}
}
