package sim

// Macro-stepping (RFC "delta engine contract", H6). Most of a run's instance events follow one
// another with nothing else happening between them: a step's end completes its batch and
// schedules the next, a KV transfer lands, a pipeline stage drains. A host that can prove no
// other event of the run comes before an instance's next event lets the driver run that event
// inside the current one (ProcessNextEventWithin), and the next, through the whole window,
// instead of returning to the host's loop after each.
//
// Nothing about an event changes: each runs the same code with the same arguments in the same
// order, so every decision and every time is the per-event one by construction, whatever the
// engine runs -- data-parallel groups, pipeline stages, speculative decoding, LoRA, KV connectors
// and offload, hybrid models -- and whether or not it states deltas. Each step is priced by its
// own call. What a window saves is the host's work between events.
//
// A window's bound is composed of independent parts, each the earliest time one source of events
// or observations allows, and the window runs an event only when every part allows it:
//   - the driver's (driverBounds): its next event is one that runs (not a dropped no-op), and
//     its engine has not refused;
//   - the host's (WindowGate): the next event anywhere else in the run, the horizon, a scheduled
//     observation (a progress snapshot), and any change the host must account between events
//     (a completion, a drop, a timeout).
// Every event source of the run is a queue the host's part reads, so a feature that adds events
// (a transfer's completion, a router scrape, an adapter load, a rank's step) bounds windows by
// queueing them; none needs a case here.

// macroStepping turns macro-stepping on. Only tests turn it off (SetMacroSteppingForTest), to
// compare a run against its per-step evaluation; no flag, environment variable or configuration
// reaches it.
var macroStepping = true

// SetMacroSteppingForTest sets whether drivers macro-step from their next event on and returns the
// previous setting. It is for tests that compare a run with and without windows.
func SetMacroSteppingForTest(on bool) (previous bool) {
	previous, macroStepping = macroStepping, on
	return previous
}

// WindowGate is a host's answer, asked before a driver runs its next event at t inside the
// current one: true when no other event of the run comes at or before t and nothing the host
// does between events is due, in which case the host has advanced its clock to t; false
// otherwise, which ends the window.
type WindowGate func(t int64) bool

// ProcessNextEventWithin is ProcessNextEvent, followed by every later event of the driver that
// driverBounds and gate allow: the window. It returns the first event, as ProcessNextEvent does.
func (d *EngineDriver) ProcessNextEventWithin(gate WindowGate) Event {
	ev := d.ProcessNextEvent()
	d.fp.windows++
	switch {
	case gate == nil:
		d.fp.breaks[WindowBreakNoGate]++
		return ev
	case !macroStepping:
		d.fp.breaks[WindowBreakOff]++
		return ev
	case ev.(*driverShim).Skipped():
		d.fp.breaks[WindowBreakSkippedHead]++
		return ev
	}
	for {
		if why := d.windowHead(); why >= 0 {
			d.fp.breaks[why]++
			return ev
		}
		if !gate(d.PeekNextEventTime()) {
			d.fp.breaks[WindowBreakHost]++
			return ev
		}
		d.ProcessNextEvent()
		d.windowSteps++
	}
}

// WindowSteps is how many events the driver ran inside an earlier one (ProcessNextEventWithin).
func (d *EngineDriver) WindowSteps() int { return d.windowSteps }

// driverBound is the driver's part of a window's bound: whether its next event may run in one,
// and the reason it ends the window when not (a WindowBreak index).
type driverBound struct {
	allows func(d *EngineDriver) bool
	why    int
}

// driverBounds are the driver's parts of a window's bound (WindowGate is the host's).
var driverBounds = []driverBound{
	// An event to run: a dropped one (a superseded wake, a finished request's timeout) leaves
	// the host's clock where it was, which only the host's loop does.
	{func(d *EngineDriver) bool { return len(d.eventQueue) > 0 }, WindowBreakNoEvent},
	{func(d *EngineDriver) bool { return !d.HeadIsNoop() }, WindowBreakNoop},
	// An engine that refused ends its run; the host reads the refusal between events.
	{func(d *EngineDriver) bool { return d.refused == nil }, WindowBreakRefused},
}

// windowHead is -1 when every driver bound allows the next event, else the first refusing
// bound's reason.
func (d *EngineDriver) windowHead() int {
	for _, b := range driverBounds {
		if !b.allows(d) {
			return b.why
		}
	}
	return -1
}
