// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

const (
	m3Packed      = "kv_cache_dtype: nvfp4, attention_config: {indexer_kv_dtype: nvfp4}"
	m3FP8Caches   = "kv_cache_dtype: fp8, attention_config: {indexer_kv_dtype: fp8}"
	m3DSpark      = ", speculative_config: {method: dspark, model: minimax-m3.1-flash-dspark, num_speculative_tokens: 7, draft_sample_method: probabilistic, attention_backend: FLASH_ATTN, kv_cache_dtype: fp8}"
	m3ExpertRanks = ", enable_expert_parallel: true"
)

// m3FlashDoc is MiniMax-M3.1-Flash on one node.
func m3FlashDoc(gpu, parallel, engine string) string {
	gpus := 8
	if gpu == "gb200-nvl72" {
		gpus = 4
	}
	return fmt.Sprintf(`kind: Scenario
name: m3f
model: minimax-m3.1-flash
engine: {kind: vllm}
cluster: {hardware: %s, nodes: 1, gpus_per_node: %d}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: m3f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {pp: 1, %s}
    engine: {max_model_len: 1048576, block_size: 128, max_num_seqs: 32, max_num_batched_tokens: 8192, language_model_only: true, disable_hybrid_kv_cache_manager: true, %s}
`, gpu, gpus, parallel, engine)
}

// GIVEN MiniMax-M3.1-Flash with its DSpark drafter and NVFP4 caches, on the GPUs of compute capability 10 and the layouts it is served in
// WHEN vLLM's forward is lowered
// THEN each of the 60 layers selects blocks from packed keys of 72 bytes and attends packed blocks on the library's kernels, 57
// of them run NVFP4 experts, and the drafter projects its context once, runs five layers of FlashAttention 4 over its own fp8
// cache in one block pass, and samples from one row at a time.
func TestM3FlashLaunchesTheTargetAndItsDrafter(t *testing.T) {
	for _, c := range []struct {
		gpu, parallel string
		q, k          int
	}{
		{"b200", "tp: 4, dp: 1", 16, 1}, {"gb200-nvl72", "tp: 4, dp: 1", 16, 1}, {"b300", "tp: 2, dp: 1", 32, 2}, {"b200", "tp: 1, dp: 4" + m3ExpertRanks, 64, 4},
	} {
		p := openEP(t, m3FlashDoc(c.gpu, c.parallel, m3Packed+m3DSpark)).Lowered().Plan
		sparse, experts, parts := 0, 0, map[plan.DraftPart]int{}
		for _, l := range p.Forward {
			switch s := l.Shape; l.Role {
			case plan.RoleBlockSparseAttention:
				sparse++
				if s.M != shapeflag.ScoreBuffer || s.Dtype != plan.DtypeNVFP4 || s.K != 72 || s.Heads != c.q || s.KVHeads != c.k {
					t.Fatalf("%s %s layer %d: block-sparse attention %+v", c.gpu, c.parallel, l.Layer, s)
				}
			case plan.RoleExperts:
				experts++
				if s.Format.PayloadBits != 4 {
					t.Fatalf("%s %s layer %d: experts of %v bits", c.gpu, c.parallel, l.Layer, s.Format.PayloadBits)
				}
			case plan.RoleAttention:
				t.Fatalf("%s %s layer %d attends every token", c.gpu, c.parallel, l.Layer)
			}
		}
		if sparse != 60 || experts != 57 {
			t.Errorf("%s %s: %d block-sparse attentions and %d experts, want 60 and 57", c.gpu, c.parallel, sparse, experts)
		}
		for _, l := range p.DraftLayers {
			if l.Role != plan.RoleAttention {
				if l.Role == plan.RoleLinear || l.Role == plan.RoleGatedMLP {
					parts[l.DraftPart]++
				}
				continue
			}
			parts["attention"]++
			if s := l.Shape; s.Dtype != plan.DtypeFP8 || s.Window != 4103 || s.Heads != c.q || s.KVHeads != c.k || l.DraftPart != plan.DraftBlock {
				t.Errorf("%s %s: the drafter's attention %+v in %s", c.gpu, c.parallel, s, l.DraftPart)
			}
		}
		// The context's two projections; two of the attention and the MLP in each layer; the sampling matrix.
		if parts[plan.DraftContext] != 2 || parts[plan.DraftBlock] != 15 || parts[plan.DraftSequential] != 1 || parts["attention"] != 5 {
			t.Errorf("%s %s: the drafter's parts %v", c.gpu, c.parallel, parts)
		}
	}
}

