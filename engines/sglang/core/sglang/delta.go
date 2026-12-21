// Original to blis-sglang.

package sglang

import (
	"errors"
	"fmt"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"

	"github.com/inference-sim/inference-sim/engines/sglang/core/sched"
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

	// The event-driven passes (sched.Launched.Fast). prevAll is whether every request of the
	// previous pass was steady; fastK counts the fast passes since the last split, whose steady
	// decoders' marks are written at the next split (settle). set is the steady decoders' totals,
	// kept per pass; gone holds the forgotten requests still in prev, by ID.
	prevAll bool
	fastK   int
	set     steadySet
	gone    map[string]*scripted

	// specOn is set when the host lets a speculating engine state its verifies as steady
	// drafters (SetSpeculativeDeltas); draftWidth is the cost model's drafter pass width.
	specOn     bool
	draftWidth int
	// ordinal is the last split's steady drafters' verify counts, by entry, for its flight.
	ordinal []int
	// specFast is set when the fast passes since the last split ran steady drafters.
	specFast bool
}

// DraftTotalsPricer is a TotalsPricer whose cost model prices a drafter from totals: the width of
// the drafter's pass over each request (kernel.DraftTotaler).
type DraftTotalsPricer interface {
	TotalsPricer
	DraftWidth() int
}

// SetSpeculativeDeltas lets a speculating engine offer deltas: a verify pass's steady decoders are
// steady drafters (engine.SteadyDelta.Width, 1 + the drafts), whose acceptance the result reads
// from the outcome's rule (engine.Outcome.Steady). A driver that reads every steady decoder as one
// token (RFC delta-engine-contract, section 5, A4) must leave it off; it is off by default, and
// set before the first pass.
func (e *Engine) SetSpeculativeDeltas(on bool) error {
	if e.delta.on || len(e.inFlight) > 0 || e.nextBatch > 0 {
		return errors.New("sglang: SetSpeculativeDeltas after the first pass")
	}
	e.delta.specOn = on
	return nil
}

// width is the tokens a steady decoder runs: a verify's 1 + drafts under speculation, else one.
func (e *Engine) width() int { return max(e.cfg.SpecNumDraftTokens, 1) }

// DeltaReady implements engine.DeltaGate. The engine offers deltas when its cost model prices
// steady decoders from totals, and it is a colocated engine whose decode passes run one token per
// request: a P/D node's passes are read by its peer request by request, a pipeline-parallel
// engine's by stage, and a verify pass carries drafts, which the contract's steady decoder has
// none of (engine.SteadyDelta). It is DeltaRefusal's "".
func (e *Engine) DeltaReady() bool { return e.DeltaRefusal() == "" }

// The engine's delta refusals (engine.DeltaRefuser), each a fixed sentence.
const (
	RefusePD             = "sglang: P/D node: its peer reads its passes request by request"
	RefusePipeline       = "sglang: pipeline stages (pp > 1): micro-batch lanes are not stated by deltas (the engine builds no pp > 1 pool until the scheduler oracle records event_loop_pp, sglangengine.ppAwaitsOracle)"
	RefuseNoTotals       = "sglang: the cost model prices no steady decoders from totals (TotalsPricer)"
	RefuseSpecNotOptedIn = "sglang: speculative decoding and the host does not read steady drafters (SetSpeculativeDeltas)"
	RefuseNoDraftTotals  = "sglang: speculative decoding and the cost model prices no drafter pass from totals (DraftTotalsPricer)"
	RefuseNoBounds       = "sglang: the cost model's operators cannot price decoders from totals (DecodeBounds)"
)

// DeltaRefusal implements engine.DeltaRefuser: why the engine offers no deltas, "" when it does.
func (e *Engine) DeltaRefusal() string {
	if e.pd != nil {
		return RefusePD
	}
	if e.cfg.PPSize > 1 {
		return RefusePipeline
	}
	tp, ok := e.pricer.(TotalsPricer)
	if !ok {
		return RefuseNoTotals
	}
	if e.cfg.SpecNumDraftTokens > 0 {
		// A verify's steady drafters, when the host reads them (SetSpeculativeDeltas) and the cost
		// model prices the drafter's passes from totals.
		if !e.delta.specOn {
			return RefuseSpecNotOptedIn
		}
		if dp, ok := tp.(DraftTotalsPricer); !ok || dp.DraftWidth() < 1 {
			return RefuseNoDraftTotals
		}
	}
	if _, ok := tp.DecodeBounds(); !ok {
		return RefuseNoBounds
	}
	return ""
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
		if dp, ok := e.pricer.(DraftTotalsPricer); ok && e.cfg.SpecNumDraftTokens > 0 {
			e.delta.draftWidth = dp.DraftWidth()
		}
		e.delta.gone = map[string]*scripted{}
		// The event-driven decode path where the scheduler runs it: SetFast refuses what it does
		// not cover, which keeps the per-step path. The delta form is stated either way.
		_ = e.sc.SetFast(true)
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
	_ engine.DeltaRefuser   = (*Engine)(nil)
)

