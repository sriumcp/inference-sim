package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"

	"github.com/inference-sim/inference-sim/sim/score"
)

// scoreTestCells are three small cells, one per client protocol: a vLLM CI repetitions cell, an
// InferenceX-style closed-loop cell with numpy-legacy lengths, and an SGLang static batch.
const scoreTestCells = `
- id: ci-gpt-oss
  model: gpt-oss-120b
  engine: vllm
  version: 0.35.0
  hardware: h200
  tp: 4
  isl: 1024
  osl: 64
  concurrency: 8
  num_prompts: 24
  num_warmups: 4
  range_ratio: 0.0
  lengths: constant
  settings: {enable_prefix_caching: true}
  measured: {source: vllm-ci-perf, repetitions_per_row: 2}
- id: ix-gpt-oss
  model: gpt-oss-120b
  engine: vllm
  version: 0.35.0
  hardware: h200
  tp: 4
  isl: 512
  osl: 32
  concurrency: 4
  num_prompts: 16
  seed: 3
  measured: {source: inferencex}
- id: sgl-kimi
  model: kimi-k2.5
  engine: sglang
  version: 1.0.0
  hardware: h200
  tp: 8
  workload: static-batch
  batch_size: 4
  isl: 2048
  osl: 32
  measured: {source: sglang-nightly}
`

func runScoreCellsInProcess(t *testing.T, cells []*scoreCell, work string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, c := range cells {
		s := runCellOnce(c, coreStandard, work, "")
		s.WallS = 0
		if s.Sim.Metrics == nil {
			t.Fatalf("cell %s: %s%s", c.ID, s.Sim.Error, s.Sim.Skipped)
		}
		b, _ := json.Marshal(s)
		out[c.ID] = string(b)
	}
	return out
}

// GIVEN cells run in-process WHEN their order changes or a cell is rerun after others THEN each
// cell's record is byte-identical (INV-6 across in-process runs). A cell's metrics depend on the cell alone: run in one process in either order, or each in a
// process of its own, every cell's record is byte-identical. This is what makes the score
// independent of --jobs (each worker runs its share in-process, in some order).
func TestScore_InProcessRunsAreIndependentOfOrder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cells.yaml")
	if err := os.WriteFile(path, []byte(scoreTestCells), 0o644); err != nil {
		t.Fatal(err)
	}
	cells, err := loadScoreCells(path, "")
	if err != nil {
		t.Fatal(err)
	}
	scoreDataArgs = []string{"--defaults-filepath", "../defaults.yaml"} // tests run in cmd/
	defer func() { scoreDataArgs = nil }()
	forward := runScoreCellsInProcess(t, cells, filepath.Join(dir, "a"))
	rev := []*scoreCell{cells[2], cells[1], cells[0]}
	backward := runScoreCellsInProcess(t, rev, filepath.Join(dir, "b"))
	again := runScoreCellsInProcess(t, cells[1:2], filepath.Join(dir, "c"))
	for id, f := range forward {
		if backward[id] != f {
			t.Errorf("cell %s differs with the order of the cells:\n%s\n%s", id, f, backward[id])
		}
	}
	if again["ix-gpt-oss"] != forward["ix-gpt-oss"] {
		t.Errorf("a cell rerun after others differs from its first run")
	}
	// The protocols left their marks: repetitions have phases, the static batch its four metrics.
	var ci, sb cellSim
	_ = json.Unmarshal([]byte(forward["ci-gpt-oss"]), &ci)
	_ = json.Unmarshal([]byte(forward["sgl-kimi"]), &sb)
	if len(ci.Sim.Metrics.Phases) != 2 || len(sb.Sim.Metrics.Values) != 4 {
		t.Fatalf("phases %d, static-batch metrics %d", len(ci.Sim.Metrics.Phases), len(sb.Sim.Metrics.Values))
	}
}

