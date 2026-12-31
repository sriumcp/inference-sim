// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3).

package moe

import (
	"math"
	"sync"
	"sync/atomic"
)

// A beta-binomial count's chance is a product of one factor of the count, one of the rows it leaves
// and one of the rows:
//
//	P(c | n) = u(c) · v(n − c) / w(n),  u(c) = Π (i − 1 + a)/i,  v(x) = Π (i − 1 + b)/i,  w(n) = Π (i − 1 + a + b)/i
//
// over i from 1. The factors depend on the spread alone, so they are tabulated once a spread and a
// sum over the counts, which a heavy tail makes as long as the rows, takes one product a count.

// spread is the factors' tables of one (a, b), grown to the longest n asked and never changed in place.
type spread struct{ u, v []float64 }

// spreadKey is the Beta parameters. A model whose spread grows with a step's tokens has one a token count.
type spreadKey struct{ a, b float64 }

var (
	spreadMu sync.Mutex
	spreads  atomic.Pointer[map[spreadKey]*spread]
)

// spreadMax is the most rows, and spreadsMax the most spreads, tabulated; past either, and where a
// factor leaves the floats, the recurrence of Routing.tiles answers.
const spreadMax, spreadsMax = 1 << 16, 64

// spreadOf is the tables of (a, b) to at least n, or nil.
func spreadOf(a, b float64, n int64) *spread {
	k := spreadKey{a, b}
	if m := spreads.Load(); m != nil {
		if s := (*m)[k]; s != nil && int64(len(s.u)) > n {
			return s
		} else if s == nil && len(*m) >= spreadsMax {
			return nil // full: asked for every step of a spread that grows, so before the copy below
		}
	}
	if n > spreadMax {
		return nil
	}
	spreadMu.Lock()
	defer spreadMu.Unlock()
	next := map[spreadKey]*spread{}
	if m := spreads.Load(); m != nil {
		for k, s := range *m {
			next[k] = s
		}
	}
	size := int64(1 << 10)
	for size <= n {
		size *= 2
	}
	if s := next[k]; s != nil && int64(len(s.u)) >= size {
		return s
	} else if s == nil && len(next) == spreadsMax {
		return nil
	}
	table := func(a float64) []float64 {
		t := make([]float64, size)
		t[0] = 1
		for i := int64(1); i < size; i++ {
			t[i] = t[i-1] * ((float64(i-1) + a) / float64(i))
		}
		return t
	}
	s := &spread{u: table(a), v: table(b)}
	next[k] = s
	spreads.Store(&next)
	return s
}

// spreadTiles is Σ_c P(c | n)/P(0 | n)·⌈(c + add)/bm⌉ over c ~ BetaBinomial(n, a, b), the sum of
// Routing.tiles before its scale. False where the tables do not answer.
func spreadTiles(a, b float64, n, add, bm int64) (float64, bool) {
	t := spreadOf(a, b, n)
	if t == nil || n < 0 || math.IsInf(t.v[n], 0) || !(t.v[n] > 0) {
		return 0, false
	}
	u, v := t.u, t.v[:n+1]
	s := 0.0
	fill := (add + bm - 1) / bm
	for lo, hi := int64(0), fill*bm-add+1; lo <= n; lo, hi, fill = hi, hi+bm, fill+1 {
		hi = min(hi, n+1)
		s += float64(fill) * chances(u[lo:hi], v[n+1-hi:n+1-lo])
	}
	s /= t.v[n]
	return s, !math.IsInf(s, 0)
}

// chances is Σ_i u[i]·v[len(v) − 1 − i], in four interleaved sums.
func chances(u, v []float64) float64 {
	var a, b, c, d float64
	for len(u) >= 4 && len(v) >= 4 {
		w := v[len(v)-4:]
		a += u[0] * w[3]
		b += u[1] * w[2]
		c += u[2] * w[1]
		d += u[3] * w[0]
		u, v = u[4:], v[:len(v)-4]
	}
	for i := range u {
		a += u[i] * v[len(v)-1-i]
	}
	return a + b + c + d
}
