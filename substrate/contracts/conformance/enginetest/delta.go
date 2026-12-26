package enginetest

import (
	"fmt"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// Differ states a full-batch engine's batches and results as deltas: the reference reading of
// the delta contract from the other side (engine.SteadyTracker reads deltas back). It calls a
// batch's request steady when the contract allows it to be: one token, a decode past its prompt,
// no drafts, no lookup, no cached tokens, and run by the previous non-empty batch. Engines that
// implement the capability natively are checked against it, and a full engine wrapped in it
// (DeltaFIFO) exercises a simulator's delta path.
type Differ struct {
	prevAll    map[string]bool             // every request the previous non-empty batch ran
	prevSteady map[string]engine.Scheduled // its steady decoders
	steady     map[engine.BatchID][]string // each batch in flight's steady decoders, ascending
	// Lanes, above one, states the batches in lanes (engine.SteadyDelta.Lane): the nth non-empty
	// batch is in lane n mod Lanes, and its steady decoders are those the previous non-empty batch
	// of its lane ran.
	Lanes int
	n     int
	slots []laneState
	// Width, above one, states verifies of Width-1 drafts as steady drafters
	// (engine.SteadyDelta.Width): a drafter is steady again when its Computed advanced by what
	// its previous result committed (committed, read from Result), and a result covers it when it
	// emitted one token plus the drafts the outcome's rule accepted (Accepted).
	Width     int
	committed map[string]int
	// Accepted is each covered drafter's accepted drafts for the result being read, set by the
	// caller (DeltaFIFO) before Result.
	Accepted map[string]int
	// List and Except, when set, are a test's choice of what the contract lets an engine state
	// either way: List keeps an entry that could be steady listed in batch b (it leaves the steady
	// set), and Except lists a steady decoder's result that could be covered.
	List, Except func(id string, b engine.BatchID) bool
}

// laneState is a lane's previous non-empty batch, as prevAll and prevSteady.
type laneState struct {
	all    map[string]bool
	steady map[string]engine.Scheduled
}

func steadyEntry(s engine.Scheduled, w int) bool {
	return s.Tokens == w && s.Drafts == w-1 && s.CachedTokens == 0 && !s.PrefixLookup &&
		s.PromptLen > 0 && s.Computed >= s.PromptLen
}

// width is the tokens a steady entry runs.
func (d *Differ) width() int { return max(d.Width, 1) }

// next is the Computed of p's entry that continues it.
func (d *Differ) next(p engine.Scheduled) (int, bool) {
	if d.width() == 1 {
		return p.Computed + 1, true
	}
	c, ok := d.committed[p.ID]
	return p.Computed + c, ok && c > 0
}

// continues reports whether entry c continues steady entry p.
func (d *Differ) continues(p, c engine.Scheduled) bool {
	n, ok := d.next(p)
	return ok && c.Computed == n && c.PromptLen == p.PromptLen
}

// Batch returns full batch b stated as a delta.
func (d *Differ) Batch(b engine.Batch) engine.Batch {
	if b.Empty() {
		b.Steady = &engine.SteadyDelta{}
		return b
	}
	lane := 0
	if d.Lanes > 1 {
		if d.slots == nil {
			d.slots = make([]laneState, d.Lanes)
		}
		lane = d.n % d.Lanes
		d.n++
		d.prevAll, d.prevSteady = d.slots[lane].all, d.slots[lane].steady
	}
	cur := map[string]engine.Scheduled{}
	all := map[string]bool{}
	var rest []engine.Scheduled
	for _, s := range b.Reqs {
		all[s.ID] = true
		if steadyEntry(s, d.width()) && d.prevAll[s.ID] && (d.List == nil || !d.List(s.ID, b.ID)) {
			cur[s.ID] = s
			continue
		}
		rest = append(rest, s)
	}
	delta := &engine.SteadyDelta{Count: len(cur), Lane: lane}
	if d.Width > 1 {
		delta.Width = d.Width
	}
	for id, p := range d.prevSteady {
		if c, ok := cur[id]; !ok || !d.continues(p, c) {
			delta.Left = append(delta.Left, id)
		}
	}
	slices.Sort(delta.Left)
	ids := make([]string, 0, len(cur))
	for id := range cur {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		c := cur[id]
		if p, ok := d.prevSteady[id]; !ok || !d.continues(p, c) {
			delta.Joined = append(delta.Joined, c)
		}
	}
	d.prevAll, d.prevSteady = all, cur
	if d.slots != nil {
		d.slots[lane] = laneState{all, cur}
	}
	if d.steady == nil {
		d.steady = map[engine.BatchID][]string{}
	}
	d.steady[b.ID] = ids
	b.Reqs, b.Steady = rest, delta
	return b
}

// Result returns full result r of batch id stated as a delta: every steady decoder of the batch
// that emitted exactly one token, not its first, and did not finish, is covered and removed from
// Emitted and EmittedOrder; the rest are Except.
func (d *Differ) Result(id engine.BatchID, r engine.Result) engine.Result {
	steady := d.steady[id]
	delete(d.steady, id)
	firsts := map[string]bool{}
	for _, f := range r.FirstTokens {
		firsts[f] = true
	}
	for _, f := range r.Finished {
		firsts[f.ID] = true
	}
	emitted := make(map[string]int, len(r.Emitted))
	for k, v := range r.Emitted {
		emitted[k] = v
	}
	if d.Width > 1 {
		if d.committed == nil {
			d.committed = map[string]int{}
		}
		for k, v := range r.Emitted {
			d.committed[k] = v
		}
		for _, f := range r.Finished {
			delete(d.committed, f.ID)
		}
	}
	out := &engine.SteadyResult{}
	for _, s := range steady {
		if n, ok := emitted[s]; ok && n == 1+d.Accepted[s] && !firsts[s] && (d.Except == nil || !d.Except(s, id)) {
			delete(emitted, s)
			continue
		}
		out.Except = append(out.Except, s)
	}
	r.Emitted = emitted
	if r.EmittedOrder != nil {
		order := make([]string, 0, len(emitted))
		for _, k := range r.EmittedOrder {
			if _, ok := emitted[k]; ok {
				order = append(order, k)
			}
		}
		r.EmittedOrder = order
	}
	r.Steady = out
	return r
}

// DeltaFIFO is the FIFO engine with the delta capability, through a Differ: its full methods
// are FIFO's, and ScheduleDelta and CompleteDelta state the same batches as deltas.
type DeltaFIFO struct {
	*FIFO
	differ Differ
	// specOn is SetSpeculativeDeltas; carry is each request's acceptance carry
	// (engine.SteadyOutcome), stepped at each verify, listed or steady, in verify order; listed
	// are each batch in flight's listed drafters.
	specOn bool
	carry  map[string]float64
	listed map[engine.BatchID][]engine.Scheduled
}

// SetChoices sets the Differ's List and Except (Differ).
func (f *DeltaFIFO) SetChoices(list, except func(id string, b engine.BatchID) bool) {
	f.differ.List, f.differ.Except = list, except
}

// SetSpeculativeDeltas implements engine.SpeculativeDeltas: verifies are stated as steady drafters
// of width 1 + Drafts.
func (f *DeltaFIFO) SetSpeculativeDeltas(on bool) error {
	f.specOn = on
	f.differ.Width = 0
	if on && f.cfg.Drafts > 0 {
		f.differ.Width = 1 + f.cfg.Drafts
	}
	return nil
}

// NewDeltaFIFO is NewFIFO with the delta capability.
func NewDeltaFIFO(cfg FIFOConfig) (*DeltaFIFO, error) {
	f, err := NewFIFO(cfg)
	if err != nil {
		return nil, err
	}
	df := &DeltaFIFO{FIFO: f}
	df.differ.Lanes = cfg.Stages
	return df, nil
}

// DeltaReady implements engine.DeltaGate: a FIFO offers deltas whatever its stages (its batches
// are stated in lanes, one per stage). It is DeltaRefusal's "".
func (f *DeltaFIFO) DeltaReady() bool { return true }

// DeltaRefusal implements engine.DeltaRefuser.
func (f *DeltaFIFO) DeltaRefusal() string { return "" }

// ScheduleDelta implements engine.DeltaScheduler.
func (f *DeltaFIFO) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	b, err := f.Schedule(now)
	if err != nil {
		return b, err
	}
	db := f.differ.Batch(b)
	if f.differ.Width > 1 {
		if f.listed == nil {
			f.listed = map[engine.BatchID][]engine.Scheduled{}
		}
		f.listed[db.ID] = db.Reqs
	}
	return db, nil
}