// steadyEntry reports whether pass entry sc of request st can be a steady decoder of width w: a
// one-token decode, or a verify of w tokens, w-1 of them drafts.
func (d *deltaState) steadyEntry(sc engine.Scheduled, st *scripted, w int) bool {
	return st != nil && d.prevID != 0 && st.inBatch == d.prevID && sc.Tokens == w && sc.Drafts == w-1 &&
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
	d.settle()
	d.set.reset(d.bounds)
	d.cur = d.cur[:0]
	var joined []engine.Scheduled
	keep := b.Reqs[:0]
	w := e.width()
	for i, sc := range b.Reqs {
		st := sts[i]
		if st != nil && sc.Drafts > 0 {
			st.verifies++
		}
		if !d.steadyEntry(sc, st, w) {
			if st != nil {
				st.inBatch = b.ID
			}
			keep = append(keep, sc)
			continue
		}
		st.inBatch = b.ID
		// A one-token decoder advances one token a pass; a drafter by what its results committed
		// since its last entry (engine.SteadyDelta.Width).
		advance := 1
		if w > 1 {
			advance = st.committed
		}
		if st.steadyIn != d.prevID || (st.steadyComputed+advance != sc.Computed && st.steadyComputed != fastDrafter) {
			joined = append(joined, sc)
			st.joinedIn = b.ID
		}
		st.steadyIn, st.steadyComputed, st.committed = b.ID, sc.Computed, 0
		steady[i] = true
		if w > 1 {
			if d.ordinal == nil {
				d.ordinal = make([]int, n)
			}
			d.ordinal[i] = st.verifies
			totals.AddRows(sc.Computed, w, d.bounds)
			if totals.Draft == nil {
				totals.Draft = new(kernel.DecodeTotals)
			}
			totals.Draft.AddRows(sc.Computed+w, d.draftWidth, d.bounds)
		} else {
			totals.Add(sc.Computed+1, d.bounds)
			st.tix = d.set.add(sc.Computed + 1)
		}
		d.cur = append(d.cur, st)
	}
	clear(b.Reqs[len(keep):])
	b.Reqs = keep
	delta := &engine.SteadyDelta{Count: len(d.cur), Joined: joined}
	if w > 1 {
		delta.Width = w
	}
	for _, st := range d.prev {
		// A decoder that stayed was marked for this pass with Computed one past; one that re-joined
		// left first.
		if st.steadyIn != b.ID || st.joinedIn == b.ID {
			delta.Left = append(delta.Left, st.id)
			st.inPrev = false
			if d.gone[st.id] == st {
				delete(d.gone, st.id)
			}
		}
	}
	for _, st := range d.cur {
		st.inPrev = true
	}
	slices.Sort(delta.Left)
	b.Steady = delta
	d.prev, d.cur = d.cur, d.prev
	d.prevID = b.ID
	d.prevAll = len(b.Reqs) == 0 && delta.Count > 0
	return steady, totals
}

// fastDrafter marks a steady drafter whose last passes were fast: its sequence is the reader's.
const fastDrafter = -1

// settle writes the marks the fast passes since the last split left unwritten: each steady decoder
// of the last pass that did not leave ran in every one of them, one token further each.
func (d *deltaState) settle() {
	if d.fastK == 0 {
		return
	}
	keep := d.prev[:0]
	for _, st := range d.prev {
		if st.leftFast {
			continue
		}
		st.inBatch, st.steadyIn = d.prevID, d.prevID
		st.steadyComputed += d.fastK
		if d.specFast {
			// A drafter ran a verify in each fast pass, and what their results committed is the
			// scheduler's: the reader applied the same results, so a drafter steady in every pass
			// since is where the reader holds it (fastDrafter).
			st.verifies += d.fastK
			st.steadyComputed = fastDrafter
		}
		keep = append(keep, st)
	}
	clear(d.prev[len(keep):])
	d.prev = keep
	d.fastK = 0
	d.specFast = false
}

