package cluster

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"

	"pgregory.net/rapid"

	cengine "github.com/inference-sim/inference-sim/engines/vllm/core/runconfig"
	"github.com/inference-sim/inference-sim/sim"
)

// macroCase is one generated run: the deployment and the requests' shapes and arrivals.
type macroCase struct {
	instances, blocks, seqs int
	horizon                 int64
	// snapEvery is the progress snapshots' interval, 0 for none.
	snapEvery int64
	// scrape is the gateway's metrics loop (fakeGateway.scrapeUs and the rest), nil for none.
	scrape *fakeGateway
	reqs   func() []*sim.Request
}

// snapshots records a run's progress snapshots.
type snapshots struct{ got []sim.ProgressSnapshot }

func (s *snapshots) OnProgress(p sim.ProgressSnapshot) { s.got = append(s.got, p) }

// runMacro runs mc with macro-stepping on or off and returns the cluster. With it on, every event
// a window runs is checked against an independent scan of every queue of the run (windowOracle).
func runMacro(t interface {
	Helper()
	Fatalf(string, ...any)
}, mc macroCase, on bool) (*ClusterSimulator, *windowOracle) {
	t.Helper()
	prev := sim.SetMacroSteppingForTest(on)
	defer sim.SetMacroSteppingForTest(prev)
	cfg := newTestSimConfig()
	cfg.Horizon = mc.horizon
	cfg.KVCacheConfig = cengine.NewKVCacheConfig(int64(mc.blocks), 16, 0, 0, 0, 0)
	cfg.BatchConfig = cengine.NewBatchConfig(int64(mc.seqs), 2048, 0)
	cs := newTestCluster(compatDeployment(cfg, mc.instances), NewSliceRequestSource(mc.reqs()), nil)
	o := &windowOracle{cs: cs}
	if mc.scrape != nil {
		o.gw = &fakeGateway{disaggregate: true, scrapeUs: mc.scrape.scrapeUs, scrapePhaseUs: mc.scrape.scrapePhaseUs,
			byLoad: mc.scrape.byLoad, releaseOnScrape: mc.scrape.releaseOnScrape,
			intake: mc.scrape.intake, intakeDelayUs: mc.scrape.intakeDelayUs, byIndex: mc.scrape.byIndex}
		cs.SetGateway(o.gw)
	}
	if mc.snapEvery > 0 {
		o.snaps = &snapshots{}
		cs.SetProgressHook(o.snaps, mc.snapEvery)
	}
	restore := o.install()
	defer restore()
	mustRun(t, cs)
	o.observed = cs.win.observed
	return cs, o
}

// windowOracle checks each event a window runs against a scan of every queue of the run written
// apart from windowBounds: no cluster event and no other instance's event at or before it, within
// the horizon. It is the last bound, so it sees only the events every other bound allowed, after
// the window ran the scrapes before it in place (what they read is compared with the per-step
// run's reads, gw.scrapes).
type windowOracle struct {
	cs         *ClusterSimulator
	ran        int
	times      []int64 // the instants of the events windows ran
	snaps      *snapshots
	gw         *fakeGateway
	observed   int // the scrapes windows ran in place
	violations []string
}

func (o *windowOracle) install() (restore func()) {
	saved := windowBounds
	windowBounds = append(slices.Clone(saved), func(c *ClusterSimulator, t int64) bool {
		if c != o.cs {
			return true
		}
		o.ran++
		o.times = append(o.times, t)
		if t > c.config.Horizon {
			o.violations = append(o.violations, fmt.Sprintf("an event at %d past the horizon %d", t, c.config.Horizon))
		}
		for _, e := range c.clusterEvents {
			if e.event.Timestamp() <= t {
				o.violations = append(o.violations, fmt.Sprintf("an event at %d ran before the cluster event %T at %d", t, e.event, e.event.Timestamp()))
				break
			}
		}
		for _, inst := range c.instances {
			if inst != c.win.inst && inst.HasPendingEvents() && inst.PeekNextEventTime() <= t {
				o.violations = append(o.violations, fmt.Sprintf("an event at %d ran before %s's at %d", t, inst.ID(), inst.PeekNextEventTime()))
			}
		}
		return true
	})
	return func() { windowBounds = saved }
}

