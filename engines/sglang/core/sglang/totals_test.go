// Original to blis-sglang.

package sglang

import (
	"math/rand"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// GIVEN a set of one-token decoders under random bounds (windows, entry widths, caps, top-k)
// WHEN decoders join, leave and advance in random order
// THEN the set's O(1)-per-pass totals equal kernel.DecodeTotals.Add over the decoders' current
// contexts, recomputed from scratch, at every pass (the reference reading of the totals).
func TestSteadySetTotalsEqualAFreshSumAfterEveryPass(t *testing.T) {
	rng := rand.New(rand.NewSource(11))
	for trial := 0; trial < 300; trial++ {
		var bounds []kernel.DecodeBound
		for k := rng.Intn(4); k > 0; k-- {
			b := kernel.DecodeBound{Entry: 1 + rng.Intn(70)}
			if rng.Intn(2) == 0 {
				b.Cap = 1 + rng.Intn(40)
			}
			bounds = append(bounds, b)
		}
		var set steadySet
		set.reset(bounds)
		ctx := map[int]int{} // index -> current context
		for pass := 0; pass < 200; pass++ {
			for k := rng.Intn(3); k > 0; k-- {
				c := 1 + rng.Intn(3000)
				ctx[set.add(c)] = c
			}
			if len(ctx) > 0 && rng.Intn(3) == 0 {
				for i := range ctx {
					set.remove(i)
					delete(ctx, i)
					break
				}
			}
			set.advance()
			for i := range ctx {
				ctx[i]++
			}
			var want, got kernel.DecodeTotals
			want.Bounded = make([]int64, len(bounds))
			for _, c := range ctx {
				want.Add(c, bounds)
			}
			set.totals(&got)
			if len(want.Bounded) == 0 {
				want.Bounded = got.Bounded
			}
			if !reflect.DeepEqual(want, got) {
				t.Fatalf("trial %d pass %d bounds %+v: totals %+v, fresh sum %+v", trial, pass, bounds, got, want)
			}
		}
	}
}