// own is request id's own acceptance rate, 0 for one the FIFO no longer holds.
func (f *DeltaFIFO) own(id string) float64 {
	if q := f.byID[id]; q != nil {
		return q.r.Acceptance
	}
	return 0
}

// CompleteDelta implements engine.DeltaCompleter.
func (f *DeltaFIFO) CompleteDelta(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	if f.differ.Width > 1 {
		// The full outcome: each verify steps its request's carry by the rule, in verify order;
		// a listed drafter's count is the outcome's, which must be the rule's.
		rule := engine.SteadyOutcome{}
		if o.Steady != nil {
			rule = *o.Steady
		}
		if f.carry == nil {
			f.carry = map[string]float64{}
		}
		full := map[string]int{}
		for _, s := range f.listed[id] {
			if s.Drafts > 0 {
				var n int
				f.carry[s.ID], n = rule.For(f.own(s.ID)).AcceptStep(f.carry[s.ID], s.Drafts)
				if q := f.byID[s.ID]; q != nil && !q.done && n != o.Accepted[s.ID] {
					// A request the host dropped is read with none.
					return engine.Result{}, fmt.Errorf("deltafifo: %s accepted %d, its carry %d", s.ID, o.Accepted[s.ID], n)
				}
				full[s.ID] = n
			}
		}
		delete(f.listed, id)
		f.differ.Accepted = map[string]int{}
		for _, sid := range f.differ.steady[id] {
			var n int
			f.carry[sid], n = rule.For(f.own(sid)).AcceptStep(f.carry[sid], f.differ.Width-1)
			full[sid], f.differ.Accepted[sid] = n, n
		}
		o = engine.Outcome{Accepted: full}
	}
	r, err := f.Complete(id, o, end)
	if err != nil {
		return r, err
	}
	return f.differ.Result(id, r), nil
}

