package sim

import (
	"math"
	"slices"
)

// latencyDist is a multiset of whole-microsecond latencies that answers what a sorted copy of it
// answers through CalculateMean and CalculatePercentile, with the same bits, without building
// and sorting that copy. Token-gap series hold one entry per output token but few distinct
// values (a decode step's gap is shared by every request in the batch), so the multiset is kept
// as counts over [lo, lo+len(counts)) when the values are non-negative, with the few entries at or
// past lo+1<<20 (a preemption's or a stall's gap) kept apart as a sorted tail, over; negative
// values, and entries few for their span, take a sorted slice of every entry (the old path, entry
// for entry). Every tail entry is
// above every counted one, so counts then over is the ascending order.
//
// Mean is exact: CalculateMean adds float64(v) in ascending order; with non-negative integer
// values whose total stays at or under 2^53 every partial sum is an exactly representable
// integer, so that float sum equals the int64 sum converted once. A total above 2^53 takes the
// float loop over the counts in ascending order, which is the same sequence of additions.
type latencyDist struct {
	n      int
	lo     int64
	counts []int32
	over   []int64 // the entries at or past lo+len(counts), ascending (counts path only)
	sorted []int64 // the fallback: every entry, ascending; nil when counts holds the multiset
}

const latencyDistMaxSpan = 1 << 20

// latencyDistSparse is the span, in microseconds per entry, past which a multiset is sorted instead:
// a few thousand first-token times spread over seconds take less work to sort than a count for
// every microsecond between them takes to clear and scan.
const latencyDistSparse = 64

// latencyDistOf builds the multiset of the entries that pieces yields (it calls pieces twice,
// with the same pieces both times).
func latencyDistOf(pieces func(emit func([]int64))) latencyDist {
	var d latencyDist
	first := true
	var lo, hi int64
	pieces(func(p []int64) {
		for _, x := range p {
			if first {
				lo, hi, first = x, x, false
			}
			lo, hi = min(lo, x), max(hi, x)
		}
		d.n += len(p)
	})
	if d.n == 0 {
		return d
	}
	if hi-lo >= latencyDistSparse && (hi-lo)/latencyDistSparse > int64(d.n) || lo < 0 {
		d.sorted = make([]int64, 0, d.n)
		pieces(func(p []int64) { d.sorted = append(d.sorted, p...) })
		sortInt64s(d.sorted)
		return d
	}
	d.lo = lo
	span := min(hi-lo+1, latencyDistMaxSpan)
	d.counts = make([]int32, span)
	pieces(func(p []int64) {
		for _, x := range p {
			if x-lo < span {
				d.counts[x-lo]++
			} else {
				d.over = append(d.over, x)
			}
		}
	})
	sortInt64s(d.over)
	return d
}

// Len is the number of entries.
func (d latencyDist) Len() int { return d.n }

// at is the i-th entry in ascending order.
func (d latencyDist) at(i int) int64 {
	if d.counts == nil {
		return d.sorted[i]
	}
	for k, c := range d.counts {
		if i < int(c) {
			return d.lo + int64(k)
		}
		i -= int(c)
	}
	if i < len(d.over) {
		return d.over[i]
	}
	panic("latencyDist: index out of range")
}

// Mean is CalculateMean of the sorted entries.
func (d latencyDist) Mean() float64 {
	if d.n == 0 {
		return 0
	}
	if d.counts == nil {
		return CalculateMean(d.sorted)
	}
	const exact = int64(1) << 53
	var total int64
	for k, c := range d.counts {
		v := d.lo + int64(k)
		if c == 0 {
			continue
		}
		if v > 0 && int64(c) > (exact-total)/v {
			return d.floatMean()
		}
		total += v * int64(c)
	}
	for _, v := range d.over {
		if v > exact-total {
			return d.floatMean()
		}
		total += v
	}
	return (float64(total) / float64(d.n)) / 1000
}

// floatMean is CalculateMean's loop over the counts: the same additions in the same order.
func (d latencyDist) floatMean() float64 {
	sum := 0.0
	for k, c := range d.counts {
		v := float64(d.lo + int64(k))
		for ; c > 0; c-- {
			sum += v
		}
	}
	for _, v := range d.over {
		sum += float64(v)
	}
	return (sum / float64(d.n)) / 1000
}

// Percentile is CalculatePercentile of the sorted entries.
func (d latencyDist) Percentile(p float64) float64 {
	if d.counts == nil {
		return CalculatePercentile(d.sorted, p)
	}
	return percentileOf(d.n, p, d.at)
}

// Sorted is every entry, ascending (tests and the rare caller that needs the entries).
func (d latencyDist) Sorted() []int64 {
	if d.counts == nil {
		return slices.Clone(d.sorted)
	}
	out := make([]int64, 0, d.n)
	for k, c := range d.counts {
		for ; c > 0; c-- {
			out = append(out, d.lo+int64(k))
		}
	}
	return append(out, d.over...)
}

// percentileOf is CalculatePercentile[int64] over n ascending entries read through at: the same
// arithmetic, operation for operation, so the same bits (TestLatencyDistMatchesSortedCopy).
func percentileOf(n int, p float64, at func(int) int64) float64 {
	if n == 0 {
		return 0
	}
	rank := float64(p / 100.0 * float64(n-1))
	lowerIdx := int(math.Floor(rank))
	upperIdx := int(math.Ceil(rank))
	if lowerIdx == upperIdx {
		return float64(at(lowerIdx)) / 1000
	}
	lowerVal := at(lowerIdx)
	upperVal := at(upperIdx)
	return float64(lowerVal)/1000 + float64(upperVal-lowerVal)*(rank-float64(lowerIdx))/1000
}