// sameRun fails unless the two runs agree on every metric of every instance and of the cluster:
// every request's token times and gaps (AllITLs is every step end's gap, in order), every count,
// every step's busy and class time.
func sameRun(t interface {
	Helper()
	Fatalf(string, ...any)
}, per, macro *ClusterSimulator) {
	t.Helper()
	if !reflect.DeepEqual(per.AggregatedMetrics(), macro.AggregatedMetrics()) {
		t.Fatalf("aggregated metrics differ with macro-stepping")
	}
	pi, mi := per.PerInstanceMetrics(), macro.PerInstanceMetrics()
	for i := range pi {
		if !reflect.DeepEqual(pi[i], mi[i]) {
			t.Fatalf("instance %d's metrics differ with macro-stepping", i)
		}
	}
	if p, m := snapsOf(per), snapsOf(macro); !reflect.DeepEqual(p, m) {
		t.Fatalf("progress snapshots differ with macro-stepping (%d per step, %d)", len(p), len(m))
	}
	if per.Clock() != macro.Clock() {
		t.Fatalf("the run ended at %d per step and %d with macro-stepping", per.Clock(), macro.Clock())
	}
	if !reflect.DeepEqual(per.inFlightSamples, macro.inFlightSamples) {
		t.Fatalf("in-flight samples differ with macro-stepping")
	}
	pg, _ := per.gateway.(*fakeGateway)
	mg, _ := macro.gateway.(*fakeGateway)
	if pg != nil && mg != nil && !reflect.DeepEqual(pg.scrapes, mg.scrapes) {
		t.Fatalf("scrapes read a different state with macro-stepping (%d reads per step, %d)%s",
			len(pg.scrapes), len(mg.scrapes), firstScrapeDiff(pg.scrapes, mg.scrapes))
	}
	if pg != nil && mg != nil && !slices.Equal(pg.intakes, mg.intakes) {
		t.Fatalf("the gateway took in other KV events with macro-stepping (%d per step, %d)", len(pg.intakes), len(mg.intakes))
	}
}

// firstScrapeDiff names the first read two scrape logs disagree on.
func firstScrapeDiff(a, b []scrapeRecord) string {
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return fmt.Sprintf(": read %d is %+v per step, %+v", i, a[i], b[i])
		}
	}
	return ""
}

// snapsOf is the progress snapshots cs delivered, by its oracle's hook.
func snapsOf(cs *ClusterSimulator) []sim.ProgressSnapshot {
	if h, ok := cs.progressHook.(*snapshots); ok {
		return h.got
	}
	return nil
}

// genMacroCase draws a deployment small enough to preempt (few KV blocks, few seats), a random
// arrival schedule (Poisson at a drawn rate, or bursts at one instant) and request lengths, and a
// horizon that may cut the run mid-decode.
func genMacroCase(t *rapid.T) macroCase {
	mc := macroCase{
		instances: rapid.IntRange(1, 3).Draw(t, "instances"),
		blocks:    rapid.IntRange(40, 2000).Draw(t, "blocks"),
		seqs:      rapid.IntRange(1, 64).Draw(t, "seqs"),
		horizon:   math.MaxInt64,
	}
	if rapid.Bool().Draw(t, "horizon cut") {
		mc.horizon = rapid.Int64Range(1_000, 5_000_000).Draw(t, "horizon")
	}
	if rapid.Bool().Draw(t, "progress snapshots") {
		mc.snapEvery = rapid.Int64Range(1_000, 200_000).Draw(t, "snapshot interval")
	}
	n := rapid.IntRange(1, 40).Draw(t, "requests")
	seed := rapid.Int64().Draw(t, "seed")
	rate := rapid.Float64Range(1, 400).Draw(t, "rate/s") / 1e6
	oMax := rapid.IntRange(1, 300).Draw(t, "max output")
	pMax := rapid.IntRange(1, 400).Draw(t, "max prompt")
	burst := rapid.Bool().Draw(t, "burst")
	mc.reqs = func() []*sim.Request {
		rs := testGenerateRequests(seed, math.MaxInt64, rate, n, 0, (pMax+1)/2, pMax/4+1, 1, pMax, (oMax+1)/2, oMax/4+1, 1, oMax)
		if burst {
			for _, r := range rs {
				r.ArrivalTime = rs[0].ArrivalTime
			}
		}
		return rs
	}
	return mc
}

