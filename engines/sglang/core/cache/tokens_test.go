// Original to blis-sglang.

package cache

import (
	"math/rand"
	"runtime"
	"slices"
	"testing"
)

// Whatever the order of appends and reads, Tokens is the prompt then the output, and what it
// returned earlier never changes as the output grows.
func TestTokensIsPromptThenOutputAsTheOutputGrows(t *testing.T) {
	for seed := range int64(200) {
		rng := rand.New(rand.NewSource(seed))
		var prompt, output []int64
		for range rng.Intn(5) * rng.Intn(50) {
			prompt = append(prompt, rng.Int63n(9))
		}
		given := slices.Clone(prompt)
		r := Req{OriginInputIDs: given[:len(given):len(given)]}
		type read struct{ got, want []int64 }
		var reads []read
		for range 300 {
			if rng.Intn(4) > 0 {
				x := rng.Int63n(9)
				output = append(output, x)
				r.OutputIDs = append(r.OutputIDs, x)
				continue
			}
			reads = append(reads, read{r.Tokens(), slices.Concat(prompt, output)})
		}
		for i, x := range reads {
			if !slices.Equal(x.got, x.want) {
				t.Fatalf("seed %d: read %d is %v, want %v", seed, i, x.got, x.want)
			}
		}
		if !slices.Equal(r.OriginInputIDs, prompt) || !slices.Equal(r.OutputIDs, output) {
			t.Fatalf("seed %d: the prompt or the output changed", seed)
		}
	}
}

// A request whose prompt or output was replaced after a read is read as it now is.
func TestTokensFollowsAReplacedPromptAndOutput(t *testing.T) {
	r := Req{OriginInputIDs: []int64{1, 2}, OutputIDs: []int64{3}}
	r.Tokens()
	r.OriginInputIDs = []int64{7, 8}
	if got := r.Tokens(); !slices.Equal(got, []int64{7, 8, 3}) {
		t.Errorf("after a new prompt of the same length: %v", got)
	}
	r.OutputIDs = []int64{4, 5}
	if got := r.Tokens(); !slices.Equal(got, []int64{7, 8, 4, 5}) {
		t.Errorf("after a new output: %v", got)
	}
}

// A tree holds memory for the tokens it stores, not for the requests that brought them: turns of
// one conversation that each add one token must not keep every turn's whole prompt.
func TestTreeMemoryFollowsDistinctTokens(t *testing.T) {
	const context, turns = 100_000, 60
	r := newRig(t, 3*context, RadixConfig{})
	turn := func(n int) {
		toks := make([]int64, n)
		for i := range toks {
			toks[i] = int64(i)
		}
		req := r.finished(toks, n)
		r.cache.Unlock(req.Lock)
		r.pool.Free(req)
	}
	heap := func() int64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.GC()
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	turn(context)
	before := heap()
	for i := 1; i <= turns; i++ {
		turn(context + i)
	}
	if grew := heap() - before; grew > 4*8*context {
		t.Errorf("%d turns that add one token each grew the heap by %d MB; one prompt is %.1f MB", turns, grew>>20, float64(8*context)/(1<<20))
	}
	runtime.KeepAlive(r)
}

// A match ends at the first token that differs, wherever that falls, and no later.
func TestMatchEndsAtTheFirstDifferentToken(t *testing.T) {
	for n := range 300 {
		a := make([]int64, 300)
		b := slices.Clone(a)
		b[n] = 1
		if got := (Key{Tokens: a}).matchAt(Key{Tokens: b}, 0, 1); got != n {
			t.Fatalf("keys that differ first at %d match over %d", n, got)
		}
	}
}

// The slots past the first skip are the whole path's, cut there, for every skip.
func TestDeviceIndicesFromIsTheWholePathCut(t *testing.T) {
	r := newRig(t, 64, RadixConfig{})
	var last NodeID
	for _, n := range []int{3, 4, 9, 17} { // each turn adds a node to the path
		toks := make([]int64, n)
		for i := range toks {
			toks[i] = int64(i)
		}
		req := r.finished(toks, n)
		last = *req.LastNode
		r.cache.Unlock(req.Lock)
	}
	core := r.cache.core
	whole := core.CollectFullDeviceIndices(last, core.RootNodeHandle(nil))
	if len(whole) != 17 {
		t.Fatalf("the path holds %d slots, want 17", len(whole))
	}
	for skip := range 20 {
		got, n := core.DeviceIndicesFrom(last, core.RootNodeHandle(nil), skip)
		if n != 17 || !slices.Equal(got, whole[min(skip, 17):]) {
			t.Errorf("skip %d: %v of %d, want %v of 17", skip, got, n, whole[min(skip, 17):])
		}
	}
}
