// Original to blis. EXPERIMENTAL: the memo framework's laws, in both builds (memos on, and
// -tags blis_nomemo). Each test states its GIVEN/WHEN/THEN contract; inputs come from seeded
// streams, named per test.

package memo

import (
	"errors"
	"hash/fnv"
	"math"
	mrand "math/rand"
	"math/rand/v2"
	"sync"
	"testing"
	"testing/quick"
)

// seed is a stream's seed from its name, so a failure reproduces.
func seed(name string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return h.Sum64()
}

// stream is a generator seeded from its name.
func stream(name string) *rand.Rand { return rand.New(rand.NewPCG(seed(name), 0)) }

// GIVEN a pure f over 0..n WHEN a Table answers any x in the domain THEN it is f(x), memos on or
// off; and a Frozen over a key set answers f(k) for every key in it.
func TestTableAndFrozenAnswerTheFunctionInsideTheirDomain(t *testing.T) {
	f := func(x int) int { return x*x - 7*x }
	law := func(n uint8, x uint8) bool {
		tb := NewTable(int(n), f)
		return int(x) > int(n) || tb.Get(int(x)) == f(int(x))
	}
	if err := quick.Check(law, &quick.Config{Rand: mrand.New(mrand.NewSource(int64(seed("table"))))}); err != nil {
		t.Error(err)
	}
	keys := []string{"a", "bb", "ccc"}
	fr := NewFrozen(keys, func(k string) int { return len(k) * 3 })
	for _, k := range keys {
		if fr.Get(k) != len(k)*3 {
			t.Errorf("frozen %q", k)
		}
	}
}

// GIVEN a Table or Frozen WHEN asked outside its domain THEN it panics, memos on and off alike
// (W2 finding 24: a memos-off build must refuse what a memos-on build refuses).
func TestOutsideTheDomainPanicsInBothBuilds(t *testing.T) {
	for name, f := range map[string]func(){
		"table below": func() { NewTable(2, func(x int) int { return x }).Get(-1) },
		"table above": func() { NewTable(2, func(x int) int { return x }).Get(3) },
		"frozen":      func() { NewFrozen([]int{1}, func(x int) int { return x }).Get(2) },
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("no panic (memos on: %v)", On)
				}
			}()
			f()
		})
	}
}

// GIVEN a pure f WHEN many goroutines ask a Shared for keys in any order THEN every answer is
// f(k); with memos on each distinct key is kept once (and f runs at most once per key per racing
// goroutine), with memos off nothing is kept; an error is returned and never remembered.
func TestSharedIsTheFunctionWhateverTheOrderAndConcurrency(t *testing.T) {
	var s Shared[[2]int, int]
	var mu sync.Mutex
	calls := map[[2]int]int{}
	f := func(k [2]int) (int, error) {
		mu.Lock()
		calls[k]++
		mu.Unlock()
		return k[0]*31 + k[1], nil
	}
	const workers, asks = 8, 400
	var wg sync.WaitGroup
	bad := make(chan string, workers)
	for w := 0; w < workers; w++ {
		r := stream("shared/" + string(rune('a'+w)))
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < asks; i++ {
				k := [2]int{r.IntN(10), r.IntN(10)}
				if v, err := s.Get(k, f); err != nil || v != k[0]*31+k[1] {
					bad <- "wrong answer"
					return
				}
			}
		}()
	}
	wg.Wait()
	close(bad)
	for b := range bad {
		t.Fatal(b)
	}
	for k, n := range calls {
		if On && n > workers || !On && n < 1 {
			t.Errorf("key %v computed %d times (memos on %v)", k, n, On)
		}
	}
	if On && s.Len() != len(calls) || !On && s.Len() != 0 {
		t.Errorf("kept %d of %d keys (memos on %v)", s.Len(), len(calls), On)
	}
	boom := errors.New("boom")
	if _, err := s.Get([2]int{99, 99}, func([2]int) (int, error) { return 0, boom }); err != boom {
		t.Fatal(err)
	}
	if v, err := s.Get([2]int{99, 99}, f); err != nil || v != 99*31+99 {
		t.Fatal("an error was remembered")
	}
}

// GIVEN a Last WHEN asked for the key it last stored THEN it answers it (memos on only); for any
// other key, never.
func TestLastRemembersExactlyTheLastKey(t *testing.T) {
	var l Last[int, string]
	if _, ok := l.Get(0); ok {
		t.Fatal("an empty Last answered")
	}
	l.Put(1, "one")
	l.Put(2, "two")
	if v, ok := l.Get(2); ok != On || ok && v != "two" {
		t.Errorf("last key: %q %v", v, ok)
	}
	if _, ok := l.Get(1); ok {
		t.Error("an earlier key answered")
	}
}

// GIVEN a declared grid WHEN any x is bracketed THEN lo <= x <= hi are adjacent grid points (x
// itself when on the grid) and x outside the grid is not inside; Lerp is exact at both ends,
// between them in between, and reproduces a linear function.
func TestGridBracketsAndInterpolates(t *testing.T) {
	r := stream("grid")
	for trial := 0; trial < 200; trial++ {
		n := 2 + r.IntN(6)
		seen := map[int64]bool{}
		var pts []int64
		for len(pts) < n {
			p := r.Int64N(10000)
			if !seen[p] {
				seen[p] = true
				pts = append(pts, p)
			}
		}
		g, err := NewGrid(pts, 1e-3)
		if err != nil {
			t.Fatal(err)
		}
		first, last := g.points[0], g.points[len(g.points)-1]
		x := r.Int64N(12000) - 1000
		lo, hi, inside := g.Bracket(x)
		if inside != (x >= first && x <= last) {
			t.Fatalf("x %d inside %v for grid %v", x, inside, g.points)
		}
		if !inside {
			continue
		}
		if lo > x || x > hi || !seen[lo] || !seen[hi] || (lo == hi) != seen[x] {
			t.Fatalf("x %d bracketed by %d, %d on %v", x, lo, hi, g.points)
		}
		for _, p := range g.points {
			if p > lo && p < hi {
				t.Fatalf("grid point %d lies inside the bracket %d..%d", p, lo, hi)
			}
		}
		a, b := r.Float64()*10, r.Float64()*10
		v := Lerp(x, lo, hi, a, b)
		if Lerp(lo, lo, hi, a, b) != a || hi != lo && Lerp(hi, lo, hi, a, b) != b || v < math.Min(a, b) || v > math.Max(a, b) {
			t.Fatalf("lerp %v between %v and %v", v, a, b)
		}
		line := func(z int64) float64 { return 3 + 0.5*float64(z) }
		if got := Lerp(x, lo, hi, line(lo), line(hi)); math.Abs(got-line(x)) > 1e-9*math.Abs(line(x)) {
			t.Fatalf("a line at %d: %v, want %v", x, got, line(x))
		}
	}
	for name, c := range map[string]struct {
		pts   []int64
		bound float64
	}{"one point": {[]int64{4}, 1e-3}, "a point twice": {[]int64{4, 4, 8}, 1e-3}, "no bound": {[]int64{1, 2}, 0}} {
		if _, err := NewGrid(c.pts, c.bound); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
