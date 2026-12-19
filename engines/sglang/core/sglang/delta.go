// Original to blis-sglang.

package sglang

import (
	"errors"
	"fmt"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// The delta capability (engine.DeltaScheduler, engine.DeltaCompleter; RFC "delta engine contract",
// SGLang). A pass states its steady decoders -- one-token decodes past their prompts, with no drafts
// and no prefix lookup, that the previous non-empty pass also ran -- as a change to that pass, and a
// result states that they each emitted one token. Not in SGLang, which hands every request of every
// pass to its model runner: the departure is the form of the answer, never a decision. The
// scheduler takes the same decisions in the same order whichever form the engine answers in.

// TotalsPricer is a Pricer that prices a delta pass's steady decoders from their totals
// (kernel.DecodeTotals) beside the requests it lists, exactly as it prices them listed.
type TotalsPricer interface {
	DecodeBounds() ([]kernel.DecodeBound, bool)
	StepTimeTotals(b engine.Batch, d *kernel.DecodeTotals) engine.Duration
	StepTimeClassesTotals(b engine.Batch, d *kernel.DecodeTotals) (engine.Duration, map[string]int64)
}

// deltaState is the engine's side of the capability.
type deltaState struct {
	// on is set by the first ScheduleDelta: the engine is driven by deltas for its life.
	on bool
	// prev is the previous non-empty pass's steady decoders; prevID that pass's ID.
	prev   []*scripted
	prevID engine.BatchID
	cur    []*scripted
	// bounds are the cost model's declared decode bounds (TotalsPricer).
	bounds []kernel.DecodeBound
	// free keeps completed passes' marks and totals for the passes after them.
	freeSteady [][]bool
	freeTotals []*kernel.DecodeTotals
}

// DeltaReady implements engine.DeltaGate. The engine offers deltas when its cost model prices
// steady decoders from totals, and it is a colocated engine whose decode passes run one token per
// request: a P/D node's passes are read by its peer request by request, a pipeline-parallel
// engine's by stage, and a verify pass carries drafts, which the contract's steady decoder has
// none of (engine.SteadyDelta).
func (e *Engine) DeltaReady() bool {
	if e.pd != nil || e.cfg.PPSize > 1 || e.cfg.SpecNumDraftTokens > 0 {
		return false
	}
	tp, ok := e.pricer.(TotalsPricer)
	if !ok {
		return false
	}
	_, ok = tp.DecodeBounds()
	return ok
}

// ScheduleDelta implements engine.DeltaScheduler.
func (e *Engine) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	if !e.delta.on {
		if len(e.inFlight) > 0 || e.nextBatch > 0 {
			return engine.Batch{}, errors.New("sglang: ScheduleDelta after Schedule: an engine is driven by deltas for its whole life or not at all")
		}
		if !e.DeltaReady() {
			return engine.Batch{}, errors.New("sglang: ScheduleDelta of an engine that offers no deltas (DeltaReady)")
		}
		e.delta.on = true
		e.delta.bounds, _ = e.pricer.(TotalsPricer).DecodeBounds()
	}
	b, err := e.Schedule(now)
	if err != nil {
		return b, err
	}
	if b.Steady == nil {
		// A schedule that launched nothing states an empty delta: the next pass is a delta against
		// the last one issued still.
		b.Steady = &engine.SteadyDelta{}
	}
	return b, nil
}

// CompleteDelta implements engine.DeltaCompleter.
func (e *Engine) CompleteDelta(id engine.BatchID, outcome engine.Outcome, end engine.Time) (engine.Result, error) {
	if !e.delta.on {
		return engine.Result{}, errors.New("sglang: CompleteDelta of an engine not driven by deltas")
	}
	return e.Complete(id, outcome, end)
}

var (
	_ engine.DeltaScheduler = (*Engine)(nil)
	_ engine.DeltaCompleter = (*Engine)(nil)
	_ engine.DeltaGate      = (*Engine)(nil)
)

// steadyEntry reports whether pass entry sc of request st can be a steady decoder.
func (d *deltaState) steadyEntry(sc engine.Scheduled, st *scripted) bool {
	return st != nil && d.prevID != 0 && st.inBatch == d.prevID && sc.Tokens == 1 && sc.Drafts == 0 &&
		sc.CachedTokens == 0 && !sc.PrefixLookup && sc.PromptLen > 0 && sc.Computed >= sc.PromptLen
}

