package engine

import (
	"fmt"
	"slices"
	"sort"
)

// The delta capability (RFC "delta engine contract", H2). Most of an engine's steps differ from
// the one before only by "every decoder advanced one token" plus a few events. An engine may say
// so instead of listing every request: ScheduleDelta returns a Batch whose Steady states its steady
// decoders as a change to its previous batch, and CompleteDelta a Result whose Steady states that
// they each emitted one token. Nothing engine-specific crosses: the delta names requests and token
// counts only. The full-batch methods stay, and a simulator that does not use the capability is
// served exactly as before.
//
// A steady decoder of a batch is a request the batch runs for exactly one token, as a decode past
// its prompt (Computed >= PromptLen > 0), with no drafts, no prefix-cache lookup and no cached
// tokens, which the engine's previous non-empty batch also ran. Which requests an engine calls
// steady is its choice within that definition; it may list any of them in Reqs instead.
//
// An engine that keeps several batches in flight over disjoint requests (vLLM's batch queue under
// pipeline parallelism, whose batches rotate through pp slots) states its batches in lanes: a
// batch's Lane is its slot, and its previous batch is the previous non-empty batch of the same
// lane, the one a request that decodes every pp steps ran last. An engine with one lane never
// states one. A steady decoder under lanes also samples: it is past its prefill, so its token is
// one a pipelined host waits on (a request still recomputing after a preemption is listed).

// DeltaScheduler is an engine that can state a batch as a delta. ScheduleDelta is Schedule, except
// that the returned Batch's Steady is set: Reqs lists only the batch's requests that are not
// steady, and Steady the change in the steady set since the engine's previous non-empty batch.
type DeltaScheduler interface {
	ScheduleDelta(now Time) (Batch, error)
}

// DeltaCompleter is an engine that can state a result as a delta. CompleteDelta is Complete for a
// batch ScheduleDelta returned, except that the Result's Steady is set: each of the batch's steady
// decoders not in Steady.Except emitted exactly one output token, was not its first and did not
// finish, and appears nowhere else in the Result.
type DeltaCompleter interface {
	CompleteDelta(id BatchID, outcome Outcome, end Time) (Result, error)
}

// Deltas returns e's delta capability, or nils when it has none. An engine that implements one
// of the two interfaces without the other is refused: a simulator could not complete the batches
// it scheduled. A simulator that uses the capability uses it for every Schedule and Complete of
// the engine's life; an engine may refuse a mix.
func Deltas(e Engine) (DeltaScheduler, DeltaCompleter, error) {
	s, okS := e.(DeltaScheduler)
	c, okC := e.(DeltaCompleter)
	switch {
	case okS && okC:
		if g, ok := e.(DeltaGate); ok && !g.DeltaReady() {
			return nil, nil, nil
		}
		return s, c, nil
	case okS || okC:
		return nil, nil, fmt.Errorf("engine %T implements only one of DeltaScheduler and DeltaCompleter", e)
	}
	return nil, nil, nil
}

// SpeculativeDeltas is an engine with the delta capability that states a verify's steady
// decoders as steady drafters (SteadyDelta.Width above one) only for a reader that opts in: one
// that reads a covered drafter's tokens from the batch's Outcome.Steady rule, not as one. The
// reader calls it before the first batch; an engine that does not speculate ignores it.
type SpeculativeDeltas interface {
	SetSpeculativeDeltas(on bool) error
}

// DeltaGate is an engine with the delta capability that can decline it for the configuration it
// was built with (Deltas then returns nils): an engine whose steps a simulator must read request by
// request, such as one split into pipeline stages, or one whose cost model cannot price steady
// decoders without their rows.
type DeltaGate interface {
	DeltaReady() bool
}

// DeltaRefuser is a DeltaGate that states why it declines: DeltaRefusal is "" exactly when
// DeltaReady is true, and otherwise a fixed sentence naming the cause (pipeline stages, a cost
// model that cannot price steady decoders from totals, a drafter it cannot state, ...). The text
// is the same for every engine built alike, so a host can count refusals by reason and hold them
// against a list of known ones. It is optional, so an engine that predates it still compiles;
// every gate in this repository implements it (a test requires it), and a host reports a gate
// that declines without one as declining for an unstated reason (RefusalUnstated), never silently.
type DeltaRefuser interface {
	DeltaRefusal() string
}

