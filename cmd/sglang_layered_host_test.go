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

// longerWaits is a registry overlay in which a multimodal model's wait before an uncaptured prefill is 50 ms longer on
// every server.
func longerWaits(t *testing.T) string {
	t.Helper()
	dir, layered := t.TempDir(), "coefficients/layered"
	files, err := filepath.Glob(filepath.Join("../substrate/registry", layered, "h?00-*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, layered), 0o755); err != nil {
		t.Fatal(err)
	}
	entry, changed := regexp.MustCompile(`(- t_eager_multimodal:\n\s+value: )([\d.]+)`), 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		longer := entry.ReplaceAllFunc(b, func(m []byte) []byte {
			p := entry.FindSubmatch(m)
			v, err := strconv.ParseFloat(string(p[2]), 64)
			if err != nil {
				t.Fatal(err)
			}
			changed++
			return strconv.AppendFloat(p[1], v+50_000, 'f', -1, 64)
		})
		if err := os.WriteFile(filepath.Join(dir, layered, filepath.Base(f)), longer, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if changed < 2 {
		t.Fatalf("the overlay lengthens %d waits, want H100's and H200's", changed)
	}
	return dir
}

// GIVEN a registry whose wait before a multimodal model's uncaptured prefill is 50 ms longer
// WHEN steps of a multimodal model (Qwen3.5) and of a text model (Nemotron-3-Super) are priced
// THEN a multimodal prefill that no graph captured takes 50 ms more, once however many prompts it holds, and no other step
// moves: not a captured prefill, a decode, or a step of the text model.
func TestAMultimodalModelWaitsBeforeAnUncapturedPrefill(t *testing.T) {
	const multimodal, text = "qwen3.5-fp8-h100-tp8-ep8-sglang.yaml", "nemotron-3-super-bf16-h200-tp8-sglang.yaml"
	captured := []string{", cuda_graph_backend_prefill: disabled", ""} // the engine's default captures prefills
	two := kernel.Batch{Reqs: append(prefillBatch(32).Reqs, prefillBatch(32).Reqs...)}
	cases := []struct {
		name, file string
		replace    []string
		batch      kernel.Batch
		want       time.Duration
	}{
		{"uncaptured prefill", multimodal, nil, prefillBatch(64), 50 * time.Millisecond},
		{"two prompts in one uncaptured step", multimodal, nil, two, 50 * time.Millisecond},
		{"captured prefill", multimodal, captured, prefillBatch(64), 0},
		{"decode", multimodal, nil, decodeBatch(8, 2000), 0},
		{"text model's prefill", text, nil, prefillBatch(64), 0},
	}
	price := func() []time.Duration {
		var d []time.Duration
		for _, c := range cases {
			d = append(d, releasePool(t, c.file, "", c.replace...).StepTimeInto(c.batch, nil).Overlap)
		}
		return d
	}
	before := price()
	registryOverlays = []string{longerWaits(t)}
	t.Cleanup(func() { registryOverlays = nil })
	for i, after := range price() {
		if got := (after - before[i]).Round(time.Microsecond); got != cases[i].want {
			t.Errorf("%s: %v longer, want %v", cases[i].name, got, cases[i].want)
		}
	}
}

// GIVEN GLM-5 on SGLang and H200
// WHEN a step finishes a prompt outside a captured graph, and when one decodes inside it
// THEN the first states the host work in its price, no more than the whole of its issue, and the second states none.
func TestLayeredSGLangStatesTheHostWorkOfAStep(t *testing.T) {
	_, _, core := sglangLayeredOf(t, "glm-5-fp8-h200-tp8-sglang.yaml")
	l := core.(interface {
		kernel.Kernel
		HostIssue(kernel.Batch) (ahead, issued time.Duration)
	})
	ahead, issued := l.HostIssue(prefillBatch(1024))
	if price := l.StepTime(prefillBatch(1024)).Overlap; ahead <= 0 || issued < ahead || ahead >= price {
		t.Errorf("a prefill of %v states %v of %v of host work", price, ahead, issued)
	}
	if ahead, issued := l.HostIssue(kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: 1, Computed: 1024, PromptLen: 1024}}}); ahead != 0 || issued != 0 {
		t.Errorf("a decode states %v of %v of host work", ahead, issued)
	}
}
