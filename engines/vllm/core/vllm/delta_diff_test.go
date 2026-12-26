// Original to blis-vllm.

package vllm

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// fullOfDelta drives an Engine through its deltas under the full methods' names.
type fullOfDelta struct {
	*Engine
	read enginetest.FullReader
	// drafters counts the steady drafters the delta batches stated; rejoins those that left and
	// joined in one batch (a Computed that did not advance by the commits read since); lazy the
	// results that listed a steady drafter they could have covered (Except, live, emitting).
	drafters, rejoins, lazy int
	// joinedPrev are the drafters each lane's previous non-empty batch joined: under async scheduling a
	// drafter's first stay re-joins, its Computed advanced by its join's whole width with no
	// commit read between (the result read was its prefill's).
	joinedPrev map[int]map[string]bool
}

func (f *fullOfDelta) Schedule(now engine.Time) (engine.Batch, error) {
	return f.read.Schedule(countDrafters{f}, now)
}

// countDrafters is the engine's ScheduleDelta, counting its steady drafters.
type countDrafters struct{ f *fullOfDelta }

func (c countDrafters) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	b, err := c.f.ScheduleDelta(now)
	if err == nil && b.Steady != nil && b.Steady.Width > 1 {
		c.f.drafters += b.Steady.Count
		joined := map[string]bool{}
		for _, j := range b.Steady.Joined {
			joined[j.ID] = true
			if _, ok := slices.BinarySearch(b.Steady.Left, j.ID); ok && !c.f.joinedPrev[b.Steady.Lane][j.ID] {
				c.f.rejoins++
			}
		}
		if c.f.joinedPrev == nil {
			c.f.joinedPrev = map[int]map[string]bool{}
		}
		c.f.joinedPrev[b.Steady.Lane] = joined
	} else if err == nil && !b.Empty() {
		delete(c.f.joinedPrev, b.Steady.Lane)
	}
	return b, err
}
func (f *fullOfDelta) Complete(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	return f.read.Complete(countDrafters{f}, id, o, end)
}

// CompleteDelta is the engine's, noting a steady drafter listed though live and emitting.
func (c countDrafters) CompleteDelta(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	r, err := c.f.CompleteDelta(id, o, end)
	if err == nil && r.Steady != nil && c.f.delta.width > 1 {
		fin := map[string]bool{}
		for _, x := range r.Finished {
			fin[x.ID] = true
		}
		for _, x := range r.Steady.Except {
			if !fin[x] && r.Emitted[x] > 0 {
				c.f.lazy++
			}
		}
	}
	return r, err
}

func sortedBatch(b engine.Batch) engine.Batch {
	b.Reqs = slices.Clone(b.Reqs)
	slices.SortFunc(b.Reqs, func(x, y engine.Scheduled) int { return strings.Compare(x.ID, y.ID) })
	if len(b.Reqs) == 0 {
		b.Reqs = nil
	}
	return b
}

func sortedResult(r engine.Result) engine.Result {
	r.EmittedOrder = nil
	for id := range r.Emitted {
		r.EmittedOrder = append(r.EmittedOrder, id)
	}
	slices.Sort(r.EmittedOrder)
	if len(r.Emitted) == 0 {
		r.Emitted, r.EmittedOrder = nil, nil
	}
	if len(r.FirstTokens) == 0 {
		r.FirstTokens = nil
	}
	return r
}

// kvState is every request's KV block IDs in every group, the pool's usage and the running order:
// what the event-driven path must leave exactly as the per-step path does.
func kvState(e *Engine) string {
	var b strings.Builder
	ids := make([]string, 0, len(e.reqs))
	for id := range e.reqs {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		fmt.Fprintf(&b, "%s:", id)
		if r := e.s.Request(id); r != nil {
			fmt.Fprintf(&b, "c%d o%d p%d s%d;", r.NumComputed, len(r.Output), r.Placeholders, r.Status)
		}
		for g := 0; g < e.s.KV.NumGroups(); g++ {
			for _, blk := range e.s.KV.GroupBlocks(g, id) {
				fmt.Fprintf(&b, "%d,", blk.ID)
			}
			b.WriteByte('|')
		}
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "usage %v running %v", e.s.KV.Usage(), e.s.Running())
	return b.String()
}

