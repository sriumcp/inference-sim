package sim

import (
	"math"
	"math/rand"
	"slices"
	"testing"
)

// TestLatencyDistMatchesSortedCopy is the reference-vs-new property for the latency summaries:
// on random multisets (narrow, wide, negative, single-valued, huge totals, narrow with stalls) cut into random
// pieces, latencyDist's mean, percentiles and count are bit-identical to CalculateMean and
// CalculatePercentile of the sorted copy the old path built.
func TestLatencyDistMatchesSortedCopy(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	ps := []float64{0, 1, 33.3, 50, 90, 95, 99, 99.9, 100}
	for trial := 0; trial < 3000; trial++ {
		n := rng.Intn(5000)
		if trial%10 == 0 {
			n = rng.Intn(3) // empty and tiny
		}
		var gen func() int64
		switch trial % 7 {
		case 0: // decode-like: few distinct gaps
			base := rng.Int63n(50000)
			gen = func() int64 { return base + int64(rng.Intn(4))*rng.Int63n(3000) }
		case 1: // wide: the sorted fallback
			gen = func() int64 { return rng.Int63n(1 << 40) }
		case 2: // negatives: the sorted fallback
			gen = func() int64 { return rng.Int63n(2000) - 1000 }
		case 3: // one value
			v := rng.Int63n(1 << 19)
			gen = func() int64 { return v }
		case 4: // a total past 2^53 inside a narrow span: the float loop
			gen = func() int64 { return 1<<52 + rng.Int63n(1000) }
		case 5:
			gen = func() int64 { return rng.Int63n(latencyDistMaxSpan) }
		default: // decode-like with rare stalls past the counted span: counts plus the tail
			base := rng.Int63n(50000)
			gen = func() int64 {
				if rng.Intn(50) == 0 {
					return base + latencyDistMaxSpan - 2 + rng.Int63n(1<<30)
				}
				return base + rng.Int63n(3000)
			}
		}
		all := make([]int64, n)
		for i := range all {
			all[i] = gen()
		}
		var pieces [][]int64
		for rest := all; len(rest) > 0; {
			k := 1 + rng.Intn(len(rest))
			pieces = append(pieces, rest[:k])
			rest = rest[k:]
		}
		d := latencyDistOf(func(emit func([]int64)) {
			for _, p := range pieces {
				emit(p)
			}
		})
		want := slices.Clone(all)
		slices.Sort(want)
		if d.Len() != len(want) {
			t.Fatalf("trial %d: Len %d, want %d", trial, d.Len(), len(want))
		}
		if got, w := d.Mean(), CalculateMean(want); math.Float64bits(got) != math.Float64bits(w) {
			t.Fatalf("trial %d (kind %d): Mean %v, want %v", trial, trial%7, got, w)
		}
		for _, p := range ps {
			if got, w := d.Percentile(p), CalculatePercentile(want, p); math.Float64bits(got) != math.Float64bits(w) {
				t.Fatalf("trial %d (kind %d): P%v %v, want %v", trial, trial%7, p, got, w)
			}
		}
		if !slices.Equal(d.Sorted(), want) && len(want) > 0 {
			t.Fatalf("trial %d: Sorted differs", trial)
		}
	}
}
