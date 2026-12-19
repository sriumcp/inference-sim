// Original to blis-sglang.

package sglang

import (
	"container/heap"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// steadySet is the totals of a set of one-token decoders that each advance one token per pass
// (kernel.DecodeTotals; RFC "delta engine contract", H1), kept in O(1) per pass: a decoder's term
// of a bound changes only when its context crosses a multiple of the bound's entry, below its cap,
// so the set counts its decoders by the pass at which they cross, and drops a decoder from those
// counts when it reaches the cap. Every total is an exact integer, equal to DecodeTotals.Add over
// the decoders' contexts.
type steadySet struct {
	bounds []kernel.DecodeBound
	// g is the passes advanced; a decoder's context is its c0 plus g.
	g, n    int
	sumC0   int64
	bounded []int64
	// cross counts, per bound, the uncapped decoders by the residue of g at which they cross.
	cross [][]int
	caps  []capHeap
	c0    []int
	alive []bool
	// longest is a max-heap of decoder indexes by c0, with dead ones dropped when they surface.
	longest maxC0
}

type capEvent struct{ at, i int }

type capHeap []capEvent

func (h capHeap) Len() int           { return len(h) }
func (h capHeap) Less(i, j int) bool { return h[i].at < h[j].at }
func (h capHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *capHeap) Push(x any)        { *h = append(*h, x.(capEvent)) }
func (h *capHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

type maxC0 struct {
	idx []int
	c0  *[]int
}

func (h maxC0) Len() int           { return len(h.idx) }
func (h maxC0) Less(i, j int) bool { return (*h.c0)[h.idx[i]] > (*h.c0)[h.idx[j]] }
func (h maxC0) Swap(i, j int)      { h.idx[i], h.idx[j] = h.idx[j], h.idx[i] }
func (h *maxC0) Push(x any)        { h.idx = append(h.idx, x.(int)) }
func (h *maxC0) Pop() any {
	x := h.idx[len(h.idx)-1]
	h.idx = h.idx[:len(h.idx)-1]
	return x
}

func modInt(a, m int) int {
	r := a % m
	if r < 0 {
		r += m
	}
	return r
}

// reset empties the set under bounds.
func (t *steadySet) reset(bounds []kernel.DecodeBound) {
	t.bounds = bounds
	t.g, t.n, t.sumC0 = 0, 0, 0
	t.bounded = t.bounded[:0]
	for range bounds {
		t.bounded = append(t.bounded, 0)
	}
	if len(t.cross) != len(bounds) {
		t.cross = make([][]int, len(bounds))
		t.caps = make([]capHeap, len(bounds))
	}
	for i, b := range bounds {
		if len(t.cross[i]) != b.Entry {
			t.cross[i] = make([]int, b.Entry)
		} else {
			clear(t.cross[i])
		}
		t.caps[i] = t.caps[i][:0]
	}
	t.c0, t.alive = t.c0[:0], t.alive[:0]
	t.longest = maxC0{idx: t.longest.idx[:0], c0: &t.c0}
}

// uncapped reports whether a decoder of context ctx still crosses under bound b.
func uncapped(b kernel.DecodeBound, ctx int) bool { return b.Cap == 0 || ctx < b.Cap*b.Entry }

// add puts a decoder of context ctx in the set and returns its index.
func (t *steadySet) add(ctx int) int {
	i := len(t.c0)
	c0 := ctx - t.g
	t.c0 = append(t.c0, c0)
	t.alive = append(t.alive, true)
	t.n++
	t.sumC0 += int64(c0)
	for k, b := range t.bounds {
		t.bounded[k] += b.Term(ctx)
		if uncapped(b, ctx) {
			t.cross[k][modInt(-c0, b.Entry)]++
			if b.Cap > 0 {
				heap.Push(&t.caps[k], capEvent{at: t.g + b.Cap*b.Entry - ctx, i: i})
			}
		}
	}
	heap.Push(&t.longest, i)
	return i
}

// remove takes decoder i out of the set.
func (t *steadySet) remove(i int) {
	if !t.alive[i] {
		panic("sglang: a steady decoder left the totals twice")
	}
	t.alive[i] = false
	ctx := t.c0[i] + t.g
	t.n--
	t.sumC0 -= int64(t.c0[i])
	for k, b := range t.bounds {
		t.bounded[k] -= b.Term(ctx)
		if uncapped(b, ctx) {
			t.cross[k][modInt(-t.c0[i], b.Entry)]--
		}
	}
}

// advance moves every decoder one token on.
func (t *steadySet) advance() {
	for k, b := range t.bounds {
		t.bounded[k] += int64(t.cross[k][modInt(t.g, b.Entry)])
	}
	t.g++
	for k, b := range t.bounds {
		h := &t.caps[k]
		for h.Len() > 0 && (*h)[0].at <= t.g {
			e := heap.Pop(h).(capEvent)
			if t.alive[e.i] {
				t.cross[k][modInt(-t.c0[e.i], b.Entry)]--
			}
		}
	}
}

// totals writes the set's totals to d.
func (t *steadySet) totals(d *kernel.DecodeTotals) {
	d.Count = t.n
	d.Context = t.sumC0 + int64(t.n)*int64(t.g)
	d.Longest = 0
	for t.longest.Len() > 0 && !t.alive[t.longest.idx[0]] {
		heap.Pop(&t.longest)
	}
	if t.n > 0 {
		d.Longest = t.c0[t.longest.idx[0]] + t.g
	}
	d.Bounded = append(d.Bounded[:0], t.bounded...)
}
