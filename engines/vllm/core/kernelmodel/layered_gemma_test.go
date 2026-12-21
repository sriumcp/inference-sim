package kernelmodel

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
)

// gemmaRoleOps maps Gemma 4's forward roles to round 3's ops (layers_gemma4, _head_ops_gemma4).
// The linear role and the standalone quantization together are round 3's four projections (o_proj
// carries its act_quant launch).
var gemmaRoleOps = map[string][]string{
	plan.RoleLinear + "+" + plan.RoleActQuant: {"qkv_proj", "o_proj", "gate_up_proj", "down_proj"},
	plan.RoleNormQuant:                        {"norm_add_quant_in", "norm_add_quant_mid"},
	plan.RoleQKVNormRope:                      {"qkv_norm_rope"}, plan.RoleKVWrite: {"kv_write"},
	plan.RoleAttention:   {"attn_decode", "attn_prefill"},
	plan.RoleActMulQuant: {"gelu_mul_quant"}, plan.RoleEmbedding: {"embedding"},
	plan.RoleFinalNorm: {"final_norm"}, plan.RoleLMHead: {"lm_head"},
	plan.RoleSampler: {"sampler"}, plan.RolePrepareInputs: {"prepare_inputs"},
	plan.RoleLogitSoftcap: {"logit_softcap"},
}

const gemmaScenarioDoc = `kind: Scenario
name: parity
model: gemma-4-31b-it-fp8-dynamic
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: parity
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: TP, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: false, max_model_len: 131072, block_size: 64, kv_cache_dtype: fp8,
      override_generation_config: {temperature: 1.0, top_k: 64, top_p: 0.95}}
`

// GIVEN round 3's per-op prices of every fixture step of Gemma 4 31B (fp8 dynamic) at TP 1 with an
// fp8 KV cache (FA4 sm90: native fp8 on the d 256 sliding layers, fp8-KV dequant on the d 512 full
// layers; CUTLASS per-token fp8 linears; Inductor norm/activation + quant kernels; the soft-capped
// logits; FlashInfer's fused top-k/top-p sampler)
// WHEN the engine's lowered forward is priced role by role through Layers 5-3 at θ
// THEN every role's device and host sums equal round 3's to 1e-9, except four stated deviations:
//   - attention: the d 512 fp8-KV dequant path runs compensated fp8 MMAs (the query and the
//     probabilities each split into a high and a residual e4m3 term, so QK and PV each run twice;
//     PV as synchronous commit groups folded into O; VFA flash_fwd_sm90.py:3123-3259), where round 3
//     priced one pass of each (attribution A7, a Layer 3 fix); both math warp-groups still compute
//     the whole S, as round 3 priced it, so the QK runs four times per tile and the tensor work is
//     twice round 3's (6d against 3d per key and row), plus the dequant chains and the split's
//     conversions: at most 2.75x round 3's attention;
//   - the q/k/v norm + rotary: the catalog graph has no partial_rotary_factor (round 3 read 0.25 from
//     config.json for the full layers), so the layered core reads the full head dim's cos/sin there;
//   - the sampler: at temperature 1 the pin launches no temperature kernel (states.py:108-119@3b3ffc97),
//     which round 3's head_ops always priced (one of its four launches);
//   - the KV write's host share: outside a full graph the attention split op's Python work rides on
//     it (plan.HostActions.EagerAttention, as for every layered FlashAttention model), which round 3's
//     Gemma 4 recipe did not count.
func TestLayeredGemma4RolesMatchTheRound3Ops(t *testing.T) {
	round3Cublas(t)
	roleParity(t, r3.LoadFile(t, "r3_gemma4_fixture.json.gz"), gemmaScenarioDoc, gemmaRoleOps,
		map[string]float64{plan.RoleQKVNormRope + " G": 0.01, plan.RoleSampler + " G": 0.30, plan.RoleSampler + " H": 0.25,
			plan.RoleKVWrite + " H": 18, plan.RoleAttention + " G": 1.75})
}

// GIVEN round 3's frozen step prices of Gemma 4 31B at TP 1 (31 batches: decode, prefill, mixed)
// WHEN the engine builds the layered core for the same deployment and prices each batch
// THEN every step is within 1% of round 3's or above it, and a full-graph step at most 25% above:
// the roles above compose to the recipe's step; the sampler's temperature kernel is the only
// deviation that removes work, and the others add it (the compensated fp8 attention passes, up to
// +20% on long-context decodes, where the d 512 layers' attention is most of the step; the
// attention split op's host work, which binds a short piecewise prefill).
func TestLayeredGemma4StepMatchesTheRound3Recipe(t *testing.T) {
	fx := r3.LoadFile(t, "r3_gemma4_fixture.json.gz")
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(strings.ReplaceAll(gemmaScenarioDoc, "TP", "1")), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	worst := 0.0
	for _, st := range fx.Configs[0].Steps {
		if oneTokenPrefillBatch(st.Batch) {
			continue // round 3 ran these piecewise; vLLM's dispatcher (and the core) a full graph
		}
		var reqs []kernel.ReqShape
		for _, b := range st.Batch {
			prompt := b[1] + b[0]
			if b[0] == 1 && b[1] > 0 {
				prompt = b[1]
			}
			reqs = append(reqs, kernel.ReqShape{Scheduled: b[0], Computed: b[1], PromptLen: prompt})
		}
		got := float64(m.StepTimeOfShapes(reqs)) * 1e-6
		e := got/st.T - 1
		t.Logf("%s B %d: got %.1f us want %.1f us (%+.2f%%)", st.Mode, len(st.Batch), got*1e6, st.T*1e6, 100*e)
		worst = math.Min(worst, e)
		if e > 0.25 && st.Mode == "FULL" {
			t.Errorf("%v: %+.2f%% above round 3", st.Batch[:1], 100*e)
		}
	}
	if worst < -0.01 {
		t.Errorf("a step is %.2f%% below round 3", 100*worst)
	}
}

// BenchmarkLayeredGemma4SteadyDecode is ns and allocations per steady Gemma 4 decode step for 64
// vs 512 running requests and 1k vs 8k context (the FA4 call choice and the sliding/global mix
// included): the step's cost may not grow with requests or context
// (priced from decode totals, as the simulator's steady path does).
func BenchmarkLayeredGemma4SteadyDecode(b *testing.B) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(strings.ReplaceAll(gemmaScenarioDoc, "TP", "1")), 0o644); err != nil {
		b.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{64, 512} {
		for _, ctx := range []int{1024, 8192} {
			b.Run(fmt.Sprintf("requests=%d/context=%d", n, ctx), func(b *testing.B) {
				bounds, ok := m.DecodeBounds()
				if !ok {
					b.Fatal("Gemma 4 does not price decodes from totals")
				}
				var d kernel.DecodeTotals
				for i := 0; i < n; i++ {
					d.Add(ctx+i, bounds)
				}
				batch := kernel.Batch{Decodes: d}
				m.k.StepTime(batch)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					m.k.StepTime(batch)
				}
			})
		}
	}
}
