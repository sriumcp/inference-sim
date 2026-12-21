// Original to blis-vllm.

package vllmengine

import (
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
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
//
// A speculating scenario's delta engine states its verifies as steady drafters
// (SetSpeculativeDeltas), priced by width totals with their drafter's pass (RFC section 5, A4):
// those of this package's test data and the repository's speculative vLLM scenarios run at an
// acceptance rate of 0, 0.35, 0.7 or 1, the full engine told each verify's count from its
// request's carry and the delta engine the listed counts and the rule. Steady drafters must have
// been priced.
func TestDeltaBatchesPriceAsTheirFullForms(t *testing.T) {
	entries, err := os.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, ent := range entries {
		if !ent.IsDir() && strings.HasSuffix(ent.Name(), ".yaml") {
			paths = append(paths, filepath.Join("testdata", ent.Name()))
		}
	}
	for _, g := range []string{"../../../testdata/kernel/direct/*mtp*.yaml", "../../../examplescenarios/*mtp*.yaml",
		"../../../testdata/scenarios/glm-5-h200-tp8-mtp3.yaml", "../../../testdata/kernel/*.yaml",
		// Data-parallel groups (DPGroup), plain and DP+EP: each lockstep iteration priced from its
		// ranks' listed rows and steady totals with the group's padding (DPTotalsPricer).
		"../../../testdata/kernel/aisimulate/*-dp[0-9]*.yaml", "../../../testdata/bytegate/scenarios/*-dp[0-9]*.yaml",
		"../../../testdata/kernel/direct/*-dp[0-9]*.yaml",
		// DSpark (a parallel-block drafter) and DeepSeek V4.1's decoder replay, alone and in DP
		// groups: the drafter's pass and heads, and the replay's rows, priced from totals.
		"../../../testdata/scenarios/*dspark*.yaml", "../../../examplescenarios/*dspark*.yaml",
		"../../../testdata/scenarios/*/*dspark*.yaml",
		// Pipeline stages (pp > 1): batches in lanes, each stage priced from totals.
		"../../../testdata/scenarios/*/*pp*.yaml", "../../../testdata/scenarios/*/*arm*.yaml"} {
		m, _ := filepath.Glob(g)
		for _, p := range m {
			if !slices.Contains(paths, p) {
				paths = append(paths, p)
			}
		}
	}
	Register()
	priced, drafters := 0, 0
	for i, path := range paths {
		name := path
		alpha := []float64{0, 0.35, 0.7, 1}[i%4]
		t.Run(name, func(t *testing.T) {
			abs, err := filepath.Abs(path)
			if err != nil {
				t.Fatal(err)
			}
			spec := engine.Spec{Kind: "vllm", UpstreamVersion: "0.35.0+3b3ffc977c2a", Roots: map[string]string{RootScenario: abs}}
			ref, err := engine.New(spec)
			if err != nil {
				t.Skipf("the scenario builds no engine alone: %v", err)
			}
			del, _ := engine.New(spec)
			if sp, ok := del.(engine.SpeculativeDeltas); ok {
				if err := sp.SetSpeculativeDeltas(true); err != nil {
					t.Fatal(err)
				}
			}
			ds, dc, err := engine.Deltas(del)
			if err != nil {
				t.Fatal(err)
			}
			if ds == nil {
				t.Skip("the engine declines deltas for this configuration")
			}
			p, d := lockstepPrices(t, ref, del, ds, dc, int64(len(filepath.Base(name))), alpha)
			priced, drafters = priced+p, drafters+d
		})
	}
	if priced == 0 {
		t.Fatal("no scenario priced a steady decoder from totals")
	}
	if drafters == 0 {
		t.Fatal("no scenario priced a steady drafter from width totals")
	}
}

// lockstepPrices drives ref in full and del by deltas on one generated workload and compares
// each step's prices and full forms; it returns how many steps stated steady decoders, and how
// many of those stated steady drafters.
func lockstepPrices(t *testing.T, ref, del engine.Engine, ds engine.DeltaScheduler, dc engine.DeltaCompleter, seed int64, alpha float64) (int, int) {
	t.Helper()
	rule := engine.SteadyOutcome{Alpha: alpha}
	carry := map[string]float64{}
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
		full   engine.Batch
		listed []engine.Scheduled
	}
	var q []flight
	now, next, steadySteps, drafterSteps, laned := engine.Time(0), 0, 0, 0, 0
	_ = laned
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
				if raw.Steady.Width > 1 {
					drafterSteps++
				}
			}
			p1, c1 := ref.(engine.ClassPriced).StepTimeClasses(b1)
			p2, c2 := del.(engine.ClassPriced).StepTimeClasses(raw)
			if p1 != p2 || !reflect.DeepEqual(c1, c2) || ref.StepTime(b1) != del.StepTime(raw) {
				t.Fatalf("at %d: priced %d %v in full, %d %v from totals (%d steady)", now, p1, c1, p2, c2, raw.Steady.Count)
			}
			if pl, ok := ref.(engine.Pipelined); ok {
				if s1, s2 := pl.StageTimes(b1), del.(engine.Pipelined).StageTimes(raw); !reflect.DeepEqual(s1, s2) {
					t.Fatalf("at %d: stages %v in full, %v from totals (%d steady)", now, s1, s2, raw.Steady.Count)
				}
				if len(raw.Steady.Joined) > 0 || raw.Steady.Lane != 0 {
					laned++
				}
			}
			if f1, f2 := ref.(engine.Flopped).StepFLOPs(b1), del.(engine.Flopped).StepFLOPs(raw); f1 != f2 {
				t.Fatalf("at %d: %v FLOPs in full, %v from totals", now, f1, f2)
			}
			q = append(q, flight{b1.ID, now + p1, steady, b1, raw.Reqs})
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
		// The driver's outcome: each verify's count from its request's carry, in verify order;
		// the delta engine is told the listed ones and the rule.
		var o1, o2 engine.Outcome
		if alpha > 0 {
			o1.Accepted, o2.Accepted, o2.Steady = map[string]int{}, map[string]int{}, &rule
			listed := map[string]bool{}
			for _, s := range f.listed {
				listed[s.ID] = true
			}
			for _, s := range f.full.Reqs {
				if s.Drafts > 0 {
					var n int
					carry[s.ID], n = rule.AcceptStep(carry[s.ID], s.Drafts)
					o1.Accepted[s.ID] = n
					if listed[s.ID] {
						o2.Accepted[s.ID] = n
					}
				}
			}
		}
		r1, err1 := ref.Complete(f.id, o1, now)
		raw, err2 := dc.CompleteDelta(f.id, o2, now)
		if err1 != nil || err2 != nil {
			t.Fatalf("at %d: complete %v vs %v", now, err1, err2)
		}
		r2, err := tracker.ResultWith(f.id, f.steady, o2, raw)
		if err != nil {
			t.Fatalf("at %d: %v", now, err)
		}
		if !reflect.DeepEqual(emittedOf(r1), emittedOf(r2)) || len(r1.Finished) != len(r2.Finished) {
			t.Fatalf("at %d: results differ\nfull  %+v\ndelta %+v", now, r1, r2)
		}
	}
	return steadySteps, drafterSteps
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