// split states pass b (its full list of entries, in pass order) as a delta: the steady decoders
// leave Reqs for Steady. It returns the pass's steady marks, by entry, and their totals, for the
// pricer and the pass's result.
func (e *Engine) split(b *engine.Batch, sts []*scripted) ([]bool, *kernel.DecodeTotals) {
	d := &e.delta
	n := len(b.Reqs)
	var steady []bool
	if k := len(d.freeSteady); k > 0 && cap(d.freeSteady[k-1]) >= n {
		steady = d.freeSteady[k-1][:n]
		clear(steady)
		d.freeSteady = d.freeSteady[:k-1]
	} else {
		steady = make([]bool, n)
	}
	var totals *kernel.DecodeTotals
	if k := len(d.freeTotals); k > 0 {
		totals = d.freeTotals[k-1]
		d.freeTotals = d.freeTotals[:k-1]
	} else {
		totals = new(kernel.DecodeTotals)
	}
	d.cur = d.cur[:0]
	var joined []engine.Scheduled
	keep := b.Reqs[:0]
	for i, sc := range b.Reqs {
		st := sts[i]
		if !d.steadyEntry(sc, st) {
			if st != nil {
				st.inBatch = b.ID
			}
			keep = append(keep, sc)
			continue
		}
		st.inBatch = b.ID
		if st.steadyIn != d.prevID || st.steadyComputed+1 != sc.Computed {
			joined = append(joined, sc)
			st.joinedIn = b.ID
		}
		st.steadyIn, st.steadyComputed = b.ID, sc.Computed
		steady[i] = true
		totals.Add(sc.Computed+1, d.bounds)
		d.cur = append(d.cur, st)
	}
	clear(b.Reqs[len(keep):])
	b.Reqs = keep
	delta := &engine.SteadyDelta{Count: len(d.cur), Joined: joined}
	for _, st := range d.prev {
		// A decoder that stayed was marked for this pass with Computed one past; one that re-joined
		// left first.
		if st.steadyIn != b.ID || st.joinedIn == b.ID {
			delta.Left = append(delta.Left, st.id)
		}
	}
	slices.Sort(delta.Left)
	b.Steady = delta
	d.prev, d.cur = d.cur, d.prev
	d.prevID = b.ID
	return steady, totals
}

// recycle keeps a completed pass's marks and totals for later passes.
func (d *deltaState) recycle(f *flight) {
	if f.steady != nil {
		d.freeSteady = append(d.freeSteady, f.steady[:0])
	}
	if f.totals != nil {
		f.totals.Reset()
		d.freeTotals = append(d.freeTotals, f.totals)
	}
	f.steady, f.totals = nil, nil
}

// steadyTotals is the totals of b's steady decoders, nil when b states none. A delta pass with
// steady decoders is priced only from its totals.
func (e *Engine) steadyTotals(b engine.Batch) *kernel.DecodeTotals {
	if b.Steady == nil || b.Steady.Count == 0 {
		return nil
	}
	for i := len(e.inFlight) - 1; i >= 0; i-- {
		if f := e.inFlight[i]; f.id == b.ID && f.totals != nil {
			return f.totals
		}
	}
	panic(fmt.Sprintf("sglang: pass %d states %d steady decoders that are not in flight", b.ID, b.Steady.Count))
}

// cover states the result of a delta pass: each steady decoder that emitted exactly one token, not
// its first, and did not finish is covered -- dropped from the requests the result lists -- and every
// other steady decoder is Except, listed as any request is.
func (e *Engine) cover(f *flight, res *engine.Result) {
	finished := map[string]bool{}
	for _, fin := range res.Finished {
		finished[fin.ID] = true
	}
	first := map[string]bool{}
	for _, id := range res.FirstTokens {
		first[id] = true
	}
	var except []string
	for i, s := range f.steady {
		if !s {
			continue
		}
		id := f.l.Forward.RIDs[i]
		if n, ok := res.Emitted[id]; ok && n == 1 && !finished[id] && !first[id] {
			delete(res.Emitted, id)
			continue
		}
		except = append(except, id)
	}
	slices.Sort(except)
	res.Steady = &engine.SteadyResult{Except: except}
}
