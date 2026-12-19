// Original to blis-vllm. EXPERIMENTAL: tests the experiment step-pricing options (exp_stepcost.go).

package vllmengine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/vllmengine/expstep"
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

// A step IR prices whole batches, so a pricer carrying one declines decode totals: the engine then
// offers no deltas and the IR sees the full batch (RFC delta-engine-contract, no-op default). The
// same kernel pricer without the IR keeps offering them.
func TestExpStepIRDeclinesDecodeTotals(t *testing.T) {
	Register()
	k, ok := pricerOf(openPool(t, "d071-032.yaml")).(kernelPricer)
	if !ok {
		t.Fatal("not the kernel pricer")
	}
	if _, ok := k.DecodeBounds(); !ok {
		t.Skip("this deployment's kernel offers no decode totals")
	}
	k.ir = &expstep.Model{}
	if _, ok := k.DecodeBounds(); ok {
		t.Fatal("a pricer with a step IR offers decode totals: deltas would hide steady decoders from the IR")
	}
}