// The refusals a host states for an engine that gives no reason of its own.
const (
	// RefusalNoCapability: the engine implements neither DeltaScheduler nor DeltaCompleter.
	RefusalNoCapability = "the engine has no delta capability (no DeltaScheduler/DeltaCompleter)"
	// RefusalUnstated: the engine's DeltaGate declines and it is no DeltaRefuser.
	RefusalUnstated = "the engine's DeltaGate declines and states no reason (no DeltaRefuser)"
)

// DeltaRefusal is why e offers no deltas: "" when Deltas would return its capability, else the
// engine's own reason (DeltaRefuser) or the host's (RefusalNoCapability, RefusalUnstated). An
// engine with half the capability is Deltas' error, not a refusal.
func DeltaRefusal(e Engine) string {
	_, okS := e.(DeltaScheduler)
	_, okC := e.(DeltaCompleter)
	if !okS || !okC {
		return RefusalNoCapability
	}
	g, ok := e.(DeltaGate)
	if !ok || g.DeltaReady() {
		return ""
	}
	if r, ok := e.(DeltaRefuser); ok {
		if why := r.DeltaRefusal(); why != "" {
			return why
		}
	}
	return RefusalUnstated
}

// SteadyDelta is a batch's steady decoders, stated as the change since the engine's previous
// non-empty batch (the previous batch ScheduleDelta returned that ran a request). A steady decoder
// of the previous batch that is steady again runs one token at Computed one past its previous
// entry, with the same PromptLen.
type SteadyDelta struct {
	// Count is how many steady decoders the batch runs.
	Count int
	// Joined are the batch's steady decoders that were not steady in the previous batch, each as
	// the full batch lists it.
	Joined []Scheduled
	// Left are the previous batch's steady decoders that are not steady in this one, ascending.
	// A request that left may still run in this batch, listed in Reqs.
	Left []string
	// Lane is the batch's lane (see above), zero for an engine with one. Joined and Left, and the
	// steady set Count states, are the lane's: the change since the previous non-empty batch of
	// the same lane. A request's acceptance carry is its own, whatever lanes its verifies ran in.
	Lane int
	// Width is, for an engine that verifies drafts, the tokens each steady decoder runs: a verify
	// of 1 + Width-1 drafts. Zero or one is the one-token decode above. Under a Width above one a
	// steady decoder runs Width tokens with Width-1 drafts, and its Computed advances by what its
	// results commit (one token plus those accepted), as the reader applies each result
	// (SteadyTracker.ResultWith), not by one a batch. Every steady decoder of a batch has the
	// same width, and a batch's width is its previous non-empty batch's while it has members.
	Width int
}

// RowWidth is the tokens each steady decoder of the batch runs: Width, or one.
func (d SteadyDelta) RowWidth() int { return max(d.Width, 1) }

// SteadyResult states, on a Result of a delta batch, that each of the batch's steady decoders
// emitted exactly one output token, except those in Except. Under a SteadyDelta.Width above one,
// each covered decoder emitted one token plus the drafts it accepted, by the batch's
// Outcome.Steady rule, and none of them was its first or finished it.
type SteadyResult struct {
	// Except are the batch's steady decoders the statement does not cover, ascending. Their
	// output, first token and finish are stated in Emitted, EmittedOrder, FirstTokens and
	// Finished, as any other request's are.
	Except []string
}

// SteadyTracker turns the delta batches and results of one engine into the full forms the
// full-batch methods would have returned. It is the reference reading of the delta contract: a
// simulator that needs a full batch, and every test of an engine's deltas, reads through it. It
// checks each delta against the steady set it holds and refuses one that cannot apply.
type SteadyTracker struct {
	members []Scheduled    // the previous non-empty batch's steady decoders, as that batch ran them
	index   map[string]int // ID -> position in members
	width   int            // the members' width (SteadyDelta.Width), one for one-token decoders
	// lanes are the trackers of the lanes other than zero, each reading its lane's batches as a
	// tracker of its own reads an engine's, but for the drafters' carries, which they share: a
	// request keeps its carry when it changes lanes. inLane is the lane tracker each pending
	// batch of drafters was read in.
	lanes  map[int]*SteadyTracker
	inLane map[BatchID]*SteadyTracker
	// drafters is each request's verifies of drafts, listed or steady, and its acceptance carry
	// (SteadyOutcome) after carried of them: replayed when a result first reads it.
	drafters map[string]*drafterCarry
	// pending are the batches of drafters read and not yet completed, by ID: each one's width,
	// the verify ordinal of each of its steady drafters, and its listed drafters.
	pending map[BatchID]pendingSteady
	// alpha is the rule the carries follow, from the first result of drafters.
	alpha *SteadyOutcome
	// Rate is a request's own acceptance rate (Request.Acceptance), nil when no request has one.
	Rate func(id string) float64
}