// lockstep runs the per-step engine and the delta engine (read back in full) side by side on w,
// and compares, at every schedule and every completion: the batch (membership, tokens, computed,
// preemption victims, finishes), the result (emitted, first tokens, finishes, KV events -- which
// carry every block cached and evicted, in order), every request's block IDs and counters, the
// pool's usage, and the running order. It returns how many decodes the event-driven path ran
// without the per-request body.
//
// Under speculation the delta engine states its verifies as steady drafters (SetSpeculativeDeltas)
// and each completion's outcome is what a driver states at acceptance rate alpha: each listed
// verify's count from the request's carry, and the rule (engine.Outcome.Steady) for the steady
// drafters, which the reader (FullReader) and the engine both replay. The per-step engine is told
// every count. It also returns how many steady drafters the delta batches stated.
func lockstep(t *testing.T, w diffWorkload, alpha float64) (quiet, drafters int) {
	t.Helper()
	newEngine := build(t, w.extra)
	mk := func() *Engine {
		e, err := newEngine()
		if err != nil {
			t.Fatalf("%s: %v\n%s", w.name, err, w.extra)
		}
		v := e.(*Engine)
		v.EnableKVEvents()
		return v
	}
	ref, dEng := mk(), mk()
	if err := dEng.SetSpeculativeDeltas(true); err != nil {
		t.Fatal(err)
	}
	rule := engine.SteadyOutcome{Alpha: alpha}
	del := &fullOfDelta{Engine: dEng}
	if alpha > 0 {
		del.read.Rule, del.read.Rate = &rule, enginetest.OwnRate
	}
	carry := map[string]float64{}
	type flight struct {
		id  engine.BatchID
		end engine.Time
		b   engine.Batch
	}
	var refQ, delQ []flight
	now := engine.Time(0)
	next := 0
	for step := 0; step < 200000; step++ {
		for next < len(w.arrivals) && w.arrivals[next].At <= now {
			a := w.arrivals[next]
			if alpha > 0 {
				a.Req.Acceptance = enginetest.OwnRate(a.Req.ID)
			}
			e1, e2 := ref.Add(a.Req, now), del.Add(a.Req, now)
			if (e1 == nil) != (e2 == nil) {
				t.Fatalf("%s: Add %s: %v vs %v", w.name, a.Req.ID, e1, e2)
			}
			next++
		}
		for {
			b1, err1 := ref.Schedule(now)
			b2, err2 := del.Schedule(now)
			if errors.Is(err1, engine.ErrNoCapacity) != errors.Is(err2, engine.ErrNoCapacity) || (err1 == nil) != (err2 == nil) {
				t.Fatalf("%s at %d: schedule errors %v vs %v\n%s", w.name, now, err1, err2, w.extra)
			}
			if err1 != nil {
				break
			}
			if !reflect.DeepEqual(sortedBatch(b1), sortedBatch(b2)) {
				t.Fatalf("%s at %d: batches differ\nper-step %+v\ndelta    %+v\n%s", w.name, now, b1, b2, w.extra)
			}
			if s1, s2 := kvState(ref), kvState(dEng); s1 != s2 {
				t.Fatalf("%s at %d: state after schedule differs\nper-step %s\ndelta    %s\n%s", w.name, now, s1, s2, w.extra)
			}
			if b1.Empty() {
				break
			}
			end := now + ref.StepTime(b1)
			refQ = append(refQ, flight{b1.ID, end, b1})
			delQ = append(delQ, flight{b2.ID, end, b2})
		}
		if len(refQ) == 0 {
			if next >= len(w.arrivals) {
				wake, ok := ref.NextWake(now)
				if !ok {
					break
				}
				now = wake
				continue
			}
			now = max(now+1, w.arrivals[next].At)
			if wake, ok := ref.NextWake(now - 1); ok && wake < now {
				now = wake
			}
			continue
		}
		f1, f2 := refQ[0], delQ[0]
		refQ, delQ = refQ[1:], delQ[1:]
		now = f1.end
		// The driver's outcome: each verify's count from its request's carry, in verify order.
		var o engine.Outcome
		for _, s := range f1.b.Reqs {
			if s.Drafts > 0 && alpha > 0 {
				var n int
				carry[s.ID], n = rule.For(enginetest.OwnRate(s.ID)).AcceptStep(carry[s.ID], s.Drafts)
				if o.Accepted == nil {
					o.Accepted = map[string]int{}
				}
				o.Accepted[s.ID] = n
			}
		}
		r1, err1 := ref.Complete(f1.id, o, now)
		r2, err2 := del.Complete(f2.id, o, now)
		if (err1 == nil) != (err2 == nil) {
			t.Fatalf("%s at %d: complete errors %v vs %v", w.name, now, err1, err2)
		}
		if !reflect.DeepEqual(sortedResult(r1), sortedResult(r2)) {
			t.Fatalf("%s at %d: results differ\nper-step %+v\ndelta    %+v\n%s", w.name, now, r1, r2, w.extra)
		}
		if s1, s2 := kvState(ref), kvState(dEng); s1 != s2 {
			t.Fatalf("%s at %d: state after complete differs\nper-step %s\ndelta    %s\n%s", w.name, now, s1, s2, w.extra)
		}
		if m1, m2 := ref.Metrics(now), dEng.Metrics(now); !reflect.DeepEqual(m1, m2) {
			t.Fatalf("%s at %d: metrics differ\nper-step %+v\ndelta    %+v\n%s", w.name, now, m1, m2, w.extra)
		}
	}
	if next < len(w.arrivals) || len(refQ) > 0 {
		t.Fatalf("%s: lockstep run did not finish", w.name)
	}
	rejoins := 0
	if dEng.pp > 1 {
		// Under pipeline stages the batches in flight vary with the queue, and a drafter's
		// Computed runs ahead of its commits by those of its own in flight: it re-joins when that
		// number changes, which is rare.
		rejoins = del.drafters / 20
	}
	if del.rejoins > rejoins || del.lazy > 0 {
		// The contract allows both; an engine that reads its commits right needs neither.
		t.Fatalf("%s: %d of %d steady drafters re-joined, %d coverable ones were listed\n%s", w.name, del.rejoins, del.drafters, del.lazy, w.extra)
	}
	return dEng.s.QuietDecodes(), del.drafters
}

