package cluster

import (
	"github.com/inference-sim/inference-sim/sim"
)

// fakeGateway is the unit-test stand-in for the llm-d router: it dispatches every request on
// arrival, round-robin over the routable instances that serve the request's model. With P/D
// pools it disaggregates when disaggregate is set, round-robin over each pool (the default
// gateway sets it, so a P/D deployment disaggregates every request unless a test installs
// &fakeGateway{} to keep requests on the decode pool). It holds no
// state between requests beyond the round-robin positions, so cluster behavior tests see the
// cluster's own mechanics, not routing policy.
type fakeGateway struct {
	host         GatewayHost
	next         map[PoolRole]int
	disaggregate bool
	// reject, when set, decides per request whether to reject it, as rejectAs (an admission
	// rejection by default).
	reject   func(*sim.Request) bool
	rejectAs Rejection
	// pin, when set, dispatches every request of a non-P/D deployment to that instance.
	pin InstanceID
	// scores, when set, is reported as Placement.Scores on every dispatch (the decision
	// trace's counterfactual ranks them). It does not influence the choice.
	scores map[string]float64
	// holdUs, when positive, holds every request that long after arrival before deciding
	// on it (a stand-in for a gateway queue delay).
	holdUs int64
	held   int
	// swallow, when set, holds every request forever (a router that never decides), with a
	// daemon tick every tickUs when positive.
	swallow bool
	tickUs  int64
	// bgTickUs, when positive, runs a daemon background tick every bgTickUs from the start, as
	// the router's metrics loop does, whatever the requests do.
	bgTickUs int64
	// abortWith, when set, aborts the run on the first arrival.
	abortWith error
	// heldUntil, when set, is reported through GatewayHoldHorizon.
	heldUntil int64
	// evictAfterUs, when positive, evicts every dispatched request that long after its dispatch,
	// retrying while it is between stages; evictOK records whether each eviction took, and done
	// each request's outcome.
	evictAfterUs int64
	evictOK      map[string]bool
	done         map[string]DoneOutcome
	// scrapeUs, when positive, scrapes every instance every scrapeUs from scrapePhaseUs on, as a
	// daemon callback at PriorityGatewayScrape (the router's metrics collection), appending each
	// instance's EngineMetricsAt and KV blocks in use to scrapes; byLoad then routes each request
	// of a non-P/D deployment to the instance with the fewest waiting plus running requests at
	// the last scrape (the lowest index on a tie), so a scrape that read the wrong state changes
	// decisions.
	scrapeUs, scrapePhaseUs int64
	byLoad                  bool
	scrapes                 []scrapeRecord
	// releaseOnScrape holds every arriving request until the next scrape, which decides on
	// each (a flow-control queue the metrics loop releases).
	releaseOnScrape bool
	queued          []*sim.Request
	// intake, when set, takes in every instance's KV events intakeDelayUs after it publishes them, as a
	// daemon callback at PriorityGatewayBackground (a router's prefix index), appending each to intakes;
	// byIndex then routes each request of a non-P/D deployment to the instance with the fewest indexed
	// blocks (the lowest index on a tie), so an intake at the wrong time changes decisions.
	intake, byIndex bool
	intakeDelayUs   int64
	intakes         []intakeRecord
	indexed         map[InstanceID]int
}

// intakeRecord is one KV event a gateway took in, at its time.
type intakeRecord struct {
	At, Published int64
	Inst          InstanceID
	Hash          string
	Removed       bool
}

// takeIn makes every instance publish its KV events to the gateway.
func (g *fakeGateway) takeIn() {
	g.indexed = map[InstanceID]int{}
	for _, inst := range g.host.Instances() {
		id := inst.ID()
		inst.SetKVEventSink(func(at int64, events []sim.KVEvent) {
			g.host.Schedule(at+g.intakeDelayUs, PriorityGatewayBackground, true, func() {
				for _, e := range events {
					g.intakes = append(g.intakes, intakeRecord{At: g.host.Now(), Published: at, Inst: id, Hash: e.Hash, Removed: e.Removed})
					if e.Removed {
						g.indexed[id]--
					} else {
						g.indexed[id]++
					}
				}
			})
		})
	}
}

// scrapeRecord is what one scrape read of one instance, at its time.
type scrapeRecord struct {
	At, KVUsed       int64
	Inst             InstanceID
	Waiting, Running int
	KVUsage          float64
	Preemptions, Seq int64
}

// scrape records every instance's state now.
func (g *fakeGateway) scrape() {
	now := g.host.Now()
	for _, inst := range g.host.Instances() {
		em := inst.EngineMetricsAt(now)
		g.scrapes = append(g.scrapes, scrapeRecord{At: now, KVUsed: inst.UsedKVBlocks(), Inst: inst.ID(),
			Waiting: em.Waiting, Running: em.Running, KVUsage: em.KVUsage, Preemptions: em.Preemptions, Seq: int64(em.Seq)})
	}
	q := g.queued
	g.queued, g.held = nil, 0
	for _, req := range q {
		g.decide(req)
	}
}

func (g *fakeGateway) HeldUntil(int64) int64 { return g.heldUntil }

func init() {
	newDefaultGateway = func() Gateway { return &fakeGateway{disaggregate: true} }
}

