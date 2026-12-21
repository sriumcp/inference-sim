package moe

import (
	"math"
	"testing"
)

// GIVEN uniform routing of T tokens over E experts (top-k), of which A carry one input
// WHEN the experts' active count and row tiles are taken
// THEN the alike rows count as one token for the active experts (T − A + 1 patterns); one alike
// row is no alike row; at a tile taller than every count the tiles are the active experts; and the
// pattern adds to the independent tokens' tiles at least nothing and at most ⌈A/bm⌉ on each of its
// k experts.
func TestAlikeRowsRouteAsOnePattern(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) <= 1e-9*max(1, math.Abs(b)) }
	for _, e := range []int64{64, 384} {
		for _, k := range []int64{2, 8} {
			for _, T := range []int64{1, 8, 16, 1024, 8192} {
				for _, A := range []int64{0, 1, 2, T / 2, T - 1, T} {
					if A > T {
						continue
					}
					r, free := Routing{T: T, E: e, K: k, A: A}, Routing{T: T, E: e, K: k}
					if A <= 1 {
						if r.Active() != free.Active() || r.Tiles(16) != free.Tiles(16) {
							t.Fatalf("T %d A %d: one alike row changes the routing", T, A)
						}
						continue
					}
					if want := (Routing{T: T - A + 1, E: e, K: k}).Active(); !near(r.Active(), want) {
						t.Fatalf("E %d k %d T %d A %d: active %v, want %v", e, k, T, A, r.Active(), want)
					}
					if !near(r.Tiles(T+1), r.Active()) {
						t.Fatalf("E %d k %d T %d A %d: tiles at a tall tile %v, active %v", e, k, T, A, r.Tiles(T+1), r.Active())
					}
					rest := Routing{T: T - A, E: e, K: k}
					for _, bm := range []int64{16, 64} {
						lo, hi := rest.Tiles(bm), rest.Tiles(bm)+float64(k*((A+bm-1)/bm))
						if got := r.Tiles(bm); got < lo*(1-1e-9) || got > hi*(1+1e-9) {
							t.Fatalf("E %d k %d T %d A %d bm %d: tiles %v outside [%v, %v]", e, k, T, A, bm, got, lo, hi)
						}
					}
				}
			}
		}
	}
}
