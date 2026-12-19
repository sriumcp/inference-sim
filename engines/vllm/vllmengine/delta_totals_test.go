// Original to blis-vllm.

package vllmengine

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// TestDeltaBatchesPriceAsTheirFullForms is the delta path's pricing law (RFC H4) on the real cost
// model: on every test scenario whose engine offers deltas (engine.DeltaGate), a full engine and a
// delta engine run the same generated workload in lockstep, and at every step the delta batch --
// its steady decoders stated only by their running totals -- is priced exactly as the full batch:
// the same step time, the same class times, the same FLOPs. The full forms of the batches and
// results agree too. A scenario whose engine declines deltas must say why by its configuration;
// at least one scenario must price steady decoders.
func TestDeltaBatchesPriceAsTheirFullForms(t *testing.T) {
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	Register()
	priced := 0
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".yaml") {
			continue
		}
		t.Run(name, func(t *testing.T) {
			spec := engine.Spec{Kind: "vllm", UpstreamVersion: "0.35.0+3b3ffc977c2a", Roots: roots(t, name)}
			ref, err := engine.New(spec)
			if err != nil {
				t.Skipf("the scenario builds no engine alone: %v", err)
			}
			del, _ := engine.New(spec)
			ds, dc, err := engine.Deltas(del)
			if err != nil {
				t.Fatal(err)
			}
			if ds == nil {
				t.Skip("the engine declines deltas for this configuration")
			}
			priced += lockstepPrices(t, ref, del, ds, dc, int64(len(name)))
		})
	}
	if priced == 0 {
		t.Fatal("no scenario priced a steady decoder from totals")
	}
}

// lockstepPrices drives ref in full and del by deltas on one generated workload and compares
// each step's prices and full forms; it returns how many steps stated steady decoders.
func lockstepPrices(t *testing.T, ref, del engine.Engine, ds engine.DeltaScheduler, dc engine.DeltaCompleter, seed int64) int {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	type arrival struct {
		at engine.Time
		r  engine.Request
	}
	var arr []arrival
	at := engine.Time(0)
	for i := range 24 {
		r := engine.Request{ID: fmt.Sprintf("r%02d", i), Prompt: make([]int32, 1+rng.Intn(3000)), Output: make([]int32, 1+rng.Intn(120))}
		for j := range r.Prompt {
			r.Prompt[j] = int32(1 + rng.Intn(30000))
		}
		arr = append(arr, arrival{at, r})
		at += engine.Time(rng.Intn(20000))
	}
	var tracker engine.SteadyTracker
	type flight struct {
		id     engine.BatchID
		end    engine.Time
		steady []string
	}
	var q []flight
	now, next, steadySteps := engine.Time(0), 0, 0
	for step := 0; step < 100000; step++ {
		for next < len(arr) && arr[next].at <= now {
			e1, e2 := ref.Add(arr[next].r, now), del.Add(arr[next].r, now)
			if (e1 == nil) != (e2 == nil) {
				t.Fatalf("Add %s: %v vs %v", arr[next].r.ID, e1, e2)
			}
			next++
		}
		for {
			b1, err1 := ref.Schedule(now)
			raw, err2 := ds.ScheduleDelta(now)
			if (err1 == nil) != (err2 == nil) {
				t.Fatalf("at %d: schedule %v vs %v", now, err1, err2)
			}
			if err1 != nil {
				if !errors.Is(err1, engine.ErrNoCapacity) {
					t.Fatalf("at %d: %v", now, err1)
				}
				break
			}
			full, steady, err := tracker.Batch(raw)
			if err != nil {
				t.Fatalf("at %d: %v", now, err)
			}
			if !reflect.DeepEqual(sortedReqs(b1), sortedReqs(full)) {
				t.Fatalf("at %d: batches differ\nfull  %+v\ndelta %+v", now, b1, full)
			}
			if b1.Empty() {
				break
			}
			if raw.Steady != nil && raw.Steady.Count > 0 {
				steadySteps++
			}
			p1, c1 := ref.(engine.ClassPriced).StepTimeClasses(b1)
			p2, c2 := del.(engine.ClassPriced).StepTimeClasses(raw)
			if p1 != p2 || !reflect.DeepEqual(c1, c2) || ref.StepTime(b1) != del.StepTime(raw) {
				t.Fatalf("at %d: priced %d %v in full, %d %v from totals (%d steady)", now, p1, c1, p2, c2, raw.Steady.Count)
			}
			if f1, f2 := ref.(engine.Flopped).StepFLOPs(b1), del.(engine.Flopped).StepFLOPs(raw); f1 != f2 {
				t.Fatalf("at %d: %v FLOPs in full, %v from totals", now, f1, f2)
			}
			q = append(q, flight{b1.ID, now + p1, steady})
		}
		if len(q) == 0 {
			if next >= len(arr) {
				wake, ok := ref.NextWake(now)
				if !ok {
					break
				}
				now = wake
				continue
			}
			now = arr[next].at
			continue
		}
		f := q[0]
		q = q[1:]
		now = max(now, f.end)
		r1, err1 := ref.Complete(f.id, engine.Outcome{}, now)
		raw, err2 := dc.CompleteDelta(f.id, engine.Outcome{}, now)
		if err1 != nil || err2 != nil {
			t.Fatalf("at %d: complete %v vs %v", now, err1, err2)
		}
		r2, err := tracker.Result(f.steady, raw)
		if err != nil {
			t.Fatalf("at %d: %v", now, err)
		}
		if !reflect.DeepEqual(emittedOf(r1), emittedOf(r2)) || len(r1.Finished) != len(r2.Finished) {
			t.Fatalf("at %d: results differ\nfull  %+v\ndelta %+v", now, r1, r2)
		}
	}
	return steadySteps
}

func sortedReqs(b engine.Batch) []engine.Scheduled {
	if len(b.Reqs) == 0 {
		return nil
	}
	out := slices.Clone(b.Reqs)
	slices.SortFunc(out, func(x, y engine.Scheduled) int { return strings.Compare(x.ID, y.ID) })
	return out
}

func emittedOf(r engine.Result) map[string]int {
	if len(r.Emitted) == 0 {
		return nil
	}
	return r.Emitted
}