// TestMacroStepping_IsThePerStepRun is H6's differential law. GIVEN a generated deployment and
// workload (instances, KV blocks, seats, Poisson or burst arrivals, lengths, a horizon cut,
// progress snapshots), WHEN it runs with macro-stepping and with the per-step reference path,
// THEN every instance and cluster metric (every request's token gaps, so every step end, and
// every count, so every decision) and every progress snapshot are equal; no windowed event runs
// while another event of the run is at or before it (the oracle's independent rescan); the
// macro run conserves requests (INV-1) and repeats itself exactly (INV-6). Windows must have run,
// so the law fails if macro-stepping is removed.
func TestMacroStepping_IsThePerStepRun(t *testing.T) {
	windows := 0
	rapid.Check(t, func(t *rapid.T) {
		mc := genMacroCase(t)
		per, _ := runMacro(t, mc, false)
		macro, o := runMacro(t, mc, true)
		if len(o.violations) > 0 {
			t.Fatalf("a window skipped an event: %v", o.violations[0])
		}
		sameRun(t, per, macro)
		l := newClusterLedger(macro)
		if injected := macro.Arrivals() - macro.RejectedRequests(); l.accounted() != injected {
			t.Fatalf("INV-1: injected %d, accounted %d [%s]", injected, l.accounted(), l)
		}
		again, _ := runMacro(t, mc, true)
		sameRun(t, macro, again)
		windows += o.ran
	})
	if windows == 0 {
		t.Fatal("no window ran an event: the law was not exercised")
	}
}

// TestMacroStepping_TiesWithArrivals is the tie law. GIVEN a generated run, WHEN arrivals are
// added exactly at instants a window ran an instance event at (where the loop's tie rule puts the
// cluster event first, BC-4) and the horizon is cut one tick before such an instant, THEN the
// macro run still equals the per-step run and the oracle sees no skipped event: the bounds are
// exact at ties and at the horizon, not merely conservative elsewhere.
func TestMacroStepping_TiesWithArrivals(t *testing.T) {
	ties := 0
	rapid.Check(t, func(t *rapid.T) {
		mc := genMacroCase(t)
		mc.horizon = math.MaxInt64
		_, first := runMacro(t, mc, true)
		if len(first.times) == 0 {
			return
		}
		k := rapid.IntRange(1, min(len(first.times), 8)).Draw(t, "tied arrivals")
		pick := rapid.Permutation(first.times).Draw(t, "instants")[:k]
		if rapid.Bool().Draw(t, "horizon at an instant") {
			mc.horizon = pick[0] - 1
		}
		base := mc.reqs
		mc.reqs = func() []*sim.Request {
			rs := base()
			extra := testGenerateRequests(7, math.MaxInt64, 1e-6, k, 0, 20, 5, 1, 40, 20, 5, 1, 40)
			for i, r := range extra {
				r.ID = fmt.Sprintf("tie_%d", i)
				r.ArrivalTime = pick[i]
			}
			rs = append(rs, extra...)
			slices.SortStableFunc(rs, func(a, b *sim.Request) int { return int(a.ArrivalTime - b.ArrivalTime) })
			return rs
		}
		per, _ := runMacro(t, mc, false)
		macro, o := runMacro(t, mc, true)
		if len(o.violations) > 0 {
			t.Fatalf("a window skipped an event: %v", o.violations[0])
		}
		sameRun(t, per, macro)
		ties += k
	})
	if ties == 0 {
		t.Fatal("no arrival was tied to an instance event")
	}
}

