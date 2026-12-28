package moe

import (
	"math"
	"math/rand/v2"
	"testing"
)

// GIVEN k distinct experts of e drawn at random, on ranks of l experts each
// WHEN the picks on the rank that holds the most are averaged over many draws
// THEN MostPicks is that average; where one rank holds every expert it is k, and with one pick it is one.
func TestMostPicksIsTheBusiestRanksShare(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for _, c := range []struct{ e, l, k int64 }{{128, 16, 4}, {128, 32, 4}, {384, 48, 6}, {256, 128, 8}, {16, 2, 8}} {
		const draws = 40000
		sum := 0.0
		for range draws {
			held := make([]int64, c.e/c.l)
			most := int64(0)
			for _, x := range rng.Perm(int(c.e))[:c.k] {
				held[int64(x)/c.l]++
				most = max(most, held[int64(x)/c.l])
			}
			sum += float64(most)
		}
		if got, want := MostPicks(c.e, c.l, c.k), sum/draws; math.Abs(got-want) > 0.02 {
			t.Errorf("%d of %d experts, %d a rank: %v, drawn %v", c.k, c.e, c.l, got, want)
		}
	}
	if got := MostPicks(128, 128, 4); got != 4 {
		t.Errorf("one rank: %v", got)
	}
	if got := MostPicks(128, 16, 1); math.Abs(got-1) > 1e-9 {
		t.Errorf("one pick: %v", got)
	}
}

// GIVEN tokens of an expert-parallel group, some of which pick alike
// WHEN the rank that holds more of their picks is priced
// THEN its rows are its share of the independent tokens and every pick it holds, its tiles hold those rows, more picks never
// mean less work, and a rank already busier with the independent tokens is priced as it is.
func TestTheRankOfTheAlikeRowsRunsTheirPicks(t *testing.T) {
	const e, l, k = 128, 16, 4
	for _, T := range []int64{64, 1024, 9216} {
		for _, A := range []int64{T / 8, T / 2, 3 * T / 4, T} {
			rows, tiles, active := 0.0, 0.0, 0.0
			for _, picks := range []int64{1000, 1670, 4000} {
				r := Routing{T: T, E: e, L: l, K: k, A: A, Picks: picks}
				if want := float64((T-A)*k*l)/e + float64(picks*A)/1000; math.Abs(r.LocalPairs()-want) > 1e-6*want {
					t.Errorf("T %d A %d picks %d: %v rows, want %v", T, A, picks, r.LocalPairs(), want)
				}
				if r.Tiles(64)*64 < r.LocalPairs()*(1-1e-9) || r.Active() > l {
					t.Errorf("T %d A %d picks %d: %v tiles of 64 for %v rows, %v experts", T, A, picks, r.Tiles(64), r.LocalPairs(), r.Active())
				}
				if r.LocalPairs() < rows || r.Tiles(64) < tiles || r.Active() < active {
					t.Errorf("T %d A %d: %d picks run less than fewer do", T, A, picks)
				}
				rows, tiles, active = r.LocalPairs(), r.Tiles(64), r.Active()
			}
		}
	}
	busy := Routing{T: 1024, E: e, L: l, K: k, A: 8, Picks: 1000, Busy: 3000}
	alone := Routing{T: 1016, E: e, L: l, K: k, Busy: 2977}
	if busy.LocalPairs() != alone.LocalPairs() || busy.Tiles(64) != alone.Tiles(64) {
		t.Errorf("eight alike rows move the busiest rank: %v rows, %v without", busy.LocalPairs(), alone.LocalPairs())
	}
}
