package kernelmodel

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// v1TFrameOverlay is PREREG3 amendment 4's variant V1: the registry overlay holding t_frame.
const v1TFrameOverlay = "../../../../substrate/registry/experiments/invariance/theta/v1-tframe"

func openMiniMaxLayered(t *testing.T, doc string, overlays []string) *Model {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	o := DataOptions()
	o.RegistryOverlays = overlays
	d, err := OpenData(o)
	if err != nil {
		t.Fatal(err)
	}
	r := withEngineRules(Repos{Scenarios: dir, Data: d})
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func hasOrigin(os []kernel.CoefficientOrigin, name, set string) bool {
	for _, o := range os {
		if o.Name == name && o.Set == set {
			return true
		}
	}
	return false
}

// GIVEN MiniMax-M2.5 TP4 on the layered core, opened with the embedded θ (V0) and with the V1
// overlay (--registry-overlay theta/v1-tframe)
// WHEN the same steps are priced
// THEN a full-graph decode step (no Python frames) prices identically; under cudagraph_mode
// PIECEWISE (the fit cells' mode) a small decode step, host-bound with the piece glue's and the
// attention split ops' frames, prices lower under V1 by exactly the plan's frames times
// (t_pyop - t_frame); and only V1's kernel provenance names t_frame from h200-tframe.
func TestLayeredTFrameVariantIsSelectedByTheOverlay(t *testing.T) {
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t)) // a θ without the optional host terms
	v0 := openMiniMaxLayered(t, minimaxScenarioDoc, nil)
	v1 := openMiniMaxLayered(t, minimaxScenarioDoc, []string{v1TFrameOverlay})
	decode := make([]kernel.ReqShape, 8)
	for i := range decode {
		decode[i] = kernel.ReqShape{Scheduled: 1, Computed: 1000, PromptLen: 1000}
	}
	if a, b := v0.StepTimeOfShapes(decode), v1.StepTimeOfShapes(decode); a != b {
		t.Errorf("full-graph decode: V0 %d us, V1 %d us; no frame runs, so they must agree", a, b)
	}
	pw := strings.Replace(minimaxScenarioDoc, "block_size: 64,", "block_size: 64, compilation_config: {cudagraph_mode: PIECEWISE},", 1)
	if pw == minimaxScenarioDoc {
		t.Fatal("the PIECEWISE variant did not apply")
	}
	pw0, pw1 := openMiniMaxLayered(t, pw, nil), openMiniMaxLayered(t, pw, []string{v1TFrameOverlay})
	// The frames a PIECEWISE step runs (plan.HostActions): the piece glue's per piece and the
	// attention split ops' per attention layer, at the 2.9565 us (t_pyop) and 0.75 us (t_frame) of record.
	pl := pw0.Lowered().Plan
	attn := 0
	for i := range pl.Forward {
		if pl.Forward[i].Role == plan.RoleAttention {
			attn++
		}
	}
	frames := float64(pl.HostActions.Pieces)*pl.HostActions.PieceGlue.Frames + float64(attn)*pl.HostActions.EagerAttention.Frames
	if frames <= 0 || pl.HostActions.PieceGlue.Frames == 0 || pl.HostActions.EagerAttention.Frames == 0 {
		t.Fatalf("the plan states no frames (pieces %d, glue %v, attention %v)", pl.HostActions.Pieces, pl.HostActions.PieceGlue, pl.HostActions.EagerAttention)
	}
	wantDelta := frames * (2.9565130727421596 - 0.75)
	for _, b := range []int{2, 4} {
		a, c := pw0.StepTimeOfShapes(decode[:b]), pw1.StepTimeOfShapes(decode[:b])
		if math.Abs(float64(a-c)-wantDelta) > 1.5 {
			t.Errorf("PIECEWISE decode B %d: V0 - V1 = %d us, want %.1f us (%v frames)", b, a-c, wantDelta, frames)
		}
		t.Logf("PIECEWISE decode B %d: V0 %d us, V1 %d us", b, a, c)
	}
	p0, p1 := v0.Kernel().Provenance(), v1.Kernel().Provenance()
	if hasOrigin(p0, "t_frame", "h200-tframe") || !hasOrigin(p1, "t_frame", "h200-tframe") {
		t.Errorf("t_frame in provenance: V0 %v, V1 %v", hasOrigin(p0, "t_frame", "h200-tframe"), hasOrigin(p1, "t_frame", "h200-tframe"))
	}
	if len(p1) != len(p0)+1 {
		t.Errorf("V1 provenance has %d entries, V0 %d: V1 adds exactly t_frame", len(p1), len(p0))
	}
}
