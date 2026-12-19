package enginetest

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// normalized is a trace with each step's requests and emitted order in one order: the full form
// read back from a delta lists a batch's steady decoders after its other requests, and the
// contract leaves a batch's order the engine's (a cost model prices the set, not the sequence).
func normalized(tr Trace) Trace {
	for i := range tr.Steps {
		s := &tr.Steps[i]
		s.Batch.Reqs = slices.Clone(s.Batch.Reqs)
		slices.SortFunc(s.Batch.Reqs, func(a, b engine.Scheduled) int { return strings.Compare(a.ID, b.ID) })
		if len(s.Result.Emitted) > 0 {
			s.Result.EmittedOrder = nil
			for id := range s.Result.Emitted {
				s.Result.EmittedOrder = append(s.Result.EmittedOrder, id)
			}
			slices.Sort(s.Result.EmittedOrder)
		} else {
			s.Result.EmittedOrder, s.Result.Emitted = nil, nil
		}
	}
	return tr
}

func arrivals(t *rapid.T) []Arrival {
	n := rapid.IntRange(1, 12).Draw(t, "requests")
	var out []Arrival
	var at engine.Time
	for i := 0; i < n; i++ {
		at += engine.Time(rapid.IntRange(0, 200).Draw(t, "gap"))
		r := req("r"+string(rune('a'+i)), rapid.IntRange(1, 40).Draw(t, "prompt"), rapid.IntRange(1, 30).Draw(t, "output"))
		out = append(out, Arrival{At: at, Req: r})
	}
	return out
}

// The delta contract's round trip (RFC H2): an engine stated as deltas (Differ) and read back
// (SteadyTracker) runs, step for step, the batches and results its full methods return, and every
// law Drive checks of an engine -- conservation, the wake protocol, the batch queue -- holds of
// the deltas. It runs over generated workloads and FIFO configurations, with one and two batches
// in flight.
func TestDeltasReadBackAsTheFullEngine(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		cfg := FIFOConfig{MaxRunning: rapid.IntRange(1, 6).Draw(rt, "running"),
			TokenBudget: rapid.IntRange(1, 48).Draw(rt, "budget"), InFlight: rapid.IntRange(1, 2).Draw(rt, "inFlight"),
			StepBaseUs: 10, StepPerTokenUs: 1}
		in := arrivals(rt)
		want, err := Drive(func() (engine.Engine, error) { return NewFIFO(cfg) }, in, Options{})
		if err != nil {
			rt.Fatalf("full engine: %v", err)
		}
		got, err := Drive(func() (engine.Engine, error) {
			f, err := NewDeltaFIFO(cfg)
			return &FullOfDeltaFIFO{DeltaFIFO: f}, err
		}, in, Options{})
		if err != nil {
			rt.Fatalf("deltas read back: %v", err)
		}
		if !reflect.DeepEqual(normalized(want), normalized(got)) {
			rt.Fatalf("deltas read back differ from the full engine:\nfull   %+v\ndeltas %+v", want, got)
		}
	})
}

// The differ states real deltas, not full batches in disguise: on a decode-heavy run most of a
// step's requests are steady, so Reqs is shorter than the batch.
func TestDifferStatesSteadyDecoders(t *testing.T) {
	f, err := NewDeltaFIFO(FIFOConfig{MaxRunning: 4, TokenBudget: 64, StepBaseUs: 10})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := f.Add(req("r"+string(rune('a'+i)), 4, 20), 0); err != nil {
			t.Fatal(err)
		}
	}
	maxSteady := 0
	for step := 0; step < 30; step++ {
		b, err := f.ScheduleDelta(engine.Time(step))
		if err != nil || b.Empty() {
			break
		}
		maxSteady = max(maxSteady, b.Steady.Count)
		if _, err := f.CompleteDelta(b.ID, engine.Outcome{}, engine.Time(step)); err != nil {
			t.Fatal(err)
		}
	}
	if maxSteady != 4 {
		t.Fatalf("at most %d steady decoders in a step of four decoding requests", maxSteady)
	}
}

// SteadyTracker refuses a delta that cannot apply to the steady set it holds, naming what is
// wrong; each case is one way an engine's delta could drift from its full batch.
func TestSteadyTrackerRefusesDeltasThatCannotApply(t *testing.T) {
	dec := func(id string, computed int) engine.Scheduled {
		return engine.Scheduled{ID: id, Tokens: 1, Computed: computed, PromptLen: 4}
	}
	start := func() *engine.SteadyTracker {
		var tr engine.SteadyTracker
		if _, _, err := tr.Batch(engine.Batch{ID: 1, Steady: &engine.SteadyDelta{Count: 1, Joined: []engine.Scheduled{dec("a", 5)}}}); err != nil {
			t.Fatal(err)
		}
		return &tr
	}
	for name, d := range map[string]engine.Batch{
		"left unknown":    {ID: 2, Steady: &engine.SteadyDelta{Count: 1, Left: []string{"z"}}},
		"joined twice":    {ID: 2, Steady: &engine.SteadyDelta{Count: 2, Joined: []engine.Scheduled{dec("a", 6)}}},
		"count wrong":     {ID: 2, Steady: &engine.SteadyDelta{Count: 2}},
		"not a decode":    {ID: 2, Steady: &engine.SteadyDelta{Count: 2, Joined: []engine.Scheduled{{ID: "b", Tokens: 2, Computed: 9, PromptLen: 4}}}},
		"inside prompt":   {ID: 2, Steady: &engine.SteadyDelta{Count: 2, Joined: []engine.Scheduled{dec("b", 3)}}},
		"steady listed":   {ID: 2, Reqs: []engine.Scheduled{dec("a", 6)}, Steady: &engine.SteadyDelta{Count: 1}},
		"left unsorted":   {ID: 2, Steady: &engine.SteadyDelta{Count: 0, Left: []string{"b", "a"}}},
		"empty but joins": {ID: 2, Steady: &engine.SteadyDelta{Joined: []engine.Scheduled{dec("b", 5)}}},
	} {
		if _, _, err := start().Batch(d); err == nil {
			t.Errorf("%s: the tracker took the delta", name)
		}
	}
	tr := start()
	full, steady, err := tr.Batch(engine.Batch{ID: 2, Steady: &engine.SteadyDelta{Count: 1}})
	if err != nil || len(full.Reqs) != 1 || full.Reqs[0].Computed != 6 || !reflect.DeepEqual(steady, []string{"a"}) {
		t.Fatalf("a staying decoder: %+v %v %v; want a at computed 6", full, steady, err)
	}
	for name, r := range map[string]engine.Result{
		"covered emitted":  {Emitted: map[string]int{"a": 1}, Steady: &engine.SteadyResult{}},
		"covered first":    {FirstTokens: []string{"a"}, Steady: &engine.SteadyResult{}},
		"covered finished": {Finished: []engine.Finished{{ID: "a"}}, Steady: &engine.SteadyResult{}},
		"except unsorted":  {Steady: &engine.SteadyResult{Except: []string{"b", "a"}}},
	} {
		if _, err := tr.Result(steady, r); err == nil {
			t.Errorf("%s: the tracker took the result", name)
		}
	}
	got, err := tr.Result(steady, engine.Result{Steady: &engine.SteadyResult{}})
	if err != nil || got.Emitted["a"] != 1 || !reflect.DeepEqual(got.EmittedOrder, []string{"a"}) {
		t.Fatalf("a covered decoder reads back as %+v, %v; want one token", got, err)
	}
}
