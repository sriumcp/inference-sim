// EXPERIMENTAL (DESIGN_R4 §2): what SGLang releases up to v0.5.11 launch that the pin does not.

package cmd

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/env"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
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

// extraDecode is what a decode step of n requests costs in release build beyond release than ("" the pin), in ms.
func extraDecode(t *testing.T, file, build, than string, replace ...string) func(n int) float64 {
	old, pin := releasePool(t, file, build, replace...), releasePool(t, file, than, replace...)
	return func(n int) float64 {
		b := decodeBatch(n, 4000)
		return (old.StepTimeInto(b, nil).Overlap.Seconds() - pin.StepTimeInto(b, nil).Overlap.Seconds()) * 1e3
	}
}

// GIVEN Qwen3.5 on a Blackwell GPU under the releases that bundle the older DeepGEMM, and under the first that does not
// WHEN decode steps are priced THEN in 8 bits the older release is dearer for a few tokens, whose tiles it pads to 128 rows, by more
// than in 4 bits, where DeepGEMM does not run and v0.5.11, whose launches cost v0.5.12's, stays within a tenth of that; the
// release after costs the same.
func TestAnOlderDeepGEMMPadsAShortStep(t *testing.T) {
	const file = "qwen3.5-nvfp4-b200-tp2-sglang.yaml"
	fp8 := []string{"-nvfp4", "-fp8", "quantization: modelopt_fp4, ", "", "tp: 2", "tp: 4", "moe_runner_backend: flashinfer_trtllm", "moe_runner_backend: auto"}
	for _, build := range []string{"v0.5.10", "v0.5.11"} {
		padded, other := extraDecode(t, file, build, "v0.5.12", fp8...)(4), extraDecode(t, file, build, "v0.5.12")(4)
		if padded <= max(other, 0) || build == "v0.5.11" && math.Abs(other) > 0.1*padded {
			t.Errorf("%s at 4 tokens: %v ms beyond v0.5.12 in 8 bits, %v in 4 bits", build, padded, other)
		}
	}
	if x := extraDecode(t, file, "v0.5.12", "v0.5.13", fp8...)(4); x != 0 {
		t.Errorf("v0.5.12 in 8 bits: %v ms beyond v0.5.13", x)
	}
}

// GIVEN GLM-5, whose indexer scales its weights in two launches up to v0.5.11 WHEN its decode steps are priced on Hopper,
// where the older DeepGEMM lays tiles out as the next release's does THEN the older release costs more by launches than the
// next: the same at every number of requests to within a tenth.
func TestAnOlderIndexerCostsALaunchMoreALayer(t *testing.T) {
	extra := extraDecode(t, "glm-5-fp8-h200-tp8-sglang.yaml", "v0.5.11", "v0.5.12")
	few, many := extra(4), extra(64)
	if few <= 0 || many < 0.9*few || many > 1.1*few {
		t.Errorf("%v ms beyond v0.5.12 at 4 requests, %v at 64", few, many)
	}
}

// openSGLangRelease opens scenario file's pool in this process as the engine factory does, under release build ("" the pin).
func openSGLangRelease(t *testing.T, file, build string) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, file))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	if build != "" {
		doc = strings.Replace(doc, "    engine: {", "    engine: {"+sglangBuildKey+": "+build+", ", 1)
	}
	path := filepath.Join(t.TempDir(), file)
	if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	catalogOverlays, registryOverlays = []string{blackwellCatalog}, []string{blackwellTheta}
	defer func() { catalogOverlays, registryOverlays = nil, nil }()
	data, err := runData()
	if err != nil {
		t.Fatal(err)
	}
	sglangKernels.reset()
	t.Cleanup(sglangKernels.reset)
	spec := engine.Spec{Kind: engineKindSGLang, UpstreamVersion: "1.0.0+c4af57ff93f3", Roots: contractRoots(path), Seed: 1}
	if _, err := (sglangHost{data: data}).Open(spec); err != nil {
		t.Fatal(err)
	}
}

