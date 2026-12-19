package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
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

// A cell's metrics depend on the cell alone: run in one process in either order, or each in a
// process of its own, every cell's record is byte-identical. This is what makes the score
// independent of --jobs (each worker runs its share in-process, in some order).
func TestScore_InProcessRunsAreIndependentOfOrder(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cells.yaml")
	if err := os.WriteFile(path, []byte(scoreTestCells), 0o644); err != nil {
		t.Fatal(err)
	}
	cells, err := loadScoreCells(path)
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

// The score of a stored input document is the score of the run that wrote it.
func TestScore_InputDocumentRescoresIdentically(t *testing.T) {
	in := []byte(`{"protocol":"prereg3","split":"dev","cells":[{"id":"x","source":"sglang-nightly","model":"m","version":"1","tp":8,"dp":1,"ep":false,"mtp":false,"batch_size":1,
	 "rows":[{"commit":"a","metrics":{"last_ttft_s":1,"latency_s":4,"output_throughput":100,"input_throughput":8000}}]}],
	 "sims":{"standard":{"x":{"metrics":{"last_ttft_s":1.1,"latency_s":4.2,"output_throughput":95,"input_throughput":7400}}}}}`)
	p := filepath.Join(t.TempDir(), "in.json")
	if err := os.WriteFile(p, in, 0o644); err != nil {
		t.Fatal(err)
	}
	scoreInputPath, scoreKernel = p, false
	defer func() { scoreInputPath = "" }()
	var a, b bytes.Buffer
	if err := runScore(&a); err != nil {
		t.Fatal(err)
	}
	if err := runScore(&b); err != nil {
		t.Fatal(err)
	}
	if a.String() != b.String() || !bytes.Contains(a.Bytes(), []byte(`"gate": "E1"`)) {
		t.Fatalf("rescore differs or has no gates:\n%s", a.String())
	}
}
