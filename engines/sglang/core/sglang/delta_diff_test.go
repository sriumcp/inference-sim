// Original to blis-sglang.

package sglang

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"

	"github.com/inference-sim/inference-sim/engines/sglang/core/sched"
	"github.com/inference-sim/inference-sim/engines/sglang/internal/testgz"
)

// totalsFlat prices a pass from per-request integer terms, and implements TotalsPricer with the
// same terms summed from totals, so a pass priced either way costs the same.
type totalsFlat struct{}

var flatBounds = []kernel.DecodeBound{{Entry: 1, Cap: 48}, {Entry: 16}, {Entry: 4, Cap: 5}}

func (totalsFlat) row(s engine.Scheduled) engine.Duration {
	if s.Tokens == 1 && s.Drafts == 0 {
		ctx := s.Computed + 1
		d := engine.Duration(ctx)
		for _, b := range flatBounds {
			d += engine.Duration(b.Term(ctx))
		}
		return d
	}
	return 7*engine.Duration(s.Tokens) + engine.Duration(s.Computed)
}

func (p totalsFlat) StepTime(b engine.Batch) engine.Duration {
	t := engine.Duration(1000)
	for _, s := range b.Reqs {
		t += p.row(s)
	}
	return t
}

func (totalsFlat) DecodeBounds() ([]kernel.DecodeBound, bool) { return flatBounds, true }

func (p totalsFlat) StepTimeTotals(b engine.Batch, d *kernel.DecodeTotals) engine.Duration {
	t := p.StepTime(b) + engine.Duration(d.Context)
	for _, v := range d.Bounded {
		t += engine.Duration(v)
	}
	return t
}

func (p totalsFlat) StepTimeClassesTotals(b engine.Batch, d *kernel.DecodeTotals) (engine.Duration, map[string]int64) {
	return p.StepTimeTotals(b, d), nil
}

// deltaCase is one randomized run: a recorded SGLang configuration with arrivals, client ends and
// outcomes drawn from seed.
type deltaCase struct {
	name string
	cfg  sched.Config
	seed int64
	// long runs more requests with longer outputs: the pool fills while verifies run.
	long bool
}

// deltaCases are the recorded configurations a delta engine serves (no speculation, no P/D, no
// pipeline stages), each under both loops, with a few seeds.
func deltaCases(t *testing.T, seeds int) []deltaCase {
	t.Helper()
	files, _ := testgz.Glob(filepath.Join(goldenDir, "*.trace.json"))
	// The hybrid configurations, with and without the mamba extra buffer.
	hybrid, _ := testgz.Glob(hybridGoldens)
	files = append(files, hybrid...)
	var out []deltaCase
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".trace.json")
		b, err := testgz.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var tr goldenTrace
		if err := json.Unmarshal(b, &tr); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		c := tr.Config
		if c.SpecNumDraftTokens > 0 || c.PPSize > 1 || c.PD != nil || (c.DisaggregationMode != "" && c.DisaggregationMode != "null") ||
			c.DisableOverlapAfterPrefill || len(c.EOSTokenIDs) == 0 {
			continue
		}
		for s := 0; s < seeds; s++ {
			out = append(out, deltaCase{name: fmt.Sprintf("%s/seed%d", name, s), cfg: c, seed: int64(len(out)*7919 + s)})
		}
	}
	if len(out) == 0 {
		t.Fatal("no recorded configuration to run")
	}
	return out
}

// servedLoop reports whether c runs under the loop overlap names. extra_buffer_lazy needs the
// overlap loop: without it the ping-pong buffer holds one slot, and the lazy prealloc's other
// slot does not exist (SGLang's get_mamba_tracking_slots and mamba_lazy_prealloc_at_boundary
// index it too).
func servedLoop(c deltaCase, overlap bool) bool {
	return overlap || c.cfg.Mamba == nil || !c.cfg.Mamba.Lazy
}

// plannedRun is a deltaCase's inputs: arrivals by time, client ends by time.
type plannedRun struct {
	arrivals []enginetest.Arrival
	ends     map[engine.Time][]string
}

