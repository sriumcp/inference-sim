package enginetest

import (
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
}

func steadyEntry(s engine.Scheduled) bool {
	return s.Tokens == 1 && s.Drafts == 0 && s.CachedTokens == 0 && !s.PrefixLookup &&
		s.PromptLen > 0 && s.Computed >= s.PromptLen
}

// Batch returns full batch b stated as a delta.
func (d *Differ) Batch(b engine.Batch) engine.Batch {
	if b.Empty() {
		b.Steady = &engine.SteadyDelta{}
		return b
	}
	cur := map[string]engine.Scheduled{}
	all := map[string]bool{}
	var rest []engine.Scheduled
	for _, s := range b.Reqs {
		all[s.ID] = true
		if steadyEntry(s) && d.prevAll[s.ID] {
			cur[s.ID] = s
			continue
		}
		rest = append(rest, s)
	}
	delta := &engine.SteadyDelta{Count: len(cur)}
	for id, p := range d.prevSteady {
		if c, ok := cur[id]; !ok || c.Computed != p.Computed+1 || c.PromptLen != p.PromptLen {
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
		if p, ok := d.prevSteady[id]; !ok || c.Computed != p.Computed+1 || c.PromptLen != p.PromptLen {
			delta.Joined = append(delta.Joined, c)
		}
	}
	d.prevAll, d.prevSteady = all, cur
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
	out := &engine.SteadyResult{}
	for _, s := range steady {
		if n, ok := emitted[s]; ok && n == 1 && !firsts[s] {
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
}

// NewDeltaFIFO is NewFIFO with the delta capability.
func NewDeltaFIFO(cfg FIFOConfig) (*DeltaFIFO, error) {
	f, err := NewFIFO(cfg)
	if err != nil {
		return nil, err
	}
	return &DeltaFIFO{FIFO: f}, nil
}

// DeltaReady implements engine.DeltaGate: a FIFO split into pipeline stages states its batches in
// full, since a simulator reads each stage's requests.
func (f *DeltaFIFO) DeltaReady() bool { return f.cfg.Stages <= 1 }

// ScheduleDelta implements engine.DeltaScheduler.
func (f *DeltaFIFO) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	b, err := f.Schedule(now)
	if err != nil {
		return b, err
	}
	return f.differ.Batch(b), nil
}

// CompleteDelta implements engine.DeltaCompleter.
func (f *DeltaFIFO) CompleteDelta(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	r, err := f.Complete(id, o, end)
	if err != nil {
		return r, err
	}
	return f.differ.Result(id, r), nil
}

var (
	_ engine.DeltaScheduler = (*DeltaFIFO)(nil)
	_ engine.DeltaCompleter = (*DeltaFIFO)(nil)
)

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
}

// Schedule is s's ScheduleDelta in its full form.
func (f *FullReader) Schedule(s engine.DeltaScheduler, now engine.Time) (engine.Batch, error) {
	b, err := s.ScheduleDelta(now)
	if err != nil {
		return b, err
	}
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
