package cluster

import (
	"fmt"

	"github.com/inference-sim/inference-sim/sim"
)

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
	// lastEvent is the time of the window's last instance event; observed counts the
	// observations the window ran (inlineObservation).
	lastEvent int64
	observed  int
	// breaks counts the windows each bound ended (windowAllows), by bound index.
	breaks [numWindowBounds]int64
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

// The windowBounds, by index. clusterBound is last: it runs observations, which only the other
// bounds' answers allow; after each it asks progressBound's and pendingBound's checks again, the
// loop's own between events.
const (
	horizonBound = iota
	othersBound
	progressBound
	membersBound
	pendingBound
	clusterBound
	numWindowBounds
)

// windowBoundNames name the bounds in the fast-path report (FastPath).
var windowBoundNames = [numWindowBounds]string{
	horizonBound:  "host: horizon",
	othersBound:   "host: another instance's event",
	progressBound: "host: progress snapshot due",
	membersBound:  "host: a member completed, dropped, stalled or drains",
	pendingBound:  "host: work pending between events",
	clusterBound:  "host: a cluster event (not an observation)",
}

// noSnapshotDue reports that no progress snapshot falls due after the event just run.
func (c *ClusterSimulator) noSnapshotDue() bool {
	return c.progressHook == nil || c.simClockProgressIntervalUs <= 0 || c.clock < c.nextSnapshotClockUs
}

// nothingPending reports that the loop has nothing else to do between events.
func (c *ClusterSimulator) nothingPending() bool {
	return c.abortErr == nil && (c.plugins == nil || c.plugins.err == nil) && len(c.drainWatches) == 0 &&
		len(c.finishedParents) == 0
}

// windowBounds are the parts of windowAllows. Each names one source of work between events.
var windowBounds = []windowBound{
	// The horizon: the loop stops at the first event past it.
	horizonBound: func(c *ClusterSimulator, t int64) bool { return t <= c.config.Horizon },
	// Every other instance, a replica's other ranks included: the loop picks the earliest event,
	// the lowest index on a tie.
	othersBound: func(c *ClusterSimulator, t int64) bool {
		for _, o := range c.instances {
			if o != c.win.inst && o.HasPendingEvents() && o.PeekNextEventTime() <= t {
				return false
			}
		}
		return true
	},
	// A progress snapshot falls due after the event at or past its time.
	progressBound: func(c *ClusterSimulator, _ int64) bool { return c.noSnapshotDue() },
	// The members completed, dropped, timed out and recorded nothing since the window began,
	// so afterInstanceEvent, recordInFlight and the completion detectors change nothing; none
	// stalled, and none drains (afterInstanceEvent's drain check reads its queues).
	membersBound: func(c *ClusterSimulator, _ int64) bool {
		for i, m := range c.win.members {
			if windowCountersOf(m) != c.win.before[i] || m.StallErr() != nil || m.State == sim.InstanceStateDraining {
				return false
			}
		}
		return true
	},
	// Nothing else pending between events: a gateway abort, a plugin error, a draining pod's
	// watch, a finished parent's tokens to release.
	pendingBound: func(c *ClusterSimulator, _ int64) bool { return c.nothingPending() },
	// No cluster event at or before t but observations, which run in place.
	clusterBound: func(c *ClusterSimulator, t int64) bool { return c.observationsThrough(t) },
}

// windowFor is the gate for an event of inst; members are the instances the event can advance
// (eventMembers).
func (c *ClusterSimulator) windowFor(inst *InstanceSimulator, members []*InstanceSimulator) sim.WindowGate {
	c.win.inst = inst
	if c.win.gate == nil {
		c.win.gate = c.windowAllows
	}
	c.win.lastEvent = c.clock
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
	for i, b := range windowBounds {
		if !b(c, t) {
			c.win.breaks[i]++
			return false
		}
	}
	c.clock = t
	c.win.lastEvent = t
	return true
}

// observationsThrough runs the cluster events at or before t when each is an observation
// (inlineObservation), and reports whether none is left. Cluster events (arrivals, router scrapes
// and ticks, transfers, autoscaler and plugin wakes) win ties with instance events (BC-4), so each
// at or before t comes first. An observation runs here, at its time, as the loop would have run
// it next: every instance has run each event before it and none after it (the bounds before this
// one), so it reads exactly the per-event state (RFC delta-engine-contract H7, as-of-t
// observations). Any other cluster event ends the window. After an observation the loop's checks
// between events run again; a window they stop, or one whose observation dispatched, rejected or
// evicted a request, ends at the observation, where the loop resumes as it would after that event.
func (c *ClusterSimulator) observationsThrough(t int64) bool {
	for len(c.clusterEvents) > 0 && c.clusterEvents[0].event.Timestamp() <= t {
		if !c.inlineObservation(c.clusterEvents[0].event) {
			return false
		}
		entry := c.popEvent()
		c.clock = entry.event.Timestamp()
		c.inInstanceEvent = false
		acts := c.gatewayActs
		entry.event.Execute(c)
		c.inInstanceEvent = true
		c.win.observed++
		if c.gatewayActs != acts || !c.noSnapshotDue() || !c.nothingPending() {
			return false
		}
	}
	return true
}

// inlineObservation reports whether ev may run inside a window: a daemon callback, the router's
// background work (a scrape, the intake of KV events, a timer), which reads instance state and
// changes the router's own. One that goes on to act on a request (a scrape or a timer that releases
// or expires a held one) ends the window (observationsThrough, gatewayActs). None runs in place while
// a plugin is hosted, whose wake may read the router's state.
func (c *ClusterSimulator) inlineObservation(ev ClusterEvent) bool {
	cb, ok := ev.(*CallbackEvent)
	return ok && cb.daemon && c.plugins == nil && c.gateway != nil
}

// FastPath is the run's fast-path accounting (sim.FastPathReport): every instance's, and the
// host's reasons for the windows its gate ended.
func (c *ClusterSimulator) FastPath() sim.FastPathReport {
	var r sim.FastPathReport
	var host int64
	for _, inst := range c.instances {
		r.Add(inst.drv.FastPath())
		host += inst.drv.HostBreaks()
	}
	var named int64
	for i, n := range c.win.breaks {
		r.AddBreak(windowBoundNames[i], n)
		named += n
	}
	if host != named {
		// Every window the gate closed is one bound's: a mismatch is a defect of this accounting.
		panic(fmt.Sprintf("fast path: the drivers count %d windows the host ended, the host %d", host, named))
	}
	r.Observations = int64(c.win.observed)
	return r
}