func planRun(c deltaCase) plannedRun {
	rng := rand.New(rand.NewSource(c.seed))
	maxIn := c.cfg.MaxReqInputLen
	if maxIn <= 0 || maxIn > 400 {
		maxIn = 400
	}
	prefixes := make([][]int32, 3)
	for i := range prefixes {
		p := make([]int32, 4+rng.Intn(maxIn/3+1))
		for j := range p {
			p[j] = int32(100 + rng.Intn(50))
		}
		prefixes[i] = p
	}
	var pr plannedRun
	pr.ends = map[engine.Time][]string{}
	n, outMax := 6+rng.Intn(20), 60
	if c.long {
		n, outMax = 40+rng.Intn(20), 400
	}
	at := engine.Time(0)
	for i := 0; i < n; i++ {
		at += engine.Time(rng.Intn(4000))
		var prompt []int32
		if rng.Intn(2) == 0 {
			prompt = slices.Clone(prefixes[rng.Intn(len(prefixes))])
		}
		for k := 1 + rng.Intn(maxIn/2+1); k > 0; k-- {
			prompt = append(prompt, int32(200+rng.Intn(1000)))
		}
		if len(prompt) > maxIn-1 {
			prompt = prompt[:maxIn-1]
		}
		out := make([]int32, 1+rng.Intn(outMax))
		for j := range out {
			out[j] = int32(300 + rng.Intn(100))
		}
		r := engine.Request{ID: fmt.Sprintf("q%02d", i), Prompt: prompt, Output: out}
		switch rng.Intn(4) {
		case 0:
			r.MaxOutputTokens = 1 + rng.Intn(len(out)+3)
		case 1:
			r.Tags = map[string]string{"ignore_eos": "true"}
		}
		pr.arrivals = append(pr.arrivals, enginetest.Arrival{At: at, Req: r})
		if rng.Intn(6) == 0 {
			end := at + engine.Time(rng.Intn(60000))
			pr.ends[end] = append(pr.ends[end], r.ID)
		}
	}
	return pr
}

// deltaTwin is an engine the differential drives both ways: an Engine or a DPGroup.
type deltaTwin interface {
	stepper
	engine.DeltaScheduler
	engine.DeltaCompleter
	engine.SteadyWindow
	DeltaReady() bool
}

// twinKit builds the engines a differential compares and reads them.
type twinKit struct {
	build func() (deltaTwin, error)
	// state is the engine's state as a string; fast how many fast passes it ran.
	state func(deltaTwin) string
	fast  func(deltaTwin) int
	// outcome is what a driver tells the engines a pass's verify accepted (nil: nothing), and
	// rule the acceptance rule it states for steady drafters.
	outcome func(engine.Batch) engine.Outcome
	rule    *engine.SteadyOutcome
	// scheduled and completed, when set, see each delta pass and its delta result with the full
	// form the reference reading made of it.
	scheduled func(delta engine.Batch)
	completed func(delta, full engine.Result)
}

// engineKit is the kit of a single engine of c's configuration.
func engineKit(c deltaCase, newPricer func() Pricer) twinKit {
	return twinKit{
		build: func() (deltaTwin, error) { return New(c.cfg, newPricer(), emptyList()) },
		state: func(e deltaTwin) string { return engineState(e.(*Engine)) },
		fast:  func(e deltaTwin) int { return e.(*Engine).sc.FastPasses() },
	}
}

// fullOfDelta drives an engine through its deltas under the full methods' names.
type fullOfDelta struct {
	deltaTwin
	read enginetest.FullReader
	// last is the delta form of the last batch ScheduleDelta returned; lastRes of the last
	// result CompleteDelta returned.
	last    engine.Batch
	lastRes engine.Result
}

func (f *fullOfDelta) Schedule(now engine.Time) (engine.Batch, error) {
	return f.read.Schedule(recordDelta{f}, now)
}

type recordDelta struct{ f *fullOfDelta }

func (r recordDelta) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	b, err := r.f.ScheduleDelta(now)
	r.f.last = b
	return b, err
}

func (f *fullOfDelta) Complete(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	return f.read.Complete(recordDeltaResult{f}, id, o, end)
}

// StepTime is the twin's StepTime: a fullOfDelta is priced by its delta form (pairs price it so).
func (f *fullOfDelta) StepTime(b engine.Batch) engine.Duration { return f.deltaTwin.StepTime(b) }

type recordDeltaResult struct{ f *fullOfDelta }

func (r recordDeltaResult) CompleteDelta(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	res, err := r.f.CompleteDelta(id, o, end)
	r.f.lastRes = res
	return res, err
}

// windowLaw checks engine.SteadyWindow's promise on a delta engine: after SteadyPasses says k,
// the next k batches are PureSteady and their results PureSteadyResult, unless an input reached
// the engine between (void voids the promise). It counts the passes run under a promise.
type windowLaw struct {
	owed     int
	promised map[engine.BatchID]bool
	total    int
}

func (w *windowLaw) void() { w.owed, w.promised = 0, map[engine.BatchID]bool{} }

func (w *windowLaw) beforeSchedule(e engine.SteadyWindow) {
	if w.owed == 0 {
		w.owed = e.SteadyPasses()
	}
}

