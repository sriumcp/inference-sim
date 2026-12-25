// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// qwen35At is a Qwen3.5-397B-A17B deployment over 8 tensor-parallel ranks: the checkpoint, the GPU, whether the ranks split the
// experts between them, and further engine settings.
func qwen35At(checkpoint, chip string, ep bool, engine string) string {
	return strings.NewReplacer("qwen3.5-397b-a17b-fp8", checkpoint, "h200", chip, "TP", "8",
		"enable_expert_parallel: true", fmt.Sprintf("enable_expert_parallel: %t", ep),
		"language_model_only: true", "language_model_only: true"+engine).Replace(qwen35ScenarioDoc)
}

// GIVEN Qwen3.5-397B-A17B's NVFP4 checkpoint on B200, with and without expert parallelism inside the tensor-parallel group
// WHEN decodes, prompts and mixed steps are priced
// THEN a step costs no more than the block-FP8 checkpoint's, whose experts are twice as large; more tokens cost more; and the
// two ways of splitting the experts, which hand each GPU the same share of them, stay within a factor of two, the expert
// parallel one no dearer over a long prompt, where a rank writes its own experts' rows alone.
func TestQwen35NVFP4OnB200IsOrdered(t *testing.T) {
	price := func(checkpoint string, ep bool) func(kernel.Batch) time.Duration {
		m := openEP(t, qwen35At(checkpoint, "b200", ep, ", kv_cache_dtype: fp8"))
		return func(b kernel.Batch) time.Duration { return m.Kernel().StepTime(b).NoOverlap }
	}
	whole, split, fp8 := price("qwen3.5-397b-a17b-nvfp4", false), price("qwen3.5-397b-a17b-nvfp4", true), price("qwen3.5-397b-a17b-fp8", true)
	var last time.Duration
	for _, b := range []kernel.Batch{m3Step(1), m3Step(64), m3Step(0, 2048), m3Step(0, 8192), m3Step(64, 8128)} {
		w, s, f := whole(b), split(b), fp8(b)
		if s > f {
			t.Errorf("%d requests: NVFP4 %v, block FP8 %v", len(b.Reqs), s, f)
		}
		if s > 2*w || w > 2*s {
			t.Errorf("%d requests: expert parallel %v, tensor parallel %v", len(b.Reqs), s, w)
		}
		if len(b.Reqs) == 1 && b.Reqs[0].Scheduled > 1 && s > w {
			t.Errorf("a prompt of %d: expert parallel %v, tensor parallel %v", b.Reqs[0].Scheduled, s, w)
		}
		if s < last {
			t.Errorf("%d requests: %v, a smaller step %v", len(b.Reqs), s, last)
		}
		last = s
	}
}

// GIVEN the NVFP4 checkpoint where its experts would run another kernel than FlashInfer's TRT-LLM ones
// WHEN the layered core opens it
// THEN it is refused, naming NVFP4 or the backend.
func TestQwen35NVFP4RefusesOtherKernels(t *testing.T) {
	for _, c := range []struct{ chip, engine, want string }{{"h200", "", "NVFP4"}, {"b200", ", moe_backend: marlin", "marlin"}} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(qwen35At("qwen3.5-397b-a17b-nvfp4", c.chip, true, c.engine)), 0o644); err != nil {
			t.Fatal(err)
		}
		r := DefaultRepos()
		r.Scenarios = dir
		if _, err := Open("s.yaml", r); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s%s: %v, want a refusal naming %q", c.chip, c.engine, err, c.want)
		}
	}
}
