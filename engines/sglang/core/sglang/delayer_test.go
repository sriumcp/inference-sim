// Original to blis-sglang.

package sglang

import (
	"fmt"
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

// seatsAfterBurst serves, on each of two ranks, a burst of eight prompts prefilled together, then singles prompts one at
// a time, then quiet decode-only passes, and then twelve long requests one at a time, which leave ever fewer free seats.
// It is the longest any of the twelve waits for its first token, in passes.
func seatsAfterBurst(t *testing.T, passes, singles, quiet int) int {
	t.Helper()
	const apart = 12 * engine.Time(1000) // longer than a short request runs
	var reqs []engine.Request
	var at []engine.Time
	now := engine.Time(0)
	add := func(out int) {
		for range 2 { // one a rank, round robin
			p := make([]int32, 20)
			for j := range p {
				p[j] = int32(1000 + len(reqs)*100 + j)
			}
			reqs = append(reqs, engine.Request{ID: fmt.Sprintf("r%03d", len(reqs)), Prompt: p, Output: outputOf(out, 9)})
			at = append(at, now)
		}
	}
	for range 8 {
		add(2)
	}
	for range singles {
		now += apart
		add(2)
	}
	if quiet > 0 {
		now += apart
		add(quiet)
		now += engine.Time(quiet+20) * 1000
	}
	first := len(reqs)
	for range 12 {
		now += apart
		add(150)
	}
	cfg := dpConfig()
	cfg.PrefillDelayerPasses, cfg.MaxTotalNumTokens = passes, 1<<17 // seats run out, never memory
	g, err := NewDP(cfg, 2, BalanceRoundRobin, &dpCost{}, emptyList())
	if err != nil {
		t.Fatal(err)
	}
	run := driveDP(t, g, reqs, at)
	worst := engine.Time(0)
	for i := first; i < len(reqs); i++ {
		f, ok := run.first[reqs[i].ID]
		if !ok {
			t.Fatalf("%s got no first token", reqs[i].ID)
		}
		worst = max(worst, f-at[i])
	}
	return int(worst / 1000)
}

// A large prefill makes later ones wait for as many free seats, but only while it is one of the last 16: older ones are
// forgotten, and passes that prefill nothing make none of them older.
func TestPrefillDelayerForgetsAnOldBatch(t *testing.T) {
	const none = 2 // a prefill admitted at once ends within two passes of its arrival
	recent := seatsAfterBurst(t, 30, 0, 0)
	if recent <= none {
		t.Fatalf("after a recent burst the longest wait is %d passes: nothing waited for seats", recent)
	}
	if old := seatsAfterBurst(t, 30, 16, 0); old > none {
		t.Errorf("16 single prompts after the burst a prefill still waits %d passes for it", old)
	}
	if quiet := seatsAfterBurst(t, 30, 0, 200); quiet <= none {
		t.Error("200 passes that prefilled nothing made the burst forgotten")
	}
}

// A prefill that waits for seats waits no more passes than the delayer allows, and a refused one counts as an attempt of
// the size it would have had, so the burst it waits for is forgotten however many passes are allowed.
func TestPrefillDelayerWaitForSeatsEnds(t *testing.T) {
	if w := seatsAfterBurst(t, 3, 0, 0); w > 3+1 {
		t.Errorf("with 3 passes allowed a prefill waits %d", w)
	}
	if w := seatsAfterBurst(t, 100000, 0, 0); w > 16+2 {
		t.Errorf("a prefill waits %d passes for a batch 16 attempts old", w)
	}
}