func (w *windowLaw) scheduled(t *testing.T, name string, step int, b engine.Batch) {
	t.Helper()
	if w.owed == 0 {
		return
	}
	if !engine.PureSteady(b) {
		t.Fatalf("%s step %d: %d pure passes were promised, but the batch is %+v", name, step, w.owed, b)
	}
	w.owed--
	w.total++
	w.promised[b.ID] = true
}

func (w *windowLaw) completed(t *testing.T, name string, step int, id engine.BatchID, r engine.Result) {
	t.Helper()
	if w.promised[id] && !engine.PureSteadyResult(r) {
		t.Fatalf("%s step %d: pass %d was promised pure, but its result is %+v", name, step, id, r)
	}
	delete(w.promised, id)
}

func sortedBatch(b engine.Batch) engine.Batch {
	b.Reqs = slices.Clone(b.Reqs)
	slices.SortFunc(b.Reqs, func(x, y engine.Scheduled) int { return strings.Compare(x.ID, y.ID) })
	if len(b.Reqs) == 0 {
		b.Reqs = nil
	}
	b.Steady = nil
	return b
}

func sortedResult(r engine.Result) engine.Result {
	r.EmittedOrder = nil
	if len(r.Emitted) == 0 {
		r.Emitted = nil
	}
	if len(r.FirstTokens) == 0 {
		r.FirstTokens = nil
	}
	if len(r.KVEvents) == 0 {
		r.KVEvents = nil
	}
	r.Steady = nil
	return r
}

// engineState is what a reader of the engine sees between steps: the scheduler's state and the
// router's snapshot.
func engineState(e *Engine) string {
	b, _ := json.Marshal(struct {
		S sched.State
		N engine.State
	}{e.sc.State(), e.Snapshot()})
	return string(b)
}

// stepper is one engine of a differential pair.
type stepper interface {
	engine.Engine
	InFlightLimit() int
}

// runPairWindow drives a full engine and a delta engine through the same inputs, step for step,
// and fails at the first step whose batch, price, result or state differs, or at the first broken
// window promise (windowLaw). It returns how many passes ran, how many steady decoders the deltas
// covered, how many fast passes ran and how many passes ran under a promise.
func runPairWindow(t *testing.T, c deltaCase, newPricer func() Pricer) (passes, covered, fast, promised int) {
	return runTwins(t, c, engineKit(c, newPricer))
}

