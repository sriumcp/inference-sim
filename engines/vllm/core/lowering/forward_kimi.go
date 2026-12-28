// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). Kimi-K2.5's decoder layers for the layered forward (forward.go), lowered as round 3's pin
// recipe states them (step/recipes/_arch_kimi.py layers_kimi_k25, 88021c79a), re-cited at 3b3ffc97.

package lowering

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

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
	// On compute capability 10 the first latent backend is FLASHINFER_MLA, whose decode takes one query token a request
	// (reorder_batch_threshold 1), and the prefill backend is FLASH_ATTN, FlashAttention 4 there (vllm/platforms/cuda.py
	// _get_backend_priorities, vllm/v1/attention/backends/mla/prefill/selector.py, v0.21.0 to v0.25.0).
	backend, attention, reorder := "FLASH_ATTN_MLA", rowFA3, flashAttnMLAReorder
	if computeCapability10(f.arch) {
		backend, attention, reorder = "FLASHINFER_MLA", rowTRTAttn, 1
		f.addBase(rowFA4Cute)
	}
	if b := f.eng.AttentionBackend; b != "" && b != backend {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5's attention is lowered on %s; attention_backend %q is not", backend, b)
	}
	cache, cacheFormat := plan.DtypeBF16, bf16Format
	switch d := f.eng.CacheDType; d {
	case "", "auto", "bfloat16":
	case "fp8", "fp8_e4m3":
		if backend != "FLASHINFER_MLA" { // flashinfer_mla.py:193-202 takes an fp8 latent cache, flashattn_mla.py none
			return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5's %s is lowered for a bf16 cache; kv_cache_dtype %q is not", backend, d)
		}
		cache, cacheFormat = plan.DtypeFP8, units.QuantFormat{PayloadBits: 8}
	default:
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5's %s is lowered for a bf16 or fp8 cache; kv_cache_dtype %q is not", backend, d)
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
	f.allReduceNorm(i, H)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: qkvA.N, K: H, Format: bf16Format}, false, false)
	entry(i, plan.RoleMLANorms, rowInductor, plan.PrimitiveShape{N: ql + lat}, false, false)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: hl * qk, K: ql, Format: bf16Format}, false, false)
	entry(i, plan.RoleRotary, rowInductor, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: rope}, false, false)
	entry(i, plan.RoleMLAKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: 1, HeadDim: lat + rope, Format: cacheFormat}, false, false)
	entry(i, plan.RoleMLAAttention, attention, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: lat, N: nope, K: rope, M: vd,
		Window: reorder, Dtype: cache}, false, false)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: oP.K / tp, Format: bf16Format}, false, false)
	f.allReduceNorm(i, H)
	if ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts"); ex != nil {
		router, sg := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GEMM"), "shared_gate_up")
		if router == nil || sg == nil || ex.TopK <= 0 || ex.N%tp != 0 || sg.N%(2*tp) != 0 {
			return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q lacks its router or shared expert, or does not shard over %d ranks", kind.ID, tp)
		}
		// The NVFP4 checkpoint quantizes the experts, the shared expert and the dense MLP and keeps the rest in bf16. Its
		// experts run FlashInfer's TRT-LLM kernels on compute capability 10.
		moe, format, side, sideFormat := rowHumming, int4G32Format, rowCublas, bf16Format
		if ex.WeightDType == model.DTypeNVFP4 {
			if !computeCapability10(f.arch) || f.eng.MoEBackend != "" && f.eng.MoEBackend != "auto" && f.eng.MoEBackend != "flashinfer_trtllm" {
				return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5's NVFP4 experts are lowered on FlashInfer's TRT-LLM kernels (compute capability 10) only")
			}
			moe, format, side, sideFormat = rowTRTLLMMoE, nvfp4Format, rowCuteDSLLinear, nvfp4Format
		} else if computeCapability10(f.arch) {
			moe = rowTRTLLMMoE // TrtLlmMxint4ExpertsMonolithic, first on compute capability 10 (oracle/int_wna16.py, v0.23.0 on)
		}
		switch f.eng.MoEBackend {
		case "flashinfer_trtllm":
			if moe != rowTRTLLMMoE {
				return fmt.Errorf("layer 6 (engine lowering): FlashInfer's TRT-LLM experts need compute capability 10")
			}
		case "", "auto":
		case "marlin":
			moe = rowMarlinMoE
		default:
			return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5's experts are lowered on Humming or Marlin; moe_backend %q is not", f.eng.MoEBackend)
		}
		f.router(i, router.N, H, false, format == int4G32Format && moe == rowTRTLLMMoE && f.build.CastsINT4Routing)
		if f.ep > 1 {
			if moe != rowTRTLLMMoE || format != nvfp4Format {
				return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5's experts under expert parallelism are lowered for NVFP4 weights on FlashInfer's TRT-LLM kernels only")
			}
			f.kimiExpertParallel(i, ex, H)
		} else {
			// vLLM's own grouped top-k selects the experts for Humming and Marlin. FlashInfer's TRT-LLM kernels route inside their
			// one call: the monolithic classes (fused_moe/experts/trtllm_nvfp4_moe.py, trtllm_mxint4_moe.py), which lead the modular
			// ones wherever one tensor-parallel group holds every expert.
			heads := shapeflag.RouterGrouped
			if moe == rowTRTLLMMoE {
				heads = f.kimiRouting()
			}
			entry(i, plan.RoleExperts, moe, plan.PrimitiveShape{M: ex.TopK, N: ex.N / tp, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: format,
				Heads: heads}, false, false)
		}
		entry(i, plan.RoleGatedMLP, side, plan.PrimitiveShape{N: sg.N / 2 / tp, K: H, M: sharedExpertSideStreamTokens, Format: sideFormat}, false, false)
		f.addShared(i, H, rowInductor, 1)
		f.kimiEagerHost(i, true, side == rowCuteDSLLinear)
		return nil
	}
	gu := nodeOf(kind, model.Op("GEMM"), "mlp_gate_up")
	if gu == nil || gu.N%(2*tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q lacks its dense MLP, or does not shard over %d ranks", kind.ID, tp)
	}
	dense, denseFormat := rowCublas, bf16Format
	if gu.WeightDType == model.DTypeNVFP4 {
		dense, denseFormat = rowCuteDSLLinear, nvfp4Format
	}
	entry(i, plan.RoleGatedMLP, dense, plan.PrimitiveShape{N: gu.N / 2 / tp, K: H, Format: denseFormat}, false, false)
	f.kimiEagerHost(i, false, dense == rowCuteDSLLinear)
	return nil
}

