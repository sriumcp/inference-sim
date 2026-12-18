// Original to blis-vllm. EXPERIMENTAL: tests the experiment step-pricing options (exp_stepcost.go).

package vllmengine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// With no experiment option the pricer is the kernel's own value. --exp-step-ir-init appends the
// deployment's init document (model, TP, version, settings with the stated host) and prices nothing
// differently.
func TestExpStepCostOptions(t *testing.T) {
	Register()
	const name = "d071-032.yaml" // minimax-m2.5, b200, tp2
	kernel := pricerOf(openPool(t, name))
	if got, err := withExpStepCost(kernel, openPool(t, name), "v", Experiment{}); err != nil || !reflect.DeepEqual(got, kernel) {
		t.Fatalf("unset: withExpStepCost changed the pricer (%v)", err)
	}
	path := filepath.Join(t.TempDir(), "init.jsonl")
	got, err := withExpStepCost(kernel, openPool(t, name), "v", Experiment{StepIRInit: path, HostCPU: "test-cpu"})
	if err != nil || !reflect.DeepEqual(got, kernel) {
		t.Fatalf("init only: withExpStepCost changed the pricer (%v)", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Init *expInitDoc `json:"init"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.Init == nil {
		t.Fatalf("init line %q: %v", raw, err)
	}
	if m.Init.Settings["host_cpu"] != "test-cpu" {
		t.Errorf("init settings.host_cpu = %v, want the stated test-cpu", m.Init.Settings["host_cpu"])
	}
	if m.Init.Model == "" || m.Init.TP != 2 || m.Init.Version != "v" || len(m.Init.Settings) == 0 {
		t.Errorf("init line %+v: want model, tp 2, version and settings", *m.Init)
	}
}