// forgetSteady drops a request the engine is done with. One still in the steady set waits in gone for
// the pass that states it left.
func (e *Engine) forgetSteady(id string) {
	if st := e.scripts[id]; st != nil && e.delta.on && st.inPrev {
		e.delta.gone[id] = st
	}
	delete(e.scripts, id)
}

// fastSplit states a fast pass (sched.Launched.Fast) as a delta. When every request of the
// previous pass was steady, the fast pass's requests are that pass's less the rows it dropped, each
// one token further: the delta is a count and the leavers, and the totals advance in O(1). Otherwise
// the pass is listed (sched.Scheduler.ForwardOf) and split as any pass is; every request of a fast
// pass is a steady decoder of it.
func (e *Engine) fastSplit(b *engine.Batch, l *sched.Launched) ([]bool, *kernel.DecodeTotals) {
	d := &e.delta
	if !d.prevAll {
		l.Forward = e.sc.ForwardOf(l)
		var sts []*scripted
		b.Reqs, sts = e.scheduled(l.Forward)
		steady, totals := e.split(b, sts)
		// A request the previous pass did not run (it was a prefill) is listed: the result lists it.
		if len(b.Reqs) > 0 {
			e.fastListed = map[string]bool{}
			for _, sc := range b.Reqs {
				e.fastListed[sc.ID] = true
			}
		}
		return steady, totals
	}
	delta := &engine.SteadyDelta{Count: l.Forward.BatchSize}
	w := e.width()
	if len(l.Fast.Left) > 0 {
		delta.Left = slices.Clone(l.Fast.Left)
		slices.Sort(delta.Left)
		for _, id := range l.Fast.Left {
			// A dropped row finished, or finishes with the result in flight (it is still live).
			st := e.scripts[id]
			if st == nil {
				st = d.gone[id]
				delete(d.gone, id)
			}
			if st == nil || !st.inPrev {
				panic(fmt.Sprintf("sglang: fast pass %d drops %s, which was no steady decoder of the pass before", b.ID, id))
			}
			st.leftFast, st.inPrev = true, false
			if w > 1 {
				st.verifies += d.fastK
			} else {
				d.set.remove(st.tix)
			}
		}
	}
	var totals *kernel.DecodeTotals
	if k := len(d.freeTotals); k > 0 {
		totals = d.freeTotals[k-1]
		d.freeTotals = d.freeTotals[:k-1]
	} else {
		totals = new(kernel.DecodeTotals)
	}
	if w > 1 {
		// A drafter's sequence advances by what its results commit, which the scheduler holds.
		delta.Width = w
		d.specFast = true
		if totals.Draft == nil {
			totals.Draft = new(kernel.DecodeTotals)
		}
		draft := totals.Draft
		e.sc.FastSeqLens(func(c int) {
			totals.AddRows(c, w, d.bounds)
			draft.AddRows(c+w, d.draftWidth, d.bounds)
		})
	} else {
		d.set.advance()
		d.set.totals(totals)
	}
	if totals.Count != delta.Count {
		panic(fmt.Sprintf("sglang: fast pass %d runs %d requests, the steady set holds %d", b.ID, delta.Count, totals.Count))
	}
	b.Steady = delta
	d.prevID = b.ID
	d.fastK++
	return nil, totals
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

// steadyAccepted is the drafts each request of pass f's verify accepted, for the scheduler: the
// listed requests' from o.Accepted, and each steady drafter's by the outcome's rule
// (engine.SteadyOutcome), replayed from its verifies. A listed count for a steady drafter must
// agree with the rule. It records the drafters' counts on f for the result's statement, and the
// tokens their results commit.
func (e *Engine) steadyAccepted(f *flight, o engine.Outcome) (map[string]int, error) {
	if !e.delta.on || e.cfg.SpecNumDraftTokens <= 0 {
		return o.Accepted, nil
	}
	rule := engine.SteadyOutcome{}
	if o.Steady != nil {
		rule = *o.Steady
	}
	// The event-driven path replays its members' verifies by the same rule.
	e.sc.SetAcceptance(rule)
	if f.steady == nil {
		return o.Accepted, nil
	}
	drafts := e.width() - 1
	var out map[string]int
	f.accepted = f.accepted[:0]
	fw := f.l.Forward
	for i, s := range f.steady {
		if !s {
			f.accepted = append(f.accepted, 0)
			// A listed verify's result commits for a steady drafter it ran before its entry.
			if (fw.Mode != sched.Extend && fw.Mode != sched.Mixed) || i >= len(fw.ExtendSeqLens) {
				if st := e.scripts[fw.RIDs[i]]; st != nil {
					st.committed += 1 + min(max(o.Accepted[fw.RIDs[i]], 0), drafts)
				}
			}
			continue
		}
		id := f.l.Forward.RIDs[i]
		st := e.scripts[id]
		if st == nil {
			st = e.delta.gone[id]
		}
		if st == nil {
			// It finished while the pass ran (the overlap loop's previous result ended it): the
			// result skips its row, and nothing reads its acceptance.
			f.accepted = append(f.accepted, 0)
			continue
		}
		k := f.ordinal[i]
		for st.carried < k-1 {
			st.carry, _ = rule.AcceptStep(st.carry, drafts)
			st.carried++
		}
		if st.carried != k-1 {
			return nil, fmt.Errorf("sglang: steady drafter %s's verify %d completed after verify %d", id, k, st.carried)
		}
		var n int
		st.carry, n = rule.AcceptStep(st.carry, drafts)
		st.carried++
		if m, ok := o.Accepted[id]; ok && m != n {
			return nil, fmt.Errorf("sglang: steady drafter %s accepted %d by the rule %+v, %d by the outcome", id, n, rule, m)
		}
		st.committed += 1 + n
		f.accepted = append(f.accepted, n)
		if out == nil {
			out = make(map[string]int, len(o.Accepted)+len(f.steady))
			for k, v := range o.Accepted {
				out[k] = v
			}
		}
		if n > 0 {
			out[id] = n
		}
	}
	if out == nil {
		return o.Accepted, nil
	}
	return out, nil
}

// coverFast states the result of fast pass f from the scheduler's events: every request of the pass
// not in except emitted one token (a verify's, one plus the drafts it accepted), not its first, and
// did not finish. The steady decoders among except are the result's Except; a listed request not in
// except is stated in Emitted.
func (e *Engine) coverFast(f *flight, except []string, accepted map[string]int, res *engine.Result) {
	if f.listed == nil {
		except = slices.Clone(except)
		slices.Sort(except)
		res.Steady = &engine.SteadyResult{Except: except}
		return
	}
	events := make(map[string]bool, len(except))
	var steady []string
	for _, id := range except {
		events[id] = true
		if !f.listed[id] {
			steady = append(steady, id)
		}
	}
	drafts := e.width() - 1
	for id := range f.listed {
		if !events[id] {
			res.Emitted[id] = 1 + min(max(accepted[id], 0), drafts)
		}
	}
	slices.Sort(steady)
	res.Steady = &engine.SteadyResult{Except: steady}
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
		want := 1
		if i < len(f.accepted) {
			want += f.accepted[i]
		}
		if n, ok := res.Emitted[id]; ok && n == want && !finished[id] && !first[id] {
			delete(res.Emitted, id)
			continue
		}
		except = append(except, id)
	}
	slices.Sort(except)
	res.Steady = &engine.SteadyResult{Except: except}
}

