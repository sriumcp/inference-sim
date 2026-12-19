// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §6).
// Reworked from the provisional memo package of round 4's first attempt (dense NaN-marked arrays
// and value-keyed maps), now shared immutable tables plus a per-pricer cache.

// Package memo is the layered core's memoization. Every layer is a pure function of its
// interface inputs, so each is memoized on exactly those inputs, and nothing a memo does can
// change a value: under -tags blis_nomemo every lookup recomputes, and the Results are the same.
//
//   - Table: a dense table over the counts 0..n (a token-count operator's price by padded
//     tokens), filled once at construction and immutable after, so one table is shared by every
//     pricer of a deployment, its clones and DP ranks, and read without a lock.
//   - Frozen: the same over a fixed set of comparable keys.
//   - Cache: a value-keyed memo one pricer fills as it goes (a dispatch choice, a facts lookup).
//     It is owned, not shared: Clone gives the clone its own.
//
// None can be iterated, so nothing on the price path depends on map order. There is no
// attention memo (DESIGN_R4 §3): attention is priced from the batch's totals every step.
package memo

import "fmt"

// Table is an immutable memo of f over 0..n.
type Table[V any] struct {
	v []V
	n int
	f func(int) V
}

// NewTable fills a table of f over 0..n. With memos off it keeps only f.
func NewTable[V any](n int, f func(int) V) *Table[V] {
	if n < 0 {
		panic(fmt.Sprintf("memo: a table over 0..%d", n))
	}
	t := &Table[V]{n: n, f: f}
	if On {
		t.v = make([]V, n+1)
		for x := range t.v {
			t.v[x] = f(x)
		}
	}
	return t
}

// Get is f(x). A count outside the table is a caller's defect (a step outside the plan's
// bounds), so it panics with memos on and off alike.
func (t *Table[V]) Get(x int) V {
	if x < 0 || x > t.n {
		panic(fmt.Sprintf("memo: count %d is outside the table's 0..%d", x, t.n))
	}
	if On {
		return t.v[x]
	}
	return t.f(x)
}

// Frozen is an immutable memo of f over a fixed key set.
type Frozen[K comparable, V any] struct {
	m map[K]V
	f func(K) V
}

// NewFrozen fills a memo of f over keys. With memos off it keeps only f.
func NewFrozen[K comparable, V any](keys []K, f func(K) V) *Frozen[K, V] {
	fr := &Frozen[K, V]{f: f}
	if On {
		fr.m = make(map[K]V, len(keys))
		for _, k := range keys {
			fr.m[k] = f(k)
		}
	}
	return fr
}

// Get is f(k). A key outside the set panics: the table was built for a domain that excludes it.
func (fr *Frozen[K, V]) Get(k K) V {
	if !On {
		return fr.f(k)
	}
	v, ok := fr.m[k]
	if !ok {
		panic(fmt.Sprintf("memo: key %v is outside the frozen table", k))
	}
	return v
}

// Cache is one pricer's memo of a pure function, filled as keys arrive. The zero value is
// ready to use; it is not safe for concurrent use.
type Cache[K comparable, V any] struct {
	m map[K]V
}

// Get is f(k), computed once per key with memos on. An error is returned, never remembered.
func (c *Cache[K, V]) Get(k K, f func(K) (V, error)) (V, error) {
	if On {
		if v, ok := c.m[k]; ok {
			return v, nil
		}
	}
	v, err := f(k)
	if err != nil || !On {
		return v, err
	}
	if c.m == nil {
		c.m = map[K]V{}
	}
	c.m[k] = v
	return v, nil
}

// Len is the number of remembered keys (0 with memos off).
func (c *Cache[K, V]) Len() int { return len(c.m) }
