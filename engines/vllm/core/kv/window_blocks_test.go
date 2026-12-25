// Original to blis-vllm.

package kv

import (
	"math/rand"
	"testing"
)

// GIVEN a request whose table spans sliding-window groups of drawn windows and block sizes, with prefix
// caching on or off
// WHEN it runs steps of drawn sizes, one token or several, with none or one step in flight
// THEN at any point it holds, in each group, the blocks its tokens fill less those wholly below
// the window of its processed tokens, and no others: a skipped block goes back to the pool at the step that
// skips it, once.
// AND a one-token step below DecodeQuiet's bounds leaves the pool as it was, and such steps are common.
func TestAWindowHoldsExactlyItsBlocksAndQuietStepsChangeNone(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	quiet, loud := 0, 0
	for c := range 200 {
		sizes := []int{4, 8, 16}
		groups := []Group{{Kind: FullAttention, BlockSize: 16}}
		for range 1 + rng.Intn(3) {
			groups = append(groups, Group{Kind: SlidingWindow, Window: 1 + rng.Intn(60), BlockSize: sizes[rng.Intn(3)]})
		}
		caching := c%2 == 0
		const total = 5000
		m := NewManagerWith(total, 16, 4096, caching, 0, Options{Groups: groups})
		free := m.Pool.NumFree()
		prompt := make([]int64, 1+rng.Intn(100))
		for i := range prompt {
			prompt[i] = int64(rng.Intn(1000))
		}
		tokens := append([]int64(nil), prompt...)
		for len(tokens) < 600 {
			tokens = append(tokens, int64(rng.Intn(1000)))
		}
		hashes := BlockHashes(tokens, m.HashBlockSize(), BlockKeys{})
		computed, last := 0, 0
		for computed < 500 {
			n := 1
			if computed == 0 {
				n = len(prompt)
			} else if rng.Intn(20) == 0 {
				n = 1 + rng.Intn(40)
			}
			inFlight := last * rng.Intn(2)
			processed := computed - inFlight
			below, processedBelow := m.DecodeQuiet("r", 0)
			isQuiet := computed > 0 && n == 1 && computed+1 < below && processed < processedBelow
			before := m.Pool.NumFree()
			if !m.Allocate("r", Alloc{Computed: computed, New: n, Hashes: hashes, NumTokens: computed + n, InFlight: inFlight, HasScheduled: true}) {
				t.Fatal("a pool with room refused")
			}
			if isQuiet {
				quiet++
				if got := m.Pool.NumFree(); got != before {
					t.Fatalf("case %d, %d computed: a quiet step moved the pool from %d to %d free", c, computed, before, got)
				}
			} else {
				loud++
			}
			computed, last = computed+n, n
			if rng.Intn(4) > 0 {
				continue
			}
			// Settle the window on everything processed so far, then count.
			if !m.Allocate("r", Alloc{Computed: computed, New: 1, Hashes: hashes, NumTokens: computed + 1, HasScheduled: true}) {
				t.Fatal("a pool with room refused")
			}
			want := 0
			for _, g := range groups {
				held := cdiv(computed+1, g.BlockSize)
				if g.Kind == SlidingWindow {
					held -= max(0, computed-g.Window+1) / g.BlockSize
				}
				want += held
			}
			if got := free - m.Pool.NumFree(); got != want {
				t.Fatalf("case %d (%+v, caching %v) at %d computed: %d blocks held, want %d", c, groups, caching, computed, got, want)
			}
		}
	}
	if 2*quiet < loud {
		t.Errorf("%d quiet steps and %d others: the bounds spare too few", quiet, loud)
	}
}