// genDeltaWorkload is genDiffWorkload with, for two seeds in three (chunked prefill on), a hybrid KV layout: sliding
// window groups beside the full one, at windows from under a block to several blocks, so the
// event-driven path's window bound (kv.Manager.DecodeQuiet) is reached and crossed.
func genDeltaWorkload(seed int64) diffWorkload {
	w := genDiffWorkload(seed)
	rng := rand.New(rand.NewSource(seed * 7919))
	// The pool is shared by the groups: give each group the blocks the draw gave the one.
	more := func(groups int) {
		var n int
		at := strings.Index(w.extra, "num_gpu_blocks: ")
		line := w.extra[at:]
		line = line[:strings.IndexByte(line, '\n')+1]
		if _, err := fmt.Sscanf(line, "num_gpu_blocks: %d", &n); err != nil {
			panic(err)
		}
		w.extra = strings.Replace(w.extra, line, fmt.Sprintf("num_gpu_blocks: %d\n", n*groups), 1)
	}
	if strings.Contains(w.extra, "enable_chunked_prefill: false") {
		return w // the engine refuses hybrid groups with chunked prefill off
	}
	switch seed % 3 {
	case 1:
		win := 1 + rng.Intn(100)
		w.extra += fmt.Sprintf("kv_layers:\n"+
			"- {count: 1, spec: sliding_window, sliding_window: %d, num_kv_heads: 1, head_size: 64}\n"+
			"- {count: 1, spec: full, num_kv_heads: 1, head_size: 64}\n", win)
		w.name += fmt.Sprintf("-window%d", win)
		more(2)
	case 2:
		a, b := 1+rng.Intn(100), 1+rng.Intn(300)
		w.extra += fmt.Sprintf("kv_layers:\n"+
			"- {count: 1, spec: sliding_window, sliding_window: %d, num_kv_heads: 1, head_size: 64}\n"+
			"- {count: 1, spec: sliding_window, sliding_window: %d, num_kv_heads: 1, head_size: 64}\n"+
			"- {count: 1, spec: full, num_kv_heads: 1, head_size: 64}\n", a, b)
		w.name += fmt.Sprintf("-windows%d,%d", a, b)
		more(3)
	}
	return w
}