// GIVEN MiniMax-M3.1-Flash on four B200s with packed caches and a drafter in fp8
// WHEN the caches are sized
// THEN a token takes 144 bytes in a head of the target, 72 in its indexer and 256 in a head of the drafter, whatever the
// drafter's dtype is where the target's is stated alone.
func TestM3FlashSizesEachCacheInItsOwnDtype(t *testing.T) {
	runs, err := openEP(t, m3FlashDoc("b200", "tp: 4, dp: 1", m3Packed+m3DSpark)).KVLayers()
	if err != nil {
		t.Fatal(err)
	}
	layers := map[string]int{}
	for _, r := range runs {
		b := r.StateBytes
		if r.Spec == "indexer" {
			b = r.NumKVHeads * r.HeadSize * r.ElemBytes
		}
		layers[fmt.Sprintf("draft %v indexer %v: %d", r.Draft, r.Spec == "indexer", b)] += r.Count
	}
	for k, n := range map[string]int{"draft false indexer false: 144": 60, "draft false indexer true: 72": 60, "draft true indexer false: 256": 5} {
		if layers[k] != n {
			t.Errorf("layers by bytes a token: %v, want %d of %q", layers, n, k)
		}
	}
}

// GIVEN MiniMax-M3.1-Flash on four B200s
// WHEN steps verify eight rows a request over growing contexts and batches
// THEN none costs less than a smaller one, each costs at least the packed bytes it reads at the published bandwidth, and the
// packed caches cost less than fp8 ones where the keys of long contexts are what is read.
func TestM3FlashReadsPackedCaches(t *testing.T) {
	step := func(m *Model, n, ctx int) float64 {
		var b kernel.Batch
		for range n {
			b.Reqs = append(b.Reqs, kernel.ReqShape{Scheduled: 8, Computed: ctx, PromptLen: ctx})
		}
		b.DecodeThreshold = 8
		return m.Kernel().StepTime(b).Overlap.Seconds()
	}
	packed := openEP(t, m3FlashDoc("b200", "tp: 4, dp: 1", m3Packed+m3DSpark))
	for _, ctx := range []int{8000, 200000} {
		last := 0.0
		for _, n := range []int{1, 4, 16, 32} {
			at, read := step(packed, n, ctx), float64(n)*60*(8*16*128*144+float64(ctx)*72)
			if at < last || at < read/8e12 {
				t.Errorf("%d requests at %d tokens take %g s, fewer %g, and read %g bytes", n, ctx, at, last, read)
			}
			last = at
		}
	}
	a, b := openEP(t, m3FlashDoc("b200", "tp: 4, dp: 1", m3Packed)), openEP(t, m3FlashDoc("b200", "tp: 4, dp: 1", m3FP8Caches))
	if p, f := step(a, 32, 200000), step(b, 32, 200000); p >= f {
		t.Errorf("32 requests of 200,000 tokens take %g s over packed caches, %g over fp8", p, f)
	}
}

// GIVEN caches or a drafter whose launches were not read, or which vLLM refuses
// WHEN the forward is lowered
// THEN it is refused, naming the setting.
func TestM3FlashRefusesWhatWasNotRead(t *testing.T) {
	for _, c := range []struct{ parallel, engine, named string }{
		{"tp: 4, dp: 1", m3Packed + strings.Replace(m3DSpark, ", kv_cache_dtype: fp8", "", 1), "speculative_config.kv_cache_dtype"},
		{"tp: 4, dp: 1", m3Packed + strings.Replace(m3DSpark, "FLASH_ATTN", "FLASHINFER_TS", 1), "FLASHINFER_TS"},
		{"tp: 4, dp: 1", m3Packed + strings.Replace(m3DSpark, "tokens: 7", "tokens: 8", 1), "8"},
		{"tp: 8, dp: 1", m3Packed, "key-value head"},
		{"tp: 4, dp: 1", "kv_cache_dtype: fp8, attention_config: {indexer_kv_dtype: nvfp4}", "indexer_kv_dtype"},
	} {
		if err := openErr(t, m3FlashDoc("b200", c.parallel, c.engine)); err == nil || !strings.Contains(err.Error(), c.named) {
			t.Errorf("%s %s: %v, want a refusal that names %s", c.parallel, c.engine, err, c.named)
		}
	}
}
