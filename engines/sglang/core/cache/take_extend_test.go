package cache

import (
	"math/rand"
	"slices"
	"testing"
)

// GIVEN two paged allocators in the same state (pages taken, some freed back unsorted and some
// staged for the sort), with the free list from roomy to just short of a batch's bound
// WHEN one extends a batch of page-aligned sequences by whole pages with AllocExtend and the
// other takes the same batch by count (TakeExtend), its pages then expanded in batch order
// THEN both succeed or both refuse, give the same slots, and leave the same free list and staged
// pages: the merge-and-sort happens exactly when AllocExtend's bound exceeds the free list.
func TestTakeExtendMovesTheAllocatorAsAllocExtend(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	merged, refused, plain := 0, 0, 0
	for trial := 0; trial < 4000; trial++ {
		ps := []int{2, 16, 64}[rng.Intn(3)]
		pages := 8 + rng.Intn(40)
		needSort := rng.Intn(2) == 0
		a := NewPagedAllocator(pages*ps, ps, nil, needSort)
		b := NewPagedAllocator(pages*ps, ps, nil, needSort)
		// The same history on both: take a run, give some back in random order.
		take := rng.Intn(pages)
		sa, _ := a.Alloc(take * ps)
		sb, _ := b.Alloc(take * ps)
		rng.Shuffle(len(sa)/ps, func(i, j int) {
			for o := 0; o < ps; o++ {
				sa[i*ps+o], sa[j*ps+o] = sa[j*ps+o], sa[i*ps+o]
				sb[i*ps+o], sb[j*ps+o] = sb[j*ps+o], sb[i*ps+o]
			}
		})
		for k := 0; k < len(sa)/ps; k++ {
			if rng.Intn(2) == 0 {
				a.Free(sa[k*ps : (k+1)*ps])
				b.Free(sb[k*ps : (k+1)*ps])
			}
		}
		bs := 1 + rng.Intn(4)
		prefix, seq, last := make([]int, bs), make([]int, bs), make([]int64, bs)
		need := 0
		for i := range bs {
			prefix[i] = (1 + rng.Intn(4)) * ps
			seq[i] = prefix[i] + rng.Intn(3)*ps
			last[i] = int64(prefix[i] - 1) // any slot: an aligned prefix never reads it
			need += seq[i] - prefix[i]
		}
		bound := need/ps + bs + 1
		if bound > len(a.free) {
			merged++
		} else {
			plain++
		}
		got, okA := a.AllocExtend(prefix, seq, last, need)
		var q SlotQueue
		okB := b.TakeExtend(bs, need/ps, need, &q)
		if okA != okB {
			t.Fatalf("trial %d: AllocExtend %v, TakeExtend %v", trial, okA, okB)
		}
		if !okA {
			refused++
		} else {
			var want []int64
			for q.Len() > 0 {
				p := q.Pop() * int64(ps)
				for o := 0; o < ps; o++ {
					want = append(want, p+int64(o))
				}
			}
			if !slices.Equal(got, want) && (len(got) != 0 || len(want) != 0) {
				t.Fatalf("trial %d: slots %v (AllocExtend) vs %v (TakeExtend)", trial, got, want)
			}
		}
		if !slices.Equal(a.free, b.free) || a.numStaged != b.numStaged || len(a.staged) != len(b.staged) {
			t.Fatalf("trial %d: free %v staged %d vs free %v staged %d", trial, a.free, a.numStaged, b.free, b.numStaged)
		}
	}
	if merged == 0 || refused == 0 || plain == 0 {
		t.Fatalf("%d trials over the bound, %d refused, %d under it: the draw misses a branch", merged, refused, plain)
	}
}