// TestDeltaPathDifferentialUnderPipelineStages is the same law under pipeline stages, whose batches
// rotate through lanes (engine.SteadyDelta.Lane): one-token decoders and drafters alike, each
// drafter's acceptance carry its own whatever lanes its verifies ran in. Steady drafters must
// have run in a pipeline, and decodes without the per-request body.
func TestDeltaPathDifferentialUnderPipelineStages(t *testing.T) {
	seeds := 96
	if testing.Short() {
		seeds = 24
	}
	var quiet, drafters atomic.Int64
	alphas := []float64{0, 0.35, 0.7, 1}
	t.Run("seeds", func(t *testing.T) {
		for seed := int64(1); seed <= int64(seeds); seed++ {
			t.Run(strconv.FormatInt(seed, 10), func(t *testing.T) {
				t.Parallel()
				w := genDeltaWorkload(seed)
				stages := 2 + seed%3
				w.name += fmt.Sprintf("-pp%d", stages)
				if strings.Contains(w.extra, "enable_chunked_prefill: false") {
					return // the engine refuses pipeline stages with chunked prefill off
				}
				// A pipeline runs under async scheduling only (the engine refuses it off).
				w.extra = strings.Replace(w.extra, "async_scheduling: false", "async_scheduling: true", 1) +
					fmt.Sprintf("pipeline_parallel_size: %d\n", stages)
				q, d := lockstep(t, w, alphas[(seed/3)%4])
				quiet.Add(int64(q))
				drafters.Add(int64(d))
			})
		}
	})
	if quiet.Load() == 0 {
		t.Fatal("no decode of a pipelined engine ran on the event-driven path")
	}
	if drafters.Load() == 0 {
		t.Fatal("no steady drafter ran under pipeline stages")
	}
}

// TestDeltaPathDifferential is the event-driven decode path's evidence (RFC H3): randomized
// workloads and KV configurations -- down to preemption pressure, with prefix caching, chunked
// prefill, the priority policy, async scheduling and speculative decoding -- run on the per-step
// engine and on the delta engine side by side, and every schedule and completion must agree on
// every decision and every block. A pass must reach the path: some decodes must have run without
// the per-request body.
func TestDeltaPathDifferential(t *testing.T) {
	seeds := 400
	if testing.Short() {
		seeds = 60
	}
	var quiet, uncached, drafters atomic.Int64
	alphas := []float64{0, 0.35, 0.7, 1}
	t.Run("seeds", func(t *testing.T) {
		for seed := int64(1); seed <= int64(seeds); seed++ {
			t.Run(strconv.FormatInt(seed, 10), func(t *testing.T) {
				t.Parallel()
				w := genDeltaWorkload(seed)
				q, d := lockstep(t, w, alphas[seed%4])
				quiet.Add(int64(q))
				drafters.Add(int64(d))
				if strings.Contains(w.extra, "enable_prefix_caching: false") {
					uncached.Add(int64(q))
				}
			})
		}
	})
	if quiet.Load() == 0 {
		t.Fatal("no decode ran on the event-driven path")
	}
	if uncached.Load() == 0 {
		t.Fatal("no decode ran on the event-driven path with prefix caching off")
	}
	if drafters.Load() == 0 {
		t.Fatal("no verify ran as a steady drafter")
	}
}

// TestDeltaPathKeepsTheEngineContract runs the contract's laws (enginetest.TestEngine) on the
// delta engine read back in full.
func TestDeltaPathKeepsTheEngineContract(t *testing.T) {
	seeds := 60
	if testing.Short() {
		seeds = 15
	}
	for seed := int64(2000); seed < 2000+int64(seeds); seed++ {
		w := genDiffWorkload(seed)
		newEngine := build(t, w.extra)
		enginetest.TestEngine(t, func() (engine.Engine, error) {
			e, err := newEngine()
			if err != nil {
				return nil, err
			}
			return &fullOfDelta{Engine: e.(*Engine)}, nil
		}, w.arrivals, w.opt)
	}
}

// An engine driven by deltas refuses the full methods, and one driven in full refuses deltas.
func TestDeltaAndFullDoNotMix(t *testing.T) {
	newEngine := build(t, "")
	e1, _ := newEngine()
	if _, err := e1.(*Engine).ScheduleDelta(0); err != nil {
		t.Fatal(err)
	}
	if _, err := e1.Schedule(0); err == nil {
		t.Error("Schedule after ScheduleDelta")
	}
	e2, _ := newEngine()
	_ = e2.Add(req("a", 4, 4), 0)
	if _, err := e2.Schedule(0); err != nil {
		t.Fatal(err)
	}
	if _, err := e2.(*Engine).ScheduleDelta(0); err == nil {
		t.Error("ScheduleDelta after Schedule")
	}
}

