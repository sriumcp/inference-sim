// EXPERIMENTAL (DESIGN_R4 §2, Layer 3).

package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// GIVEN experts split over 8 ranks and a third of 12 picks a token sent to expert 0
// WHEN steps grow
// THEN the rank that holds it has its even share of the other picks and all of those; its tiles are at least what its rows fill,
// at most one partly filled for each of its experts more, and no fewer than an even rank's; and no sink is the plain routing.
func TestASinkLoadsOneExpertOfTheRank(t *testing.T) {
	const experts, ranks, picks, sink, block = 256, 8, 8, 4, 64
	for _, tokens := range []int64{1, 16, 128, 8192} {
		even := moe.Routing{T: tokens, E: experts, K: picks, L: experts / ranks}
		busy := even
		busy.Sink = sink
		rows := float64(tokens*picks)/ranks + float64(tokens*sink)
		if got := busy.LocalPairs(); got != rows {
			t.Errorf("%d tokens: %g rows on the rank, want %g", tokens, got, rows)
		}
		if got := busy.Pairs(); got != tokens*(picks+sink) {
			t.Errorf("%d tokens: %d picks", tokens, got)
		}
		tiles := busy.Tiles(block)
		if tiles < rows/block || tiles > rows/block+experts/ranks || tiles < even.Tiles(block) {
			t.Errorf("%d tokens: %g tiles of %d rows for %g rows", tokens, tiles, block, rows)
		}
		if a := busy.Active(); a < math.Max(even.Active(), 1) || a > experts/ranks {
			t.Errorf("%d tokens: %g experts with a row, %g without the sink", tokens, a, even.Active())
		}
	}
}
