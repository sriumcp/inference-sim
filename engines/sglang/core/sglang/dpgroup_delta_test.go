// Original to blis-sglang.

package sglang

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/inference-sim/inference-sim/engines/sglang/core/sched"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// totalsFlatDP is totalsFlat across the ranks of a lock-step iteration, with the ranks coupled as
// the MoE gather couples them: every running rank also pays the group's tokens, its own and its
// steady decoders included. Listed or by totals, an iteration costs the same.
type totalsFlatDP struct{ totalsFlat }

func (p totalsFlatDP) StepTimesAcrossDP(ranks []engine.Batch) []engine.Duration {
	return p.StepTimesAcrossDPTotals(ranks, nil)
}

func (p totalsFlatDP) StepTimesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) []engine.Duration {
	steady := func(i int) *kernel.DecodeTotals {
		if totals == nil || totals[i] == nil {
			return &kernel.DecodeTotals{}
		}
		return totals[i]
	}
	group := 0
	for i, b := range ranks {
		group += b.Tokens() + steady(i).Count
	}
	out := make([]engine.Duration, len(ranks))
	for i, b := range ranks {
		if len(b.Reqs)+steady(i).Count == 0 {
			continue
		}
		out[i] = p.StepTimeTotals(b, steady(i)) + engine.Duration(group)
	}
	return out
}

func (p totalsFlatDP) StepTimesClassesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) ([]engine.Duration, []map[string]int64) {
	return p.StepTimesAcrossDPTotals(ranks, totals), make([]map[string]int64, len(ranks))
}

// dpKit is the kit of an attention-DP group of dp ranks of c's configuration.
func dpKit(c deltaCase, dp int, method string) twinKit {
	return twinKit{
		build: func() (deltaTwin, error) { return NewDP(c.cfg, dp, method, totalsFlatDP{}, emptyList()) },
		state: func(e deltaTwin) string {
			g := e.(*DPGroup)
			var ranks []sched.State
			for _, r := range g.ranks {
				ranks = append(ranks, r.sc.State())
			}
			b, _ := json.Marshal(struct {
				R []sched.State
				N engine.State
			}{ranks, g.Snapshot()})
			return string(b)
		},
		fast: func(e deltaTwin) int {
			n := 0
			for _, r := range e.(*DPGroup).ranks {
				n += r.sc.FastPasses()
			}
			return n
		},
	}
}

// GIVEN every recorded SGLang configuration a delta engine serves, as an attention-DP group of 2
// to 4 ranks under each load-balance method the colocated controller has, under both loops, with
// random arrivals, shared prefixes, budgets and client ends
// WHEN one group is driven by the full methods and a twin by its deltas (each rank's), read back
// through engine.SteadyTracker
// THEN every iteration's batch, price (the slowest rank, coupled across ranks) and result, and
// the ranks' state at random steps and at the end, are equal; every window the group promises
// (the least of its ranks') holds; and the path is used.
func TestDPGroupDeltaEqualsFullGroupStepByStep(t *testing.T) {
	total, covered, fast, promised := 0, 0, 0, 0
	methods := []string{BalanceRoundRobin, BalanceTotalRequests, BalanceTotalTokens}
	for i, c := range deltaCases(t, 1) {
		for _, overlap := range []bool{false, true} {
			if !servedLoop(c, overlap) {
				continue
			}
			c := c
			dp, method := 2+i%3, methods[i%len(methods)]
			c.cfg.EnableOverlap = overlap
			c.name = fmt.Sprintf("%s/dp%d/%s/overlap=%v", c.name, dp, method, overlap)
			p, cv, f, w := runTwins(t, c, dpKit(c, dp, method))
			total += p
			covered += cv
			fast += f
			promised += w
		}
	}
	if covered == 0 || fast == 0 || promised == 0 {
		t.Fatalf("%d iterations, %d steady decoders covered, %d fast passes, %d promised pure", total, covered, fast, promised)
	}
	t.Logf("%d iterations, %d steady decoders covered, %d fast passes, %d promised pure", total, covered, fast, promised)
}
