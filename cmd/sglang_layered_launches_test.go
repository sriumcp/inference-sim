// EXPERIMENTAL (DESIGN_R4 §2): what SGLang's releases launch ahead of the kernel before, on Qwen3.5.

package cmd

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// GIVEN Qwen3.5 on two B200, whose bf16 products of few tokens SGLang runs on kernels of its own from v0.5.17, and in v0.5.16
// where asked by name
// WHEN decodes are priced
// THEN v0.5.17's of a few requests are cheaper than v0.5.16's and as dear as those of v0.5.16 asked for them, a prefill costs the
// same with them and without, and so does everything on Hopper, which has no such kernel.
func TestSmallProductsRunOnSGLangsOwnKernelsFromTheirRelease(t *testing.T) {
	const asked = bf16State + "bf16_gemm_backend: cutedsl, "
	few, prompt := decodeBatch(4, 2000), prefillBatch(long)
	own, library, named := us(t, false, "v0.5.17", bf16State, few), us(t, false, "v0.5.16", bf16State, few), us(t, false, "v0.5.16", asked, few)
	if own >= library || !near(own, named) {
		t.Errorf("a decode costs %.2f us on v0.5.17, %.2f on v0.5.16 and %.2f asked by name", own, library, named)
	}
	if a, b := us(t, false, "v0.5.16", bf16State, prompt), us(t, false, "v0.5.16", asked, prompt); a != b {
		t.Errorf("a long prefill costs %.2f us, and %.2f with the kernels for few tokens", a, b)
	}
	for _, b := range []kernel.Batch{few, prompt} {
		if a, b := us(t, true, "v0.5.16", "", b), us(t, true, "v0.5.17", "", b); !near(a, b) {
			t.Errorf("Hopper: %.2f us on v0.5.16 and %.2f on v0.5.17", a, b)
		}
	}
}

// GIVEN Qwen3.5 on two B200, whose gated norm v0.5.14 made a dependent launch
// WHEN decodes of a few requests are priced
// THEN v0.5.14's are cheaper than v0.5.13's by some of the 45 launches that now overlap the kernel before, and by no more than
// all of their time.
func TestADependentGatedNormHidesItsLaunch(t *testing.T) {
	b := decodeBatch(1, 2000)
	if saved := us(t, false, "v0.5.13", bf16State, b) - us(t, false, "v0.5.14", bf16State, b); saved < 20 || saved > 60*10 {
		t.Errorf("the dependent launches save %.2f us", saved)
	}
}

// GIVEN Qwen3.5 with its drafter on H100, where the scheduler waits for a verify's lengths
// WHEN its attention runs on FlashInfer's wrapper, which plans every batch on the CPU, and on FlashAttention, which does not
// THEN the step holds more host work for FlashInfer's, as much for many requests as for one, and a server that does not draft
// holds no more.
func TestFlashInfersPlansCostTheHostWhereItIsWaitedFor(t *testing.T) {
	host := func(backend, settings string, b kernel.Batch) float64 {
		k := releasePool(t, "qwen3.5-fp8-h100-tp8-ep8-sglang.yaml", "v0.5.19", "attention_backend: flashinfer", settings+"attention_backend: "+backend, "kv_cache_dtype: fp8_e4m3", "kv_cache_dtype: auto")
		return k.StepTime(b).PerResource[kernel.ResourceHost].Seconds() * 1e6
	}
	const fi, fa3 = "flashinfer", "fa3"
	one := host(fi, chain4, rowsBatch(1, 4, 2000)) - host(fa3, chain4, rowsBatch(1, 4, 2000))
	many := host(fi, chain4, rowsBatch(8, 4, 2000)) - host(fa3, chain4, rowsBatch(8, 4, 2000))
	plain := host(fi, "", decodeBatch(1, 2000)) - host(fa3, "", decodeBatch(1, 2000))
	t.Log(one, many, plain)
	if one < 100 || !near(one, many) || plain >= one/2 {
		t.Errorf("FlashInfer's plans hold the host %.1f us for 1 request, %.1f for 8, and %.1f without a drafter", one, many, plain)
	}
}
