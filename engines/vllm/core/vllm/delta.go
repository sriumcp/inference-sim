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
	// prev is the previous non-empty batch's steady decoders; prevID that batch's ID. Under
	// pipeline stages the batches rotate through pp lanes (engine.SteadyDelta.Lane): prev and
	// prevID are those of the lane the batch being built is in (lane), and slots keep the other
	// lanes', swapped in by enter.
	prev   []*reqState
	prevID engine.BatchID
	lane   int
	slots  []laneSlot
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
	// specOn is SetSpeculativeDeltas. Under it a speculating engine's verifies of all K drafts are
	// steady drafters of width = 1 + K (engine.SteadyDelta.Width), priced by width totals with
	// their drafter's pass of draftWidth rows (kernel.DraftTotaler); width is one otherwise.
	specOn            bool
	width, draftWidth int
}

// laneSlot is a lane's previous batch and its steady decoders, while another lane's batch is built.
type laneSlot struct {
	prev   []*reqState
	prevID engine.BatchID
}

// enter makes lane the one the next batch is built in.
func (d *deltaState) enter(lane int) {
	if lane == d.lane || len(d.slots) == 0 {
		return
	}
	d.slots[d.lane] = laneSlot{d.prev, d.prevID}
	d.prev, d.prevID = d.slots[lane].prev, d.slots[lane].prevID
	d.lane = lane
}

// DraftTotalsPricer is a TotalsPricer whose cost model prices verifies by width totals with their
// drafter's pass (kernel.DraftTotaler): the bounds those totals align with, and the drafter's rows
// a request.
type DraftTotalsPricer interface {
	TotalsPricer
	DraftDecodeBounds() ([]kernel.DecodeBound, bool)
	DraftWidth() int
}

// SetSpeculativeDeltas implements engine.SpeculativeDeltas: a host that reads a covered drafter's
// tokens from the outcome's rule (engine.Outcome.Steady) lets a speculating engine state its
// verifies as steady drafters. It is off by default, and set before the first batch.
func (e *Engine) SetSpeculativeDeltas(on bool) error {
	if e.delta.on || len(e.pending) > 0 || e.nextID > 0 {
		return errors.New("vllm: SetSpeculativeDeltas after the first batch")
	}
	e.delta.specOn = on
	return nil
}

// draftPricer is the pricer's drafter totals when the engine states steady drafters: it
// speculates, the host opted in, and the cost model prices verifies by width totals.
func (e *Engine) draftPricer() (DraftTotalsPricer, []kernel.DecodeBound, bool) {
	if e.specTokens == 0 || !e.delta.specOn {
		return nil, nil, false
	}
	dp, ok := e.pricer.(DraftTotalsPricer)
	if !ok || dp.DraftWidth() < 1 {
		return nil, nil, false
	}
	if _, ok := dp.DecodeBounds(); ok {
		return nil, nil, false // a pricer that prices no drafter beside its totals
	}
	bounds, ok := dp.DraftDecodeBounds()
	return dp, bounds, ok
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

// StageTotalsPricer is a Pricer that splits a batch's price by pipeline stage (StagePricer) with
// its steady decoders stated by totals, as StageTimes splits it with them listed.
type StageTotalsPricer interface {
	StageTimesTotals(b engine.Batch, d *kernel.DecodeTotals) []engine.Duration
}

// DeltaReady implements engine.DeltaGate: the engine offers deltas when its cost model prices
// steady decoders from totals, and under pipeline stages splits them by stage too (their batches
// are stated in lanes). It is DeltaRefusal's "".
func (e *Engine) DeltaReady() bool { return e.DeltaRefusal() == "" }

// The engine's delta refusals (engine.DeltaRefuser), each a fixed sentence.
const (
	RefusePipelineSpec   = "vllm: pipeline stages (pp > 1) with speculative decoding: the verifies' lanes are not stated by deltas"
	RefuseNoStageTotals  = "vllm: pipeline stages (pp > 1) and the cost model splits no step by stage from totals (StageTotalsPricer)"
	RefuseSpecNotOptedIn = "vllm: speculative decoding and the host does not read steady drafters (SetSpeculativeDeltas)"
	RefuseNoDraftTotals  = "vllm: speculative decoding and the cost model prices no drafter from width totals (DraftTotalsPricer)"
	RefuseDraftAsPlain   = "vllm: speculative decoding and the cost model prices verifies as plain decoders, not drafter width totals"
	RefuseNoDraftBounds  = "vllm: speculative decoding and the cost model's drafter cannot price from totals (DraftDecodeBounds)"
	RefuseNoTotals       = "vllm: the cost model prices no steady decoders from totals (TotalsPricer)"
	RefuseNoBounds       = "vllm: the cost model's operators cannot price decoders from totals (DecodeBounds)"
)

var (
	_ engine.DeltaGate    = (*Engine)(nil)
	_ engine.DeltaRefuser = (*Engine)(nil)
)

// DeltaRefusal implements engine.DeltaRefuser: why the engine offers no deltas, "" when it does.
func (e *Engine) DeltaRefusal() string {
	if e.pp > 1 {
		if e.specTokens > 0 {
			return RefusePipelineSpec
		}
		if _, ok := e.pricer.(StageTotalsPricer); !ok {
			return RefuseNoStageTotals
		}
	}
	if e.specTokens > 0 {
		if !e.delta.specOn {
			return RefuseSpecNotOptedIn
		}
		dp, ok := e.pricer.(DraftTotalsPricer)
		if !ok || dp.DraftWidth() < 1 {
			return RefuseNoDraftTotals
		}
		if _, ok := dp.DecodeBounds(); ok {
			return RefuseDraftAsPlain
		}
		if _, ok := dp.DraftDecodeBounds(); !ok {
			return RefuseNoDraftBounds
		}
		return ""
	}
	tp, ok := e.pricer.(TotalsPricer)
	if !ok {
		return RefuseNoTotals
	}
	if _, ok := tp.DecodeBounds(); !ok {
		return RefuseNoBounds
	}
	return ""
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
		e.startDeltas()
	}
	return e.schedulePublic(now)
}

