// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).

package deepgemm

import (
	"math/rand/v2"
	"testing"
)

// GIVEN any block-FP8 GEMM on a Blackwell GPU WHEN the older library lays it out THEN no layout of the tiles that the library
// has needs fewer waves, no tile has fewer than 128 rows, and a problem of 1 to 128 rows has the layout of 128.
func TestTheOlderBlackwellLayoutTakesTheFewestWaves(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	waves := func(m, n, bm, bn, sms int64) int64 { return cdiv(cdiv(m, bm)*cdiv(n, bn), sms) }
	for range 3000 {
		m, n, k, sms := 1+r.Int64N(5000), 1+r.Int64N(20000), BlockK*(1+r.Int64N(200)), 40+r.Int64N(120)
		c, err := SM100Waves(m, n, k, sms)
		if err != nil {
			t.Fatal(err)
		}
		if c.BlockM < 128 || c.BlockM%128 != 0 || c.BlockN > 256 {
			t.Fatalf("m %d n %d k %d on %d SMs: tile %+v", m, n, k, sms, c)
		}
		for bm := int64(128); bm <= 256; bm *= 2 {
			for bn := int64(32); bn <= 256; bn += 32 {
				if got, other := waves(m, n, c.BlockM, c.BlockN, sms), waves(m, n, bm, bn, sms); other < got {
					t.Fatalf("m %d n %d on %d SMs: %d waves of %+v, but %d of %dx%d", m, n, sms, got, c, other, bm, bn)
				}
			}
		}
		one, _ := SM100Waves(1+r.Int64N(128), n, k, sms)
		if full, _ := SM100Waves(128, n, k, sms); one != full {
			t.Fatalf("n %d k %d on %d SMs: a short step has %+v, 128 rows %+v", n, k, sms, one, full)
		}
	}
	for _, bad := range [][4]int64{{0, 1, 128, 148}, {1, 0, 128, 148}, {1, 1, 100, 148}, {1, 1, 128, 0}} {
		if _, err := SM100Waves(bad[0], bad[1], bad[2], bad[3]); err == nil {
			t.Errorf("%v: laid out", bad)
		}
	}
}
