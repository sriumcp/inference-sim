package kernelmodel

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// releaseDoc is a pool of model on four of chip (eight for the largest models) under the layered core (GLM-5 under the standard one), with the engine
// settings given.
func releaseDoc(model, chip string, settings ...string) string {
	core, tp := "layered", 4
	if model == "glm-5" {
		core = "standard"
	}
	if model == "glm-5" || model == "kimi-k2.5" {
		tp = 8
	}
	return fmt.Sprintf(`kind: Scenario
name: older-release
engine: {kind: vllm}
model: %s
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
cluster: {hardware: %s, nodes: 1, gpus_per_node: 8}
---
kind: Deployment
name: older-release
pricing: {core: %s}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: 1, enable_expert_parallel: false}
    engine: {%s}
`, model, chip, core, tp, strings.Join(append([]string{"max_model_len: 32768", "max_num_seqs: 64", "block_size: 64"}, settings...), ", "))
}

func openRelease(t *testing.T, doc string) (*Model, error) {
	t.Helper()
	r := DefaultRepos()
	r.Scenarios = t.TempDir()
	if err := os.WriteFile(filepath.Join(r.Scenarios, "s.yaml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	return Open("s.yaml", r)
}

// GIVEN a pool that names an older vLLM release WHEN it is opened THEN it runs as the pool that states that release's layers and
// defaults one by one, and not as the pin.
func TestNamedReleaseRunsAsItsSettingsStatedOneByOne(t *testing.T) {
	const profiled = "enable_extensible_kv_cache: false"
	for _, tc := range []struct {
		model, chip, release string
		stated               []string
	}{
		{"gpt-oss-120b", "h200", "v0.13.0", []string{"vllm_build: gpt-oss-v0.16", profiled, "async_scheduling: false"}},
		{"gpt-oss-120b", "h200", "v0.20.0", []string{"vllm_build: triton-kernels-v3.6.0-rebuild", profiled}},
		{"gpt-oss-120b", "b200", "v0.21.0", []string{"vllm_build: flashinfer-0.6.8", profiled, "max_cudagraph_capture_size: 128"}},
		{"minimax-m2.5", "b200", "v0.17.0", []string{"vllm_build: minimax-m2-v0.20", profiled, "moe_backend: triton", "max_cudagraph_capture_size: 128"}},
		{"kimi-k2.5", "h200", "v0.16.0", []string{"vllm_build: kimi-k2-v0.16", profiled, "moe_backend: marlin"}},
		{"gpt-oss-120b", "b200", "v0.20.0", []string{"vllm_build: flashinfer-tunes-powers", profiled, "max_cudagraph_capture_size: 128"}},
		{"glm-5", "h200", "v0.22.0", []string{profiled}},
	} {
		t.Run(tc.model+" "+tc.release, func(t *testing.T) {
			var got [3]string
			for i, settings := range [][]string{{"vllm_build: " + tc.release}, tc.stated, nil} {
				m, err := openRelease(t, releaseDoc(tc.model, tc.chip, settings...))
				if err != nil {
					t.Fatalf("%v: %v", settings, err)
				}
				s, err := m.SettingsCheckedByGroups()
				if err != nil {
					t.Fatal(err)
				}
				e, err := m.Engine()
				if err != nil {
					t.Fatal(err)
				}
				b, err := json.Marshal([]any{m.lowered.Plan, e, s.KVBlocks})
				if err != nil {
					t.Fatal(err)
				}
				got[i] = string(b)
			}
			if got[0] != got[1] {
				t.Errorf("the named release does not run as %v", tc.stated)
			}
			if got[0] == got[2] {
				t.Error("the named release runs as the pin")
			}
		})
	}
}

// GIVEN a pool that names a release and states one of its defaults otherwise WHEN it is opened THEN the stated value holds.
func TestStatedSettingWinsOverTheReleases(t *testing.T) {
	m, err := openRelease(t, releaseDoc("gpt-oss-120b", "h200", "vllm_build: v0.13.0", "async_scheduling: true"))
	if err != nil {
		t.Fatal(err)
	}
	if e, err := m.Engine(); err != nil || e.AsyncScheduling == nil || !*e.AsyncScheduling {
		t.Errorf("async_scheduling %v (%v), want the stated true", e.AsyncScheduling, err)
	}
}

// GIVEN a release WHEN this build does not model it THEN the pool is refused; WHEN it has not read the model's layers there THEN
// the assumptions say that the pin's stand in.
func TestReleaseThatIsNotModelledIsNeverSilent(t *testing.T) {
	for _, name := range []string{"v0.36.0", "v0.35.0", "v0.9.0", "0.16.0", "v1.0.0"} {
		if _, err := openRelease(t, releaseDoc("gpt-oss-120b", "h200", "vllm_build: "+name)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v, want a refusal that names it", name, err)
		}
	}
	for model, disclosed := range map[string]bool{"glm-5": true, "gpt-oss-120b": false} {
		m, err := openRelease(t, releaseDoc(model, "h200", "vllm_build: v0.22.0"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(m.EngineAssumptions(), "\n"), "layers were not read at that release"); got != disclosed {
			t.Errorf("%s: disclosed %v, want %v", model, got, disclosed)
		}
	}
}