// runTwins is runPairWindow for the engines kit builds.
func runTwins(t *testing.T, c deltaCase, kit twinKit) (passes, covered, fast, promised int) {
	t.Helper()
	defer func() {
		// A path the port does not model, which it states by panic (a refusal), ends the case: the
		// reference engine meets it first, and nothing past it is served.
		if p := recover(); p != nil {
			if m := fmt.Sprint(p); strings.Contains(m, "is not modelled") {
				t.Logf("%s: ends at an unmodelled path after %d passes: %s", c.name, passes, m)
				return
			}
			panic(p)
		}
	}()
	pr := planRun(c)
	// State is read at some steps only: a read writes every lazy request's fields, and the
	// event-driven path must also hold over runs of passes no one reads.
	peek := rand.New(rand.NewSource(c.seed + 1))
	full, err := kit.build()
	if err != nil {
		t.Fatal(err)
	}
	de, err := kit.build()
	if err != nil {
		t.Fatal(err)
	}
	if !de.DeltaReady() {
		t.Fatalf("%s: the engine offers no deltas", c.name)
	}
	delta := &fullOfDelta{deltaTwin: de}
	delta.read.Rule = kit.rule
	law := &windowLaw{}
	law.void()
	engines := []stepper{full, delta}
	type pass struct {
		id  engine.BatchID
		end engine.Time
		b   engine.Batch
	}
	inFlight := [2][]pass{}
	now := engine.Time(0)
	next := 0
	var endTimes []engine.Time
	for at := range pr.ends {
		endTimes = append(endTimes, at)
	}
	slices.Sort(endTimes)
	for step := 0; step < 20000; step++ {
		for next < len(pr.arrivals) && pr.arrivals[next].At <= now {
			a := pr.arrivals[next]
			law.void()
			e1, e2 := full.Add(a.Req, now), delta.Add(a.Req, now)
			if (e1 == nil) != (e2 == nil) {
				t.Fatalf("%s: Add %s: %v vs %v", c.name, a.Req.ID, e1, e2)
			}
			next++
		}
		for len(endTimes) > 0 && endTimes[0] <= now {
			for _, id := range pr.ends[endTimes[0]] {
				law.void()
				if e1, e2 := full.Finish(id, engine.FinishAbort, now), delta.Finish(id, engine.FinishAbort, now); (e1 == nil) != (e2 == nil) {
					t.Fatalf("%s: Finish %s: %v vs %v", c.name, id, e1, e2)
				}
			}
			endTimes = endTimes[1:]
		}
		// Schedule while there is room, as a simulator does.
		progressed := false
		for len(inFlight[0]) < full.InFlightLimit() {
			var bs [2]engine.Batch
			var errs [2]error
			law.beforeSchedule(de)
			for i, e := range engines {
				bs[i], errs[i] = e.Schedule(now)
			}
			if !errors.Is(errs[0], errs[1]) && (errs[0] == nil || errs[1] == nil || errs[0].Error() != errs[1].Error()) {
				t.Fatalf("%s step %d: Schedule: %v vs %v", c.name, step, errs[0], errs[1])
			}
			if errs[0] != nil {
				if strings.Contains(errs[0].Error(), "is not modelled") {
					// A refusal the scheduler states as an error ends the case as one by panic does.
					t.Logf("%s: ends at an unmodelled path after %d passes: %v", c.name, passes, errs[0])
					return passes, covered, kit.fast(de), law.total
				}
				break
			}
			if a, b := sortedBatch(bs[0]), sortedBatch(bs[1]); !reflect.DeepEqual(a, b) {
				t.Fatalf("%s step %d: batch\nfull  %+v\ndelta %+v", c.name, step, a, b)
			}
			if bs[0].Empty() {
				break
			}
			law.scheduled(t, c.name, step, delta.last)
			if kit.scheduled != nil {
				kit.scheduled(delta.last)
			}
			if st := delta.last.Steady; st != nil {
				covered += st.Count
			}
			// Price the delta pass as the simulator sees it (its delta form), and the full one.
			p1, priced := full.StepTime(bs[0]), de.StepTime(delta.last)
			if p1 != priced {
				t.Fatalf("%s step %d: price %d (full) vs %d (delta)", c.name, step, p1, priced)
			}
			passes++
			inFlight[0] = append(inFlight[0], pass{bs[0].ID, now + p1, bs[0]})
			inFlight[1] = append(inFlight[1], pass{bs[1].ID, now + priced, bs[1]})
			progressed = true
		}
		if peek.Intn(5) > 0 {
			// not read
		} else if s1, s2 := kit.state(full), kit.state(de); s1 != s2 {
			t.Fatalf("%s step %d: state after schedule\nfull  %s\ndelta %s", c.name, step, s1, s2)
		}
		if len(inFlight[0]) == 0 {
			// Idle: jump to the next input.
			nextAt := engine.Time(-1)
			if next < len(pr.arrivals) {
				nextAt = pr.arrivals[next].At
			}
			if len(endTimes) > 0 && (nextAt < 0 || endTimes[0] < nextAt) {
				nextAt = endTimes[0]
			}
			if nextAt < 0 {
				if !progressed {
					if s1, s2 := kit.state(full), kit.state(de); s1 != s2 {
						t.Fatalf("%s: state at the end\nfull  %s\ndelta %s", c.name, s1, s2)
					}
					return passes, covered, kit.fast(de), law.total
				}
				continue
			}
			now = max(now, nextAt)
			continue
		}
		p := inFlight[0][0]
		now = max(now, p.end)
		var rs [2]engine.Result
		var o engine.Outcome
		if kit.outcome != nil {
			o = kit.outcome(p.b)
		}
		for i, e := range engines {
			var err error
			rs[i], err = e.Complete(inFlight[i][0].id, o, now)
			if err != nil {
				t.Fatalf("%s step %d: Complete: %v", c.name, step, err)
			}
			inFlight[i] = inFlight[i][1:]
		}
		law.completed(t, c.name, step, p.id, delta.lastRes)
		if kit.completed != nil {
			kit.completed(delta.lastRes, rs[1])
		}
		if a, b := sortedResult(rs[0]), sortedResult(rs[1]); !reflect.DeepEqual(a, b) {
			t.Fatalf("%s step %d: result\nfull  %+v\ndelta %+v", c.name, step, a, b)
		}
		if peek.Intn(5) > 0 {
			// not read
		} else if s1, s2 := kit.state(full), kit.state(de); s1 != s2 {
			t.Fatalf("%s step %d: state after complete\nfull  %s\ndelta %s", c.name, step, s1, s2)
		}
	}
	t.Fatalf("%s: did not drain", c.name)
	return
}

