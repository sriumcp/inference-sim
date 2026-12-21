package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/sim"
)

// TestFullStepLeg is the re-exec target for runPPLeg's full-step leg: TestKernelCLILeg with the
// engine driven by its full Schedule and Complete (sim.SetDeltasForTest), the reference the delta
// path must reproduce.
func TestFullStepLeg(t *testing.T) {
	if os.Getenv(kernelCLIArgsEnv) == "" {
		t.Skip("re-exec target only; driven by runPPLeg")
	}
	sim.SetDeltasForTest(false)
	TestKernelCLILeg(t)
}

// runPPLeg runs `blis <args...>` in a child process, by deltas or (full) in full steps, and returns
// its Result without the process's own fields, and the fast-path report it left out.
func runPPLeg(t *testing.T, full bool, args ...string) (map[string]any, map[string]any) {
	t.Helper()
	all := append(append([]string{}, args...), "--catalog", testCatalogDir(), "--registry", testRegistryDir(),
		"--defaults-filepath", "../defaults.yaml")
	leg := "^TestKernelCLILeg$"
	if full {
		leg = "^TestFullStepLeg$"
	}
	c := exec.Command(os.Args[0], "-test.run="+leg)
	c.Env = append(os.Environ(), kernelCLIArgsEnv+"="+strings.Join(all, "\x1f"))
	var out, errBuf bytes.Buffer
	c.Stdout, c.Stderr = &out, &errBuf
	if err := c.Run(); err != nil {
		t.Fatalf("blis %s (full steps %v): %v\n%s", strings.Join(args, " "), full, err, errBuf.String())
	}
	var res map[string]any
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("blis %s: the Result is not JSON: %v", strings.Join(args, " "), err)
	}
	rt, _ := res["runtime"].(map[string]any)
	fp, _ := rt["fast_path"].(map[string]any)
	delete(res, "runtime")
	delete(res, "revisions")
	return res, fp
}

// sumKey is the sum of every number a document holds under key.
func sumKey(v any, key string) float64 {
	var n float64
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if f, ok := e.(float64); ok && k == key {
				n += f
			}
			n += sumKey(e, key)
		}
	case []any:
		for _, e := range x {
			n += sumKey(e, key)
		}
	}
	return n
}

// ppDeltaScenarios writes the pipeline-parallel scenarios the cases below run, each derived from a
// shipped scenario by the fields that state its layout and its KV budget.
func ppDeltaScenarios(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	raw, err := os.ReadFile("../testdata/kernel/aisimulate/llama-3.1-70b-instruct-h200-fp8-vllm-tp4.yaml")
	if err != nil {
		t.Fatal(err)
	}
	derive := func(name, tp, pp, extra string) {
		s := string(raw)
		for _, e := range [][2]string{{"name: llama-3.1-70b-instruct-h200-fp8-vllm-tp4", "name: " + name},
			{"      tp: 4", "      tp: " + tp}, {"      pp: 1", "      pp: " + pp},
			{"      quantization: fp8\n", "      quantization: fp8\n" + extra}} {
			if !strings.Contains(s, e[0]) {
				t.Fatalf("%q not found", e[0])
			}
			s = strings.ReplaceAll(s, e[0], e[1])
		}
		if err := os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	derive("pp2", "2", "2", "")
	derive("pp4", "1", "4", "")
	derive("pp2small", "2", "2", "      gpu_memory_utilization: 0.3\n")
	derive("pp2budget", "2", "2", "      max_num_batched_tokens: 2048\n")
	lora := "lora:\n  adapter_capacity: 2\n  adapters:\n    - id: a0\n      rank: 8\n    - id: a1\n      rank: 16\n    - id: a2\n      rank: 32\n"
	if err := os.WriteFile(filepath.Join(dir, "lora.yaml"), []byte(lora), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestPipelineDeltaPathIsTheFullPath is the delta path's law under pipeline stages (RFC
// delta-engine-contract, PP on the delta path). GIVEN a pipeline-parallel deployment, WHEN it runs
// with its batches stated as deltas in lanes and in full steps, THEN the Result is the full-step
// Result outside the process's own fields: every request's token times, every step's busy and
// class time, every engine report. The cases vary the stage count, the concurrency, the prefill
// chunking and the KV budget (preemptions). The delta leg must take the fast path: every forward
// pass a delta step, no refusal (Result.runtime.fast_path), and the full-step leg none.
func TestPipelineDeltaPathIsTheFullPath(t *testing.T) {
	if testing.Short() {
		t.Skip("runs every case twice")
	}
	dir := ppDeltaScenarios(t)
	long := []string{"--prompt-tokens", "3000", "--prompt-tokens-max", "7000", "--output-tokens", "1500", "--output-tokens-max", "6000"}
	cases := []struct {
		name     string
		args     []string
		preempts bool
	}{
		{"pp2", []string{"--scenario", "pp2.yaml", "--rate", "20", "--num-requests", "150"}, false},
		{"pp4", []string{"--scenario", "pp4.yaml", "--rate", "20", "--num-requests", "150"}, false},
		{"pp2-closed-loop", []string{"--scenario", "pp2.yaml", "--concurrency", "48", "--num-requests", "150"}, false},
		{"pp2-one-client", []string{"--scenario", "pp2.yaml", "--concurrency", "1", "--num-requests", "20"}, false},
		{"pp2-chunked-prefill", append([]string{"--scenario", "pp2budget.yaml", "--rate", "30", "--num-requests", "120"}, long...), false},
		{"pp2-preemption", append([]string{"--scenario", "pp2small.yaml", "--rate", "40", "--num-requests", "200"}, long...), true},
		{"pp2-lora", []string{"--scenario", "pp2.yaml", "--rate", "20", "--num-requests", "120", "--lora-config", "@lora"}, false},
		{"pp4-preemption-cluster", append([]string{"--scenario", "pp4.yaml", "--num-instances", "2", "--rate", "60", "--num-requests", "200"}, long...), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			args := append(append([]string{"run"}, c.args...), "--scenarios", dir)
			for i, a := range args {
				if a == "@lora" {
					args[i] = filepath.Join(dir, "lora.yaml")
				}
			}
			fast, fp := runPPLeg(t, false, args...)
			full, fpFull := runPPLeg(t, true, args...)
			if !reflect.DeepEqual(fast, full) {
				t.Fatalf("the Result differs between the delta path and full steps")
			}
			if fp["delta_steps"].(float64) == 0 || fp["full_steps"].(float64) != 0 || fp["refusals"] != nil {
				t.Errorf("the pipeline-parallel run left the delta path: %v", fp)
			}
			if fpFull["delta_steps"].(float64) != 0 || fpFull["full_steps"].(float64) == 0 {
				t.Errorf("the reference leg took delta steps: %v", fpFull)
			}
			if c.preempts && sumKey(fast, "preemptions") == 0 {
				t.Errorf("the case preempts nothing, so it does not exercise the freed-request wait")
			}
		})
	}
}
