package cluster

import (
	"fmt"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/trace"

	"github.com/inference-sim/inference-sim/sim"
	"github.com/inference-sim/inference-sim/sim/workload"
)

// phasedRequests returns n warm-up requests of the same prompt followed by m measured requests
// of that prompt, all recorded at arrival 0 (inference-sim#1926).
func phasedRequests(n, m, prompt, out int) []*sim.Request {
	mk := func(id string, phase sim.Phase) *sim.Request {
		r := &sim.Request{ID: id, InputTokens: make([]sim.TokenID, prompt), OutputTokens: make([]sim.TokenID, out),
			State: sim.StateQueued, Phase: phase}
		for j := range r.InputTokens {
			r.InputTokens[j] = sim.TokenID(j + 1) // the same prompt, so the warm-up leaves it cached
		}
		return r
	}
	var reqs []*sim.Request
	for i := 0; i < n; i++ {
		reqs = append(reqs, mk(fmt.Sprintf("warm_%d", i), sim.PhaseWarmup))
	}
	for i := 0; i < m; i++ {
		reqs = append(reqs, mk(fmt.Sprintf("meas_%d", i), "measured"))
	}
	return reqs
}

func phasedCluster(t *testing.T, reqs []*sim.Request, phases []trace.Phase, horizon int64) *ClusterSimulator {
	t.Helper()
	gate, initial, err := workload.NewPhaseGate(phases, reqs)
	if err != nil {
		t.Fatal(err)
	}
	cfg := newTestDeploymentConfig(1)
	if horizon > 0 {
		cfg.Horizon = horizon
		editEngine(&cfg, func(c *simConfig) { c.Horizon = horizon })
	}
	cs := newTestCluster(cfg, NewSliceRequestSource(initial), nil)
	cs.SetGate(gate)
	mustRun(t, cs)
	return cs
}

// clientEnd is when the client has request id's whole response: its arrival plus the E2E its
// Result row states (the benchmark client's latency, which stops at the stream's last chunk,
// before the server's completion overhead: cmd/result_rows.go fillCompleted).
func clientEnd(cs *ClusterSimulator, id string) int64 {
	m := cs.AggregatedMetrics()
	for _, rm := range m.RequestRows() {
		if rm.ID == id {
			return cs.RequestFacts()[id].ArrivalUs + int64(rm.ClientLatencyTicks(m.RequestE2Es[id]))
		}
	}
	panic("no row for " + id)
}

// GIVEN a warm-up phase and a measured phase with an offset WHEN the warm-up's last stream ends
// THEN the measured requests are sent at that instant plus the offset, as a client that gathers
// the warm-up before starting the benchmark does, and the engine's prefix cache carries across:
// the measured requests hit the prefix the warm-up left.
func TestPhaseGate_MeasuredPhaseStartsAfterWarmupDrainsWithCacheCarried(t *testing.T) {
	phases := []trace.Phase{{Name: "warmup"}, {Name: "measured", OffsetUs: 1000}}
	cs := phasedCluster(t, phasedRequests(2, 2, 256, 8), phases, 0)
	tally := cs.Fates().Tally()
	if tally.ByFate[sim.FateCompleted] != 4 || tally.Created != 4 {
		t.Fatalf("tally = %+v, want 4 created and completed", tally)
	}
	lastWarmEnd := max(clientEnd(cs, "warm_0"), clientEnd(cs, "warm_1"))
	for _, id := range []string{"meas_0", "meas_1"} {
		f := cs.RequestFacts()[id]
		if f.ArrivalUs != lastWarmEnd+1000 {
			t.Errorf("%s arrives at %d, want the warm-up's last stream end %d plus the phase offset 1000", id, f.ArrivalUs, lastWarmEnd)
		}
	}
	hits := 0
	for _, rm := range cs.AggregatedMetrics().RequestRows() {
		if rm.ID[:4] == "meas" {
			hits += int(rm.CacheHits.Device)
		}
	}
	if hits == 0 {
		t.Errorf("the measured requests hit no cached token: the warm-up's prefix did not carry across the phases")
	}
}

// GIVEN a phase with concurrency c WHEN it runs THEN, counting a request in flight from its send
// to its last token (a benchmark client's worker, vllm/benchmarks/serve.py L1070-L1082
// @3b3ffc97), at most c are in flight at any instant and exactly c are reached; and every
// request after the first c is sent at the instant another one's stream ended, so the worker
// is never idle (the client does not wait for the server's completion overhead).
func TestPhaseGate_ConcurrencyLimitsTheRequestsInFlight(t *testing.T) {
	for _, c := range []int{1, 2, 3} {
		phases := []trace.Phase{{Name: "warmup"}, {Name: "measured", Concurrency: c}}
		cs := phasedCluster(t, phasedRequests(1, 7, 128, 16), phases, 0)
		type span struct{ from, to int64 }
		var spans []span
		ends := map[int64]int{}
		for i := 0; i < 7; i++ {
			id := fmt.Sprintf("meas_%d", i)
			if f, ok := cs.Fates().Fate(id); !ok || f.Fate != sim.FateCompleted {
				t.Fatalf("c=%d: %s did not complete", c, id)
			}
			sp := span{cs.RequestFacts()[id].ArrivalUs, clientEnd(cs, id)}
			spans = append(spans, sp)
			ends[sp.to]++
		}
		maxIn := 0
		for _, s := range spans {
			n := 0
			for _, o := range spans {
				if o.from <= s.from && s.from < o.to {
					n++
				}
			}
			maxIn = max(maxIn, n)
		}
		if maxIn != c {
			t.Errorf("c=%d: at most %d measured requests were in flight at once, want exactly %d", c, maxIn, c)
		}
		start := spans[0].from
		for i, s := range spans {
			if s.from == start {
				continue
			}
			if ends[s.from] == 0 {
				t.Errorf("c=%d: meas_%d sent at %d, when no stream ended", c, i, s.from)
			}
			ends[s.from]--
		}
	}
}

// A run cut short before a phase starts leaves its requests not started, each with a row.
func TestPhaseGate_UnsentRequestsEndNotStarted(t *testing.T) {
	phases := []trace.Phase{{Name: "warmup"}, {Name: "measured"}}
	cs := phasedCluster(t, phasedRequests(1, 3, 256, 5000), phases, 20_000)
	tally := cs.Fates().Tally()
	if tally.PlannedNotIssued != 3 || tally.Created != 1 || tally.Total() != 1 {
		t.Fatalf("tally = %+v, want the 3 unsent measured requests planned and not issued, 1 generated", tally)
	}
	if f := cs.RequestFacts()["meas_0"]; f.Phase != "measured" || f.PromptTokens != 256 {
		t.Errorf("unsent request facts = %+v, want phase measured and 256 prompt tokens", f)
	}
}