type drafterCarry struct {
	verifies, carried int
	// drafts are the drafts of each verify after carried, in order: a listed verify may verify
	// fewer than its steady ones.
	drafts []int
	carry  float64
	own    float64 // Request.Acceptance
}

type pendingSteady struct {
	width   int
	ordinal map[string]int
	listed  []string
}

// step replays the next verify's step of the carry under rule, at that verify's drafts, and
// returns what it accepted.
func (d *drafterCarry) step(rule SteadyOutcome) int {
	var n int
	d.carry, n = rule.For(d.own).AcceptStep(d.carry, d.drafts[0])
	d.drafts = d.drafts[1:]
	d.carried++
	return n
}

func (t *SteadyTracker) drafter(id string) *drafterCarry {
	if t.drafters == nil {
		t.drafters = map[string]*drafterCarry{}
	}
	d := t.drafters[id]
	if d == nil {
		d = &drafterCarry{}
		if t.Rate != nil {
			d.own = t.Rate(id)
		}
		t.drafters[id] = d
	}
	return d
}

// Batch returns the full form of delta batch b: b with its steady decoders listed in Reqs after
// its own requests, in the tracker's order, and Steady nil. steady is the IDs of those decoders,
// ascending, for Result. A batch with no Steady is returned as it is.
func (t *SteadyTracker) Batch(b Batch) (full Batch, steady []string, err error) {
	if b.Steady == nil {
		return b, nil, nil
	}
	d := b.Steady
	if d.Lane != 0 && (len(b.Reqs) > 0 || d.Count > 0) {
		if d.Lane < 0 {
			return Batch{}, nil, fmt.Errorf("steady delta: lane %d", d.Lane)
		}
		if t.lanes == nil {
			t.lanes, t.inLane = map[int]*SteadyTracker{}, map[BatchID]*SteadyTracker{}
		}
		lt := t.lanes[d.Lane]
		if lt == nil {
			if t.drafters == nil {
				t.drafters = map[string]*drafterCarry{}
			}
			lt = &SteadyTracker{drafters: t.drafters, Rate: t.Rate}
			t.lanes[d.Lane] = lt
		}
		d0 := *d
		d0.Lane = 0
		b0 := b
		b0.Steady = &d0
		full, steady, err = lt.Batch(b0)
		if _, ok := lt.pending[b.ID]; ok {
			t.inLane[b.ID] = lt
		}
		return full, steady, err
	}
	if len(b.Reqs) == 0 && d.Count == 0 {
		// An empty batch: the previous non-empty batch stays the reference.
		if len(d.Joined) > 0 || len(d.Left) > 0 {
			return Batch{}, nil, fmt.Errorf("steady delta: an empty batch states joins or leaves")
		}
		full = b
		full.Steady = nil
		return full, nil, nil
	}
	if t.index == nil {
		t.index = map[string]int{}
	}
	if !sort.StringsAreSorted(d.Left) {
		return Batch{}, nil, fmt.Errorf("steady delta: Left is not ascending")
	}
	w := d.RowWidth()
	if len(t.members) > 0 && len(t.members) > len(d.Left) && w != t.width {
		return Batch{}, nil, fmt.Errorf("steady delta: width %d, but the steady set's is %d", w, t.width)
	}
	for _, id := range d.Left {
		if _, ok := t.index[id]; !ok {
			return Batch{}, nil, fmt.Errorf("steady delta: %q left the steady set without being in it", id)
		}
		t.remove(id)
	}
	t.width = w
	if w == 1 {
		for i := range t.members {
			t.members[i].Computed++
		}
	}
	for _, s := range d.Joined {
		if _, ok := t.index[s.ID]; ok {
			return Batch{}, nil, fmt.Errorf("steady delta: %q joined the steady set it is in", s.ID)
		}
		if s.Tokens != w || s.Drafts != w-1 || s.CachedTokens != 0 || s.PrefixLookup || s.PromptLen <= 0 || s.Computed < s.PromptLen {
			return Batch{}, nil, fmt.Errorf("steady delta: %q joined as %+v, which is no steady decoder of width %d", s.ID, s, w)
		}
		t.index[s.ID] = len(t.members)
		t.members = append(t.members, s)
	}
	p := pendingSteady{width: w}
	for _, s := range b.Reqs {
		if s.Drafts > 0 {
			d := t.drafter(s.ID)
			d.verifies++
			d.drafts = append(d.drafts, s.Drafts)
			p.listed = append(p.listed, s.ID)
		}
	}
	if w > 1 && len(t.members) > 0 {
		p.ordinal = make(map[string]int, len(t.members))
		for _, s := range t.members {
			d := t.drafter(s.ID)
			d.verifies++
			d.drafts = append(d.drafts, w-1)
			p.ordinal[s.ID] = d.verifies
		}
	}
	if p.ordinal != nil || p.listed != nil {
		if t.pending == nil {
			t.pending = map[BatchID]pendingSteady{}
		}
		t.pending[b.ID] = p
	}
	if len(t.members) != d.Count {
		return Batch{}, nil, fmt.Errorf("steady delta: Count %d, but the steady set holds %d", d.Count, len(t.members))
	}
	full = b
	full.Steady = nil
	full.Reqs = make([]Scheduled, 0, len(b.Reqs)+len(t.members))
	full.Reqs = append(full.Reqs, b.Reqs...)
	for _, s := range b.Reqs {
		if _, ok := t.index[s.ID]; ok {
			return Batch{}, nil, fmt.Errorf("steady delta: %q is both steady and listed", s.ID)
		}
	}
	full.Reqs = append(full.Reqs, t.members...)
	steady = make([]string, len(t.members))
	for i, s := range t.members {
		steady[i] = s.ID
	}
	slices.Sort(steady)
	return full, steady, nil
}

