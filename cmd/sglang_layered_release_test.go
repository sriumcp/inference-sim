// EXPERIMENTAL (DESIGN_R4 §2): what SGLang releases up to v0.5.11 launch that the pin does not.

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
)

// releasePool opens scenario file with replacements, as SGLang release build runs it ("" the pin).
func releasePool(t *testing.T, file, build string, replace ...string) *latencykernel.Layered {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, file))
	if err != nil {
		t.Fatal(err)
	}
	if build != "" {
		replace = append(replace, "engine: {trust", "engine: {"+sglangBuildKey+": "+build+", trust")
	}
	k, err := sglangLayeredOfDoc(strings.NewReplacer(replace...).Replace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// extraDecode is what a decode step of n requests costs in release build beyond the pin, in ms.
func extraDecode(t *testing.T, file, build string, replace ...string) func(n int) float64 {
	old, pin := releasePool(t, file, build, replace...), releasePool(t, file, "", replace...)
	return func(n int) float64 {
		b := decodeBatch(n, 4000)
		return (old.StepTimeInto(b, nil).Overlap.Seconds() - pin.StepTimeInto(b, nil).Overlap.Seconds()) * 1e3
	}
}

// GIVEN Qwen3.5 on a Blackwell GPU under a release that bundles the older DeepGEMM, and under the first that does not
// WHEN decode steps are priced THEN in 8 bits the older release is dearer for a few tokens, whose tiles it pads to 128 rows,
// the later release costs what the pin does, and in 4 bits, where DeepGEMM does not run, no release differs.
func TestAnOlderDeepGEMMPadsAShortStep(t *testing.T) {
	const file = "qwen3.5-nvfp4-b200-tp2-sglang.yaml"
	fp8 := []string{"-nvfp4", "-fp8", "quantization: modelopt_fp4, ", "", "tp: 2", "tp: 4", "moe_runner_backend: flashinfer_trtllm", "moe_runner_backend: auto"}
	for _, build := range []string{"v0.5.10", "v0.5.11"} {
		if x := extraDecode(t, file, build, fp8...)(4); x <= 0 {
			t.Errorf("%s in 8 bits: %v ms beyond the pin at 4 tokens", build, x)
		}
		if x := extraDecode(t, file, build)(4); x != 0 {
			t.Errorf("%s in 4 bits: %v ms beyond the pin", build, x)
		}
	}
	if x := extraDecode(t, file, "v0.5.12", fp8...)(4); x != 0 {
		t.Errorf("v0.5.12 in 8 bits: %v ms beyond the pin", x)
	}
}

// GIVEN GLM-5, whose indexer scales its weights in two launches up to v0.5.11 WHEN its decode steps are priced on Hopper,
// where the older DeepGEMM lays tiles out as the pin's does THEN the older release costs more by launches: the same at every
// number of requests to within a tenth.
func TestAnOlderIndexerCostsALaunchMoreALayer(t *testing.T) {
	const file = "glm-5-fp8-h200-tp8-sglang.yaml"
	extra := extraDecode(t, file, "v0.5.11")
	few, many := extra(4), extra(64)
	if few <= 0 || many < 0.9*few || many > 1.1*few {
		t.Errorf("%v ms beyond the pin at 4 requests, %v at 64", few, many)
	}
	if x := extraDecode(t, file, "v0.5.12")(4); x != 0 {
		t.Errorf("v0.5.12: %v ms beyond the pin", x)
	}
}
