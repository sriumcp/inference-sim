// Original to blis-sglang.

package cache

import (
	"math/rand"
	"slices"
	"testing"
)

// Released pages return to the front of the free list. Whatever the order of takes by count,
// allocations and releases, the paged allocator hands out the pages of a list rebuilt in full at
// each release (paged.py:375-380@297e54fd), and pages taken by count and read only later are still
// the pages that were taken.
func TestPagedAllocatorReleasesMatchTheListRebuiltInFull(t *testing.T) {
	for seed := int64(0); seed < 60; seed++ {
		rng := rand.New(rand.NewSource(seed))
		const ps = 4
		n := 1 + rng.Intn(60)
		a := NewPagedAllocator(n*ps, ps, nil, false)
		ref := make([]int64, n)
		for i := range ref {
			ref[i] = int64(i + 1)
		}
		var q SlotQueue
		var queued, held []int64 // pages on q, oldest first, and pages read off it or allocated
		for step := 0; step < 300; step++ {
			k := rng.Intn(n/3 + 2)
			switch op := rng.Intn(4); op {
			case 0:
				ok := a.TakeDecode(k, k, &q)
				if ok != (k <= len(ref)) {
					t.Fatalf("seed %d step %d: take %d of %d: %v", seed, step, k, len(ref), ok)
				}
				if ok {
					queued = append(queued, ref[:k]...)
					ref = ref[k:]
				}
			case 1:
				slots, ok := a.Alloc(k * ps)
				if ok != (k <= len(ref)) {
					t.Fatalf("seed %d step %d: alloc %d of %d: %v", seed, step, k, len(ref), ok)
				}
				if ok {
					for i := 0; i < k; i++ {
						if slots[i*ps] != ref[i]*ps {
							t.Fatalf("seed %d step %d: page %d of the allocation is %d, want %d", seed, step, i, slots[i*ps]/ps, ref[i])
						}
					}
					held = append(held, ref[:k]...)
					ref = ref[k:]
				}
			case 2:
				for ; k > 0 && q.Len() > 0; k-- {
					if got := q.Pop(); got != queued[0] {
						t.Fatalf("seed %d step %d: popped page %d, want the taken page %d", seed, step, got, queued[0])
					}
					held, queued = append(held, queued[0]), queued[1:]
				}
			case 3:
				k = min(k, len(held))
				rng.Shuffle(len(held), func(i, j int) { held[i], held[j] = held[j], held[i] })
				slots := make([]int64, 0, k*ps)
				for _, p := range held[:k] {
					for o := int64(0); o < ps; o++ {
						slots = append(slots, p*ps+o)
					}
				}
				a.FreeSegment(slots, 0)
				ref = slices.Concat(held[:k], ref)
				held = held[k:]
			}
			if got, want := a.AvailableSize(), len(ref)*ps; got != want {
				t.Fatalf("seed %d step %d: %d slots free, want %d", seed, step, got, want)
			}
		}
	}
}
