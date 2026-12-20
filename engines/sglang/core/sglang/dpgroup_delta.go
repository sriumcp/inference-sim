// Original to blis-sglang.

package sglang

import (
	"errors"
	"fmt"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// The delta capability of an attention-DP group (RFC delta-engine-contract, SGLang). Each rank is
// a delta engine of its own; the group's delta is the ranks' deltas side by side: its steady set
// is the union of the ranks' (a request lives on one rank), its count their sum, its joins and
// leaves theirs. The lock-step iteration is priced from each rank's listed requests and steady
// totals (DPTotalsPricer), as the group prices the listed ranks (DPPricer).

// DPTotalsPricer prices a lock-step iteration of an attention-DP group whose ranks state steady
// decoders by totals: StepTimesAcrossDP and StepTimesClassesAcrossDP of the ranks' batches, rank i
// also running the steady decoders totals[i] states (nil for none).
type DPTotalsPricer interface {
	TotalsPricer
	StepTimesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) []engine.Duration
	StepTimesClassesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) ([]engine.Duration, []map[string]int64)
}

// dpDelta is the group's side of the delta capability.
type dpDelta struct {
	on bool
	// last is each rank's steady count after its last non-empty batch. A rank that sits out an
	// iteration the group runs (its last decoders finished, say) did not run its steady decoders
	// in it: they leave the group's steady set there, and the rank lists them next (sitOut).
	last []int
}

// DeltaReady implements engine.DeltaGate: every rank offers deltas and the group's pricer prices
// a lock-step iteration from totals. It is DeltaRefusal's "".
func (g *DPGroup) DeltaReady() bool { return g.DeltaRefusal() == "" }

// The group's own delta refusals (engine.DeltaRefuser).
const (
	RefuseGroupPD    = "sglang: data-parallel P/D node: its peer reads its passes request by request"
	RefuseNoDPTotals = "sglang: data-parallel group whose pricer prices no lock-step iteration from totals (DPTotalsPricer)"
)

// DeltaRefusal implements engine.DeltaRefuser: the group's own reason, else its first rank's.
func (g *DPGroup) DeltaRefusal() string {
	if g.pd != nil {
		return RefuseGroupPD
	}
	if _, ok := g.pricer.(DPTotalsPricer); !ok {
		return RefuseNoDPTotals
	}
	for _, r := range g.ranks {
		if why := r.DeltaRefusal(); why != "" {
			return why
		}
	}
	return ""
}

// SetSpeculativeDeltas implements engine.SpeculativeDeltas for every rank: a verify iteration's
// steady decoders are steady drafters, each rank's priced from its width totals and its drafter's
// pass (DPTotalsPricer over kernel.DecodeTotals.Width and Draft), and the group's delta states
// their width.
func (g *DPGroup) SetSpeculativeDeltas(on bool) error {
	if g.delta.on || len(g.inflight) > 0 || g.nextID > 0 {
		return errors.New("sglang: SetSpeculativeDeltas after the group's first iteration")
	}
	for _, r := range g.ranks {
		if err := r.SetSpeculativeDeltas(on); err != nil {
			return err
		}
	}
	return nil
}

