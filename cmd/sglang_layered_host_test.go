// EXPERIMENTAL (DESIGN_R4 §2): where the layered core takes SGLang's host times from.

package cmd

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// hostTimesTimes is a registry overlay whose SGLang host times of the standard core (a request's fixed admission and an
// uncaptured kernel's issue) are factor times the registry's.
func hostTimesTimes(t *testing.T, factor float64) string {
	t.Helper()
	const file = "coefficients/cost-model-host-overheads.yaml"
	b, err := os.ReadFile(filepath.Join("../substrate/registry", file))
	if err != nil {
		t.Fatal(err)
	}
	entry := regexp.MustCompile(`(- (?:host_admission_per_request|host_issue_eager_per_kernel|host_issue_eager_decode_per_kernel):\n\s+value: )([\d.]+)`)
	scaled := entry.ReplaceAllFunc(b, func(m []byte) []byte {
		p := entry.FindSubmatch(m)
		v, err := strconv.ParseFloat(string(p[2]), 64)
		if err != nil {
			t.Fatal(err)
		}
		return strconv.AppendFloat(p[1], factor*v, 'f', -1, 64)
	})
	scaled = regexp.MustCompile(`(?m)^\s+ci95: .*\n`).ReplaceAll(scaled, nil)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "coefficients"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), scaled, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// GIVEN GLM-5 on SGLang and H200, and a registry whose host times of the standard core are ten times as long
// WHEN a step finishes a prompt outside a captured graph
// THEN the standard core's price rises and the layered core's does not move: it reads its own constants alone.
func TestLayeredSGLangReadsNoHostTimeOfTheStandardCore(t *testing.T) {
	const file = "glm-5-fp8-h200-tp8-sglang.yaml"
	prices := func() (standard, layered time.Duration) {
		_, k, l := sglangLayeredOf(t, file)
		return k.StepTime(prefillBatch(1024)).Overlap, l.StepTime(prefillBatch(1024)).Overlap
	}
	standard, layered := prices()
	registryOverlays = []string{hostTimesTimes(t, 10)}
	t.Cleanup(func() { registryOverlays = nil })
	slowStandard, slowLayered := prices()
	if slowStandard <= standard {
		t.Errorf("standard core: %v with the longer host times, %v without", slowStandard, standard)
	}
	if slowLayered != layered {
		t.Errorf("layered core: %v with the standard core's host times tenfold, %v without", slowLayered, layered)
	}
}

// GIVEN a multimodal model (Qwen3.5) and a text model (Nemotron-3-Super) on SGLang, each with prefill graphs and without
// WHEN short steps are priced
// THEN the multimodal model alone waits before a prefill no graph captured: once a step however many prompts it holds,
// and never before a captured prefill or a decode.
func TestAMultimodalModelWaitsBeforeAnUncapturedPrefill(t *testing.T) {
	const multimodal, text = "qwen3.5-fp8-h100-tp8-ep8-sglang.yaml", "nemotron-3-super-bf16-h200-tp8-sglang.yaml"
	// The engine's default captures prefills; Qwen3.5's scenario turns that off.
	ms := func(file string, b kernel.Batch, graphs bool) float64 {
		var replace []string
		switch {
		case graphs && file == multimodal:
			replace = []string{", cuda_graph_backend_prefill: disabled", ""}
		case !graphs && file == text:
			replace = []string{"engine: {trust", "engine: {cuda_graph_backend_prefill: disabled, trust"}
		}
		return releasePool(t, file, "", replace...).StepTimeInto(b, nil).Overlap.Seconds() * 1e3
	}
	one := prefillBatch(64)
	two := kernel.Batch{Reqs: append(prefillBatch(32).Reqs, prefillBatch(32).Reqs...)}

	extra := ms(multimodal, one, false) - ms(multimodal, one, true)
	if other := ms(text, one, false) - ms(text, one, true); extra < 80 || other > extra/2 {
		t.Errorf("an uncaptured prefill costs the multimodal model %.1f ms more and the text model %.1f", extra, other)
	}
	if a, b := ms(multimodal, one, false), ms(multimodal, two, false); b > 1.2*a {
		t.Errorf("two prompts in a step take %.1f ms, one %.1f: the wait is once a step", b, a)
	}
	if a, b := ms(multimodal, decodeBatch(8, 2000), false), ms(multimodal, decodeBatch(8, 2000), true); a != b {
		t.Errorf("a decode step takes %.2f ms without prefill graphs, %.2f with", a, b)
	}
}
