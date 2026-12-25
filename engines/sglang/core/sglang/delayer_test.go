// Original to blis-sglang.

package sglang

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// delayed is a DP group whose ranks hold a prefill for the others, for up to passes passes (0: no delayer).
func delayed(t *testing.T, dp, passes int, p Pricer) *DPGroup {
	t.Helper()
	cfg := dpConfig()
	cfg.PrefillDelayerPasses = passes
	g, err := NewDP(cfg, dp, BalanceRoundRobin, p, emptyList())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// prefillPasses is the iterations in which some rank prefilled a whole prompt.
func prefillPasses(c *dpCost, prompt int) (n int) {
	for _, ranks := range c.asked {
		for _, b := range ranks {
			if b.Tokens() >= prompt {
				n++
				break
			}
		}
	}
	return n
}

// --enable-prefill-delayer makes the ranks prefill together: on staggered arrivals fewer iterations carry a prefill,
// and every request still finishes.
func TestPrefillDelayerGathersPrefills(t *testing.T) {
	const prompt = 400
	reqs, at := dpLoad(48, prompt, 40)
	for i := range at {
		at[i] = engine.Time(i * 3000) // one arrival every pass or two, so a rank often prefills alone
	}
	without := 0
	for _, passes := range []int{0, 4, 30} {
		c := &dpCost{}
		run := driveDP(t, delayed(t, 4, passes, c), reqs, at)
		if len(run.done) != len(reqs) || len(run.first) != len(reqs) {
			t.Fatalf("%d passes: %d first tokens and %d finished of %d requests", passes, len(run.first), len(run.done), len(reqs))
		}
		n := prefillPasses(c, prompt)
		if passes == 0 {
			without = n
		} else if n >= without {
			t.Errorf("%d passes: %d iterations prefill, not fewer than the %d without the delayer", passes, n, without)
		}
	}
}

// A request that arrives alone is not held for ever: the wait is bounded by the passes it may take, also when no rank
// has anything else to run.
func TestPrefillDelayerWaitIsBounded(t *testing.T) {
	reqs, at := dpLoad(1, 400, 5)
	free := driveDP(t, delayed(t, 4, 0, &dpCost{}), reqs, at)
	held := driveDP(t, delayed(t, 4, 30, &dpCost{}), reqs, at)
	if held.end < free.end {
		t.Errorf("a held request finished at %d, before %d without the delayer", held.end, free.end)
	}
	if wait := held.first["r00"] - free.first["r00"]; wait > engine.Time(30*1000) {
		t.Errorf("a lone request waited %d for its prefill, more than 30 empty passes", wait)
	}
}

// Ranks that all have a request to prefill wait for no one: equal requests that arrive together on every rank are served
// exactly as without the delayer.
func TestPrefillDelayerLeavesUnanimousRanksAlone(t *testing.T) {
	reqs, at := dpLoad(8, 300, 8)
	for i := range at {
		at[i] = engine.Time(i / 4 * 50000)
	}
	ra, rb := driveDP(t, delayed(t, 4, 0, &dpCost{}), reqs, at), driveDP(t, delayed(t, 4, 30, &dpCost{}), reqs, at)
	for id, f := range ra.first {
		if rb.first[id] != f || rb.done[id] != ra.done[id] {
			t.Errorf("%s: first token and end %d, %d with the delayer, %d, %d without", id, rb.first[id], rb.done[id], f, ra.done[id])
		}
	}
}
