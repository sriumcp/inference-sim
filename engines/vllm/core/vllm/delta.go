// Original to blis-vllm.

package vllm

import (
	"errors"
	"fmt"
	"slices"

	core "github.com/inference-sim/inference-sim/engines/vllm/core/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// The delta capability (engine.DeltaScheduler, engine.DeltaCompleter; RFC "delta engine
// contract", H2-H3). A batch states its steady decoders -- one-token decodes past their prompts,
// with no drafts and no lookup, that the previous non-empty batch also ran -- as a change to that
// batch, and a result states that they each emitted one token. Where the scheduler can, it runs
// the event-driven decode path (sched.Scheduler.SetFast), which schedules those decoders without
// the per-request body that would only confirm them. Not in vLLM, which lists every request of
// every step: the departure is the form of the answer and the order of its evaluation, never a
// decision.

// deltaState is the engine's side of the capability.
type deltaState struct {
	// on is set by the first ScheduleDelta: the engine is driven by deltas for its life.
	on bool
	// prev is the previous non-empty batch's steady decoders; prevID that batch's ID.
	prev   []*reqState
	prevID engine.BatchID
	// cur collects this batch's steady decoders; next is the batch's sequence number, seq the
	// last one given (the engine's batch IDs skip batches that run nothing).
	cur       []*reqState
	next, seq engine.BatchID
	// steady marks the batch being built's steady decoders by Order index, for its result.
	steady []bool
	// bounds are the cost model's declared decode bounds when it prices steady decoders from
	// totals (TotalsPricer; priced), and totals the batch being built's.
	bounds []kernel.DecodeBound
	priced bool
	totals *kernel.DecodeTotals
	// free keeps completed batches' marks and totals for the batches after them.
	freeSteady [][]bool
	freeTotals []*kernel.DecodeTotals
}

// TotalsPricer is a Pricer that prices a delta batch's steady decoders from their totals
// (kernel.DecodeTotals) beside the requests it lists, exactly as it prices them listed: the
// engine then never lists them for the cost model.
type TotalsPricer interface {
	DecodeBounds() ([]kernel.DecodeBound, bool)
	StepTimeTotals(b engine.Batch, d *kernel.DecodeTotals) engine.Duration
	StepTimeClassesTotals(b engine.Batch, d *kernel.DecodeTotals) (engine.Duration, map[string]int64)
	StepClassNanosTotals(b engine.Batch, d *kernel.DecodeTotals) map[string]int64
	StepFLOPsTotals(b engine.Batch, d *kernel.DecodeTotals) float64
}

// DeltaReady implements engine.DeltaGate: the engine offers deltas when its cost model prices
// steady decoders from totals and its steps are not split into pipeline stages (whose requests a
// simulator reads one by one).
func (e *Engine) DeltaReady() bool {
	if e.pp > 1 {
		return false
	}
	tp, ok := e.pricer.(TotalsPricer)
	if !ok {
		return false
	}
	_, ok = tp.DecodeBounds()
	return ok
}

// steadyTotals is the totals of b's steady decoders, nil when b states none. A delta batch with
// steady decoders is priced only from its totals: one whose engine cannot is a misuse.
func (e *Engine) steadyTotals(b engine.Batch) *kernel.DecodeTotals {
	if b.Steady == nil || b.Steady.Count == 0 {
		return nil
	}
	for i := len(e.pending) - 1; i >= 0; i-- {
		if e.pending[i].id == b.ID {
			if t := e.pending[i].totals; t != nil {
				return t
			}
			break
		}
	}
	panic(fmt.Sprintf("vllm: batch %d states %d steady decoders the cost model cannot price (no TotalsPricer, or not in flight)", b.ID, b.Steady.Count))
}

// pendingOf is the in-flight record of batch id, taking the steady marks and totals of the batch
// just built.
func (e *Engine) pendingOf(id engine.BatchID, cb core.Batch) pendingBatch {
	pb := pendingBatch{id: id, b: cb}
	if e.delta.on {
		pb.steady, pb.totals = e.delta.steady, e.delta.totals
		e.delta.steady, e.delta.totals = nil, nil
	}
	return pb
}

// recycle keeps a completed batch's buffers for later batches: its steady marks and totals, and
// the scheduler's output buffers (core.Core.Recycle; the event-driven path only).
func (e *Engine) recycle(pb pendingBatch) {
	if e.delta.on {
		e.core.Recycle(&pb.b)
	}
	e.delta.recycle(pb)
}

// recycle keeps a completed batch's marks and totals for later batches.
func (d *deltaState) recycle(pb pendingBatch) {
	if pb.steady != nil {
		d.freeSteady = append(d.freeSteady, pb.steady[:0])
	}
	if pb.totals != nil {
		pb.totals.Reset()
		d.freeTotals = append(d.freeTotals, pb.totals)
	}
}

// ScheduleDelta implements engine.DeltaScheduler.
func (e *Engine) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	if !e.delta.on {
		if len(e.pending) > 0 || e.nextID > 0 {
			return engine.Batch{}, errors.New("vllm: ScheduleDelta after Schedule: an engine is driven by deltas for its whole life or not at all")
		}
		e.delta.on = true
		if tp, ok := e.pricer.(TotalsPricer); ok {
			e.delta.bounds, e.delta.priced = tp.DecodeBounds()
		}
		if e.specTokens == 0 {
			// The event-driven decode path where the scheduler runs it: SetFast refuses a KV
			// connector, which keeps the per-step path. The delta form is stated either way.
			_ = e.s.SetFast(true)
		}
	}
	return e.schedulePublic(now)
}