// GIVEN every recorded SGLang configuration a delta engine serves, under both loops, with random
// arrivals, shared prefixes, budgets, ignore_eos and client ends (named seeded streams)
// WHEN one engine is driven by the full methods (the per-step reference path) and a twin by its
// deltas and event-driven passes, read back through the contract's reference reading
// (engine.SteadyTracker)
// THEN every pass's batch, price and result, and the scheduler state at random steps and at the
// end, are equal; and the deltas cover steady decoders and fast passes run (the path is used, not
// only offered); and every window the delta engine promises (engine.SteadyWindow) holds: each
// promised pass is PureSteady and its result PureSteadyResult unless an input arrived between.
func TestDeltaEngineEqualsFullEngineStepByStep(t *testing.T) {
	total, covered, fast, promised := 0, 0, 0, 0
	var buf struct{ passes, fast, promised, bnd int }
	for _, c := range deltaCases(t, 3) {
		for _, overlap := range []bool{false, true} {
			if !servedLoop(c, overlap) {
				continue
			}
			c := c
			c.cfg.EnableOverlap = overlap
			c.name = fmt.Sprintf("%s/overlap=%v", c.name, overlap)
			kit := engineKit(c, func() Pricer { return totalsFlat{} })
			bnd, fastOf := 0, kit.fast
			kit.fast = func(e deltaTwin) int {
				bnd = e.(*Engine).sc.FastBoundaryRows()
				return fastOf(e)
			}
			p, cv, f, w := runTwins(t, c, kit)
			if m := c.cfg.Mamba; m != nil && m.ExtraBuffer {
				buf.passes, buf.fast, buf.promised, buf.bnd = buf.passes+p, buf.fast+f, buf.promised+w, buf.bnd+bnd
			}
			total += p
			covered += cv
			fast += f
			promised += w
		}
	}
	if covered == 0 || fast == 0 || promised == 0 {
		t.Fatalf("%d passes, %d steady decoders covered, %d fast passes, %d promised pure", total, covered, fast, promised)
	}
	t.Logf("%d passes, %d steady decoders covered, %d fast passes, %d promised pure", total, covered, fast, promised)
	// The hybrid pools with the mamba extra buffer run the path, and their track boundaries are
	// processed as events of fast passes.
	if buf.fast == 0 || buf.promised == 0 || buf.bnd == 0 {
		t.Fatalf("extra buffer: %+v", buf)
	}
	t.Logf("extra buffer: %d passes, %d fast, %d promised pure, %d boundary rows on fast passes", buf.passes, buf.fast, buf.promised, buf.bnd)
}

// GIVEN every recorded hybrid configuration with the mamba extra buffer (eager and lazy), its
// track grid shrunk to a few tokens so that most passes hold rows at a track boundary or one
// short of it, at page sizes 1 and 2, under both loops (the lazy form under overlap only)
// WHEN a full engine and a delta engine are driven through the same random inputs
// THEN every pass, price, result and the recurrent state (tracking slots, positions and lengths)
// are equal; and fast passes process boundary rows as events, under promised windows.
func TestDeltaEngineEqualsFullEngineAtTrackBoundaries(t *testing.T) {
	var passes, fast, promised, bnd int
	for _, c := range deltaCases(t, 2) {
		m := c.cfg.Mamba
		if m == nil || !m.ExtraBuffer {
			continue
		}
		for _, g := range []struct{ grid, page int }{{2, 1}, {3, 1}, {4, 2}} {
			for _, overlap := range []bool{false, true} {
				if !servedLoop(c, overlap) {
					continue
				}
				c := c
				mc := *m
				mc.TrackInterval, mc.StateChunkSize, mc.TreeSlotInterval = g.grid, g.grid, g.grid
				c.cfg.Mamba, c.cfg.PageSize, c.cfg.EnableOverlap = &mc, g.page, overlap
				c.name = fmt.Sprintf("%s/grid%d/page%d/overlap=%v", c.name, g.grid, g.page, overlap)
				kit := engineKit(c, func() Pricer { return totalsFlat{} })
				fastOf := kit.fast
				kit.fast = func(e deltaTwin) int {
					bnd += e.(*Engine).sc.FastBoundaryRows()
					return fastOf(e)
				}
				p, _, f, w := runTwins(t, c, kit)
				passes, fast, promised = passes+p, fast+f, promised+w
			}
		}
	}
	if fast == 0 || promised == 0 || bnd == 0 {
		t.Fatalf("%d passes, %d fast, %d promised, %d boundary rows", passes, fast, promised, bnd)
	}
	t.Logf("%d passes, %d fast, %d promised pure, %d boundary rows on fast passes", passes, fast, promised, bnd)
}