// startDeltas turns the delta form on for the engine's life: ScheduleDelta's first call, and a
// data-parallel group's for each of its ranks (DPGroup.ScheduleDelta).
func (e *Engine) startDeltas() {
	e.delta.on = true
	e.delta.width = 1
	if e.pp > 1 {
		e.delta.slots = make([]laneSlot, e.pp)
	}
	if dp, bounds, ok := e.draftPricer(); ok {
		e.delta.bounds, e.delta.priced = bounds, true
		e.delta.width, e.delta.draftWidth = 1+e.specTokens, dp.DraftWidth()
	} else if e.specTokens > 0 && e.delta.specOn {
		// A host that reads steady drafters with a cost model that prices none by totals (a
		// test's): the engine states them, unpriced.
		e.delta.width = 1 + e.specTokens
	} else if tp, ok := e.pricer.(TotalsPricer); ok {
		e.delta.bounds, e.delta.priced = tp.DecodeBounds()
	}
	if e.specTokens == 0 || e.delta.width > 1 {
		// The event-driven decode path where the scheduler runs it (under speculation, its
		// verifies: sched.quietVerify): SetFast refuses a KV connector, which keeps the
		// per-step path. The delta form is stated either way.
		_ = e.s.SetFast(true)
	}
}

// CompleteDelta implements engine.DeltaCompleter.
func (e *Engine) CompleteDelta(id engine.BatchID, outcome engine.Outcome, end engine.Time) (engine.Result, error) {
	if !e.delta.on {
		return engine.Result{}, errors.New("vllm: CompleteDelta of an engine not driven by deltas")
	}
	return e.completePublic(id, outcome, end)
}

// coveredTokens is what a covered steady decoder of pb emits: one token, plus, for a steady
// drafter, the drafts its carry accepted.
func (e *Engine) coveredTokens(pb pendingBatch, st *reqState) int {
	if e.delta.width > 1 && st.accOf == pb.b.ID+1 {
		return 1 + st.acc
	}
	return 1
}

var (
	_ engine.SpeculativeDeltas = (*Engine)(nil)
	_ engine.DeltaScheduler    = (*Engine)(nil)
	_ engine.DeltaCompleter    = (*Engine)(nil)
)

// steadyEntry reports whether batch entry sc of request st can be a steady decoder (the
// contract's definition): one token past the prompt, no drafts, no lookup, and run by the
// previous non-empty batch.
// Under steady drafters (width above one) the entry is a verify of all K drafts, each a real one
// (real: none is a -1 padding slot, which the rejection sampler always rejects).
func (d *deltaState) steadyEntry(sc engine.Scheduled, st *reqState, real bool) bool {
	w := max(d.width, 1)
	return st != nil && d.prevID != 0 && st.inBatch == d.prevID && sc.Tokens == w && sc.Drafts == w-1 &&
		(w == 1 || real) && sc.CachedTokens == 0 && !sc.PrefixLookup && sc.PromptLen > 0 && sc.Computed >= sc.PromptLen &&
		(len(d.slots) == 0 || sc.Computed >= st.prefillLen)
}