var (
	_ engine.DeltaScheduler    = (*DeltaFIFO)(nil)
	_ engine.SpeculativeDeltas = (*DeltaFIFO)(nil)
	_ engine.DeltaCompleter    = (*DeltaFIFO)(nil)
)

// OwnRate is a request's own acceptance rate in a test whose requests accept at different rates: a
// function of its ID, zero (the rule's rate) for some.
func OwnRate(id string) float64 {
	n := 0
	for _, c := range id {
		n = 31*n + int(c)
	}
	return []float64{0, 0.15, 0.55, 0.9}[(n%4+4)%4]
}

// FullReader reads a delta engine's batches and results back in their full forms
// (engine.SteadyTracker), keeping each batch's steady decoders until its result. A wrapper that
// calls it from Schedule and Complete drives a delta engine through the full methods' names, so
// every law Drive checks of a full engine is checked of the deltas (FullOfDeltaFIFO).
type FullReader struct {
	tracker engine.SteadyTracker
	steady  map[engine.BatchID][]string
	// Rule is, for an engine of steady drafters (engine.SteadyDelta.Width above one), the
	// acceptance rule Complete states to it (engine.Outcome.Steady), as a driver does: the full
	// outcome's counts for the batch's steady decoders are dropped, and the rule stands for them.
	Rule *engine.SteadyOutcome
	// Rate is a request's own acceptance rate (engine.SteadyTracker.Rate), nil when none has one.
	Rate func(id string) float64
}

// Schedule is s's ScheduleDelta in its full form.
func (f *FullReader) Schedule(s engine.DeltaScheduler, now engine.Time) (engine.Batch, error) {
	b, err := s.ScheduleDelta(now)
	if err != nil {
		return b, err
	}
	f.tracker.Rate = f.Rate
	full, steady, err := f.tracker.Batch(b)
	if err != nil {
		return engine.Batch{}, err
	}
	if f.steady == nil {
		f.steady = map[engine.BatchID][]string{}
	}
	f.steady[full.ID] = steady
	return full, nil
}

// Complete is c's CompleteDelta in its full form.
func (f *FullReader) Complete(c engine.DeltaCompleter, id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	if f.Rule != nil {
		// The steady decoders' counts are the rule's, not listed.
		steady := f.steady[id]
		listed := map[string]int{}
		for k, n := range o.Accepted {
			if _, ok := slices.BinarySearch(steady, k); !ok {
				listed[k] = n
			}
		}
		o.Accepted, o.Steady = listed, f.Rule
	}
	r, err := c.CompleteDelta(id, o, end)
	if err != nil {
		return r, err
	}
	steady := f.steady[id]
	delete(f.steady, id)
	return f.tracker.ResultWith(id, steady, o, r)
}

// FullOfDeltaFIFO is a DeltaFIFO driven through the full methods' names by way of its deltas.
type FullOfDeltaFIFO struct {
	*DeltaFIFO
	read FullReader
}

// Schedule implements engine.Engine through ScheduleDelta.
func (f *FullOfDeltaFIFO) Schedule(now engine.Time) (engine.Batch, error) {
	return f.read.Schedule(f.DeltaFIFO, now)
}

// Complete implements engine.Engine through CompleteDelta.
func (f *FullOfDeltaFIFO) Complete(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	return f.read.Complete(f.DeltaFIFO, id, o, end)
}
