package sim

import (
	"fmt"
	"reflect"
	"testing"

	"pgregory.net/rapid"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// halfDelta implements only ScheduleDelta, which the driver refuses at construction.
type halfDelta struct{ *enginetest.FIFO }

func (h halfDelta) ScheduleDelta(now engine.Time) (engine.Batch, error) { return h.Schedule(now) }

func TestEngineDriver_RefusesHalfTheDeltaCapability(t *testing.T) {
	f, err := enginetest.NewFIFO(enginetest.FIFOConfig{MaxRunning: 1, TokenBudget: 8, StepBaseUs: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if recover() == nil {
			t.Fatal("the driver took an engine with ScheduleDelta and no CompleteDelta")
		}
	}()
	NewEngineDriver(halfDelta{f}, EngineDriverConfig{Horizon: 1 << 40})
}

// A driver drives an engine that states deltas exactly as it drives the same engine through its
// full methods (RFC H2): every request's TTFT, ITL, client chunks and completion, and every
// metric, are the same, over generated workloads, batch queues and driver settings, the client's
// stream interval among them (grouped delivery of steady decoders' tokens, written at settle).
//
// Under speculation (drafts above zero, any acceptance rate in [0, 1]) the engine states its
// verifies as steady drafters (SteadyDelta.Width, RFC section 5, A4): the driver opts in, walks
// only the listed rows in the outcome, states the rule for the rest, and writes each covered
// drafter's verify as one token plus the drafts its own carry accepts. Steady drafters must have
// run, or the law was not exercised.
func TestEngineDriver_DeltaEngineRunsAsItsFullForm(t *testing.T) {
	drafters, laned, lanedDrafters := 0, 0, 0
	rapid.Check(t, func(rt *rapid.T) {
		drafts := 0
		if rapid.Bool().Draw(rt, "speculative") {
			drafts = rapid.IntRange(1, 4).Draw(rt, "drafts")
		}
		cfg := enginetest.FIFOConfig{MaxRunning: rapid.IntRange(1, 6).Draw(rt, "running"),
			TokenBudget: rapid.IntRange(1+drafts, 64).Draw(rt, "budget"), InFlight: rapid.IntRange(1, 2).Draw(rt, "inFlight"),
			StepBaseUs: int64(rapid.IntRange(1, 50).Draw(rt, "base")), StepPerTokenUs: int64(rapid.IntRange(0, 3).Draw(rt, "perToken")),
			Drafts: drafts}
		// Pipeline stages: the engine keeps one batch in flight per stage and states its batches in
		// lanes (SteadyDelta.Lane), each decoder, or drafter, steady against its lane's last.
		if stages := rapid.SampledFrom([]int{0, 0, 2, 3, 4}).Draw(rt, "stages"); stages > 1 {
			cfg.Stages, cfg.InFlight = stages, stages
		}
		// A horizon inside the run ends it with steady decoders mid-run and batches in flight.
		horizon := int64(1 << 40)
		if rapid.Bool().Draw(rt, "cut") {
			horizon = int64(rapid.IntRange(1, 4000).Draw(rt, "horizon"))
		}
		dcfg := EngineDriverConfig{Horizon: horizon,
			OutputTokenProcessingTime: int64(rapid.IntRange(0, 5).Draw(rt, "otp")),
			ResumeGapFromLastToken:    rapid.Bool().Draw(rt, "resumeGap"),
			ApplyAtStepStart:          cfg.InFlight == 1 && rapid.Bool().Draw(rt, "applyAtStart"),
			// 0 and 1 deliver every step; above 1 the client receives groups (vLLM's stream_interval).
			StreamInterval: rapid.IntRange(0, 12).Draw(rt, "streamInterval"), StreamExact: rapid.Bool().Draw(rt, "streamExact")}
		if drafts > 0 {
			dcfg.Acceptance = rapid.SampledFrom([]float64{0, 0.35, 0.5, 0.7, 1, rapid.Float64Range(0, 1).Draw(rt, "alpha")}).Draw(rt, "acceptance")
		}
		type arrival struct {
			at          int64
			prompt, out int
			deadline    int64
		}
		var arr []arrival
		var at int64
		for i, n := 0, rapid.IntRange(1, 10).Draw(rt, "requests"); i < n; i++ {
			at += int64(rapid.IntRange(0, 300).Draw(rt, "gap"))
			a := arrival{at: at, prompt: rapid.IntRange(1, 40).Draw(rt, "prompt"), out: rapid.IntRange(1, 40).Draw(rt, "output")}
			if rapid.IntRange(0, 3).Draw(rt, "timesOut") == 0 {
				// A timeout, often while the request decodes steadily.
				a.deadline = at + int64(rapid.IntRange(1, 3000).Draw(rt, "deadline"))
			}
			arr = append(arr, a)
		}
		run := func(eng engine.Engine) (*EngineDriver, []*Request) {
			d := NewEngineDriver(eng, dcfg)
			var reqs []*Request
			for i, a := range arr {
				r := &Request{ID: fmt.Sprintf("r%02d", i), InputTokens: tokens(a.prompt), OutputTokens: tokens(a.out), ArrivalTime: a.at,
					Deadline: a.deadline}
				reqs = append(reqs, r)
				d.InjectArrival(r)
			}
			d.Run()
			d.Finalize()
			return d, reqs
		}
		full, err := enginetest.NewFIFO(cfg)
		if err != nil {
			rt.Fatal(err)
		}
		inner, err := enginetest.NewDeltaFIFO(cfg)
		if err != nil {
			rt.Fatal(err)
		}
		if rapid.Bool().Draw(rt, "choices") {
			// The engine lists some entries it could state steady, and some results it could cover.
			lk, ek := uint64(rapid.IntRange(2, 6).Draw(rt, "listEvery")), uint64(rapid.IntRange(2, 6).Draw(rt, "exceptEvery"))
			pick := func(k, salt uint64) func(string, engine.BatchID) bool {
				return func(id string, b engine.BatchID) bool {
					h := salt
					for _, c := range id {
						h = h*31 + uint64(c)
					}
					return (h+uint64(b)*7919)%k == 0
				}
			}
			inner.SetChoices(pick(lk, 17), pick(ek, 29))
		}
		delta := &countingDelta{DeltaFIFO: inner}
		df, rf := run(full)
		dd, rd := run(delta)
		drafters += delta.drafters
		if cfg.Stages > 1 && dd.delta.multi {
			laned++
			lanedDrafters += delta.drafters
		}
		if !dd.deltas() || df.deltas() {
			rt.Fatalf("the driver drove the delta engine by deltas: %v, the full engine: %v", dd.deltas(), df.deltas())
		}
		for i := range rf {
			if !reflect.DeepEqual(rf[i], rd[i]) {
				rt.Fatalf("request %s: full %#v, delta %#v", rf[i].ID, *rf[i], *rd[i])
			}
		}
		if !reflect.DeepEqual(df.Metrics, dd.Metrics) {
			rt.Fatalf("metrics differ:\nfull  %+v\ndelta %+v", df.Metrics, dd.Metrics)
		}
	})
	if drafters == 0 {
		t.Fatal("no batch ran steady drafters: the speculative half of the law was not exercised")
	}
	if laned == 0 {
		t.Fatal("no run stated its batches in lanes: the pipeline half of the law was not exercised")
	}
	if lanedDrafters == 0 {
		t.Fatal("no steady drafter ran under pipeline stages: their product was not exercised")
	}
}

// countingDelta counts the steady drafters its batches state.
type countingDelta struct {
	*enginetest.DeltaFIFO
	drafters int
}

func (c *countingDelta) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	b, err := c.DeltaFIFO.ScheduleDelta(now)
	if err == nil && b.Steady != nil && b.Steady.Width > 1 {
		c.drafters += b.Steady.Count
	}
	return b, err
}

// TestEngineDriver_PipelinedDeltaFreesASteadyDecoderItsWait is the pipeline wait's freed-request law
// on the delta path. GIVEN a pipelined engine whose last batches ran one steady decoder that then
// timed out, WHEN another request arrives while the freed one's batch is still in the pipeline,
// THEN the new request's first step does not wait on that batch's token (the runner frees a
// finished request's state), as on the full path: the delta form names a steady decoder by count
// only, and must still see it freed. The arrival times sweep the span the batch is in flight.
func TestEngineDriver_PipelinedDeltaFreesASteadyDecoderItsWait(t *testing.T) {
	t.Run("freed", func(t *testing.T) { pipelinedFreedWait(t, true) })
	t.Run("kept", func(t *testing.T) { pipelinedFreedWait(t, false) })
}

// lastHeavy puts a batch's whole price on the last stage but one tick each on the others, so a
// step's wait on the token of the step pp back (ppWait) binds: the first stage frees long before
// that step leaves the last.
func lastHeavy(st []engine.Duration) []engine.Duration {
	var sum engine.Duration
	for i := range st {
		sum += st[i]
		st[i] = 1
	}
	st[len(st)-1] = sum - engine.Duration(len(st)-1)
	return st
}

type heavyFull struct{ *enginetest.FIFO }

func (h heavyFull) StageTimes(b engine.Batch) []engine.Duration {
	return lastHeavy(h.FIFO.StageTimes(b))
}

type heavyDelta struct{ *enginetest.DeltaFIFO }

func (h heavyDelta) StageTimes(b engine.Batch) []engine.Duration {
	return lastHeavy(h.DeltaFIFO.StageTimes(b))
}

func pipelinedFreedWait(t *testing.T, timeout bool) {
	// One token a batch, so each batch is one request's and the batches rotate through the
	// requests, as a decode-only batch queue does.
	cfg := enginetest.FIFOConfig{MaxRunning: 4, TokenBudget: 1, InFlight: 5, Stages: 3, StepBaseUs: 90, StepPerTokenUs: 1}
	for gap := int64(0); gap < 400; gap += 3 {
		run := func(eng engine.Engine) (*EngineDriver, []*Request) {
			d := NewEngineDriver(eng, EngineDriverConfig{Horizon: 1 << 40})
			var reqs []*Request
			for i, id := range []string{"a", "b", "c"} {
				r := &Request{ID: id, InputTokens: tokens(1), OutputTokens: tokens(120), ArrivalTime: int64(i)}
				if timeout && id == "a" {
					r.Deadline = 3000 + gap
				}
				reqs = append(reqs, r)
				d.InjectArrival(r)
			}
			d.Run()
			d.Finalize()
			return d, reqs
		}
		full, err := enginetest.NewFIFO(cfg)
		if err != nil {
			t.Fatal(err)
		}
		delta, err := enginetest.NewDeltaFIFO(cfg)
		if err != nil {
			t.Fatal(err)
		}
		df, rf := run(heavyFull{full})
		dd, rd := run(heavyDelta{delta})
		if !dd.deltas() || !dd.delta.multi {
			t.Fatalf("gap %d: the delta engine did not state lanes", gap)
		}
		if !reflect.DeepEqual(rf, rd) || !reflect.DeepEqual(df.Metrics, dd.Metrics) {
			t.Fatalf("gap %d: the delta path's run differs from the full path's\nfull  %+v\ndelta %+v", gap, df.Metrics, dd.Metrics)
		}
	}
}

// TestEngineDriver_PipelineWaitReadsSteadyDecodersByCount is the T-pp wait's law (ppWait) for the
// runner steps a delta states by count: a step that ran steady decoders gates the step pp after it
// for as long as one of them is live, and not once every one has been freed (preempted, or finished
// since), as a step listing the same requests does. GIVEN steps of two steady decoders, each a member
// of its lane's stint, THEN freeing one leaves the wait, freeing both lifts it, a request that never
// ran in the step frees nothing of it, and a stint that ended and was written still names its
// members.
func TestEngineDriver_PipelineWaitReadsSteadyDecodersByCount(t *testing.T) {
	newDriver := func() *EngineDriver {
		d := &EngineDriver{reqs: map[string]*driverReq{}, stageFreeAt: make([]int64, 2)}
		d.delta.multi = true
		d.delta.laneOf = []uint8{0, 1, 0, 1}
		for _, id := range []string{"x", "y", "z"} {
			d.reqs[id] = &driverReq{stints: []steadyStint{{from: 0, to: openStint, lane: 0}}}
		}
		// Runner step 0 (lane 0) ran x and y as steady decoders; step 1 (lane 1) ran z.
		d.recentStages = []stagedBatch{{end: 500, steadyN: 2, seq: 0, lane: 0}, {end: 600, steadyN: 1, seq: 1, lane: 1}}
		d.reqs["z"].stints = []steadyStint{{from: 1, to: openStint, lane: 1}}
		return d
	}
	d := newDriver()
	if got := d.ppWait(2); got != 500 {
		t.Fatalf("two live steady decoders: wait %d, want 500", got)
	}
	d.freeSteady("x")
	if got := d.ppWait(2); got != 500 {
		t.Fatalf("one of two freed: wait %d, want 500", got)
	}
	d.freeSteady("z") // ran in the other lane's step only: frees nothing of step 0
	if got := d.ppWait(2); got != 500 {
		t.Fatalf("a request of another step freed: wait %d, want 500", got)
	}
	d.freeSteady("y")
	d.freeSteady("y") // freed twice (preempted, then finished): counted once
	if got := d.ppWait(2); got != 0 {
		t.Fatalf("both freed: wait %d, want 0", got)
	}
	// A stint that ended and was written (settle) is remembered for the wait.
	d = newDriver()
	d.delta.ends = []int{0, 1, 2, 3}
	d.delta.widths = []int32{1, 1, 1, 1}
	d.delta.issued, d.delta.done = 4, 4
	d.reqs["x"].stints[0].to, d.reqs["x"].settled = 2, 2
	d.settle(d.reqs["x"], 4)
	if len(d.reqs["x"].stints) != 0 {
		t.Fatalf("the written stint is kept: %v", d.reqs["x"].stints)
	}
	d.freeSteady("x")
	d.freeSteady("y")
	if got := d.ppWait(2); got != 0 {
		t.Fatalf("members named by a written stint freed: wait %d, want 0", got)
	}
}
