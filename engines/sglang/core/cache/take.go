// Original to blis-sglang.

package cache

// The event-driven decode path of the scheduler (RFC "delta engine contract", SGLang) takes a
// decode step's KV by count and assigns it to its requests later, when each is next read. The
// allocator's state moves exactly as Alloc and AllocDecode move it: the same units leave the
// same free list at the same step, in the same order, and every merge and failure is the same.
// Which taken unit a request is later given is not SGLang's choice of slot: a slot's index is
// read by nothing a run reports (the radix cache and the request rows hold it; sizes, matches,
// evictions and events read tokens and counts).

// SlotQueue holds taken units, oldest first: slots of a token allocator or pages of a paged one.
// A segment is a run of consecutive units or a slice of the free list the allocator no longer
// reads or writes.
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
	q.pushSlice(a.free[:newPages:newPages])
	a.free = a.free[newPages:]
	return true
}

var (
	_ DecodeTaker = (*TokenAllocator)(nil)
	_ DecodeTaker = (*PagedAllocator)(nil)
)
