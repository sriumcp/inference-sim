package kv

import (
	"fmt"
	"math/rand"
	"reflect"
	"testing"
)

// mapFreeRefusal is the refusal freeOrdered made with a map of listings before it counted them
// on the blocks: the message of the first block listed more times than it holds references.
func mapFreeRefusal(ordered []*Block) string {
	held := map[*Block]int{}
	for _, b := range ordered {
		if b.Null {
			continue
		}
		held[b]++
		if held[b] > b.RefCnt {
			return fmt.Sprintf("kv: freeing block %d more times than its %d reference(s)", b.ID, b.RefCnt)
		}
	}
	return ""
}

func freeRefusal(p *Pool, ordered []*Block) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = r.(string)
		}
	}()
	p.Free(ordered)
	return ""
}

// TestFree_RefusalMatchesMapCheck: over random reference counts and free lists with repeats and
// the null block, Free refuses exactly the lists the map check refused, with its message; a
// refused call leaves every count and the free queue as they were, and no listing count behind.
func TestFree_RefusalMatchesMapCheck(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	for trial := 0; trial < 3000; trial++ {
		p := NewPool(12, true)
		held := p.New(8)
		for _, b := range held {
			b.RefCnt += rng.Intn(3)
		}
		var ordered []*Block
		for n := rng.Intn(10); n > 0; n-- {
			if rng.Intn(8) == 0 {
				ordered = append(ordered, p.null)
			} else {
				ordered = append(ordered, held[rng.Intn(len(held))])
			}
		}
		refs := make([]int, len(held))
		for i, b := range held {
			refs[i] = b.RefCnt
		}
		queue := iterIDs(p)
		want := mapFreeRefusal(ordered)
		got := freeRefusal(p, ordered)
		if got != want {
			t.Fatalf("trial %d: refusal %q, want %q", trial, got, want)
		}
		for i, b := range held {
			if b.freeing != 0 {
				t.Fatalf("trial %d: block %d left freeing=%d", trial, b.ID, b.freeing)
			}
			if want != "" && b.RefCnt != refs[i] {
				t.Fatalf("trial %d: refused call changed block %d's count %d -> %d", trial, b.ID, refs[i], b.RefCnt)
			}
		}
		if want != "" && !reflect.DeepEqual(iterIDs(p), queue) {
			t.Fatalf("trial %d: refused call changed the free queue", trial)
		}
	}
}