func (g *fakeGateway) Start(host GatewayHost) error {
	g.host = host
	g.next = map[PoolRole]int{}
	if g.intake {
		g.takeIn()
	}
	if g.bgTickUs > 0 {
		var tick func()
		tick = func() { g.host.Schedule(g.host.Now()+g.bgTickUs, PriorityGatewayBackground, true, tick) }
		tick()
	}
	if g.scrapeUs > 0 {
		var tick func()
		tick = func() {
			g.scrape()
			g.host.Schedule(g.host.Now()+g.scrapeUs, PriorityGatewayScrape, true, tick)
		}
		g.host.Schedule(g.host.Now()+g.scrapePhaseUs, PriorityGatewayScrape, true, tick)
	}
	return nil
}

func (g *fakeGateway) OnArrival(req *sim.Request) {
	if g.abortWith != nil {
		g.host.Abort(g.abortWith)
	}
	if g.swallow {
		g.held++
		if g.tickUs > 0 && g.held == 1 {
			var tick func()
			tick = func() { g.host.Schedule(g.host.Now()+g.tickUs, PriorityGatewayBackground, true, tick) }
			tick()
		}
		return
	}
	if g.releaseOnScrape {
		g.held++
		g.queued = append(g.queued, req)
		return
	}
	if g.holdUs > 0 {
		g.held++
		g.host.Schedule(g.host.Now()+g.holdUs, PriorityGatewayRequest, false, func() {
			g.held--
			g.decide(req)
		})
		return
	}
	g.decide(req)
}

func (g *fakeGateway) decide(req *sim.Request) {
	if g.reject != nil && g.reject(req) {
		g.host.Reject(req, g.rejectAs, "fake gateway")
		return
	}
	pooled := false
	for _, inst := range g.host.Instances() {
		if g.host.PoolRole(inst.ID()) != 0 {
			pooled = true
			break
		}
	}
	if !pooled && g.pin != "" {
		g.host.Dispatch(req, Placement{Decode: g.pin, Scores: g.scores})
		return
	}
	if !pooled && g.byLoad {
		g.host.Dispatch(req, Placement{Decode: g.leastLoaded()})
		return
	}
	if !pooled && g.byIndex {
		best := g.host.Instances()[0].ID()
		for _, inst := range g.host.Instances() {
			if g.indexed[inst.ID()] < g.indexed[best] {
				best = inst.ID()
			}
		}
		g.host.Dispatch(req, Placement{Decode: best})
		return
	}
	if !pooled {
		if id, ok := g.pick(req, 0); ok {
			g.host.Dispatch(req, Placement{Decode: id, Scores: g.scores})
			return
		}
		g.host.Reject(req, RejectedRouting, "no routable instance")
		return
	}
	decode, ok := g.pick(req, PoolRoleDecode)
	if !ok {
		g.host.Reject(req, RejectedRouting, "no routable decode instance")
		return
	}
	p := Placement{Decode: decode, Scores: g.scores}
	if g.disaggregate {
		prefill, ok := g.pick(req, PoolRolePrefill)
		if !ok {
			g.host.Reject(req, RejectedRouting, "no routable prefill instance")
			return
		}
		p.Prefill = prefill
	}
	g.host.Dispatch(req, p)
	g.scheduleEviction(req)
}

func (g *fakeGateway) scheduleEviction(req *sim.Request) {
	if g.evictAfterUs <= 0 {
		return
	}
	var try func()
	try = func() {
		if g.evictOK == nil {
			g.evictOK = map[string]bool{}
		}
		if _, ended := g.done[req.ID]; ended {
			return
		}
		if g.evictOK[req.ID] = g.host.Evict(req); !g.evictOK[req.ID] {
			g.host.Schedule(g.host.Now()+100, PriorityGatewayRequest, false, try) // between stages: retry
		}
	}
	g.host.Schedule(g.host.Now()+g.evictAfterUs, PriorityGatewayRequest, false, try)
}

// pick returns the next routable instance with the role (0 = any) serving req's model.
// leastLoaded is the instance with the fewest waiting plus running requests at the last scrape,
// the lowest index on a tie; the first instance before any scrape.
func (g *fakeGateway) leastLoaded() InstanceID {
	insts := g.host.Instances()
	if len(g.scrapes) < len(insts) {
		return insts[0].ID()
	}
	last := g.scrapes[len(g.scrapes)-len(insts):]
	best := 0
	for i, r := range last {
		if r.Waiting+r.Running < last[best].Waiting+last[best].Running {
			best = i
		}
	}
	return last[best].Inst
}

func (g *fakeGateway) pick(req *sim.Request, role PoolRole) (InstanceID, bool) {
	var candidates []*InstanceSimulator
	for _, inst := range g.host.Instances() {
		if !inst.IsRoutable() {
			continue
		}
		if role != 0 && !g.host.PoolRole(inst.ID()).Has(role) {
			continue
		}
		if req.Model != "" && inst.Model != "" && inst.Model != req.Model {
			continue
		}
		candidates = append(candidates, inst)
	}
	if len(candidates) == 0 {
		return "", false
	}
	i := g.next[role] % len(candidates)
	g.next[role]++
	return candidates[i].ID(), true
}

func (g *fakeGateway) OnDispatched(*sim.Request, int64) {}
func (g *fakeGateway) OnFirstToken(*sim.Request, int64) {}
func (g *fakeGateway) OnDone(req *sim.Request, _ int64, o DoneOutcome) {
	if g.done == nil {
		g.done = map[string]DoneOutcome{}
	}
	if _, twice := g.done[req.ID]; twice {
		panic("fakeGateway: " + req.ID + " ended twice")
	}
	g.done[req.ID] = o
}
func (g *fakeGateway) OnInstanceChange(*InstanceSimulator) {}
func (g *fakeGateway) Pending() int                        { return g.held }
func (g *fakeGateway) Stop()                               {}
