package lowering

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	blisschemas "github.com/inference-sim/inference-sim/substrate/contracts"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	vllmrules "github.com/inference-sim/inference-sim/engines/vllm/core/rulepack"
	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// lowerLayeredDSV4 lowers DeepSeek-V4-Pro on one H200 node for the layered core with the parallel
// layout and moe_backend stated.
func lowerLayeredDSV4(t *testing.T, parallel, backend string) (*plan.Lowered, error) {
	t.Helper()
	return lowerLayered(t, "deepseek-v4-pro", "h200", parallel, backend)
}

// lowerLayered is lowerLayeredDSV4 for a model and chip of the catalog.
func lowerLayered(t *testing.T, name, hw, parallel, backend string) (*plan.Lowered, error) {
	t.Helper()
	eng := "{}"
	if backend != "" {
		eng = "{moe_backend: " + backend + "}"
	}
	return lowerLayeredWith(t, name, hw, parallel, eng, "")
}

// lowerLayeredWith states the pool's whole engine block, and the catalog graph of its drafter where it names one.
func lowerLayeredWith(t *testing.T, name, hw, parallel, eng, drafter string) (*plan.Lowered, error) {
	t.Helper()
	body := fmt.Sprintf("kind: Scenario\nname: l\nmodel: %s\ncoefficients: [cost-model-primitives]\n"+
		"engine: {kind: vllm}\ncluster:\n  hardware: %s\n  fabric: ib-400g\n  nodes: 1\n  gpus_per_node: 8\n---\n"+
		"kind: Deployment\nname: d\npools:\n  - role: colocated\n    nodes: 1\n    parallel: {%s}\n    engine: %s\npricing:\n  core: layered\n",
		name, hw, parallel, eng)
	path := filepath.Join(t.TempDir(), "s.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	sc, dep, err := blisschemas.LoadBundle(path)
	if err != nil {
		t.Fatal(err)
	}
	g, err := data.Model(name)
	if err != nil {
		t.Fatal(err)
	}
	chip, err := data.Chip(hw)
	if err != nil {
		t.Fatal(err)
	}
	s, err := vllmsettings.OfPool(dep, 0)
	if err != nil {
		t.Fatal(err)
	}
	var draft *model.Graph
	if drafter != "" {
		if draft, err = data.Model(drafter); err != nil {
			t.Fatal(err)
		}
	}
	return Lower(Input{Scenario: sc, Deployment: dep, Model: g, Draft: draft, Chip: chip, Rules: vllmrules.Lookup(rulesVersion), Settings: s})
}

// GIVEN DeepSeek-V4-Pro on H200, whose MXFP4 experts run Humming at moe_backend auto on sm90 at the
// pin (select_deepseek_v4_mxfp4_moe_backend, oracle/mxfp4.py:501-526@3b3ffc97) as an indexed GEMM
// without expert parallelism and a grouped_contiguous one with it (fused_humming_moe.py:123-137)
// WHEN the layered forward is lowered at TP8 with moe_backend unset, auto, humming and marlin, and
// under expert parallelism with moe_backend unset and marlin
// THEN unset, auto and humming lower every layer's experts on Humming's row with block-FP8
// activations in groups of 128 (Shape.HeadDim); marlin lowers them on Marlin's MoE row with none;
// expert parallelism lowers on both, and Humming's activations are gathered in fp8, quantized ahead of the dispatch.
func TestDeepSeekV4ExpertsLowerOnTheBackendThePinSelects(t *testing.T) {
	tp8 := "tp: 8, pp: 1, dp: 1"
	for _, c := range []struct {
		stated  string
		humming bool
	}{{"", true}, {"auto", true}, {"humming", true}, {"marlin", false}} {
		l, err := lowerLayeredDSV4(t, tp8, c.stated)
		if err != nil {
			t.Fatalf("moe_backend %q: %v", c.stated, err)
		}
		n := 0
		for _, e := range l.Plan.Forward {
			if e.Role != plan.RoleExperts {
				continue
			}
			n++
			onHumming := e.Primitive == rowHumming.prim && e.KernelImpl.Library == rowHumming.lib
			onMarlin := e.Primitive == rowMarlinMoE.prim && e.KernelImpl.Library == rowMarlinMoE.lib
			if c.humming != onHumming || c.humming == onMarlin || (e.Shape.HeadDim == 128) != c.humming {
				t.Fatalf("moe_backend %q: layer %d experts %s %+v head_dim %d", c.stated, e.Layer, e.Primitive, e.KernelImpl, e.Shape.HeadDim)
			}
		}
		if n == 0 {
			t.Fatalf("moe_backend %q: no experts entry", c.stated)
		}
	}
	ep := "tp: 1, pp: 1, dp: 8, enable_expert_parallel: true"
	for backend, bits := range map[string]int{"": 8, "marlin": 0} {
		l, err := lowerLayeredDSV4(t, ep, backend)
		if err != nil {
			t.Errorf("EP on %q: %v", backend, err)
			continue
		}
		for _, e := range l.Plan.Forward {
			if e.Role == plan.RoleMoEDispatch && int(e.Shape.Format.PayloadBits) != bits {
				t.Fatalf("EP on %q dispatches activations of %d bits, want %d (0: bf16)", backend, e.Shape.Format.PayloadBits, bits)
			}
		}
	}
}
