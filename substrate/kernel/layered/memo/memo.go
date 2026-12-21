// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §6, §2.7.3).
// Reworked from the provisional memo package of round 4's first attempt (dense NaN-marked arrays
// and value-keyed maps): shared tables only, plus the declared interpolation grid (W2 review
// findings 13 and 24).

// Package memo is the layered core's memoization. Every layer is a pure function of its
// interface inputs, so each is memoized on exactly those inputs, and nothing a memo does can
// change a value: under -tags blis_nomemo every lookup recomputes, and the Results are the same
// (Grid, the one exception, is within its declared bound).
//
//   - Table: a dense table over the counts 0..n, filled once at construction and immutable
//     after, read without a lock.
//   - Frozen: the same over a fixed set of comparable keys.
//   - Shared: a read-mostly table over keys that arrive at run time (a dispatch choice, a step's
//     token-count prices). Each key is written once, its value a pure function of the key, so
//     the order keys arrive in, and which clone or data-parallel rank asks first, never matters.
//     One Shared serves every clone and rank of a deployment (DESIGN_R4 §6); it is safe for
//     concurrent use.
//   - Last: one pricer's one-entry memo of the key it saw last, which a steady run hits on every
//     step without hashing.
//   - Grid: a declared, fixed grid per problem kind that a smooth price may be interpolated on
//     (DESIGN_R4 §2.7.3), with a declared error bound.
//
// None can be iterated, so nothing on the price path depends on map order. There is no
// exact attention memo (DESIGN_R4 §3): attention is priced from the batch's totals every step.
package memo

import (
	"fmt"
	"sort"
	"sync"
)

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

// NewFrozen fills a memo of f over keys. With memos off it keeps the key set (its domain) and f.
func NewFrozen[K comparable, V any](keys []K, f func(K) V) *Frozen[K, V] {
	fr := &Frozen[K, V]{f: f, m: make(map[K]V, len(keys))}
	for _, k := range keys {
		var v V
		if On {
			v = f(k)
		}
		fr.m[k] = v
	}
	return fr
}

// Get is f(k). A key outside the set panics, memos on and off alike: the table was built for a
// domain that excludes it.
func (fr *Frozen[K, V]) Get(k K) V {
	v, ok := fr.m[k]
	if !ok {
		panic(fmt.Sprintf("memo: key %v is outside the frozen table", k))
	}
	if !On {
		return fr.f(k)
	}
	return v
}

// Shared is a read-mostly memo of a pure function over keys that arrive at run time, shared by
// every pricer of a deployment. The zero value is ready to use.
type Shared[K comparable, V any] struct {
	mu sync.RWMutex
	m  map[K]V
}

// Get is f(k), computed at most once per key with memos on (two pricers that miss together
// may both compute it; the values are equal, and the first stored is kept). An error is
// returned, never remembered.
func (s *Shared[K, V]) Get(k K, f func(K) (V, error)) (V, error) {
	if !On {
		return f(k)
	}
	s.mu.RLock()
	v, ok := s.m[k]
	s.mu.RUnlock()
	if ok {
		stats.sharedHits.Add(1)
		return v, nil
	}
	stats.sharedMisses.Add(1)
	v, err := f(k)
	if err != nil {
		return v, err
	}
	s.mu.Lock()
	if old, ok := s.m[k]; ok {
		v = old
	} else {
		if s.m == nil {
			s.m = map[K]V{}
		}
		s.m[k] = v
	}
	s.mu.Unlock()
	return v, nil
}

// Len is the number of remembered keys (0 with memos off).
func (s *Shared[K, V]) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.m)
}

// Last is one pricer's memo of the last key it was asked for. The zero value is empty. It is
// owned, not shared: a clone has its own.
type Last[K comparable, V any] struct {
	k  K
	v  V
	ok bool
}

// Get is the value remembered for k, and whether k is the key remembered (never, memos off).
func (l *Last[K, V]) Get(k K) (V, bool) {
	if On && l.ok && l.k == k {
		stats.lastHits.Add(1)
		return l.v, true
	}
	if On {
		stats.lastMisses.Add(1)
	}
	var zero V
	return zero, false
}

// Put remembers v for k (nothing, memos off).
func (l *Last[K, V]) Put(k K, v V) {
	if On {
		l.k, l.v, l.ok = k, v, true
	}
}

// Grid is a declared, fixed grid along one integer coordinate of a problem kind's price, and the
// relative error bound its author measured and declared for interpolating on it (DESIGN_R4
// §2.7.3). The grid is fixed by the problem kind, never by the order prices were asked in, so
// interpolated prices are deterministic. It is off unless a layer declares one; with memos off
// every price is exact, and the memo-transparency test holds the two within Bound.
type Grid struct {
	points []int64
	// Bound is the declared largest relative error of an interpolated price against the exact one.
	Bound float64
}

// NewGrid declares a grid over points (strictly increasing once sorted, at least two) with the
// measured relative error bound.
func NewGrid(points []int64, bound float64) (*Grid, error) {
	p := append([]int64(nil), points...)
	sort.Slice(p, func(i, j int) bool { return p[i] < p[j] })
	if len(p) < 2 {
		return nil, fmt.Errorf("memo: a grid needs at least two points, got %d", len(p))
	}
	for i := 1; i < len(p); i++ {
		if p[i] == p[i-1] {
			return nil, fmt.Errorf("memo: grid point %d is declared twice", p[i])
		}
	}
	if !(bound > 0) {
		return nil, fmt.Errorf("memo: a grid declares a positive error bound, got %v", bound)
	}
	return &Grid{points: p, Bound: bound}, nil
}

// Bracket is the grid points around x, lo <= x <= hi, and whether x is inside the grid. A point
// on the grid brackets itself (lo == hi == x).
func (g *Grid) Bracket(x int64) (lo, hi int64, inside bool) {
	p := g.points
	if x < p[0] || x > p[len(p)-1] {
		return 0, 0, false
	}
	i := sort.Search(len(p), func(i int) bool { return p[i] >= x })
	if p[i] == x {
		return x, x, true
	}
	return p[i-1], p[i], true
}

// Lerp is the value at x on the line through (lo, a) and (hi, b): a at lo, b at hi, and between
// them for any x in between.
func Lerp(x, lo, hi int64, a, b float64) float64 {
	switch x {
	case lo:
		return a
	case hi:
		return b
	}
	w := float64(x-lo) / float64(hi-lo)
	return a + (b-a)*w
}