// specDeltaWorkload is genDeltaWorkload with speculation always on (chunked prefill on, which the
// engine needs for it) and, for half the seeds, a token budget of a few verifies, so some verifies
// are cut short (listed, fewer drafts) between steady ones and others wait a step.
func specDeltaWorkload(seed int64) diffWorkload {
	w := genDeltaWorkload(seed)
	rng := rand.New(rand.NewSource(seed * 104729))
	w.extra = strings.Replace(w.extra, "enable_chunked_prefill: false\n", "", 1)
	k := 1 + rng.Intn(4)
	if at := strings.Index(w.extra, "speculative_config:"); at >= 0 {
		end := at + strings.IndexByte(w.extra[at:], '\n') + 1
		w.extra = w.extra[:at] + w.extra[end:]
	}
	w.extra += fmt.Sprintf("speculative_config: {method: eagle3, num_speculative_tokens: %d}\n", k)
	if seed%2 == 0 {
		// vLLM refuses a budget below max_num_seqs: fewer seats, so the budget binds.
		var seqs int
		if _, err := fmt.Sscanf(w.extra[strings.Index(w.extra, "max_num_seqs: "):], "max_num_seqs: %d", &seqs); err != nil {
			panic(err)
		}
		seqs = min(seqs, 1+rng.Intn(3*(1+k)))
		set := func(key string, v int) {
			at := strings.Index(w.extra, key+": ")
			end := at + strings.IndexByte(w.extra[at:], '\n') + 1
			w.extra = w.extra[:at] + fmt.Sprintf("%s: %d\n", key, v) + w.extra[end:]
		}
		set("max_num_seqs", seqs)
		set("max_num_batched_tokens", max(seqs, (1+k)*(1+rng.Intn(4))+rng.Intn(1+k)))
	}
	w.name += fmt.Sprintf("-spec%d", k)
	return w
}

// TestDeltaPathDifferentialUnderSpeculation is the steady drafters' evidence (RFC section 5, A4):
// GIVEN generated speculative workloads, some under a token budget of a few verifies, at
// acceptance rates 0, 0.35, 0.7 and 1
// WHEN the per-step engine (told every verify's count) and the delta engine (told the listed
// counts and the rule, its verifies stated as steady drafters) run side by side
// THEN every batch, result, block and metric agrees at every step; no drafter re-joins but at its
// first stay under async scheduling, and no live emitting drafter is left uncovered. The delta
// engine's scheduler runs the event-driven path (sched.quietVerify), the reference's the body.
func TestDeltaPathDifferentialUnderSpeculation(t *testing.T) {
	seeds := 160
	if testing.Short() {
		seeds = 40
	}
	var draftersN, quietN, refusedN atomic.Int64
	t.Run("seeds", func(t *testing.T) {
		for seed := int64(1); seed <= int64(seeds); seed++ {
			t.Run(strconv.FormatInt(seed, 10), func(t *testing.T) {
				t.Parallel()
				w := specDeltaWorkload(seed)
				if _, err := build(t, w.extra)(); err != nil {
					refusedN.Add(1)
					return // a configuration the engine refuses
				}
				q, d := lockstep(t, w, []float64{0, 0.35, 0.7, 1}[(seed/2)%4])
				draftersN.Add(int64(d))
				quietN.Add(int64(q))
			})
		}
	})
	drafters, quiet, refused := int(draftersN.Load()), int(quietN.Load()), int(refusedN.Load())
	if drafters == 0 {
		t.Fatal("no verify ran as a steady drafter")
	}
	if quiet == 0 {
		t.Fatal("no verify ran on the event-driven path (sched.quietVerify)")
	}
	if refused > seeds/10 {
		t.Fatalf("%d of %d configurations refused: the generator does not reach the engine", refused, seeds)
	}
	t.Logf("%d steady drafters, %d verifies scheduled without the body, %d of %d configurations refused", drafters, quiet, refused, seeds)
}
