package memo

import "hash/maphash"

// Direct is one pricer's bounded memo of keys that arrive at run time and may not repeat (a
// step's context key, a shapeful problem): a direct-mapped table of a fixed number of slots,
// each holding the last key that hashed to it. A lookup of a key in its slot hits; any other
// misses, and Put overwrites the slot. Unlike a map it never allocates after New, whatever the
// key's size, so a run whose keys change every step (contexts that grow) prices each miss into
// the slot it already owns. Owned, not shared: a clone has its own. With memos off it remembers
// nothing.
type Direct[K comparable, V any] struct {
	slots []directSlot[K, V]
	mask  uint64
}

type directSlot[K comparable, V any] struct {
	k  K
	v  V
	ok bool
}

// directSeed is the process's hash seed; which slot a key takes changes no value (Direct is exact).
var directSeed = maphash.MakeSeed()

// NewDirect is a table of n slots, n rounded up to a power of two.
func NewDirect[K comparable, V any](n int) *Direct[K, V] {
	size := 1
	for size < n {
		size <<= 1
	}
	return &Direct[K, V]{slots: make([]directSlot[K, V], size), mask: uint64(size - 1)}
}

// Get is the value remembered for k, and whether it is remembered.
func (d *Direct[K, V]) Get(k K) (V, bool) {
	if On {
		s := &d.slots[maphash.Comparable(directSeed, k)&d.mask]
		if s.ok && s.k == k {
			stats.lastHits.Add(1)
			return s.v, true
		}
		stats.lastMisses.Add(1)
	}
	var zero V
	return zero, false
}

// Slot is the slot k takes, for a caller that writes its value in place (a value holding scratch
// the slot keeps); Put marks it.
func (d *Direct[K, V]) Slot(k K) *V {
	return &d.slots[maphash.Comparable(directSeed, k)&d.mask].v
}

// Put remembers v for k (nothing, memos off), evicting the slot's earlier key.
func (d *Direct[K, V]) Put(k K, v V) {
	if On {
		s := &d.slots[maphash.Comparable(directSeed, k)&d.mask]
		s.k, s.v, s.ok = k, v, true
	}
}

// Invalidate forgets the slot k takes (before its value is rewritten in place).
func (d *Direct[K, V]) Invalidate(k K) {
	d.slots[maphash.Comparable(directSeed, k)&d.mask].ok = false
}
