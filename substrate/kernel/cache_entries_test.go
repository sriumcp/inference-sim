package latencykernel

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// GIVEN a model that keeps a cache of keys and values and an index beside it, with no drafter
// WHEN the engine states the bytes of one cache's entries
// THEN a sequence's memory grows by that cache's entries at the bytes stated beyond the ones the catalog records, whichever
// cache it is; and a width stated for the drafter's cache, or for one the model does not own, changes nothing.
func TestAStatedEntryWidthSetsTheBytesOfItsCacheAlone(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	const tokens = 1 << 14
	in := planCase(t, d, "qwen3.8-flash-next-fp8", "h200", 1, "tp: 1, pp: 1, dp: 1", nil)
	bytes := func(e ...plan.CacheEntry) int64 {
		k, err := New(withLowered(in, func(l *plan.Lowered) { l.Plan.Cache.Entries = e }))
		if err != nil {
			t.Fatal(err)
		}
		return k.SequenceVariableBytes(tokens)
	}
	was, seen := bytes(), map[model.CacheKind]bool{}
	in.Model.EachNode(func(_ string, n model.Node) {
		for _, c := range n.Caches {
			if !c.Owned || seen[c.Kind] || c.Kind != model.CacheKV && c.Kind != model.CacheIndex {
				continue
			}
			seen[c.Kind] = true
			entry := c.EntryBytes("")
			twice, thrice := bytes(plan.CacheEntry{Cache: c.Name, Bytes: 2 * entry})-was, bytes(plan.CacheEntry{Cache: c.Name, Bytes: 3 * entry})-was
			if twice <= 0 || thrice != 2*twice {
				t.Errorf("%s: entries of 2 and 3 times the bytes add %d and %d bytes a sequence", c.Name, twice, thrice)
			}
			if got := bytes(plan.CacheEntry{Cache: c.Name, Bytes: entry}); got != was {
				t.Errorf("%s: stating the catalog's own %d bytes moves a sequence from %d to %d", c.Name, entry, was, got)
			}
			if got := bytes(plan.CacheEntry{Cache: c.Name, Draft: true, Bytes: 2 * entry}); got != was {
				t.Errorf("%s: a drafter's width moves the target's sequence from %d to %d", c.Name, was, got)
			}
		}
	})
	if len(seen) != 2 {
		t.Fatalf("the model owns caches of kinds %v, want keys and values and an index", seen)
	}
	if got := bytes(plan.CacheEntry{Cache: "nowhere", Bytes: 1 << 20}); got != was {
		t.Errorf("a cache the model does not own moves a sequence from %d to %d", was, got)
	}
}
