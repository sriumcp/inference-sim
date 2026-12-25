package sim

import (
	"fmt"
	"sort"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// Fast-path accounting. A run takes the fastest path its configuration allows: delta steps (the
// engine states its steady decoders as a change, RFC delta-engine-contract), macro windows (H6:
// an instance's events run inside one another), observations in place inside windows (H7). Each
// fallback from one of them is counted with its reason, never silent (R1): an engine that offers
// no deltas states why (engine.DeltaRefusal), and every window ends for a named reason, the
// driver's (WindowBreak*) or the host's. The counters are plain integers on the hot path; the
// report is built once, at the end, and goes to the Result's runtime section, which the
// determinism comparison (INV-6) leaves out.

// The reasons a driver ends a window (ProcessNextEventWithin), by index.
const (
	// WindowBreakNoEvent: the driver has no next event.
	WindowBreakNoEvent = iota
	// WindowBreakNoop: the driver's next event is dropped (a superseded wake, a finished
	// request's timeout), which only the host's loop pops.
	WindowBreakNoop
	// WindowBreakRefused: the engine refused and its run ended.
	WindowBreakRefused
	// WindowBreakHost: the host's gate (WindowGate) closed the window; the host counts why.
	WindowBreakHost
	// WindowBreakSkippedHead: the window's first event was dropped, so no window opened.
	WindowBreakSkippedHead
	// WindowBreakOff: macro-stepping is off (tests only, SetMacroSteppingForTest).
	WindowBreakOff
	// WindowBreakNoGate: the host offered no gate.
	WindowBreakNoGate
	numWindowBreaks
)

// windowBreakNames are the reasons' names in the report.
var windowBreakNames = [numWindowBreaks]string{
	WindowBreakNoEvent:     "driver: no next event",
	WindowBreakNoop:        "driver: next event dropped",
	WindowBreakRefused:     "driver: engine refused",
	WindowBreakHost:        "host",
	WindowBreakSkippedHead: "driver: first event dropped",
	WindowBreakOff:         "driver: macro-stepping off (test only)",
	WindowBreakNoGate:      "driver: host offered no gate",
}

// Driver-side delta fallbacks: the driver's own reasons for full steps, beside an engine's.
const (
	// RefusalGroupNoRankSteady: a data-parallel group's engine offers deltas but states no rank's
	// steady decoders (RankSteady), which the leader splits the group's delta by.
	RefusalGroupNoRankSteady = "sim: data-parallel group engine states no per-rank steady counts (RankSteady)"
)

// RefusalDeltasOff: the host runs its engines in full steps (tests only, SetDeltasForTest).
const RefusalDeltasOff = "sim: delta steps are off (test only)"

// deltasEnabled lets a driver drive an engine that states deltas by them. Only tests turn it off.
var deltasEnabled = true

// SetDeltasForTest sets whether drivers use an engine's deltas and returns the previous setting.
// Off, every engine is driven by its full Schedule and Complete: the reference the delta path is
// compared against. It is for tests that compare a run with and without deltas.
func SetDeltasForTest(on bool) (previous bool) {
	previous, deltasEnabled = deltasEnabled, on
	return previous
}

// driverFastPath is one driver's counters.
type driverFastPath struct {
	// deltaSteps and fullSteps count the forward passes the driver issued as deltas and in full.
	deltaSteps, fullSteps int64
	// events counts the events the driver ran (ProcessNextEvent), windowed or not.
	events int64
	// windows counts the windows opened (ProcessNextEventWithin calls), breaks why each ended.
	windows int64
	breaks  [numWindowBreaks]int64
	// refusal is why the driver steps in full ("" when by deltas, or before it decided).
	refusal string
}

// FastPathReport is the fast-path accounting of a run, or of one driver.
type FastPathReport struct {
	// DeltaSteps and FullSteps are the forward passes issued as deltas and in full.
	DeltaSteps, FullSteps int64
	// Events are the instance events run; WindowEvents those run inside a window.
	Events, WindowEvents int64
	// Windows are the windows opened; WindowBreaks counts why each ended, by reason.
	Windows      int64
	WindowBreaks map[string]int64
	// Observations are the cluster observations (router scrapes, timers and KV-event intakes) run
	// in place inside windows.
	Observations int64
	// Refusals counts the instances that step in full, by reason; Instances all instances.
	Refusals  map[string]int64
	Instances int64
}

// FastPath is the driver's accounting.
func (d *EngineDriver) FastPath() FastPathReport {
	r := FastPathReport{DeltaSteps: d.fp.deltaSteps, FullSteps: d.fp.fullSteps, Events: d.fp.events,
		WindowEvents: int64(d.windowSteps), Windows: d.fp.windows, Instances: 1}
	for i, n := range d.fp.breaks {
		if n > 0 && i != WindowBreakHost {
			r.addBreak(windowBreakNames[i], n)
		}
	}
	if why := d.fp.refusal; why != "" && d.delta.decided {
		r.Refusals = map[string]int64{why: 1}
	}
	return r
}

// HostBreaks is how many of the driver's windows its host's gate closed.
func (d *EngineDriver) HostBreaks() int64 { return d.fp.breaks[WindowBreakHost] }

func (r *FastPathReport) addBreak(why string, n int64) {
	if r.WindowBreaks == nil {
		r.WindowBreaks = map[string]int64{}
	}
	r.WindowBreaks[why] += n
}

// AddBreak counts n windows ended for why (a host's reasons).
func (r *FastPathReport) AddBreak(why string, n int64) {
	if n > 0 {
		r.addBreak(why, n)
	}
}

// Add folds o into r.
func (r *FastPathReport) Add(o FastPathReport) {
	r.DeltaSteps += o.DeltaSteps
	r.FullSteps += o.FullSteps
	r.Events += o.Events
	r.WindowEvents += o.WindowEvents
	r.Windows += o.Windows
	r.Observations += o.Observations
	r.Instances += o.Instances
	for k, n := range o.WindowBreaks {
		r.addBreak(k, n)
	}
	for k, n := range o.Refusals {
		if r.Refusals == nil {
			r.Refusals = map[string]int64{}
		}
		r.Refusals[k] += n
	}
}

// DeltaShare is the share of forward passes issued as deltas (1 when none ran).
func (r FastPathReport) DeltaShare() float64 {
	if n := r.DeltaSteps + r.FullSteps; n > 0 {
		return float64(r.DeltaSteps) / float64(n)
	}
	return 1
}

// WindowShare is the share of instance events run inside windows (0 when none ran).
func (r FastPathReport) WindowShare() float64 {
	if r.Events > 0 {
		return float64(r.WindowEvents) / float64(r.Events)
	}
	return 0
}

// Summary is the report as one line, for standard error.
func (r FastPathReport) Summary() string {
	var b strings.Builder
	fmt.Fprintf(&b, "fast path: delta %d/%d steps (%.1f%%), windows cover %d/%d events (%.1f%%), %d observations in place",
		r.DeltaSteps, r.DeltaSteps+r.FullSteps, 100*r.DeltaShare(), r.WindowEvents, r.Events, 100*r.WindowShare(), r.Observations)
	if len(r.Refusals) > 0 {
		keys := make([]string, 0, len(r.Refusals))
		for k := range r.Refusals {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		b.WriteString("; FALLBACK:")
		for _, k := range keys {
			fmt.Fprintf(&b, " [%d instance(s): %s]", r.Refusals[k], k)
		}
	}
	return b.String()
}

// countStep counts one forward pass, by deltas or in full.
func (f *driverFastPath) countStep(delta bool) {
	if delta {
		f.deltaSteps++
	} else {
		f.fullSteps++
	}
}

// groupRefusal is why a data-parallel group steps in full: the engine's reason, or the driver's
// when the engine offers deltas it cannot split by rank; "" when it steps by deltas.
func groupRefusal(eng engine.Engine, deltas, split bool) string {
	switch {
	case !deltas:
		return engine.DeltaRefusal(eng)
	case !split:
		return RefusalGroupNoRankSteady
	}
	return ""
}