// GIVEN a run's scoring input document WHEN it is written out (--write-input) and scored again
// (--input) THEN the score equals the run's (differential: the document loses nothing the score
// reads; INV-6). The cells' sims are real runs; the measured rows are drawn from a seeded stream.
func TestScore_StoredInputRescoresToTheRunsScore(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cells.yaml")
	if err := os.WriteFile(path, []byte(scoreTestCells), 0o644); err != nil {
		t.Fatal(err)
	}
	cells, err := loadScoreCells(path, "")
	if err != nil {
		t.Fatal(err)
	}
	scoreDataArgs = []string{"--defaults-filepath", "../defaults.yaml"}
	defer func() { scoreDataArgs = nil }()
	var sims []cellSim
	for _, c := range cells {
		sims = append(sims, runCellOnce(c, coreStandard, dir, ""))
	}
	rows := map[string][]score.Row{}
	r := rand.New(rand.NewSource(5))
	for _, s := range sims {
		for k := 0; k < 3; k++ {
			vals := score.Values{}
			for key, x := range s.Sim.Metrics.Values {
				y := *x * (0.8 + 0.4*r.Float64())
				vals[key] = &y
			}
			rows[s.ID] = append(rows[s.ID], score.Row{Commit: fmt.Sprint(k % 2), Metrics: vals})
		}
	}
	in := buildScoreInput(cells, rows, sims)
	var direct bytes.Buffer
	if err := scoreDocument(&direct, in, nil); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(in)
	p := filepath.Join(dir, "in.json")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	scoreInputPath, scoreKernel = p, false
	defer func() { scoreInputPath = "" }()
	var stored bytes.Buffer
	if err := runScore(&stored); err != nil {
		t.Fatal(err)
	}
	if direct.String() != stored.String() {
		t.Fatalf("the stored document scores differently from the run")
	}
	var rep score.Report3
	if err := json.Unmarshal(direct.Bytes(), &rep); err != nil || len(rep.Sources) != 3 {
		t.Fatalf("want one score per source (3), got %d (%v)", len(rep.Sources), err)
	}
	// The static-batch source is broken down by batch size (PREREG3 4.2).
	strata := map[string]bool{}
	for _, s := range rep.Sources {
		for _, st := range s.Strata {
			strata[s.Source+"/"+st.Name] = true
		}
	}
	if !strata["sglang-nightly/batch size 4"] {
		t.Fatalf("no batch-size stratum for the static batch: %v", strata)
	}
}

// FuzzScoreCells: the cells-file parser refuses or accepts any document without panicking, and
// every cell it accepts has the defaults a run needs (dp, pp >= 1; gpus = tp*dp*pp unless stated).
func FuzzScoreCells(f *testing.F) {
	f.Add([]byte(scoreTestCells))
	f.Add([]byte("- {id: a, engine: vllm, tp: 2, isl: 1, osl: 1, concurrency: 1}\n"))
	dir := f.TempDir()
	f.Fuzz(func(t *testing.T, b []byte) {
		p := filepath.Join(dir, "c.yaml")
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		cells, err := loadScoreCells(p, "")
		if err != nil {
			return
		}
		for _, c := range cells {
			if c.DP < 1 || c.PP < 1 || c.GPUs == 0 || c.RangeRatio == nil {
				t.Fatalf("cell %s accepted without defaults: %+v", c.ID, c)
			}
		}
	})
}

// The derived settings apply as run_e2e.py applied them: a block size only to its model's cells
// and only when the cell states none; recipe-only settings never reach the scenario; a cell the
// file declares not scoreable is skipped with its reason.
func TestScore_DerivedSettings(t *testing.T) {
	dir := t.TempDir()
	cells := `
- {id: ci-glm-5.1-fp8-abc-tp8-8192x1024-c128, model: glm-5.1-fp8, engine: vllm, tp: 8, isl: 8, osl: 8, concurrency: 1, measured: {source: vllm-ci-perf}}
- {id: ci-glm-5.1-fp8-abd-tp8-8192x1024-c128, model: other, engine: vllm, tp: 8, isl: 8, osl: 8, concurrency: 1, measured: {source: vllm-ci-perf}}
- {id: ix-gpt-oss-120b-v0.22.0-tp4-8192x1024-c4, model: gpt-oss-120b, engine: vllm, tp: 4, isl: 8, osl: 8, concurrency: 1, settings: {block_size: 32}, measured: {source: inferencex}}
`
	p := filepath.Join(dir, "c.yaml")
	if err := os.WriteFile(p, []byte(cells), 0o644); err != nil {
		t.Fatal(err)
	}
	cs, err := loadScoreCells(p, "../substrate/registry/experiments/invariance/e2e/derived_settings.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cs[0].Settings["block_size"] == nil || cs[0].notScoreable == "" {
		t.Errorf("glm-5.1-fp8 cell: block_size %v, not scoreable %q", cs[0].Settings["block_size"], cs[0].notScoreable)
	}
	if cs[1].Settings["block_size"] != nil {
		t.Errorf("a block-size rule applied to another model's cell")
	}
	if cs[2].Settings["block_size"] != 32 {
		t.Errorf("a derived block size overrode the cell's own: %v", cs[2].Settings["block_size"])
	}
	for _, c := range cs {
		if _, ok := c.Settings["sampling"]; ok {
			t.Errorf("cell %s: the recipe-only setting sampling reached the scenario settings", c.ID)
		}
	}
}

