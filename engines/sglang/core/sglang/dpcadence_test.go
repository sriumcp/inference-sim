// Original to blis-sglang.

package sglang

import (
	"slices"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"

	"github.com/inference-sim/inference-sim/engines/sglang/core/sched"
)

// kindsOf states each iteration the group ran: whether any rank prefilled and whether any decoded, a pass of a rank being a
// prefill where it runs more tokens a request than a decode's width.
func kindsOf(c *dpCost, width int) (prefilled, decoded []bool) {
	for _, ranks := range c.asked {
		p, d := false, false
		for _, b := range ranks {
			for _, r := range b.Reqs {
				p, d = p || r.Tokens > width, d || r.Tokens <= width
			}
		}
		prefilled, decoded = append(prefilled, p), append(decoded, d)
	}
	return prefilled, decoded
}

func dpWith(t *testing.T, c Pricer, change func(*sched.Config)) *DPGroup {
	t.Helper()
	cfg := dpConfig()
	change(&cfg)
	g, err := NewDP(cfg, 4, BalanceRoundRobin, c, emptyList())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// GIVEN a data-parallel group with a prefill-decode interval of n, requests arriving one rank after another
// WHEN any rank prefills
// THEN no rank prefills in the next n iterations while some rank decodes, whichever rank the next prefill waits on; every
// request finishes; and a lone request, with nothing decoding, waits for nothing (_should_defer_prefill@c4af57ff).
func TestAPrefillDecodeIntervalIsTheGroups(t *testing.T) {
	const n = 5
	reqs, at := dpLoad(32, 400, 40)
	c := &dpCost{}
	run := driveDP(t, dpWith(t, c, func(cfg *sched.Config) { cfg.PrefillDecodeInterval = n }), reqs, at)
	if len(run.done) != len(reqs) {
		t.Fatalf("%d of %d requests finished", len(run.done), len(reqs))
	}
	prefilled, _ := kindsOf(c, 1)
	last, prefills := -n-1, 0
	for i, p := range prefilled {
		if !p {
			continue
		}
		if prefills++; i-last <= n {
			t.Errorf("iteration %d prefills %d after another, inside an interval of %d", i, i-last, n)
		}
		last = i
	}
	if prefills < 3 || prefills == len(prefilled) {
		t.Fatalf("%d of %d iterations prefill: the load tests nothing", prefills, len(prefilled))
	}
	one, when := dpLoad(1, 400, 5)
	held, free := driveDP(t, dpWith(t, &dpCost{}, func(cfg *sched.Config) { cfg.PrefillDecodeInterval = n }), one, when), driveDP(t, dpWith(t, &dpCost{}, func(*sched.Config) {}), one, when)
	if held.end != free.end {
		t.Errorf("a lone request ends at %d under the interval, %d without", held.end, free.end)
	}
}

// GIVEN a data-parallel group under speculative decoding
// WHEN one rank prefills while others hold decoding requests
// THEN no iteration mixes the two, where without speculation some do; every request finishes, and no request is lost to the
// iterations its rank sat out (scheduler.py get_next_batch_to_run@v0.5.17, prepare_mlp_sync_batch_raw).
func TestSpeculatingRanksSitOutAPeersPrefill(t *testing.T) {
	reqs, at := dpLoad(32, 400, 40)
	for i := range at {
		at[i] = engine.Time(i * 3000)
	}
	for _, spec := range []bool{false, true} {
		c, width := &dpCost{}, 1
		g := dpWith(t, c, func(cfg *sched.Config) {
			if spec {
				width = 4
				cfg.SpecNumSteps, cfg.SpecNumDraftTokens = 3, 4
			}
		})
		run := driveDP(t, g, reqs, at)
		if len(run.done) != len(reqs) {
			t.Fatalf("speculating %t: %d of %d requests finished", spec, len(run.done), len(reqs))
		}
		prefilled, decoded := kindsOf(c, width)
		mixed := 0
		for i := range prefilled {
			if prefilled[i] && decoded[i] {
				mixed++
			}
		}
		if (mixed > 0) == spec || !slices.Contains(decoded, true) {
			t.Errorf("speculating %t: %d of %d iterations mix a prefill with decodes", spec, mixed, len(prefilled))
		}
	}
}
