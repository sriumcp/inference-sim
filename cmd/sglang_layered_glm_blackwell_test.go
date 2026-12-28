// EXPERIMENTAL (DESIGN_R4 §2): GLM-5's sparse attention on Blackwell under SGLang's layered core, by release and launch.

package cmd

import (
	"math"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// glmBlackwell prices GLM-5 at tp 8 on B200 under the engine settings eng.
func glmBlackwell(t *testing.T, eng string) func(kernel.Batch) float64 {
	t.Helper()
	return sparseOnBlackwell(t, "glm-5", eng)
}

func sparseOnBlackwell(t *testing.T, model, eng string) func(kernel.Batch) float64 {
	t.Helper()
	doc := strings.Replace(sglDoc(model, 8, "trust_remote_code: true, attention_backend: dsa, moe_runner_backend: flashinfer_trtllm, "+
		"mem_fraction_static: 0.85, chunked_prefill_size: 32768, "+eng), "h200", "b200", 1)
	l, err := sglangLayeredOfDoc(doc)
	if err != nil {
		t.Fatalf("%s: %v", eng, err)
	}
	return func(b kernel.Batch) float64 { return l.StepTime(b).Overlap.Seconds() }
}

func prefills(n, tokens int) kernel.Batch {
	var x kernel.Batch
	for range n {
		x.Reqs = append(x.Reqs, prefillBatch(tokens).Reqs...)
	}
	return x
}

// GIVEN GLM-5 on B200 on two releases, of which v0.5.12 keeps every prefill sparse and v0.5.13 lets requests of at most
// 2,048 rows attend whole
// WHEN the same prompts are prefilled without a graph, and inside one
// THEN the releases part over short requests; by their launches alone, far less, past the bound and in a captured prefill,
// which cannot choose.
func TestSGLangGLMPrefillAttendsWholeByRelease(t *testing.T) {
	const cache = "kv_cache_dtype: fp8_e4m3, dsa_prefill_backend: trtllm, dsa_decode_backend: trtllm, "
	const eager, captured = cache + "cuda_graph_backend_prefill: disabled, ", cache + "cuda_graph_max_bs_prefill: 2048, "
	parts := func(settings string, b kernel.Batch) float64 { // of the step's time, between the releases
		x, y := glmBlackwell(t, settings+"sglang_build: v0.5.12")(b), glmBlackwell(t, settings+"sglang_build: v0.5.13")(b)
		return math.Abs(float64(x)/float64(y) - 1)
	}
	short, long, held := parts(eager, prefills(8, 1024)), parts(eager, prefills(1, 8192)), parts(captured, prefills(2, 512))
	if short < 3*max(long, held) {
		t.Errorf("the releases part by %.4f over short requests, %.4f past the bound and %.4f inside a graph", short, long, held)
	}
}

// GIVEN GLM-5 on B200 with FlashMLA's prefill and FlashInfer's decode over a bf16 cache
// WHEN it is priced
// THEN more tokens and more requests never cost less.
func TestSGLangGLMSplitSparseBackendsOnBlackwell(t *testing.T) {
	split := glmBlackwell(t, "kv_cache_dtype: bfloat16, dsa_prefill_backend: flashmla_sparse, dsa_decode_backend: trtllm, "+
		"cuda_graph_backend_prefill: disabled, sglang_build: v0.5.10")
	last := 0.0
	for _, n := range []int{1024, 4096, 16384, 32768} {
		p := split(prefills(1, n))
		if p < last {
			t.Errorf("a prefill of %d tokens costs %v s, a shorter one %v", n, p, last)
		}
		last = p
	}
	last = 0
	for _, b := range []int{1, 8, 64} {
		d := split(decodeBatch(b, 4096))
		if d < last {
			t.Errorf("%d decodes cost %v s, fewer cost %v", b, d, last)
		}
		last = d
	}
}

// GIVEN GLM-5.2, of whose layers three in four read the cache rows an earlier layer chose, beside GLM-5, where each layer
// chooses its own
// WHEN both decode over a long context, where the choice is what grows
// THEN the shared choice saves time, and a longer context adds less to it.
func TestSGLangSharedSparseIndexIsCheaper(t *testing.T) {
	const eng = "kv_cache_dtype: fp8_e4m3, dsa_prefill_backend: trtllm, dsa_decode_backend: trtllm, cuda_graph_backend_prefill: disabled"
	own, shared := sparseOnBlackwell(t, "glm-5", eng), sparseOnBlackwell(t, "glm-5.2-fp8", eng)
	short, long := decodeBatch(32, 4096), decodeBatch(32, 131072)
	if own(long) <= shared(long) {
		t.Errorf("a decode at 131072 tokens: %v s with shared choices, %v with a choice a layer", shared(long), own(long))
	}
	if a, b := own(long)-own(short), shared(long)-shared(short); a <= b {
		t.Errorf("a longer context adds %v s with shared choices and %v with a choice a layer", b, a)
	}
}
