package layeredfast

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
)

// blackwellDoc is a one-node B200 deployment of model on the layered core.
func blackwellDoc(model string, tp, dp int, ep bool, eng string) string {
	return fmt.Sprintf(`kind: Scenario
name: f
model: %s
engine: {kind: vllm}
cluster: {hardware: b200, nodes: 1, gpus_per_node: 8}
`+coeffs+`---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: %d, enable_expert_parallel: %v}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, enable_prefix_caching: false, max_model_len: 32768, kv_cache_dtype: fp8%s}
`, model, tp, dp, ep, eng)
}

func mustOpen(t *testing.T, doc string) *latencykernel.Layered {
	t.Helper()
	k, err := openDoc(doc)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// decodeStep is the price of one step of n decoders at context ctx on each of dp ranks, in milliseconds.
func decodeStep(k *latencykernel.Layered, dp, n, ctx int) float64 {
	bounds, _ := k.DecodeBounds()
	b := steadySteps(bounds, n, ctx, 1)[0]
	if dp > 1 {
		b.GroupTokens = dp * n
	}
	return k.StepTimeInto(b, map[kernel.Resource]time.Duration{}).Overlap.Seconds() * 1e3
}

// prefillStep is the price of one step that prefills a prompt of tokens on each of dp ranks, in milliseconds.
func prefillStep(k *latencykernel.Layered, dp, tokens int) float64 {
	b := kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: tokens, PromptLen: tokens}}}
	if dp > 1 {
		b.GroupTokens = dp * tokens
	}
	return k.StepTimeInto(b, map[kernel.Resource]time.Duration{}).Overlap.Seconds() * 1e3
}

// vLLM fused more of DeepSeek-V4's layer with each release from v0.20: an older layer launches everything the newer one
// does and more, so no step of it is faster than the pin's. Between v0.20 and v0.21 that holds for the small steps alone:
// v0.21.0 leaves FlashInfer's start-up tuning off, so its experts take the untuned tile at a large step.
func TestOlderDeepSeekV4LayersAreNoFaster(t *testing.T) {
	builds := []string{", vllm_build: deepseek-v4-v0.20", ", vllm_build: deepseek-v4-v0.21", ""}
	var ks []*latencykernel.Layered
	for _, b := range builds {
		ks = append(ks, mustOpen(t, blackwellDoc("deepseek-v4-pro", 8, 1, false, b)))
	}
	for _, n := range []int{1, 8, 16, 17, 64, 512} {
		old, mid, pin := decodeStep(ks[0], 1, n, 2000), decodeStep(ks[1], 1, n, 2000), decodeStep(ks[2], 1, n, 2000)
		if old <= pin || mid <= pin || n <= 64 && old < mid {
			t.Errorf("%d decoders: a step takes %.3f ms at v0.20, %.3f at v0.21 and %.3f at the pin; neither may beat the pin, nor v0.20 beat v0.21 at a small step", n, old, mid, pin)
		}
	}
	for _, n := range []int{128, 2048, 8192} {
		if old, pin := prefillStep(ks[0], 1, n), prefillStep(ks[2], 1, n); old <= pin {
			t.Errorf("a prefill of %d tokens takes %.3f ms at v0.20, not longer than %.3f at the pin", n, old, pin)
		}
	}
}

// Expert parallelism opens on the deployments vLLM runs it on: inside a tensor-parallel group, across data-parallel ranks,
// and on MegaMoE. A step never gets cheaper with more decoders or a longer prefill.
func TestExpertParallelStepsGrowWithTheirTokens(t *testing.T) {
	for _, d := range []struct {
		name, model string
		tp, dp      int
		eng         string
	}{
		{"DeepSeek-V4 in one group", "deepseek-v4-pro", 8, 1, ""},
		{"DeepSeek-V4 across ranks", "deepseek-v4-pro", 1, 8, ""},
		{"DeepSeek-V4 on MegaMoE", "deepseek-v4-pro", 1, 8, ", moe_backend: deep_gemm_mega_moe"},
		{"MiniMax-M2.5 across ranks", "minimax-m2.5-nvfp4", 1, 2, ""},
	} {
		k := mustOpen(t, blackwellDoc(d.model, d.tp, d.dp, true, d.eng))
		last := 0.0
		for _, n := range []int{1, 4, 16, 64, 256} {
			step := decodeStep(k, d.dp, n, 2000)
			if step < last {
				t.Errorf("%s: a step of %d decoders takes %.3f ms, less than %.3f with fewer", d.name, n, step, last)
			}
			last = step
		}
		if a, b := prefillStep(k, d.dp, 1024), prefillStep(k, d.dp, 8192); a >= b {
			t.Errorf("%s: a prefill of 1024 tokens takes %.3f ms, one of 8192 %.3f", d.name, a, b)
		}
	}
}

// MegaMoE exchanges experts' tokens between data-parallel ranks (nvidia/model.py): without them the deployment is refused.
func TestMegaMoENeedsDataParallelRanks(t *testing.T) {
	if _, err := openDoc(blackwellDoc("deepseek-v4-pro", 8, 1, false, ", moe_backend: deep_gemm_mega_moe")); err == nil {
		t.Errorf("MegaMoE without expert parallelism: got %v, want a refusal", err)
	}
}

// An fp8 latent cache reads half the bytes of a bf16 one: Kimi-K2.5's decode step is faster on it, by more the longer the
// context.
func TestFP8LatentCacheSavesMoreAtLongerContexts(t *testing.T) {
	half := mustOpen(t, blackwellDoc("kimi-k2.5-nvfp4", 8, 1, false, ""))
	full := mustOpen(t, strings.Replace(blackwellDoc("kimi-k2.5-nvfp4", 8, 1, false, ""), ", kv_cache_dtype: fp8", "", 1))
	last := 0.0
	for _, ctx := range []int{4000, 12000, 30000} {
		gain := decodeStep(full, 1, 64, ctx) - decodeStep(half, 1, 64, ctx)
		if gain <= last {
			t.Errorf("context %d: fp8 saves %.3f ms a step, not more than %.3f at a shorter context", ctx, gain, last)
		}
		last = gain
	}
}
