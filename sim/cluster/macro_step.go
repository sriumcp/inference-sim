package cluster

import "github.com/inference-sim/inference-sim/sim"

// Macro-stepping's host side (RFC "delta engine contract", H6; sim.EngineDriver.ProcessNextEventWithin).
// An instance event may run the instance's later events inside it when the loop would have run
// each of them next anyway, with nothing between them that does any work: windowAllows is that
// proof, asked before each one, composed of windowBounds.

// window is the instance event a window runs in: its members (the instance, or a lockstep
// replica's ranks) and their terminal-request counters before the event.
type window struct {
	inst    *InstanceSimulator
	members []*InstanceSimulator
	before  []windowCounters
	// gate is windowAllows as a WindowGate, made once.
	gate sim.WindowGate
}

// windowCounters is what the loop's bookkeeping after an instance event reads of each member:
// the terminal counters (afterInstanceEvent, recordInFlight) and the requests with a recorded
// completion (a P/D pool's completion detectors).
type windowCounters struct {
	instanceCounters
	recorded int
}

func windowCountersOf(inst *InstanceSimulator) windowCounters {
	return windowCounters{instanceCounters: countersOf(inst), recorded: len(inst.Metrics().RequestCompletionTimes)}
}

// windowBound is one part of a window's host bound: whether the loop, back from the event just
// run, would do nothing for its part but pick the window's next event, at t.
type windowBound func(c *ClusterSimulator, t int64) bool

// windowBounds are the parts of windowAllows. Each names one source of work between events.
var windowBounds = []windowBound{
	// The horizon: the loop stops at the first event past it.
	func(c *ClusterSimulator, t int64) bool { return t <= c.config.Horizon },
	// Cluster events (arrivals, router scrapes and ticks, transfers, autoscaler and plugin
	// wakes) win ties with instance events (BC-4).
	func(c *ClusterSimulator, t int64) bool {
		return len(c.clusterEvents) == 0 || t < c.clusterEvents[0].event.Timestamp()
	},
	// Every other instance, a replica's other ranks included: the loop picks the earliest event,
	// the lowest index on a tie.
	func(c *ClusterSimulator, t int64) bool {
		for _, o := range c.instances {
			if o != c.win.inst && o.HasPendingEvents() && o.PeekNextEventTime() <= t {
				return false
			}
		}
		return true
	},
	// A progress snapshot falls due after the event at or past its time.
	func(c *ClusterSimulator, _ int64) bool {
		return c.progressHook == nil || c.simClockProgressIntervalUs <= 0 || c.clock < c.nextSnapshotClockUs
	},
	// The members completed, dropped, timed out and recorded nothing since the window began,
	// so afterInstanceEvent, recordInFlight and the completion detectors change nothing; none
	// stalled, and none drains (afterInstanceEvent's drain check reads its queues).
	func(c *ClusterSimulator, _ int64) bool {
		for i, m := range c.win.members {
			if windowCountersOf(m) != c.win.before[i] || m.StallErr() != nil || m.State == sim.InstanceStateDraining {
				return false
			}
		}
		return true
	},
	// Nothing else pending between events: a gateway abort, a plugin error, a draining pod's
	// watch, a finished parent's tokens to release.
	func(c *ClusterSimulator, _ int64) bool {
		return c.abortErr == nil && (c.plugins == nil || c.plugins.err == nil) && len(c.drainWatches) == 0 &&
			len(c.finishedParents) == 0
	},
}

// windowFor is the gate for an event of inst; members are the instances the event can advance
// (eventMembers).
func (c *ClusterSimulator) windowFor(inst *InstanceSimulator, members []*InstanceSimulator) sim.WindowGate {
	c.win.inst = inst
	if c.win.gate == nil {
		c.win.gate = c.windowAllows
	}
	c.win.members = append(c.win.members[:0], members...)
	c.win.before = c.win.before[:0]
	for _, m := range members {
		c.win.before = append(c.win.before, windowCountersOf(m))
	}
	return c.win.gate
}

// windowAllows reports whether every windowBound allows the window's next event, at t; when they
// do it advances the cluster clock to t, as the loop does.
func (c *ClusterSimulator) windowAllows(t int64) bool {
	for _, b := range windowBounds {
		if !b(c, t) {
			return false
		}
	}
	c.clock = t
	return true
}
