// Original to blis-sglang.

package cache

import "slices"

// The event-driven decode path of the scheduler (RFC "delta engine contract", SGLang) takes a
// decode step's KV by count and assigns it to its requests later, when each is next read. The
// allocator's state moves exactly as Alloc and AllocDecode move it: the same units leave the
// same free list at the same step, in the same order, and every merge and failure is the same.
// Which taken unit a request is later given is not SGLang's choice of slot: a slot's index is
// read by nothing a run reports (the radix cache and the request rows hold it; sizes, matches,
// evictions and events read tokens and counts).

// SlotQueue holds taken units, oldest first: slots of a token allocator or pages of a paged one.
// A segment is a run of consecutive units or a slice of units the allocator no longer reads or
// writes.
type SlotQueue struct {
	segs []slotSeg
	n    int
}

type slotSeg struct {
	run   int64 // the first unit of a run; 0 for a slice
	runN  int
	slice []int64
}

// Len is how many units the queue holds.
func (q *SlotQueue) Len() int { return q.n }

func (q *SlotQueue) pushRun(first int64, n int) {
	if n > 0 {
		q.segs = append(q.segs, slotSeg{run: first, runN: n})
		q.n += n
	}
}

func (q *SlotQueue) pushSlice(xs []int64) {
	if len(xs) > 0 {
		q.segs = append(q.segs, slotSeg{slice: xs})
		q.n += len(xs)
	}
}

// Pop takes the oldest unit.
func (q *SlotQueue) Pop() int64 {
	if q.n == 0 {
		panic("cache: pop from an empty slot queue")
	}
	s := &q.segs[0]
	var v int64
	if s.slice != nil {
		v = s.slice[0]
		s.slice = s.slice[1:]
		if len(s.slice) == 0 {
			q.segs = q.segs[1:]
		}
	} else {
		v = s.run
		s.run++
		s.runN--
		if s.runN == 0 {
			q.segs = q.segs[1:]
		}
	}
	q.n--
	if q.n == 0 {
		q.segs = q.segs[:0]
	}
	return v
}

// DecodeTaker is an allocator that takes a decode step's KV by count (the event-driven decode
// path). TakeDecode moves the allocator as the decode step's allocation does -- Alloc(bs) for a
// token allocator, AllocDecode for bs sequences of which newPages start a page for a paged one --
// and puts the units it took on q: slots, or pages. It reports false where that allocation fails,
// having changed what the allocation changes before it fails.
type DecodeTaker interface {
	TakeDecode(bs, newPages int, q *SlotQueue) bool
}

// TakeDecode implements DecodeTaker: Alloc(bs), its slots on q.
func (a *TokenAllocator) TakeDecode(bs, _ int, q *SlotQueue) bool {
	if a.needSort && bs > a.run()+len(a.free) {
		a.mergeAndSortFree()
	}
	if bs > a.run()+len(a.free) {
		return false
	}
	k := min(bs, a.run())
	q.pushRun(a.next, k)
	a.next += int64(k)
	// The front of the free list is never written again: frees append past its end, and a merge
	// or a flatten builds a new list.
	q.pushSlice(a.free[: bs-k : bs-k])
	a.free = a.free[bs-k:]
	return true
}

// TakeDecode implements DecodeTaker: AllocDecode for bs sequences, newPages of which start a page;
// the new pages on q.
func (a *PagedAllocator) TakeDecode(bs, newPages int, q *SlotQueue) bool {
	if bs > len(a.free) {
		a.mergeAndSortFree()
	}
	if newPages > len(a.free) {
		return false
	}
	q.pushSlice(slices.Clone(a.free[:newPages])) // a release writes over the front
	a.free = a.free[newPages:]
	return true
}

var (
	_ DecodeTaker = (*TokenAllocator)(nil)
	_ DecodeTaker = (*PagedAllocator)(nil)
)

// ExtendTaker is a paged allocator that takes a verify pass's KV by count (the event-driven decode
// path under speculation): TakeExtend moves the allocator as AllocExtend of bs sequences extending
// by extendTokens tokens over whole pages, newPages of them, does, and puts the pages on q.
type ExtendTaker interface {
	TakeExtend(bs, newPages, extendTokens int, q *SlotQueue) bool
}

// TakeExtend implements ExtendTaker: AllocExtend's free-list check (the merge when its bound on the
// pages exceeds the free list, and the refusal when the pages do too) and its taking of newPages
// pages, for sequences whose prefix and end are page aligned.
func (a *PagedAllocator) TakeExtend(bs, newPages, extendTokens int, q *SlotQueue) bool {
	if maxNewPages := extendTokens/a.pageSize + bs + 1; maxNewPages > len(a.free) {
		a.mergeAndSortFree()
		if maxNewPages > len(a.free) && newPages > len(a.free) {
			return false
		}
	}
	q.pushSlice(slices.Clone(a.free[:newPages])) // a release writes over the front
	a.free = a.free[newPages:]
	return true
}

var _ ExtendTaker = (*PagedAllocator)(nil)