func (t *SteadyTracker) remove(id string) {
	i := t.index[id]
	last := len(t.members) - 1
	t.members[i] = t.members[last]
	t.index[t.members[i].ID] = i
	t.members = t.members[:last]
	delete(t.index, id)
}

// Result returns the full form of r, the result of the batch whose steady decoders are steady
// (Batch's second return): each covered decoder added to Emitted with one token, and EmittedOrder
// rebuilt ascending. A result with no Steady is returned as it is. It is ResultWith of no
// outcome, and refuses a batch of steady drafters (SteadyDelta.Width above one).
func (t *SteadyTracker) Result(steady []string, r Result) (Result, error) {
	if t.width > 1 && len(steady) > 0 {
		return Result{}, fmt.Errorf("steady result: drafters of width %d read with no outcome (ResultWith)", t.width)
	}
	return t.ResultWith(0, steady, Outcome{}, r)
}

// ResultWith is Result for batch id completed with outcome o: under a SteadyDelta.Width above
// one each covered drafter is added with one token plus the drafts o.Steady's rule accepted for
// it, and a steady drafter's Computed advances by what each result read after its entry commits,
// steady or listed (one token plus those accepted). A tracker that reads drafters counts every
// batch's verifies from Batch, so the batches must be read in order, each before its result.
func (t *SteadyTracker) ResultWith(id BatchID, steady []string, o Outcome, r Result) (Result, error) {
	if lt := t.inLane[id]; lt != nil {
		delete(t.inLane, id)
		return lt.ResultWith(id, steady, o, r)
	}
	p, ok := t.pending[id]
	delete(t.pending, id)
	if t.width > 1 {
		for _, l := range p.listed {
			if i, ok := t.index[l]; ok {
				t.members[i].Computed += 1 + o.Accepted[l]
			}
		}
	}
	if r.Steady == nil {
		return r, nil
	}
	w, ordinal := 1, p.ordinal
	if ok {
		w = p.width
	}
	rule := SteadyOutcome{}
	if o.Steady != nil {
		rule = *o.Steady
	}
	if w > 1 {
		if t.alpha == nil {
			t.alpha = &rule
		} else if *t.alpha != rule {
			return Result{}, fmt.Errorf("steady result: the acceptance rule changed from %+v to %+v", *t.alpha, rule)
		}
	}
	// Every steady drafter's verify takes its step of the rule, its carry first replayed over the
	// verifies before it, and commits one token more than it accepted.
	accepted := make(map[string]int, len(steady))
	for _, id := range steady {
		accepted[id] = 1
		if w <= 1 {
			continue
		}
		d, k := t.drafters[id], ordinal[id]
		if d == nil {
			continue // finished by an earlier result: the engine lists, never covers, its row
		}
		for d.carried < k-1 {
			d.step(rule)
		}
		if d.carried != k-1 {
			return Result{}, fmt.Errorf("steady result: drafter %q's verify %d read after verify %d", id, k, d.carried)
		}
		n := d.step(rule)
		accepted[id] = 1 + n
		if i, ok := t.index[id]; ok {
			t.members[i].Computed += 1 + n
		}
	}
	for _, f := range r.Finished {
		delete(t.drafters, f.ID)
	}
	except := r.Steady.Except
	if !sort.StringsAreSorted(except) {
		return Result{}, fmt.Errorf("steady result: Except is not ascending")
	}
	full := r
	full.Steady = nil
	full.Emitted = make(map[string]int, len(r.Emitted)+len(steady))
	for id, n := range r.Emitted {
		full.Emitted[id] = n
	}
	covered := map[string]bool{}
	for _, id := range steady {
		if _, ok := slices.BinarySearch(except, id); ok {
			continue
		}
		if _, ok := r.Emitted[id]; ok {
			return Result{}, fmt.Errorf("steady result: covered decoder %q is also in Emitted", id)
		}
		covered[id] = true
		full.Emitted[id] = accepted[id]
	}
	for _, id := range r.FirstTokens {
		if covered[id] {
			return Result{}, fmt.Errorf("steady result: covered decoder %q has its first token", id)
		}
	}
	for _, f := range r.Finished {
		if covered[f.ID] {
			return Result{}, fmt.Errorf("steady result: covered decoder %q finished", f.ID)
		}
	}
	full.EmittedOrder = make([]string, 0, len(full.Emitted))
	for id := range full.Emitted {
		full.EmittedOrder = append(full.EmittedOrder, id)
	}
	slices.Sort(full.EmittedOrder)
	return full, nil
}

