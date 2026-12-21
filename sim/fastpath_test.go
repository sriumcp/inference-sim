package sim

import (
	"fmt"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/enginetest"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// unstatedGate declines deltas and states no reason: a DeltaRefuser whose DeltaRefusal says
// nothing.
type unstatedGate struct{ *enginetest.DeltaFIFO }

func (unstatedGate) DeltaReady() bool     { return false }
func (unstatedGate) DeltaRefusal() string { return "" }

func fastPathRun(t *testing.T, eng engine.Engine, within WindowGate) *EngineDriver {
	t.Helper()
	d := NewEngineDriver(eng, EngineDriverConfig{Horizon: 1 << 40})
	for i := range 6 {
		d.InjectArrival(&Request{ID: fmt.Sprintf("r%d", i), InputTokens: tokens(8 + i), OutputTokens: tokens(20 + 3*i), ArrivalTime: int64(40 * i)})
	}
	if within == nil {
		d.Run()
	} else {
		for d.HasPendingEvents() {
			d.ProcessNextEventWithin(within)
		}
	}
	d.Finalize()
	return d
}

func fifoCfg(stages int) enginetest.FIFOConfig {
	return enginetest.FIFOConfig{MaxRunning: 4, TokenBudget: 32, StepBaseUs: 5, StepPerTokenUs: 1, Stages: stages, InFlight: max(stages, 1)}
}

// TestFastPath_StepsAndRefusals is the driver's step accounting. GIVEN one workload, WHEN it runs
// on an engine with no delta capability, on its delta form, on a delta engine split into pipeline
// stages, and on one that declines without saying why, THEN the delta form issues every pass the
// full form does as a delta and states no refusal; the others issue full passes only, and each
// states its reason: the host's for no capability, the engine's own for stages, and the host's
// "unstated" for a gate with no reason. No fallback is silent.
func TestFastPath_StepsAndRefusals(t *testing.T) {
	full, err := enginetest.NewFIFO(fifoCfg(0))
	if err != nil {
		t.Fatal(err)
	}
	delta, err := enginetest.NewDeltaFIFO(fifoCfg(0))
	if err != nil {
		t.Fatal(err)
	}
	staged, err := enginetest.NewDeltaFIFO(fifoCfg(2))
	if err != nil {
		t.Fatal(err)
	}
	staged2, err := enginetest.NewDeltaFIFO(fifoCfg(2))
	if err != nil {
		t.Fatal(err)
	}
	staged3, err := enginetest.NewDeltaFIFO(fifoCfg(2))
	if err != nil {
		t.Fatal(err)
	}
	// A delta engine split into pipeline stages states its batches in lanes: every pass is a delta.
	stagedFull, err := enginetest.NewFIFO(fifoCfg(2))
	if err != nil {
		t.Fatal(err)
	}
	sf, sd := fastPathRun(t, stagedFull, nil).FastPath(), fastPathRun(t, staged, nil).FastPath()
	if sd.DeltaSteps != sf.FullSteps || sd.FullSteps != 0 || len(sd.Refusals) != 0 {
		t.Fatalf("staged: %d delta/%d full steps and refusals %v, the full engine %d steps", sd.DeltaSteps, sd.FullSteps, sd.Refusals, sf.FullSteps)
	}
	fr := fastPathRun(t, full, nil).FastPath()
	dr := fastPathRun(t, delta, nil).FastPath()
	if fr.FullSteps == 0 || fr.DeltaSteps != 0 || dr.DeltaSteps != fr.FullSteps || dr.FullSteps != 0 {
		t.Fatalf("steps: full engine %d full/%d delta, delta engine %d full/%d delta", fr.FullSteps, fr.DeltaSteps, dr.FullSteps, dr.DeltaSteps)
	}
	if len(dr.Refusals) != 0 {
		t.Fatalf("the delta engine states refusals %v", dr.Refusals)
	}
	for name, c := range map[string]struct {
		r    FastPathReport
		want string
	}{
		"no capability": {fr, engine.RefusalNoCapability},
		"stated":        {fastPathRun(t, statedGate{staged3}, nil).FastPath(), statedGateReason},
		"unstated":      {fastPathRun(t, unstatedGate{staged2}, nil).FastPath(), engine.RefusalUnstated},
	} {
		if c.r.DeltaSteps != 0 || c.r.FullSteps == 0 {
			t.Errorf("%s: %d delta, %d full steps", name, c.r.DeltaSteps, c.r.FullSteps)
		}
		if len(c.r.Refusals) != 1 || c.r.Refusals[c.want] != 1 {
			t.Errorf("%s: refusals %v, want {%q: 1}", name, c.r.Refusals, c.want)
		}
	}
}

// statedGate is a delta engine that declines for a reason it states.
type statedGate struct{ *enginetest.DeltaFIFO }

const statedGateReason = "test: a configuration the engine states no deltas for"

func (statedGate) DeltaReady() bool     { return false }
func (statedGate) DeltaRefusal() string { return statedGateReason }

// TestFastPath_EveryWindowEndsForAReason is the window accounting's conservation law. GIVEN a run
// stepped by ProcessNextEventWithin under a host gate that allows some events and refuses others,
// THEN every window opened is ended exactly once for a named reason (the breaks sum to the
// windows), the events run in windows are WindowSteps, every event is counted once (windowed or
// the window's first), and the gate's refusals are the host's breaks.
func TestFastPath_EveryWindowEndsForAReason(t *testing.T) {
	for _, every := range []int{1, 2, 3, 1 << 30} {
		eng, err := enginetest.NewDeltaFIFO(fifoCfg(0))
		if err != nil {
			t.Fatal(err)
		}
		n, refused := 0, int64(0)
		gate := func(int64) bool {
			n++
			if n%every == 0 {
				refused++
				return false
			}
			return true
		}
		d := fastPathRun(t, eng, gate)
		r := d.FastPath()
		var breaks int64
		for _, k := range r.WindowBreaks {
			breaks += k
		}
		breaks += d.HostBreaks()
		if breaks != r.Windows || r.Windows == 0 {
			t.Fatalf("every %d: %d windows, %d breaks (%v, host %d)", every, r.Windows, breaks, r.WindowBreaks, d.HostBreaks())
		}
		if d.HostBreaks() != refused {
			t.Fatalf("every %d: the gate refused %d times, the driver counts %d host breaks", every, refused, d.HostBreaks())
		}
		if r.WindowEvents != int64(d.WindowSteps()) || r.Events < r.WindowEvents || r.Events > r.WindowEvents+r.Windows {
			t.Fatalf("every %d: events %d, window events %d (steps %d), windows %d", every, r.Events, r.WindowEvents, d.WindowSteps(), r.Windows)
		}
		if every > 1 && r.WindowEvents == 0 {
			t.Fatalf("every %d: no event ran inside a window", every)
		}
	}
}

// TestFastPath_ReportFolds: Add sums counters and merges reasons; DeltaShare and WindowShare are
// the shares the summary prints.
func TestFastPath_ReportFolds(t *testing.T) {
	a := FastPathReport{DeltaSteps: 3, FullSteps: 1, Events: 10, WindowEvents: 5, Windows: 2, Instances: 1,
		WindowBreaks: map[string]int64{"x": 2}, Refusals: map[string]int64{"r": 1}}
	b := FastPathReport{DeltaSteps: 1, Events: 10, WindowEvents: 10, Windows: 1, Instances: 1, WindowBreaks: map[string]int64{"x": 1}}
	var s FastPathReport
	s.Add(a)
	s.Add(b)
	if s.DeltaSteps != 4 || s.FullSteps != 1 || s.Events != 20 || s.WindowEvents != 15 || s.Windows != 3 || s.Instances != 2 ||
		s.WindowBreaks["x"] != 3 || s.Refusals["r"] != 1 {
		t.Fatalf("sum %+v", s)
	}
	if s.DeltaShare() != 0.8 || s.WindowShare() != 0.75 {
		t.Fatalf("shares %v %v", s.DeltaShare(), s.WindowShare())
	}
	if (FastPathReport{}).DeltaShare() != 1 || (FastPathReport{}).WindowShare() != 0 {
		t.Fatal("an empty report: delta share 1, window share 0")
	}
}
