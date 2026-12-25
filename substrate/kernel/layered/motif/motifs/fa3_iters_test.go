package motifs

import (
	"math/rand/v2"
	"testing"
)

// iterations walks the tiles of an attention call as the kernel does, a query block at a time, and
// counts the key blocks each reads by asking of every block whether one of its keys is visible to one
// of the block's queries. It is the definition; tileIters is its closed forms and shifts.
func iterations(sq, sk, g, bm, bn int64, pack, causal bool) (mb, sum, mx int64) {
	rows := sq
	if pack {
		rows = sq * g
	}
	for lo := int64(0); lo < rows; lo += bm {
		q := min(lo+bm, rows) - 1 // the block's last query sees the most keys
		if pack {
			q /= g
		}
		n := int64(0)
		for key := int64(0); key < sk; key += bn {
			if !causal || key <= q+sk-sq { // bottom-right aligned
				n++
			}
		}
		mb, sum, mx = mb+1, sum+n, max(mx, n)
	}
	return mb, sum, mx
}

// GIVEN calls of random lengths, groups and tiles, power-of-two sizes and not WHEN the key blocks each
// query block reads are counted THEN the count is the walk's.
func TestTileIterationsAreTheKernelsWalk(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 3))
	for range 4000 {
		sq := 1 + r.Int64N(700)
		sk := sq + r.Int64N(3000)
		g := []int64{1, 2, 3, 6, 8, 16}[r.IntN(6)]
		bm, bn := []int64{64, 96, 128, 192, 256}[r.IntN(5)], []int64{32, 64, 96, 128}[r.IntN(4)]
		pack, causal := r.IntN(2) == 0, r.IntN(2) == 0
		mb, sum, mx := tileIters(sq, sk, g, bm, bn, pack, causal, -1)
		wmb, wsum, wmx := iterations(sq, sk, g, bm, bn, pack, causal)
		if mb != wmb || sum != wsum || mx != wmx {
			t.Fatalf("sq %d sk %d g %d tile %dx%d pack %v causal %v: %d blocks, %d and %d at most; the walk %d, %d, %d", sq, sk, g, bm, bn, pack, causal, mb, sum, mx, wmb, wsum, wmx)
		}
	}
}