// SteadyPasses implements engine.SteadyWindow: the scheduler's window of fast passes
// (sched.Scheduler.SteadyPasses), when the last pass was itself stated by its steady decoders
// alone, so the next fast pass states none joining; 0 otherwise.
func (e *Engine) SteadyPasses() int {
	if !e.delta.on || !e.delta.prevAll || len(e.pendingEv) > 0 {
		return 0
	}
	// A pass in flight that was not fast restates the members' events when it completes.
	for _, f := range e.inFlight {
		if f.l.Fast == nil {
			return 0
		}
	}
	return e.sc.SteadyPasses()
}

var _ engine.SteadyWindow = (*Engine)(nil)

// idle reports whether the engine holds no request and no pass in flight.
func (e *Engine) idle() bool { return len(e.inFlight) == 0 && e.sc.Idle() }

// sitOut is a group iteration this engine did not run, as a rank of an attention-DP group: its
// steady decoders were not run by the group's last iteration, so they leave the group's steady set
// now. It returns them, and forgets that its last pass ran them: its next pass lists them, and
// they join the steady set from the pass after.
func (e *Engine) sitOut() []string {
	d := &e.delta
	d.settle()
	ids := make([]string, 0, len(d.prev))
	for _, st := range d.prev {
		ids = append(ids, st.id)
		st.inPrev = false
		if d.gone[st.id] == st {
			delete(d.gone, st.id)
		}
	}
	clear(d.prev)
	d.prev = d.prev[:0]
	d.prevID, d.prevAll = 0, false
	return ids
}
