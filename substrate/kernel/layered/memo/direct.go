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
	slots []Cell[K, V]
	mask  uint64
}

// Cell is one slot: the key it holds, its value, and whether the value is that key's (OK).
type Cell[K comparable, V any] struct {
	k  K
	V  V
	OK bool
}

// directSeed is the process's hash seed; which slot a key takes changes no value (Direct is exact).
var directSeed = maphash.MakeSeed()

// NewDirect is a table of n slots, n rounded up to a power of two.
func NewDirect[K comparable, V any](n int) *Direct[K, V] {
	size := 1
	for size < n {
		size <<= 1
	}
	return &Direct[K, V]{slots: make([]Cell[K, V], size), mask: uint64(size - 1)}
}

// Mix folds v into hash h (a multiply by an odd constant and a shift of the product's high bits down).
func Mix(h, v uint64) uint64 {
	h = (h ^ v) * mixer
	return h ^ h>>32
}

const mixer = 0x9e3779b97f4a7c15

// Get is the value remembered for k, and whether it is remembered.
func (d *Direct[K, V]) Get(k K) (V, bool) {
	if On {
		s := &d.slots[maphash.Comparable(directSeed, k)&d.mask]
		if s.OK && s.k == k {
			stats.lastHits.Add(1)
			return s.V, true
		}
		stats.lastMisses.Add(1)
	}
	var zero V
	return zero, false
}

// Cell is the slot k takes, holding k: OK where its value is remembered, else the storage of the key
// it evicts, for a caller that builds a large value in place and then sets OK (never, memos off).
func (d *Direct[K, V]) Cell(k K) *Cell[K, V] {
	return d.CellAt(maphash.Comparable(directSeed, k), &k)
}

// CellAt is Cell with k's hash given, for a large key whose slot a few of its fields decide well. The
// whole key is still compared, so a hash that leaves a field out costs hits, never a wrong value. One
// table is read with one hash.
func (d *Direct[K, V]) CellAt(hash uint64, k *K) *Cell[K, V] {
	s := &d.slots[hash&d.mask]
	if On && s.OK && s.k == *k {
		stats.lastHits.Add(1)
		return s
	}
	if On {
		stats.lastMisses.Add(1)
	}
	s.k, s.OK = *k, false
	return s
}

// Slot is the slot k takes, for a caller that writes its value in place (a value holding scratch
// the slot keeps); Put marks it.
func (d *Direct[K, V]) Slot(k K) *V {
	return &d.slots[maphash.Comparable(directSeed, k)&d.mask].V
}

// Put remembers v for k (nothing, memos off), evicting the slot's earlier key.
func (d *Direct[K, V]) Put(k K, v V) {
	if On {
		s := &d.slots[maphash.Comparable(directSeed, k)&d.mask]
		s.k, s.V, s.OK = k, v, true
	}
}

// Invalidate forgets the slot k takes (before its value is rewritten in place).
func (d *Direct[K, V]) Invalidate(k K) {
	d.slots[maphash.Comparable(directSeed, k)&d.mask].OK = false
}