// kimiTorchLinear is one bf16 linear called from Python: the module, its quantization method's apply, and F.linear.
var kimiTorchLinear = plan.HostCount{Ops: 1, Views: 2, Frames: 6}

// kimiEagerHost states the Python a layer runs in a pass above the capture ceiling: the bodies of its opaque custom ops, by
// code analysis at v0.17.0 and v0.25.0. The latent cache write is unified_mla_kv_cache_update around a Triton launch
// (layers/attention/mla_attention.py); the two all-reduces are vLLM's symmetric-memory call or FlashInfer's; moe_forward_shared
// holds the gate, the routed experts and the shared expert's two linears around its activation (fused_moe/runner). The latent
// projections, norms and rotary run inside the compiled graph, and the attention op runs in Python in every pass.
func (f *forwardBuilder) kimiEagerHost(i int, moe, flashInferLinears bool) {
	if f.eagerMin <= 0 {
		return
	}
	n := ehSum(ehCop, ehTri)
	if f.tp > 1 {
		n = ehSum(n, ehAR, ehAR)
	}
	if moe {
		linear := kimiTorchLinear
		if flashInferLinears {
			linear = ehLin
		}
		n = ehSum(n, ehMod, ehMoE, kimiTorchLinear, ehMod, linear, ehCop, linear)
	}
	f.entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if l := f.last(); l != nil {
		l.EagerHost = &[]plan.HostTerm{{Count: n, MinTokens: f.eagerMin}}
	}
}

// kimiRouting is what the release launches around FlashInfer's call to route the experts DeepSeek's way (engineconfig.Runs).
func (f *forwardBuilder) kimiRouting() int {
	var b int
	if f.build.CastsRoutingBias {
		b |= shapeflag.CastsBias
	}
	if f.build.RoutesApart {
		b |= shapeflag.RoutesApart
	}
	return b
}

// kimiExpertParallel is the routed NVFP4 experts where f.ep ranks hold Experts/ep of them each, unsharded (read at nightly
// e2fa2859, fused_moe/oracle/nvfp4.py select_nvfp4_moe_backend: FLASHINFER_TRTLLM first, its monolithic class before its
// modular one).
//
//   - Inside one tensor-parallel group no dispatch runs (config.py use_all2all_kernels needs data parallelism), so the
//     monolithic class stands: one FlashInfer call routes and runs this rank's experts over every token, and the layer's
//     all-reduce adds the ranks' shares.
//   - Across data-parallel ranks the monolithic class refuses (trtllm_nvfp4_moe.py _supports_parallel_config) and the modular
//     one runs: vLLM's grouped top-k, the all-gather of the quantized hidden states, their block scales and the routes
//     (prepare_finalize/naive_dp_ep.py), the pack of the ids and weights, FlashInfer's call and the reduce-scatter.
func (f *forwardBuilder) kimiExpertParallel(i int, ex *model.Node, H int) {
	across := f.tp == 1
	heads := shapeflag.OwnTokens | f.kimiRouting()
	if across {
		heads = shapeflag.SeparateSelection | shapeflag.GroupedSelection
		f.addBase(rowGather)
		f.addBase(rowReduceScatter)
		f.entry(i, plan.RoleMoEDispatch, rowGather, plan.PrimitiveShape{N: H, M: ex.TopK, Format: nvfp4Format}, false, false)
		f.last().Collective = &plan.Collective{Group: f.ep}
	}
	f.entry(i, plan.RoleExperts, rowTRTLLMMoE, plan.PrimitiveShape{M: ex.TopK, N: ex.N, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(),
		Format: nvfp4Format, Heads: heads, KVHeads: f.ep}, false, false)
	if across {
		f.entry(i, plan.RoleMoECombine, rowReduceScatter, plan.PrimitiveShape{N: H}, false, false)
		f.last().Collective = &plan.Collective{Group: f.ep}
	}
}