// TestMacroStepping_ScrapesReadThePerStepState is H7's as-of-t law (RFC delta-engine-contract,
// step 7). GIVEN a generated run whose gateway scrapes every instance on a drawn interval and
// phase (a daemon callback at PriorityGatewayScrape, as the router's metrics loop), routes by the
// scraped load or round-robin, and may hold every request until the next scrape (a flow-control
// queue the scrape releases), WHEN it runs with macro-stepping and per step, THEN every scrape
// reads the same state at the same time (every instance's waiting, running, KV usage, KV blocks,
// preemptions and publication sequence), so no scrape is skipped, repeated or moved, and every
// metric, in-flight sample and progress snapshot is equal; the oracle sees no other event
// skipped. Scrapes must have run inside windows, so the law fails if they end windows again.
func TestMacroStepping_ScrapesReadThePerStepState(t *testing.T) {
	inline, released := 0, 0
	rapid.Check(t, func(t *rapid.T) {
		mc := genMacroCase(t)
		every := rapid.Int64Range(200, 100_000).Draw(t, "scrape interval")
		mc.scrape = &fakeGateway{scrapeUs: every, scrapePhaseUs: rapid.Int64Range(0, every-1).Draw(t, "scrape phase"),
			byLoad: rapid.Bool().Draw(t, "route by scraped load"), releaseOnScrape: rapid.Bool().Draw(t, "scrape releases requests")}
		per, _ := runMacro(t, mc, false)
		macro, o := runMacro(t, mc, true)
		if len(o.violations) > 0 {
			t.Fatalf("a window skipped an event: %v", o.violations[0])
		}
		sameRun(t, per, macro)
		l := newClusterLedger(macro)
		if injected := macro.Arrivals() - macro.RejectedRequests(); l.accounted() != injected {
			t.Fatalf("INV-1: injected %d, accounted %d [%s]", injected, l.accounted(), l)
		}
		again, _ := runMacro(t, mc, true)
		sameRun(t, macro, again)
		inline += o.observed
		if mc.scrape.releaseOnScrape {
			released++
		}
	})
	if inline == 0 || released == 0 {
		t.Fatalf("scrapes ran in windows %d times, in %d runs that release requests: the law was not exercised", inline, released)
	}
}

// TestMacroStepping_TheIndexTakesInKVEventsAtTheirTimes is the as-of-t law of the router's prefix index. GIVEN a
// generated run whose gateway takes in every instance's KV events a drawn delay after each step publishes them (a
// daemon callback at PriorityGatewayBackground, as the router's intake), routes by what it has indexed or round-robin,
// and may scrape and hold requests until the next scrape, WHEN it runs with macro-stepping and per step, THEN it takes
// in the same events in the same order at the same times and every metric is equal; the oracle sees no other event
// skipped. Intakes must have run inside windows, so the law fails if they end windows again.
func TestMacroStepping_TheIndexTakesInKVEventsAtTheirTimes(t *testing.T) {
	inline, taken, released := 0, 0, 0
	rapid.Check(t, func(t *rapid.T) {
		mc := genMacroCase(t)
		mc.scrape = &fakeGateway{intake: true, intakeDelayUs: rapid.Int64Range(0, 100_000).Draw(t, "delay"),
			byIndex: rapid.Bool().Draw(t, "route by index")}
		scrapes := rapid.Bool().Draw(t, "scrapes")
		if scrapes {
			mc.scrape.scrapeUs = rapid.Int64Range(200, 100_000).Draw(t, "scrape interval")
			mc.scrape.releaseOnScrape = rapid.Bool().Draw(t, "scrape releases requests")
		}
		held := mc.scrape.releaseOnScrape
		per, _ := runMacro(t, mc, false)
		macro, o := runMacro(t, mc, true)
		if len(o.violations) > 0 {
			t.Fatalf("a window skipped an event: %v", o.violations[0])
		}
		sameRun(t, per, macro)
		again, _ := runMacro(t, mc, true)
		sameRun(t, macro, again)
		if !scrapes {
			inline += o.observed
		} else if held {
			released++
		}
		taken += len(o.gw.intakes)
	})
	if inline == 0 || taken == 0 || released == 0 {
		t.Fatalf("intakes ran in windows %d times, of %d events taken in, in %d runs that hold requests: the law was not exercised", inline, taken, released)
	}
}
