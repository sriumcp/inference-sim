package memo

import (
	"math/rand/v2"
	"testing"
)

// GIVEN a direct-mapped memo much smaller than its key set WHEN random keys are put and got
// THEN a hit returns exactly the value last put for that key (never another key's that shares
// its slot), with memos on, and nothing with memos off; Put and Get allocate nothing.
func TestDirect_HitsOnlyItsOwnKey(t *testing.T) {
	type key struct {
		a, b int
		s    string
	}
	hash := func(k key) uint64 { return Mix(Mix(uint64(k.a), uint64(k.b)), uint64(k.s[0])) }
	d := NewDirect[key, int](4)
	ref := map[key]int{}
	rng := rand.New(rand.NewPCG(1, 2))
	hits := 0
	for i := range 20000 {
		k := key{rng.IntN(9), rng.IntN(3), []string{"x", "y"}[rng.IntN(2)]}
		if v, ok := d.Get(hash(k), &k); ok {
			hits++
			if want, seen := ref[k]; !seen || v != want {
				t.Fatalf("step %d: hit for %+v returns %d, last put %d (put %v)", i, k, v, want, seen)
			}
		}
		d.Put(hash(k), &k, i)
		ref[k] = i
	}
	if On && hits == 0 {
		t.Fatal("no lookup hit: the memo remembers nothing")
	}
	if !On && hits != 0 {
		t.Fatal("memos off, and a lookup hit")
	}
	k := key{1, 2, "x"}
	if n := testing.AllocsPerRun(100, func() { d.Put(hash(k), &k, 1); d.Get(hash(k), &k) }); n != 0 {
		t.Fatalf("Put and Get allocate %v", n)
	}
}