// GIVEN a Result whose scored requests all completed WHEN the driver reads it THEN it reports no
// problem, and each phase's throughput is every output token of that phase over the phase's span
// per GPU (vllm bench serve). WHEN one scored request is missing THEN that request is the one named
// problem (whether it is absent or present with another fate) and the throughput is the same law
// over the requests that completed.
func TestScore_DriverReadsEveryScoredRequest(t *testing.T) {
	c := &scoreCell{ID: "x", Engine: "vllm", TP: 2, DP: 1, PP: 1, GPUs: 2, ISL: 100, OSL: 10, Concurrency: 2,
		NumPrompts: 4, Measured: scoreMeasured{Source: "vllm-ci-perf"}}
	law := func(rows []result.RequestRow) float64 {
		var tok, first, last int64 = 0, rows[0].ArrivalUs, 0
		for _, r := range rows {
			tok += int64(r.OutputTokens)
			first = min(first, r.ArrivalUs)
			last = max(last, r.ArrivalUs+*r.E2EUs)
		}
		return float64(tok) / (float64(last-first) / 1e6) / float64(c.GPUs)
	}
	near := func(a, b float64) bool { return a-b <= 1e-9*b && b-a <= 1e-9*b }
	r := rand.New(rand.NewSource(23))
	for trial := 0; trial < 50; trial++ {
		scored := map[int]scoredReq{}
		res := &result.Result{}
		for i := 0; i < 4; i++ {
			e2e, ttft, tpot := int64(1000+r.Intn(1e6)), int64(1+r.Intn(999)), float64(r.Intn(100))
			out := 1 + r.Intn(20)
			scored[i] = scoredReq{"main1", i, 100, out}
			res.RequestRows = append(res.RequestRows, result.RequestRow{ID: fmt.Sprintf("request_%d", i), Fate: result.FateCompleted,
				ArrivalUs: int64(r.Intn(1000)), TTFTUs: &ttft, TPOTUs: &tpot, E2EUs: &e2e, PromptTokens: 100, OutputTokens: out})
		}
		sm, problems := c.metricsOf(res, scored, map[string][]int64{})
		if got, want := *sm.Phases["main1"][score.OutputTputPerGPU], law(res.RequestRows); len(problems) != 0 || !near(got, want) {
			t.Fatalf("throughput %v, want %v; problems %v", got, want, problems)
		}
		drop := r.Intn(4)
		rest := append(append([]result.RequestRow{}, res.RequestRows[:drop]...), res.RequestRows[drop+1:]...)
		if trial%2 == 1 { // present in the Result, but it did not complete
			failed := res.RequestRows[drop]
			failed.Fate = []result.Fate{result.FateDropped, result.FateTimedOut, result.FateInFlightAtHorizon}[r.Intn(3)]
			res.RequestRows = append(rest, failed)
		} else {
			res.RequestRows = rest
		}
		sm2, problems2 := c.metricsOf(res, scored, map[string][]int64{})
		named := fmt.Sprintf("request_%d ", drop)
		if got, want := *sm2.Phases["main1"][score.OutputTputPerGPU], law(rest); len(problems2) != 1 ||
			!strings.HasPrefix(problems2[0], named) || !near(got, want) {
			t.Fatalf("dropped request_%d: problems %v, throughput %v want %v", drop, problems2, got, want)
		}
	}
}
