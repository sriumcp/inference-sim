package workload

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"slices"
	"testing"

	"github.com/inference-sim/inference-sim/sim"
)

// randomReplayableSpec draws a workload spec of one to three clients. Each client is
// independently given a shared prefix, a multimodal prompt, lifecycle windows, or (at most one
// client) multi-turn reasoning sessions; one spec in four is time-varying instead (every client
// windowed, each window with its own rate), so the generator's single-shot path, its windowed
// path and its session path all appear in the draws.
func randomReplayableSpec(rng *rand.Rand) *WorkloadSpec {
	n := 1 + rng.Intn(3)
	clients := make([]ClientSpec, 0, n)
	sessions := false
	for i := 0; i < n; i++ {
		c := ClientSpec{
			ID:           fmt.Sprintf("c%d", i),
			RateFraction: 0.2 + rng.Float64(),
			Arrival:      ArrivalSpec{Process: []string{"poisson", "constant"}[rng.Intn(2)]},
			InputDist:    DistSpec{Type: "gaussian", Params: map[string]float64{"mean": float64(20 + rng.Intn(200)), "std_dev": 10, "min": 1, "max": 600}},
			OutputDist:   DistSpec{Type: "exponential", Params: map[string]float64{"mean": float64(5 + rng.Intn(60))}},
		}
		switch rng.Intn(5) {
		case 0:
			c.PrefixGroup = fmt.Sprintf("g%d", rng.Intn(2))
			c.PrefixLength = 16 + rng.Intn(64)
		case 1:
			c.Multimodal = &MultimodalSpec{
				TextDist:       DistSpec{Type: "constant", Params: map[string]float64{"value": float64(10 + rng.Intn(50))}},
				ImageDist:      DistSpec{Type: "constant", Params: map[string]float64{"value": float64(30 + rng.Intn(100))}},
				ImageCountDist: DistSpec{Type: "constant", Params: map[string]float64{"value": float64(1 + rng.Intn(3))}},
			}
		case 2:
			start := int64(rng.Intn(2_000_000))
			c.Lifecycle = &LifecycleSpec{Windows: []ActiveWindow{
				{StartUs: start, EndUs: start + 3_000_000},
				{StartUs: start + 4_000_000, EndUs: start + 9_000_000},
			}}
		case 3:
			if !sessions {
				sessions = true
				c.Reasoning = &ReasoningSpec{
					ReasonRatioDist: DistSpec{Type: "constant", Params: map[string]float64{"value": 0.3}},
					MultiTurn:       &MultiTurnSpec{MaxRounds: 2 + rng.Intn(3), ThinkTimeUs: 100_000, ContextGrowth: "accumulate"},
				}
			}
		}
		clients = append(clients, c)
	}
	if rng.Intn(4) == 0 {
		for i := range clients {
			lo, hi := 0.5+rng.Float64(), 0.5+rng.Float64()
			clients[i].Reasoning = nil
			clients[i].Lifecycle = &LifecycleSpec{Windows: []ActiveWindow{
				{StartUs: 0, EndUs: 5_000_000, TraceRate: &lo},
				{StartUs: 5_000_000, EndUs: 11_000_000, TraceRate: &hi},
			}}
		}
	}
	return &WorkloadSpec{Version: "2", Seed: rng.Int63n(1 << 40), Category: "language",
		AggregateRate: 5 + 40*rng.Float64(), Clients: clients}
}

// TestReplayOfAnExportedTraceServesTheRunsTokenIDs is the mechanism INV-13 rests on (#3167).
//
// GIVEN a random workload spec (single-shot, shared-prefix, multimodal, time-varying and
// session clients mixed) generated as `blis run` generates it,
// WHEN its requests are written as a trace, read back and loaded as `blis replay` loads them,
// THEN every request no session drives carries the run's token IDs, prompt and output, ID for
// ID: not only the counts. An engine whose prefix cache matches single tokens (SGLang's page of
// 1) serves two prompts of equal length and different IDs differently, so equal counts alone
// do not make the replay the run.
func TestReplayOfAnExportedTraceServesTheRunsTokenIDs(t *testing.T) {
	rng := rand.New(rand.NewSource(3167))
	checked := 0
	for draw := 0; draw < 40; draw++ {
		spec := randomReplayableSpec(rng)
		t.Run(fmt.Sprintf("draw%02d", draw), func(t *testing.T) {
			src, _, _, err := GenerateWorkloadLazy(spec, 12_000_000, 300)
			if err != nil {
				t.Fatalf("spec %+v: %v", spec, err)
			}
			run := drainLazy(t, src)
			if len(run) == 0 {
				t.Skip("the spec generated no request")
			}
			dir := t.TempDir()
			header := &TraceHeader{Version: TraceVersion, TimeUnit: "microseconds", Mode: "generated", WorkloadSeed: &spec.Seed}
			hp, dp := filepath.Join(dir, "t.yaml"), filepath.Join(dir, "t.csv")
			if err := ExportTraceV2(header, RequestsToTraceRecords(run), hp, dp); err != nil {
				t.Fatal(err)
			}
			tr, err := LoadTraceV2(hp, dp)
			if err != nil {
				t.Fatal(err)
			}
			replayed, err := LoadTraceV2Requests(tr, spec.Seed)
			if err != nil {
				t.Fatal(err)
			}
			if len(replayed) != len(run) {
				t.Fatalf("replayed %d requests, the run generated %d", len(replayed), len(run))
			}
			for i, want := range run {
				if want.SessionID != "" {
					continue // a session's rounds are the session manager's (LoadTraceV2SessionBlueprints)
				}
				got := replayed[i]
				if !slices.Equal(got.InputTokens, want.InputTokens) {
					t.Fatalf("request %d (client %s): the replay's prompt IDs differ from the run's", i, want.ClientID)
				}
				if !slices.Equal(got.OutputTokens, want.OutputTokens) {
					t.Fatalf("request %d (client %s): the replay's output IDs differ from the run's", i, want.ClientID)
				}
				checked++
			}
		})
	}
	if checked < 1000 {
		t.Fatalf("only %d requests were compared: the property is close to vacuous", checked)
	}
}

// TestTokenStreamCellRoundTripsAndRefusesAMalformedCell is the token_stream cell's codec law:
// GIVEN any request family, WHEN it is encoded into the cell and decoded under the same seed,
// THEN it is the same family; and a cell with no separator or no component is refused, never
// read as another family.
func TestTokenStreamCellRoundTripsAndRefusesAMalformedCell(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	for i := 0; i < 200; i++ {
		seed := rng.Int63()
		fam := requestStreams(clientStreams(seed, rng.Intn(9)), rng.Int63n(1e6))
		if rng.Intn(2) == 0 {
			fam = requestStreams(windowStreams(clientStreams(seed, rng.Intn(9)), rng.Intn(4)), rng.Int63n(1e6))
		}
		got, err := recordTokenStreams(seed, TraceRecord{TokenStream: encodeTokenStream(fam)})
		if err != nil || got != fam {
			t.Fatalf("family %+v came back as %+v (err %v)", fam, got, err)
		}
	}
	if encodeTokenStream(sim.Streams{}) != "" {
		t.Fatal("a request that names no family must leave the cell empty")
	}
	for _, bad := range []string{"no-separator", "#request/1"} {
		if _, err := recordTokenStreams(1, TraceRecord{TokenStream: bad}); err == nil {
			t.Errorf("cell %q was accepted", bad)
		}
	}
}
