// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). Kimi-K2.5's decoder layers for the layered forward (forward.go), lowered as round 3's pin
// recipe states them (step/recipes/_arch_kimi.py layers_kimi_k25, 88021c79a), re-cited at 3b3ffc97.

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// Kimi-K2.5's rows beyond the gpt-oss set: the attention auxiliaries (the chunked context's gather and
// merge of states, _C.attention_aux) and the Humming kernels the WNA16 experts run on sm90.
var (
	rowAttnAux = forwardRow{plan.PrimAttentionDecode, "vllm-csrc", "_C.attention_aux"}
	rowHumming = forwardRow{plan.PrimGEMM, "humming-kernels", "humming[jit]"}
)

// flashAttnMLAReorder is FLASH_ATTN_MLA's reorder_batch_threshold: a request scheduling at most this
// many tokens runs the absorbed decode path (vllm/v1/attention/backends/mla/flashattn_mla.py:123-126@3b3ffc97).
const flashAttnMLAReorder = 512

// sharedExpertSideStreamTokens is the most tokens at which the shared expert runs on the auxiliary
// stream beside the routed experts (vllm/model_executor/layers/fused_moe/runner/shared_experts.py:74-139@3b3ffc97).
const sharedExpertSideStreamTokens = 256

var int4G32Format = units.QuantFormat{PayloadBits: 4, ScaleBits: 16, BlockElements: 32}

// kimiLayer: KimiK25ForConditionalGeneration builds its text tower as DeepseekV2ForCausalLM
// (kimi_k25.py:381-389; deepseek_v2.py). Per layer: fused_qkv_a_proj (replicated bf16, :991-1005), the
// q_a and kv_a RMSNorms (one Inductor kernel), q_b_proj (column-parallel, :1018-1027), deepseek_yarn
// RoPE on q_pe and k_pe (native under Inductor), concat_and_cache_mla, MLAAttention on FLASH_ATTN_MLA
// (the first sm90 MLA backend for a bf16 cache, platforms/cuda.py:180-188), o_proj (:1045-1052), two
// all-reduce + add-RMSNorm (cuda.py:773-801); the MoE layers' bf16 router (gate_linear.py:302-400,
// tier 7 F.linear), the grouped top-k (router_factory.py:172-215), the compressed-tensors int4 group-32
// experts on Humming (compressed_tensors_moe.py:97-147, oracle/int_wna16.py:165-187, humming/
// priority.py:11-49) and the bf16 shared expert (deepseek_v2.py:362-375); the dense layer 0's bf16 MLP.
func kimiLayer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	f.base = []forwardRow{rowCustomAR, rowMoERouting, rowActAndMul, rowAten, rowAttnAux}
	if b := f.eng.AttentionBackend; b != "" && b != "FLASH_ATTN_MLA" {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5's attention is lowered on FLASH_ATTN_MLA; attention_backend %q is not", b)
	}
	if d := f.eng.CacheDType; d != "" && d != "auto" && d != "bfloat16" {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5's FLASH_ATTN_MLA is lowered for a bf16 cache; kv_cache_dtype %q is not", d)
	}
	att := nodeOf(kind, model.Op("Attention"), "")
	qkvA, qB, oP := nodeOf(kind, model.Op("GEMM"), "qkv_a_proj"), nodeOf(kind, model.Op("GEMM"), "q_b_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj")
	if att == nil || qkvA == nil || qB == nil || oP == nil || att.AttentionKind != model.AttentionMLA || att.NumKVHeads != 1 {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q lacks its MLA attention or projections", kind.ID)
	}
	tp, H, entry := f.tp, f.H, f.entry
	lat, rope := att.KVLoRARank, att.QKRopeHeadDim
	qk, vd := att.PrefillQKHeadDim, att.PrefillVHeadDim
	nope, ql := qk-rope, qkvA.N-lat-rope
	if lat <= 0 || rope <= 0 || nope <= 0 || vd <= 0 || ql <= 0 || att.NumQHeads%tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q: latent %d, rope %d, nope %d, v %d, q latent %d over %d ranks",
			kind.ID, lat, rope, nope, vd, ql, tp)
	}
	hl := att.NumQHeads / tp
	entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: H}, true, false)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: qkvA.N, K: H, Format: bf16Format}, false, false)
	entry(i, plan.RoleMLANorms, rowInductor, plan.PrimitiveShape{N: ql + lat}, false, false)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: hl * qk, K: ql, Format: bf16Format}, false, false)
	entry(i, plan.RoleRotary, rowInductor, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: rope}, false, false)
	entry(i, plan.RoleMLAKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: 1, HeadDim: lat + rope, Format: bf16Format}, false, false)
	entry(i, plan.RoleMLAAttention, rowFA3, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: lat, N: nope, K: rope, M: vd,
		Window: flashAttnMLAReorder, Dtype: plan.DtypeBF16}, false, false)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: oP.K / tp, Format: bf16Format}, false, false)
	entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: H}, true, false)
	if ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts"); ex != nil {
		router, sg := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GEMM"), "shared_gate_up")
		if router == nil || sg == nil || ex.TopK <= 0 || ex.N%tp != 0 || sg.N%(2*tp) != 0 {
			return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q lacks its router or shared expert, or does not shard over %d ranks", kind.ID, tp)
		}
		moe := rowHumming
		switch f.eng.MoEBackend {
		case "", "auto":
		case "marlin":
			moe = rowMarlinMoE
		default:
			return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5's experts are lowered on Humming or Marlin; moe_backend %q is not", f.eng.MoEBackend)
		}
		entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: H, Format: bf16Format}, false, false)
		entry(i, plan.RoleExperts, moe, plan.PrimitiveShape{M: ex.TopK, N: ex.N / tp, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), Format: int4G32Format,
			Heads: routerGrouped}, false, false)
		entry(i, plan.RoleGatedMLP, rowCublas, plan.PrimitiveShape{N: sg.N / 2 / tp, K: H, M: sharedExpertSideStreamTokens, Format: bf16Format}, false, false)
		return nil
	}
	gu := nodeOf(kind, model.Op("GEMM"), "mlp_gate_up")
	if gu == nil || gu.N%(2*tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q lacks its dense MLP, or does not shard over %d ranks", kind.ID, tp)
	}
	entry(i, plan.RoleGatedMLP, rowCublas, plan.PrimitiveShape{N: gu.N / 2 / tp, K: H, Format: bf16Format}, false, false)
	return nil
}

// routerGrouped is the experts entry's Shape.Heads for the grouped top-k router (op/forward/experts
// RouterGrouped).
const routerGrouped = 2
