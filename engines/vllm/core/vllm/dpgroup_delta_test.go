// Original to blis-vllm.

package vllm

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// fullOfDPDelta drives a DPGroup through its deltas under the full methods' names, and counts
// what the deltas stated.
type fullOfDPDelta struct {
	*DPGroup
	read enginetest.FullReader
	// steady counts the steady decoders the iterations stated; sitOuts the steady decoders that
	// left because their rank ran no batch of an issued iteration (Engine.sitOut).
	steady, sitOuts int
}

func (f *fullOfDPDelta) Schedule(now engine.Time) (engine.Batch, error) {
	return f.read.Schedule(dpCounter{f}, now)
}

func (f *fullOfDPDelta) Complete(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	return f.read.Complete(f.DPGroup, id, o, end)
}

// dpCounter is the group's ScheduleDelta, counting steady decoders and sit-outs.
type dpCounter struct{ f *fullOfDPDelta }

func (c dpCounter) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	g := c.f.DPGroup
	b, err := g.ScheduleDelta(now)
	if err != nil || b.Empty() {
		return b, err
	}
	c.f.steady += b.Steady.Count
	it := g.inflight[len(g.inflight)-1]
	for _, id := range b.Steady.Left {
		if r, ok := g.rankOf[id]; ok {
			if _, ran := it.rank[r]; !ran {
				c.f.sitOuts++
			}
		}
	}
	return b, nil
}

// dpKVState is every rank's kvState.
func dpKVState(g *DPGroup) string {
	var b strings.Builder
	for i, r := range g.ranks {
		fmt.Fprintf(&b, "rank %d\n%s\n", i, kvState(r.e))
	}
	return b.String()
}

// dpWorkload is genDeltaWorkload (or, with spec, specDeltaWorkload) as a data-parallel group of
// two to four ranks, sometimes with a prefill schedule interval, and with arrivals thinned or
// burst so ranks run uneven loads and some sit idle.
func dpWorkload(seed int64, spec bool) diffWorkload {
	var w diffWorkload
	if spec {
		w = specDeltaWorkload(seed)
	} else {
		w = genDeltaWorkload(seed)
	}
	rng := rand.New(rand.NewSource(seed * 31337))
	dp := 2 + rng.Intn(3)
	w.extra += fmt.Sprintf("data_parallel_size: %d\n", dp)
	if rng.Intn(3) == 0 {
		w.extra += fmt.Sprintf("prefill_schedule_interval: %d\n", 1+rng.Intn(4))
	}
	if rng.Intn(2) == 0 && len(w.arrivals) > 2 {
		// A burst: every request at the first's instant, the balancer spreading them unevenly.
		for i := range w.arrivals {
			w.arrivals[i].At = w.arrivals[0].At + engine.Time(rng.Intn(3))
		}
		for i := 1; i < len(w.arrivals); i++ {
			w.arrivals[i].At = max(w.arrivals[i].At, w.arrivals[i-1].At)
		}
	}
	w.name += fmt.Sprintf("-dp%d", dp)
	return w
}