// SteadyWindow is an optional capability of a delta engine: the engine's own bound on a window
// of pure steady passes (RFC delta-engine-contract, H6 and H7). A driver that macro-steps reads it
// to know, before scheduling, how many passes it may run without per-request work: each such
// pass's batch is PureSteady and its result PureSteadyResult, so the pass changes no request but
// by one token each, and only its price (from the engine's totals) differs pass to pass.
type SteadyWindow interface {
	// SteadyPasses is how many of the engine's next passes, from its next ScheduleDelta on, it
	// promises are pure: each of those ScheduleDelta calls returns a PureSteady batch and that
	// batch's CompleteDelta a PureSteadyResult. The promise holds only while nothing else reaches
	// the engine: an Add, Finish, TransferDone, Deliver or wake between the calls voids it, and
	// the driver asks again. The passes already in flight are not part of it. 0 promises nothing.
	// It changes no state: calling it, or not, leaves every later batch and result as they were.
	SteadyPasses() int
}

// PureSteady reports whether b, a batch ScheduleDelta returned, is a pure steady pass: it runs
// its steady decoders only, none joining or leaving, and lists, preempts, finishes and starts
// nothing.
func PureSteady(b Batch) bool {
	d := b.Steady
	return d != nil && d.Count > 0 && len(d.Joined) == 0 && len(d.Left) == 0 && len(b.Reqs) == 0 &&
		len(b.Preempted) == 0 && len(b.Finished) == 0 && len(b.TransfersStarted) == 0
}

// PureSteadyResult reports whether r, a result CompleteDelta returned, is a pure steady result:
// every steady decoder of its pass emitted one token, not its first, and did not finish, and
// nothing else happened.
func PureSteadyResult(r Result) bool {
	return r.Steady != nil && len(r.Steady.Except) == 0 && len(r.Emitted) == 0 && len(r.FirstTokens) == 0 &&
		len(r.Finished) == 0 && len(r.KVEvents) == 0 && len(r.Handoffs) == 0
}
