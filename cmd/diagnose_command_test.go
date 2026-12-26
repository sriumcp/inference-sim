package cmd

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/sim/diagnose"
	"github.com/inference-sim/inference-sim/sim/score"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// diagnoseTestCells are small closed-loop cells of one model whose loads, lengths and GPU counts
// differ, so that the costs respond differently from cell to cell.
func diagnoseTestCells() string {
	var b strings.Builder
	for i, c := range [][4]int{{1, 128, 32, 1}, {8, 128, 32, 1}, {32, 128, 32, 1}, {1, 4096, 16, 1}, {4, 4096, 16, 2}, {16, 1024, 32, 2}, {1, 128, 32, 4}, {32, 1024, 32, 4}} {
		fmt.Fprintf(&b, "- {id: c%d, model: gpt-oss-120b, engine: vllm, version: 0.35.0, hardware: h200, concurrency: %d, isl: %d, osl: %d, tp: %d, gpus: %d, num_prompts: %d, seed: 3, measured: {source: inferencex}}\n",
			i, c[0], c[1], c[2], c[3], c[3], 4*c[0])
	}
	return b.String()
}

func blisOutput(t *testing.T, args ...string) []byte {
	t.Helper()
	cmd := exec.Command(builtBlis(t), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("blis %s: %v\n%s", args[0], err, scoreTail(stderr.String(), 10))
	}
	return out
}

// GIVEN runs "measured" on a server whose one kind of cost is higher than the registry says WHEN
// they are diagnosed THEN that cost is named with the factor it was planted at; and runs of the
// registry's own server are at the noise floor.
func TestDiagnose_NamesThePlantedCost(t *testing.T) {
	data, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cells := filepath.Join(dir, "cells.yaml")
	if err := os.WriteFile(cells, []byte(diagnoseTestCells()), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(name string, planted theta.Cost, factor float64) diagnose.Group {
		args := []string{"score", "--sims-only", "--cells", cells, "--cores", coreLayered, "--baseline", coreLayered}
		if factor != 1 {
			overlay := filepath.Join(dir, name)
			for _, s := range data.LayeredSets() {
				if err := writeOverlaySet(theta.Raise(s, planted, factor), filepath.Join(overlay, "coefficients", "layered")); err != nil {
					t.Fatal(err)
				}
			}
			args = append(args, "--registry-overlay", overlay)
		}
		rows := map[string][]score.Row{}
		sc := bufio.NewScanner(bytes.NewReader(blisOutput(t, args...)))
		sc.Buffer(nil, 1<<26)
		for sc.Scan() {
			var s cellSim
			if err := json.Unmarshal(sc.Bytes(), &s); err != nil {
				t.Fatal(err)
			}
			if s.Sim.Metrics == nil {
				t.Fatalf("%s: %s%s", s.ID, s.Sim.Error, s.Sim.Skipped)
			}
			rows[s.ID] = []score.Row{{Metrics: s.Sim.Metrics.Values}}
		}
		b, err := json.Marshal(map[string]any{"cells": rows})
		if err != nil {
			t.Fatal(err)
		}
		measured := filepath.Join(dir, name+".json")
		if err := os.WriteFile(measured, b, 0o644); err != nil {
			t.Fatal(err)
		}
		var rep diagnoseReport
		if err := json.Unmarshal(blisOutput(t, "diagnose", "--cells", cells, "--measured", measured), &rep); err != nil {
			t.Fatal(err)
		}
		if len(rep.Groups) != 1 || rep.Groups[0].Runs != 8 || len(rep.Left) != 0 {
			t.Fatalf("%s: groups %+v, left out %+v", name, rep.Groups, rep.Left)
		}
		return rep.Groups[0]
	}
	if g := run("same", theta.CostMemory, 1); g.Verdict != diagnose.AtFloor {
		t.Errorf("the registry's own server: %s, %+v", g.Verdict, g.Suspects)
	}
	for _, c := range []theta.Cost{theta.CostMemory, theta.CostLaunch} {
		g := run(c.String(), c, 1.4)
		if s := g.Suspects[0]; s.Cost != c.String() || g.Verdict == diagnose.Unexplained || math.Abs(math.Log(s.Factor/1.4)) > 0.1 {
			t.Errorf("%s 1.4 times higher: %s, %+v", c, g.Verdict, g.Suspects)
		}
	}
}

// Held-out runs are refused: a diagnosis would turn their measured speeds into a repair.
func TestDiagnose_RefusesHeldOutCells(t *testing.T) {
	dir := t.TempDir()
	cells, rows := filepath.Join(dir, "cells.yaml"), filepath.Join(dir, "rows.json")
	held := strings.Replace(diagnoseTestCells(), "measured:", "split: {role: heldout}, measured:", 1)
	if err := os.WriteFile(cells, []byte(held), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rows, []byte(`{"cells": {}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(builtBlis(t), "diagnose", "--cells", cells, "--measured", rows).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "held out") {
		t.Fatalf("held-out cells: err %v\n%s", err, out)
	}
}