// GIVEN a prompt a server has already seen WHEN its host work is priced again THEN the pin charges it less the second time for
// GLM-5.3-Flash, whose messages it tokenizes one by one and caches, and as much as before for a model with a Jinja template;
// releases up to v0.5.22 charge every model the same again.
func TestAnOlderFrontendTokenizesAConversationAgain(t *testing.T) {
	prompt := make([]int32, 4000)
	for i := range prompt {
		prompt[i] = int32(i % 997)
	}
	starts := []int32{0, 3000}
	const cached, whole = "glm-5.3-flash-fp8-h200-tp8-ep8-sglang.yaml", "qwen3.5-nvfp4-b200-tp2-sglang.yaml"
	again := func(file, build string) (first, second time.Duration) {
		openSGLangRelease(t, file, build)
		host := sglangHostEnvironment(nil, 0).(env.PromptDemander)
		ask := func() time.Duration {
			h, err := host.PromptHostDemand(plan.PoolPlan{}, prompt, starts)
			if err != nil {
				t.Fatal(err)
			}
			return h.Service
		}
		return ask(), ask()
	}
	first, second := again(cached, "")
	if second >= first {
		t.Errorf("the pin tokenizes a repeated prompt for %v after %v", second, first)
	}
	if a, b := again(whole, ""); a != b {
		t.Errorf("the pin tokenizes a repeated prompt of a Jinja template for %v after %v", b, a)
	}
	if a, b := again(cached, "v0.5.22"); a != first || b != first {
		t.Errorf("v0.5.22: %v then %v, want %v each time", a, b, first)
	}
}

// GIVEN a chat with a multimodal model on a release up to v0.5.21 THEN its frontend works twice as long on the prompt as v0.5.22's
// does, which stopped tokenizing it a second time. A plain completion, which has no messages, and a text model are tokenized once.
func TestAnOlderFrontendTokenizesAMultimodalChatTwice(t *testing.T) {
	prompt := make([]int32, 4000)
	service := func(file, build string, starts []int32) time.Duration {
		openSGLangRelease(t, file, build)
		h, err := sglangHostEnvironment(nil, 0).(env.PromptDemander).PromptHostDemand(plan.PoolPlan{}, prompt, starts)
		if err != nil {
			t.Fatal(err)
		}
		return h.Service
	}
	const multimodal, text = "qwen3.5-nvfp4-b200-tp2-sglang.yaml", "deepseek-r1-fp8-h200-tp8-sglang.yaml"
	chat := []int32{0, 3000}
	for _, c := range []struct {
		name, file string
		starts     []int32
		times      time.Duration
	}{
		{"a multimodal chat", multimodal, chat, 2},
		{"a multimodal completion", multimodal, nil, 1},
		{"a text chat", text, chat, 1},
	} {
		if got, want := service(c.file, "v0.5.21", c.starts), c.times*service(c.file, "v0.5.22", c.starts); got != want {
			t.Errorf("%s: %v of host work on v0.5.21, want %v", c.name, got, want)
		}
	}
}

// GIVEN a long chat with a model that reads text alone WHEN v0.5.22 tokenizes it THEN its host work is a small part of
// v0.5.21's, as its pieces are encoded at once. A short chat, a plain completion and a multimodal model's chat, whose
// frontend keeps to one thread, are encoded from end to end by both.
func TestANewerFrontendEncodesALongTextChatInPieces(t *testing.T) {
	service := func(file, build string, tokens int, starts []int32) time.Duration {
		openSGLangRelease(t, file, build)
		h, err := sglangHostEnvironment(nil, 0).(env.PromptDemander).PromptHostDemand(plan.PoolPlan{}, make([]int32, tokens), starts)
		if err != nil {
			t.Fatal(err)
		}
		return h.Service
	}
	const text, multimodal = "glm-5-fp8-h200-tp8-sglang.yaml", "qwen3.5-nvfp4-b200-tp2-sglang.yaml"
	chat := []int32{0, 3000}
	for _, c := range []struct {
		name, file, older string
		tokens            int
		starts            []int32
		faster            bool
	}{
		{"a long text chat", text, "v0.5.21", 80000, chat, true},
		{"a short text chat", text, "v0.5.21", 4000, chat, false},
		{"a long text completion", text, "v0.5.21", 80000, nil, false},
		{"a long multimodal chat", multimodal, "", 80000, chat, false},
	} {
		was, is := service(c.file, c.older, c.tokens, c.starts), service(c.file, "v0.5.22", c.tokens, c.starts)
		if c.faster && is > was/2 || !c.faster && is != was {
			t.Errorf("%s: %v of host work on v0.5.22 and %v on the other release", c.name, is, was)
		}
	}
}