// ScheduleDelta implements engine.DeltaScheduler: Schedule, each rank scheduled by its deltas.
func (g *DPGroup) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	if !g.delta.on {
		if len(g.inflight) > 0 || g.nextID > 0 {
			return engine.Batch{}, errors.New("sglang: ScheduleDelta after Schedule: a group is driven by deltas for its whole life or not at all")
		}
		if !g.DeltaReady() {
			return engine.Batch{}, errors.New("sglang: ScheduleDelta of a group that offers no deltas (DeltaReady)")
		}
		g.delta.on = true
		g.delta.last = make([]int, len(g.ranks))
	}
	b, err := g.schedule(now, func(r *Engine, now engine.Time) (engine.Batch, error) { return r.ScheduleDelta(now) })
	if err != nil {
		return b, err
	}
	steady := &engine.SteadyDelta{}
	if w := g.ranks[0].width(); w > 1 {
		// Every rank verifies the same drafts: the group's steady drafters share their width.
		steady.Width = w
	}
	it := g.lastIter(b.ID)
	for i := range g.ranks {
		rb, ran := it.batch(i)
		if !ran {
			if b.ID != 0 && g.delta.last[i] > 0 {
				steady.Left = append(steady.Left, g.ranks[i].sitOut()...)
				g.delta.last[i] = 0
			}
			continue
		}
		d := rb.Steady
		steady.Count += d.Count
		steady.Joined = append(steady.Joined, d.Joined...)
		steady.Left = append(steady.Left, d.Left...)
		g.delta.last[i] = d.Count
	}
	slices.Sort(steady.Left)
	b.Steady = steady
	return b, nil
}

// lastIter is the iteration id launched; nil when it launched none (id 0).
func (g *DPGroup) lastIter(id engine.BatchID) *dpIter {
	if id == 0 {
		return &dpIter{}
	}
	return g.inflight[len(g.inflight)-1]
}

// batch is rank i's batch of the iteration, as the rank issued it, and whether the rank ran one.
func (it *dpIter) batch(i int) (engine.Batch, bool) {
	b, ok := it.batches[i]
	return b, ok
}

// CompleteDelta implements engine.DeltaCompleter: Complete, each rank completed by its deltas and
// the ranks' steady results side by side.
func (g *DPGroup) CompleteDelta(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	if !g.delta.on {
		return engine.Result{}, errors.New("sglang: CompleteDelta of a group not driven by deltas")
	}
	return g.Complete(id, o, end)
}

// dpTotals is each rank's batch and steady totals of the iteration b states, when b is a delta
// with steady decoders; ok false otherwise.
func (g *DPGroup) dpTotals(b engine.Batch) (ranks []engine.Batch, totals []*kernel.DecodeTotals, ok bool) {
	if b.Steady == nil || !g.delta.on {
		return nil, nil, false
	}
	var it *dpIter
	for _, f := range g.inflight {
		if f.id == b.ID {
			it = f
		}
	}
	if it == nil {
		panic(fmt.Sprintf("sglang: DP iteration %d is not in flight", b.ID))
	}
	ranks = make([]engine.Batch, len(g.ranks))
	totals = make([]*kernel.DecodeTotals, len(g.ranks))
	for i, r := range g.ranks {
		rb, ran := it.batch(i)
		if !ran {
			continue
		}
		ranks[i] = engine.Batch{ID: rb.ID, Reqs: rb.Reqs, SkipDrafts: b.SkipDrafts}
		if rb.Steady != nil && rb.Steady.Count > 0 {
			totals[i] = r.steadyTotals(rb)
		}
	}
	return ranks, totals, true
}

// SteadyPasses implements engine.SteadyWindow: the least of the ranks' windows, every rank that
// holds steady decoders promising; a rank with none runs nothing and bounds nothing, unless it has
// work to start.
func (g *DPGroup) SteadyPasses() int {
	if !g.delta.on {
		return 0
	}
	k, any := -1, false
	for _, r := range g.ranks {
		n := r.SteadyPasses()
		if n == 0 {
			if r.idle() {
				continue
			}
			return 0
		}
		any = true
		if k < 0 || n < k {
			k = n
		}
	}
	if !any {
		return 0
	}
	return k
}

var (
	_ engine.DeltaScheduler = (*DPGroup)(nil)
	_ engine.DeltaCompleter = (*DPGroup)(nil)
	_ engine.DeltaGate      = (*DPGroup)(nil)
	_ engine.DeltaRefuser   = (*DPGroup)(nil)
	_ engine.SteadyWindow   = (*DPGroup)(nil)

	_ engine.SpeculativeDeltas = (*DPGroup)(nil)
)
