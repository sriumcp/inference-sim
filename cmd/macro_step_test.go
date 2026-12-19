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

// TestMacroStepPerStepLeg is the re-exec target for runMacroLeg's per-step leg: TestKernelCLILeg
// with macro-stepping off (sim.SetMacroSteppingForTest), the per-event evaluation the windows
// must reproduce.
func TestMacroStepPerStepLeg(t *testing.T) {
	if os.Getenv(kernelCLIArgsEnv) == "" {
		t.Skip("re-exec target only; driven by runMacroLeg")
	}
	sim.SetMacroSteppingForTest(false)
	TestKernelCLILeg(t)
}

// runMacroLeg runs `blis <args...>` against the vendored catalog and registry in a child process,
// with macro-stepping on, or off (perStep), and returns its Result without the fields a run's
// process sets (runtime, revisions).
func runMacroLeg(t *testing.T, perStep bool, args ...string) map[string]any {
	t.Helper()
	full := append(append([]string{}, args...), "--catalog", testCatalogDir(), "--registry", testRegistryDir(),
		"--defaults-filepath", "../defaults.yaml")
	leg := "^TestKernelCLILeg$"
	if perStep {
		leg = "^TestMacroStepPerStepLeg$"
	}
	c := exec.Command(os.Args[0], "-test.run="+leg)
	c.Env = append(os.Environ(), kernelCLIArgsEnv+"="+strings.Join(full, "\x1f"))
	var out, errBuf bytes.Buffer
	c.Stdout, c.Stderr = &out, &errBuf
	if err := c.Run(); err != nil {
		t.Fatalf("blis %s (per step %v): %v\n%s", strings.Join(args, " "), perStep, err, errBuf.String())
	}
	var res map[string]any
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("blis %s: the Result is not JSON: %v", strings.Join(args, " "), err)
	}
	delete(res, "runtime")
	delete(res, "revisions")
	return res
}