// verifies steps the acceptance carry of every verify of completed batch pb, in the batch's
// order, by the outcome's rule (each request's verifies complete in order, so its carry steps in
// verify order, as the host's does), records a steady drafter's count for apply, and adds each
// verify's commit (one token plus those accepted: a listed one's from the outcome) to since,
// which the reader adds to a member's Computed (engine.SteadyTracker); a join starts it anew.
func (d *deltaState) verifies(pb pendingBatch, o engine.Outcome, reqs map[string]*reqState) {
	rule := engine.SteadyOutcome{}
	if o.Steady != nil {
		rule = *o.Steady
	}
	for i, id := range pb.b.Out.Order {
		st := reqs[id]
		k := len(pb.b.Out.SpecDecode[id])
		if st == nil || k == 0 {
			continue
		}
		var acc int
		if pb.steady[i] {
			st.carry, acc = rule.AcceptStep(st.carry, k)
			st.acc, st.accOf = acc, pb.b.ID+1
		} else {
			st.carry, _ = rule.AcceptStep(st.carry, k)
			acc = o.Accepted[id]
		}
		st.since += 1 + acc // read at its next steady entry, which a join resets
	}
}

// begin starts a batch of n entries.
func (d *deltaState) begin(n, lane int) {
	d.enter(lane)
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
func (d *deltaState) add(i int, sc engine.Scheduled, st *reqState, real bool, joined *[]engine.Scheduled) bool {
	steady := d.steadyEntry(sc, st, real)
	if st != nil {
		st.inBatch = d.next
	}
	if !steady {
		return false
	}
	advance := 1
	if d.width > 1 {
		advance = st.since // what the results read since its last entry committed
	}
	if st.steadyIn != d.prevID || st.steadyComputed+advance != sc.Computed {
		*joined = append(*joined, sc)
		st.joinedIn = d.next
	}
	st.steadyIn, st.steadyComputed, st.since = d.next, sc.Computed, 0
	d.steady[i] = true
	if d.totals != nil {
		if d.width > 1 {
			// The verify's rows, and its drafter's pass over the context they commit at most.
			d.totals.AddRows(sc.Computed, d.width, d.bounds)
			if d.totals.Draft == nil {
				d.totals.Draft = new(kernel.DecodeTotals)
			}
			d.totals.Draft.AddRows(sc.Computed+d.width, d.draftWidth, d.bounds)
		} else {
			d.totals.Add(sc.Computed+1, d.bounds) // the decode's context, its new token included
		}
	}
	d.cur = append(d.cur, st)
	return true
}

// finish states the batch's Steady from the decoders add collected, and makes the batch the
// previous one when it runs anything.
func (d *deltaState) finish(b *engine.Batch, joined []engine.Scheduled) {
	delta := &engine.SteadyDelta{Count: len(d.cur), Joined: joined, Lane: d.lane}
	if d.width > 1 {
		delta.Width = d.width
	}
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
// request is. It returns the sampled requests left to list and how many tokens the decoders it
// covered emitted.
func (e *Engine) coverSteady(pb pendingBatch, srs []sampledReq, res *engine.Result) ([]sampledReq, int) {
	covered := 0
	keep := srs[:0]
	for _, sr := range srs {
		if k := e.coveredTokens(pb, sr.st); pb.steady[sr.idx] && sr.r.Live() && len(sr.r.Output)-sr.before == k && sr.st.emitted > 0 {
			sr.st.emitted += k
			covered += k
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

// take is the steady marks and totals of the batch batchOf just built, which a data-parallel
// group keeps with its iteration (DPGroup) as an engine keeps them with its pending batch.
func (d *deltaState) take() ([]bool, *kernel.DecodeTotals) {
	s, t := d.steady, d.totals
	d.steady, d.totals = nil, nil
	return s, t
}

// sitOut is a data-parallel group iteration this engine, a rank, did not run (it scheduled
// nothing, or nothing that ran tokens): its steady decoders were not run by the group's last
// batch, so they leave the group's steady set there. It returns them and forgets that its last
// batch ran them: its next batch lists them, and they join from the batch after (as SGLang's
// attention-DP ranks do, engines/sglang/core/sglang/delta.go, sitOut).
func (e *Engine) sitOut() []string {
	d := &e.delta
	ids := make([]string, 0, len(d.prev))
	for _, st := range d.prev {
		ids = append(ids, st.req.ID)
	}
	clear(d.prev)
	d.prev = d.prev[:0]
	d.prevID = 0
	return ids
}
