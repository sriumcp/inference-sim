package score

import (
	"encoding/json"
	"math"
	"reflect"
	"testing"
)

func v(x float64) *float64 { return &x }

func ciRow(commit string, ttft float64) Row {
	return Row{Commit: commit, Metrics: Values{MedianTTFTms: v(ttft), MedianITLms: v(10), MedianTPOTms: v(10), OutputTputPerGPU: v(100)}}
}

// simVals is a sim off by the same ratio ttft/100 on every metric.
func simVals(ttft float64) Sim {
	r := ttft / 100
	return Sim{Metrics: &SimMetrics{Values: Values{MedianTTFTms: v(ttft), MedianITLms: v(10 * r), MedianTPOTms: v(10 * r), OutputTputPerGPU: v(100 * r)}}}
}

// vLLM CI's measured value collapses same-commit executions first (PREREG3 2.1): commit a's
// three executions count once.
func TestPrereg3_CIMeasuredCollapsesSameCommit(t *testing.T) {
	c := Cell{ID: "x", Source: SourceVLLMCI, Rows: []Row{ciRow("a", 10), ciRow("a", 20), ciRow("a", 30), ciRow("b", 40)}}
	if got := *measured3(c, ServingMetrics)[MedianTTFTms]; got != 30 {
		t.Fatalf("measured TTFT = %v, want median(median(10,20,30), 40) = 30", got)
	}
	c.Source = SourceSGLangNightly
	c.Rows = []Row{{Commit: "a", Metrics: Values{LastTTFTs: v(1)}}, {Commit: "a", Metrics: Values{LastTTFTs: v(2)}},
		{Commit: "b", Metrics: Values{LastTTFTs: v(9)}}, {Commit: "z", FloorOnly: true, Metrics: Values{LastTTFTs: v(100)}}}
	if got := *measured3(c, StaticBatchMetrics)[LastTTFTs]; got != 2 {
		t.Fatalf("SGLang measured = %v, want the plain median over non-floor-only rows, 2", got)
	}
}

// F1 pools same-commit residuals only; F2 pools each cell's commit values about its median.
func TestPrereg3_FloorsSeparateSameCommitFromDrift(t *testing.T) {
	cells := []Cell{{ID: "x", Source: SourceVLLMCI, Rows: []Row{ciRow("a", 100), ciRow("a", 100), ciRow("b", 200), ciRow("c", 400)}}}
	fl := floors3(SourceVLLMCI, cells, ServingMetrics, nil)
	f1 := fl["F1 (same commit)"][MedianTTFTms]
	if f1.N != 2 || f1.Groups != 1 || *f1.Sigma != 0 {
		t.Fatalf("F1 = %+v, want 2 zero residuals in 1 group", f1)
	}
	f2 := fl["F2 (window commits)"][MedianTTFTms]
	want := madScale * math.Log(2) // residuals log(1/2), 0, log 2
	if f2.N != 3 || math.Abs(*f2.Sigma-want) > 1e-12 {
		t.Fatalf("F2 = %+v, want sigma %v over 3 residuals", f2, want)
	}
}

func scoreOf(t *testing.T, in *Input) *Report3 {
	t.Helper()
	r, err := ScorePrereg3(in, Options{Cores: []string{"standard", "layered"}, Baseline: "standard", Candidate: "layered"})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// E1 and E2 on held-out cells: a candidate 5% off passes E1 and beats a baseline 20% off; the
// verdict does not depend on the order of the cells.
func TestPrereg3_GatesAndOrderInvariance(t *testing.T) {
	var cells []Cell
	sims := map[string]map[string]Sim{"standard": {}, "layered": {}}
	for i, id := range []string{"c1", "c2", "c3"} {
		cells = append(cells, Cell{ID: id, Source: SourceVLLMCI, Model: id, Rows: []Row{ciRow("a", 100)}})
		sims["standard"][id] = simVals(120 + float64(i))
		sims["layered"][id] = simVals(105 - float64(i))
	}
	in := &Input{Protocol: "prereg3", Split: "heldout", Cells: cells, Sims: sims}
	r := scoreOf(t, in)
	s := r.Sources[0]
	if !s.Pass || s.Scored != 3 {
		t.Fatalf("source = %+v", s)
	}
	for _, g := range s.Gates {
		if g.Diagnostic || !g.Pass {
			t.Fatalf("gate %+v: want a decided pass", g)
		}
	}
	rev := &Input{Protocol: "prereg3", Split: "heldout", Cells: []Cell{cells[2], cells[0], cells[1]}, Sims: sims}
	a, _ := json.Marshal(r.Sources)
	b, _ := json.Marshal(scoreOf(t, rev).Sources)
	if string(a) != string(b) {
		t.Fatalf("source scores depend on cell order")
	}
	in.Split = "dev"
	for _, g := range scoreOf(t, in).Sources[0].Gates {
		if !g.Diagnostic {
			t.Fatalf("a development gate must be diagnostic (amendment 2): %+v", g)
		}
	}
}

// A cell a core did not price is reported with its reason and left out of the pooled set.
func TestPrereg3_UnpricedCellIsNamedNotPooled(t *testing.T) {
	cells := []Cell{{ID: "c1", Source: SourceVLLMCI, Rows: []Row{ciRow("a", 100)}}, {ID: "c2", Source: SourceVLLMCI, Rows: []Row{ciRow("a", 100)}}}
	sims := map[string]map[string]Sim{"standard": {"c1": simVals(110), "c2": simVals(110)},
		"layered": {"c1": simVals(101), "c2": {Skipped: "layered core not priced yet"}}}
	r := scoreOf(t, &Input{Split: "dev", Cells: cells, Sims: sims})
	if r.Sources[0].Scored != 1 || r.Cells[1].Why["layered"] != "layered core not priced yet" {
		t.Fatalf("scored %d, why %v", r.Sources[0].Scored, r.Cells[1].Why)
	}
}

func i64(x int64) *int64 { return &x }

// Serving metrics follow vllm bench serve: tpot only over requests with more than one output
// token; itl pooled over requests; throughput = tokens / (last end - first send) / gpus.
func TestServing_BenchmarkDefinitions(t *testing.T) {
	rows := []Request{
		{ArrivalUs: 0, TTFTUs: i64(1000), TPOTUs: v(500), E2EUs: 2000, OutputTokens: 3, GapsUs: []int64{500, 500}},
		{ArrivalUs: 1000, TTFTUs: i64(3000), TPOTUs: v(9999), E2EUs: 3000, OutputTokens: 1},
	}
	p := Serving(rows, 2)
	want := Values{MedianTTFTms: v(2), MedianTPOTms: v(0.5), MedianITLms: v(0.5), OutputTputPerGPU: v(4.0 / 0.004 / 2)}
	if !reflect.DeepEqual(p.Values, want) {
		t.Fatalf("got %v want %v", p.Values, want)
	}
}

// Static batch follows one_batch_server: last_ttft is the latest first token, output
// throughput counts bs*osl over the decode window.
func TestStaticBatch_ToolDefinitions(t *testing.T) {
	rows := []Request{{ArrivalUs: 1e6, TTFTUs: i64(2e5), E2EUs: 3e6}, {ArrivalUs: 1e6, TTFTUs: i64(5e5), E2EUs: 2e6}}
	got := StaticBatch(rows, 1e6, 8192, 512)
	if *got[LastTTFTs] != 0.5 || *got[LatencyS] != 3 || *got[OutputThroughput] != 2*512/2.5 || *got[InputThroughput] != 2*8192/0.5 {
		t.Fatalf("got %v", got)
	}
}