// dpLockstep runs the per-step group and the delta group (read back in full) side by side on w and
// compares, at every schedule and every completion, the batch, the result, every rank's blocks,
// counters and running order, and the metrics. It returns the steady decoders stated, the
// sit-outs, and the decodes the ranks' event-driven paths ran without the per-request body.
func dpLockstep(t *testing.T, w diffWorkload, alpha float64) (steady, sitOuts, quiet int, ok bool) {
	t.Helper()
	newEngine := build(t, w.extra)
	mk := func() *DPGroup {
		e, err := newEngine()
		if err != nil {
			return nil
		}
		g, isGroup := e.(*DPGroup)
		if !isGroup {
			t.Fatalf("%s: not a group (%T)", w.name, e)
		}
		g.EnableKVEvents()
		return g
	}
	ref, dg := mk(), mk()
	if ref == nil {
		return 0, 0, 0, false
	}
	if err := dg.SetSpeculativeDeltas(true); err != nil {
		t.Fatal(err)
	}
	rule := engine.SteadyOutcome{Alpha: alpha}
	del := &fullOfDPDelta{DPGroup: dg}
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
			if s1, s2 := dpKVState(ref), dpKVState(dg); s1 != s2 {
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
				if w2, ok2 := dg.NextWake(now); !ok2 || w2 != wake {
					t.Fatalf("%s at %d: wakes differ: %d vs %d,%v", w.name, now, wake, w2, ok2)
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
		if s1, s2 := dpKVState(ref), dpKVState(dg); s1 != s2 {
			t.Fatalf("%s at %d: state after complete differs\nper-step %s\ndelta    %s\n%s", w.name, now, s1, s2, w.extra)
		}
		if m1, m2 := ref.Metrics(now), dg.Metrics(now); !reflect.DeepEqual(m1, m2) {
			t.Fatalf("%s at %d: metrics differ\nper-step %+v\ndelta    %+v\n%s", w.name, now, m1, m2, w.extra)
		}
		for i := range ref.ranks {
			if m1, m2 := ref.RankMetrics(i, now), dg.RankMetrics(i, now); !reflect.DeepEqual(m1, m2) {
				t.Fatalf("%s at %d: rank %d metrics differ", w.name, now, i)
			}
		}
	}
	if next < len(w.arrivals) || len(refQ) > 0 {
		t.Fatalf("%s: lockstep run did not finish", w.name)
	}
	a1, d1 := ref.LockstepSteps()
	if a2, d2 := dg.LockstepSteps(); a1 != a2 || d1 != d2 {
		t.Fatalf("%s: lockstep iterations %d/%d dummy vs %d/%d", w.name, a1, d1, a2, d2)
	}
	for _, r := range dg.ranks {
		quiet += r.e.s.QuietDecodes()
	}
	return del.steady, del.sitOuts, quiet, true
}

// TestDPDeltaPathDifferential is the vLLM DP group's delta evidence (RFC delta-engine-contract,
// vLLM DP):
// GIVEN generated workloads on groups of two to four ranks -- uneven and bursty arrivals, idle
// ranks, KV pressure down to preemption, prefix caching, chunked prefill, the priority policy,
// async scheduling, a prefill schedule interval, and (half the seeds) speculative decoding at
// acceptance 0..1 under budgets of a few verifies
// WHEN the per-step group and the delta group run side by side, pass by pass
// THEN every batch, result, block, running order, metric and wake agrees at every step, and the
// deltas state steady decoders, ranks that sit out, and decodes run on the event-driven path.
func TestDPDeltaPathDifferential(t *testing.T) {
	seeds := 240
	if testing.Short() {
		seeds = 40
	}
	steady, sitOuts, quiet, refused, specSteady := 0, 0, 0, 0, 0
	alphas := []float64{0, 0.35, 0.7, 1}
	var mu sync.Mutex
	t.Run("seeds", func(t *testing.T) { // returns when every parallel seed has ended
		for seed := int64(1); seed <= int64(seeds); seed++ {
			t.Run(fmt.Sprint(seed), func(t *testing.T) {
				t.Parallel()
				spec := seed%2 == 0
				s, so, q, ok := dpLockstep(t, dpWorkload(seed, spec), alphas[(seed/2)%4])
				mu.Lock()
				defer mu.Unlock()
				if !ok {
					refused++
					return
				}
				steady, sitOuts, quiet = steady+s, sitOuts+so, quiet+q
				if spec {
					specSteady += s
				}
			})
		}
	})
	if steady == 0 || specSteady == 0 {
		t.Fatalf("steady decoders %d (speculative %d): the deltas cover nothing", steady, specSteady)
	}
	if sitOuts == 0 {
		t.Fatal("no rank sat out an iteration with steady decoders: the generator does not reach sitOut")
	}
	if quiet == 0 {
		t.Fatal("no decode ran on a rank's event-driven path")
	}
	if refused > seeds/5 {
		t.Fatalf("%d of %d configurations refused", refused, seeds)
	}
	t.Logf("%d steady decoders (%d speculative), %d sit-outs, %d quiet decodes, %d of %d refused", steady, specSteady, sitOuts, quiet, refused, seeds)
}

// TestDPDeltaPathKeepsTheEngineContract runs the contract's laws (enginetest.TestEngine) on the
// delta group read back in full.
func TestDPDeltaPathKeepsTheEngineContract(t *testing.T) {
	seeds := 40
	if testing.Short() {
		seeds = 10
	}
	for seed := int64(3000); seed < 3000+int64(seeds); seed++ {
		w := dpWorkload(seed, false)
		newEngine := build(t, w.extra)
		if _, err := newEngine(); err != nil {
			continue
		}
		enginetest.TestEngine(t, func() (engine.Engine, error) {
			e, err := newEngine()
			if err != nil {
				return nil, err
			}
			return &fullOfDPDelta{DPGroup: e.(*DPGroup)}, nil
		}, w.arrivals, w.opt)
	}
}

// GIVEN a two-rank group driven by deltas, with one request on each rank decoding steadily
// WHEN the rank-1 request finishes and rank 1 has nothing left to run while rank 0 keeps decoding
// THEN rank 0's decoder stays steady and the group's iteration states no Left for it; and when
// a rank runs no batch of an issued iteration its steady decoders are stated Left (sitOut) and
// listed in its next batch, never steady against a batch that did not run them.
func TestDPDeltaRankThatSitsOutListsItsDecodersNext(t *testing.T) {
	src := "block_size: 4\nmax_num_seqs: 4\nmax_num_batched_tokens: 64\nmax_model_len: 256\nnum_gpu_blocks: 80\n" +
		"async_scheduling: false\npipeline_parallel_size: 1\ndata_parallel_size: 2\n"
	e, err := build(t, src)()
	if err != nil {
		t.Fatal(err)
	}
	g := e.(*DPGroup)
	_ = g.Add(req("a", 8, 40), 0)
	_ = g.Add(req("b", 8, 40), 0)
	if g.rankOf["a"] == g.rankOf["b"] {
		t.Fatal("both requests on one rank")
	}
	now := engine.Time(0)
	run := func() engine.Batch {
		t.Helper()
		b, err := g.ScheduleDelta(now)
		if err != nil {
			t.Fatal(err)
		}
		if !b.Empty() {
			now += 10
			if _, err := g.CompleteDelta(b.ID, engine.Outcome{}, now); err != nil {
				t.Fatal(err)
			}
		}
		return b
	}
	for i := 0; i < 4; i++ {
		run()
	}
	b := run()
	if b.Steady.Count != 2 || len(b.Reqs) != 0 {
		t.Fatalf("two steady decoders expected, got %+v", b)
	}
	// Abort b: its rank has nothing left to run, and b leaves the steady set.
	rb := g.rankOf["b"]
	if err := g.Finish("b", engine.FinishAbort, now); err != nil {
		t.Fatal(err)
	}
	b = run()
	if b.Steady.Count != 1 || len(b.Steady.Left) != 1 || b.Steady.Left[0] != "b" {
		t.Fatalf("after b's abort: %+v %+v", b, b.Steady)
	}
	// Now make rank of a sit out directly: sitOut states its decoder Left and the next batch lists it.
	ra := g.rankOf["a"]
	if ra == rb {
		t.Fatal("ranks")
	}
	left := g.ranks[ra].e.sitOut()
	if len(left) != 1 || left[0] != "a" {
		t.Fatalf("sitOut = %v, want [a]", left)
	}
	b = run()
	if b.Steady.Count != 0 || len(b.Reqs) != 1 || b.Reqs[0].ID != "a" {
		t.Fatalf("the batch after a sit-out lists a: %+v %+v", b.Reqs, b.Steady)
	}
	b = run()
	if b.Steady.Count != 1 || len(b.Steady.Joined) != 1 || b.Steady.Joined[0].ID != "a" {
		t.Fatalf("a joins the batch after: %+v %+v", b.Reqs, b.Steady)
	}
}

// GIVEN rank totals of steady decoders
// WHEN they are merged for the group's FLOPs
// THEN every integer term is the sum of the ranks' and the longest context the largest.
func TestDPMergedTotalsAreTheRanksSums(t *testing.T) {
	bounds := []kernel.DecodeBound{{Entry: 4}, {Entry: 1, Cap: 10}}
	var a, b kernel.DecodeTotals
	for _, c := range []int{3, 17, 40} {
		a.Add(c, bounds)
	}
	for _, c := range []int{5, 90} {
		b.Add(c, bounds)
	}
	var want kernel.DecodeTotals
	for _, c := range []int{3, 17, 40, 5, 90} {
		want.Add(c, bounds)
	}
	got := mergedTotals([]*kernel.DecodeTotals{&a, nil, &b})
	if !reflect.DeepEqual(*got, want) {
		t.Fatalf("merged %+v, want %+v", *got, want)
	}
	if mergedTotals([]*kernel.DecodeTotals{nil, {}}) != nil {
		t.Fatal("no steady decoders merge to nil")
	}
}
