// Original to blis-vllm.

package vllm

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// fullOfDelta drives an Engine through its deltas under the full methods' names.
type fullOfDelta struct {
	*Engine
	read enginetest.FullReader
}

func (f *fullOfDelta) Schedule(now engine.Time) (engine.Batch, error) {
	return f.read.Schedule(f.Engine, now)
}
func (f *fullOfDelta) Complete(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	return f.read.Complete(f.Engine, id, o, end)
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
func lockstep(t *testing.T, w diffWorkload) int {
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
	del := &fullOfDelta{Engine: dEng}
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
		var o engine.Outcome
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
	}
	if next < len(w.arrivals) || len(refQ) > 0 {
		t.Fatalf("%s: lockstep run did not finish", w.name)
	}
	return dEng.s.QuietDecodes()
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
	quiet := 0
	for seed := int64(1); seed <= int64(seeds); seed++ {
		quiet += lockstep(t, genDeltaWorkload(seed))
	}
	if quiet == 0 {
		t.Fatal("no decode ran on the event-driven path")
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