// CompleteDelta implements engine.DeltaCompleter.
func (e *Engine) CompleteDelta(id engine.BatchID, outcome engine.Outcome, end engine.Time) (engine.Result, error) {
	if !e.delta.on {
		return engine.Result{}, errors.New("vllm: CompleteDelta of an engine not driven by deltas")
	}
	return e.completePublic(id, outcome, end)
}

var (
	_ engine.DeltaScheduler = (*Engine)(nil)
	_ engine.DeltaCompleter = (*Engine)(nil)
)

// steadyEntry reports whether batch entry sc of request st can be a steady decoder (the
// contract's definition): one token past the prompt, no drafts, no lookup, and run by the
// previous non-empty batch.
func (d *deltaState) steadyEntry(sc engine.Scheduled, st *reqState) bool {
	return st != nil && d.prevID != 0 && st.inBatch == d.prevID && sc.Tokens == 1 && sc.Drafts == 0 &&
		sc.CachedTokens == 0 && !sc.PrefixLookup && sc.PromptLen > 0 && sc.Computed >= sc.PromptLen
}

// begin starts a batch of n entries.
func (d *deltaState) begin(n int) {
	d.seq++
	d.next = d.seq
	d.cur = d.cur[:0]
	if k := len(d.freeSteady); k > 0 && cap(d.freeSteady[k-1]) >= n {
		d.steady = d.freeSteady[k-1][:n]
		clear(d.steady)
		d.freeSteady = d.freeSteady[:k-1]
	} else {
		d.steady = make([]bool, n)
	}
	d.totals = nil
	if d.priced {
		if k := len(d.freeTotals); k > 0 {
			d.totals = d.freeTotals[k-1]
			d.freeTotals = d.freeTotals[:k-1]
		} else {
			d.totals = new(kernel.DecodeTotals)
		}
	}
}

// add records entry i (sc, of request st) and reports whether it is steady, in which case the
// batch states it in Steady rather than Reqs; joined collects the decoders that join.
func (d *deltaState) add(i int, sc engine.Scheduled, st *reqState, joined *[]engine.Scheduled) bool {
	steady := d.steadyEntry(sc, st)
	if st != nil {
		st.inBatch = d.next
	}
	if !steady {
		return false
	}
	if st.steadyIn != d.prevID || st.steadyComputed+1 != sc.Computed {
		*joined = append(*joined, sc)
		st.joinedIn = d.next
	}
	st.steadyIn, st.steadyComputed = d.next, sc.Computed
	d.steady[i] = true
	if d.totals != nil {
		d.totals.Add(sc.Computed+1, d.bounds) // the decode's context, its new token included
	}
	d.cur = append(d.cur, st)
	return true
}

// finish states the batch's Steady from the decoders add collected, and makes the batch the
// previous one when it runs anything.
func (d *deltaState) finish(b *engine.Batch, joined []engine.Scheduled) {
	delta := &engine.SteadyDelta{Count: len(d.cur), Joined: joined}
	for _, st := range d.prev {
		// A decoder that stayed was marked for this batch with Computed one past; one that
		// re-joined (a Computed that did not advance by one) left first.
		if st.steadyIn != d.next || st.joinedIn == d.next {
			delta.Left = append(delta.Left, st.req.ID)
		}
	}
	if len(b.Reqs) == 0 && delta.Count == 0 {
		// An empty batch is never issued: it states nothing, and the next batch is a delta
		// against the last issued one still.
		b.Steady = &engine.SteadyDelta{}
		return
	}
	slices.Sort(delta.Left)
	b.Steady = delta
	d.prev, d.cur = d.cur, d.prev
	d.prevID = d.next
}

// coverSteady states the result of a delta batch: each steady decoder that sampled exactly one
// token, not its first, and is still live is covered -- counted on its request and dropped from
// the requests the result lists -- and every other steady decoder is Except, listed as any
// request is. It returns the sampled requests left to list and how many it covered.
func (e *Engine) coverSteady(pb pendingBatch, srs []sampledReq, res *engine.Result) ([]sampledReq, int) {
	covered := 0
	keep := srs[:0]
	for _, sr := range srs {
		if pb.steady[sr.idx] && sr.r.Live() && len(sr.r.Output)-sr.before == 1 && sr.st.emitted > 0 {
			sr.st.emitted++
			covered++
			pb.steady[sr.idx] = false
			continue
		}
		keep = append(keep, sr)
	}
	clear(srs[len(keep):])
	var except []string
	for i, s := range pb.steady {
		if s {
			except = append(except, pb.b.Out.Order[i])
		}
	}
	slices.Sort(except)
	res.Steady = &engine.SteadyResult{Except: except}
	return keep, covered
}
