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
	drafters := 0
	rapid.Check(t, func(rt *rapid.T) {
		drafts := 0
		if rapid.Bool().Draw(rt, "speculative") {
			drafts = rapid.IntRange(1, 4).Draw(rt, "drafts")
		}
		cfg := enginetest.FIFOConfig{MaxRunning: rapid.IntRange(1, 6).Draw(rt, "running"),
			TokenBudget: rapid.IntRange(1+drafts, 64).Draw(rt, "budget"), InFlight: rapid.IntRange(1, 2).Draw(rt, "inFlight"),
			StepBaseUs: int64(rapid.IntRange(1, 50).Draw(rt, "base")), StepPerTokenUs: int64(rapid.IntRange(0, 3).Draw(rt, "perToken")),
			Drafts: drafts}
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
			StreamInterval: rapid.IntRange(0, 12).Draw(rt, "streamInterval")}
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