// macroScenarios writes the scenarios the feature cases need beside the repository's: a
// pipeline-parallel deployment and a hybrid (Mamba) model, each derived from a shipped scenario
// by the one field that turns the feature on.
func macroScenarios(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	derive := func(src, name string, edits ...[2]string) {
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		s := string(raw)
		for _, e := range edits {
			if !strings.Contains(s, e[0]) {
				t.Fatalf("%s: %q not found", src, e[0])
			}
			s = strings.ReplaceAll(s, e[0], e[1])
		}
		if err := os.WriteFile(filepath.Join(dir, name+".yaml"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	derive("../testdata/kernel/aisimulate/llama-3.1-70b-instruct-h200-fp8-vllm-tp4.yaml", "pp2",
		[2]string{"name: llama-3.1-70b-instruct-h200-fp8-vllm-tp4", "name: pp2"}, [2]string{"      pp: 1", "      pp: 2"})
	derive("../examplescenarios/gpt-oss-120b-h100-fp4-vllm-tp2.yaml", "hybrid",
		[2]string{"name: gpt-oss-120b-h100-fp4-vllm-tp2", "name: hybrid"}, [2]string{"model: gpt-oss-120b", "model: granite-4.2-30b"},
		[2]string{"      quantization: nvfp4\n", ""}, [2]string{"      tp: 2", "      tp: 1"})
	lora := "lora:\n  adapter_capacity: 2\n  adapters:\n    - id: a0\n      rank: 8\n    - id: a1\n      rank: 16\n    - id: a2\n      rank: 32\n"
	if err := os.WriteFile(filepath.Join(dir, "lora.yaml"), []byte(lora), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestMacroStepping_EveryFeatureIsItsPerStepRun is macro-stepping's differential law over the
// features a run combines (RFC delta-engine-contract, H6). GIVEN a scenario that turns one
// feature on, WHEN it runs with windows and on the per-step reference path, THEN the Result is
// the per-step Result, outside the process's own fields -- every request's token
// times, every step's busy and class time, every router and engine report. Each case turns on one
// feature: data-parallel ranks with expert parallelism, pipeline stages, MTP speculative decoding,
// KV offload with a draft model, P/D disaggregation over a KV connector, a hybrid Mamba model,
// LoRA adapters, a multi-instance cluster, and SGLang. A replay of a run's trace is its run too
// (INV-13), with windows and without. That windows run at all on these paths is
// TestMacroStepping_IsThePerStepRun's guard (sim/cluster); this test is the per-feature reference
// comparison, mutation-checked by dropping the cluster-event and counter bounds.
func TestMacroStepping_EveryFeatureIsItsPerStepRun(t *testing.T) {
	if testing.Short() {
		t.Skip("runs every feature's scenario twice")
	}
	ex, _ := filepath.Abs("../examplescenarios")
	ai, _ := filepath.Abs(testScenarios)
	gen := macroScenarios(t)
	spec, _ := filepath.Abs("../testdata/scenarios")
	gate, _ := filepath.Abs("../testdata/bytegate/scenarios")
	load := []string{"--rate", "20", "--num-requests", "120"}
	cases := map[string][]string{
		"base":    {"--scenario", "llama-3.1-70b-instruct-h200-fp8-vllm-tp4.yaml", "--scenarios", ai},
		"dp-ep":   {"--scenario", "minimax-m2.5-b200-fp4-vllm-tp2-ep4-dp2.yaml", "--scenarios", ai},
		"pp":      {"--scenario", "pp2.yaml", "--scenarios", gen},
		"mtp":     {"--scenario", "deepseek-v4-pro-b300-fp4-vllm-tp4-mtp2.yaml", "--scenarios", ex},
		"offload": {"--scenario", "deepseek-v4.1-flash-h100-tp8-dspark5.yaml", "--scenarios", ex, "--prompt-tokens", "4096"},
		"pd":      {"--scenario", "glm-5-h200-3p1d-ib.yaml", "--scenarios", ex},
		"hybrid":  {"--scenario", "hybrid.yaml", "--scenarios", gen},
		"lora":    {"--scenario", "gpt-oss-120b-h100-fp4-vllm-tp2.yaml", "--scenarios", ex, "--lora-config", filepath.Join(gen, "lora.yaml")},
		"cluster": {"--scenario", "gpt-oss-120b-h100-fp4-vllm-tp2-2node.yaml", "--scenarios", ex, "--num-instances", "4"},
		"sglang":  {"--scenario", "qwen3.5-397b-a17b-b200-fp8-sglang-tp4.yaml", "--scenarios", ai},
		"closed":  {"--scenario", "gpt-oss-120b-h100-fp4-vllm-tp2.yaml", "--scenarios", ex, "--concurrency", "32"},
		// Steady drafters (RFC section 5, A4): vLLM MTP and SGLang EAGLE at acceptance rates
		// whose carries accept some drafts and not others.
		"mtp-35":       {"--scenario", "deepseek-v4-pro-b300-fp4-vllm-tp4-mtp2.yaml", "--scenarios", ex, "--speculative-acceptance-rate", "0.35"},
		"mtp3-70":      {"--scenario", "glm-5-h200-tp8-mtp3.yaml", "--scenarios", spec, "--speculative-acceptance-rate", "0.7"},
		"sglang-eagle": {"--scenario", "sglang-glm-eagle.yaml", "--scenarios", gate, "--speculative-thinking", "on", "--speculative-category", "coding"},
	}
	for name, args := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			run := append(append([]string{"run"}, args...), load...)
			if name == "closed" {
				run = append(append([]string{"run"}, args...), "--num-requests", "120")
			}
			macro, per := runMacroLeg(t, false, run...), runMacroLeg(t, true, run...)
			if !reflect.DeepEqual(macro, per) {
				t.Fatalf("the Result differs with macro-stepping")
			}
			if name != "base" && name != "closed" && name != "cluster" && name != "mtp-35" && name != "sglang-eagle" {
				return
			}
			prefix := filepath.Join(t.TempDir(), "trace")
			runMacroLeg(t, false, append(run, "--trace-output", prefix)...)
			scen := args[:4]
			if strings.HasPrefix(name, "mtp") || strings.HasPrefix(name, "sglang-") {
				scen = args // the acceptance flags are the run's, which replay states again
			}
			replay := append([]string{"replay", "--trace-header", prefix + ".yaml", "--trace-data", prefix + ".csv"}, scen...)
			if name == "cluster" {
				replay = append(replay, args[4:]...)
			}
			rm, rp := runMacroLeg(t, false, replay...), runMacroLeg(t, true, replay...)
			if !reflect.DeepEqual(rm, rp) {
				t.Fatalf("the replay's Result differs with macro-stepping")
			}
			for _, k := range []string{"metrics", "requests", "breakdowns"} {
				if !reflect.DeepEqual(rm[k], macro[k]) {
					t.Errorf("INV-13: the replay's %s differ from the run's", k)
				}
			}
		})
	}
}
