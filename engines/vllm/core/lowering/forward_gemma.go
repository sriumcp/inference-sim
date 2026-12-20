// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). The Gemma 4 dense text tower (Gemma4ForConditionalGeneration) of the layered forward,
// lowered as round 3's pin recipe states it (step/recipes/_arch_gemma4.py layers_gemma4 and
// _head_ops_gemma4, 88021c79a), re-cited at vLLM 3b3ffc97:
//
//   - the whole model compiled by Inductor with piecewise splits at attention and the KV update
//     (vllm/model_executor/models/gemma4.py:1172-1175); the norms and the gated activation are native
//     under Inductor (custom ops off, vllm/config/vllm.py:210-229), so the residual add + RMSNorm and
//     the gelu_tanh·up fuse with the next linear's per-token fp8 quantization (norm_quant,
//     act_mul_quant); o_proj's input leaves a split op, so its quantization is standalone (act_quant);
//   - compressed-tensors W8A8 fp8 (per-channel weight, dynamic per-token activation;
//     compressed_tensors_w8a8_fp8.py:40-79) on CutlassFP8ScaledMMLinearKernel (kernels/linear/
//     __init__.py:491-500: FlashInferFP8ScaledMM needs compute capability 10.0);
//   - attention: one QKV projection whose N is (Hq + 2·Hkv)·d on every layer (attention_k_eq_v
//     full layers load K into both slots, gemma4.py:494-525,664-668), q/k/v norms and rotary
//     (:593-604,654-688), then FA4 (Gemma4Config.verify_and_update_config sets flash_attn_version 4 for
//     head dims {256, 512}, vllm/model_executor/models/config.py:571-636; text batches route to the
//     causal FlashAttention child of TRITON_FLASH_ATTN, vllm/platforms/cuda.py:166-176,
//     vllm/v1/attention/backends/composite.py:23-52,87-116); the sliding layers' query is quantized to
//     fp8 (FA4_SM90_FP8_HEAD_SIZES, fa_utils.py:13-15; attention.py:512-529,566-575);
//   - the head: logits soft-capped in place, eager (LogitsProcessor(soft_cap), gemma4.py:1665-1670;
//     logits_processor.py:239-244).
//
// Analysed at tensor parallelism 1 with an fp8 KV cache only (a bf16 cache runs an FA3/FA4 mix).
// Graph gaps: the full layers' partial_rotary_factor (0.25) and final_logit_softcapping are not in the
// catalog graph; the rotary prices the full head dim and the soft cap is lowered for every Gemma 4.

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

var (
	rowScaledMM = forwardRow{plan.PrimGEMM, "vllm-csrc", "_C.cutlass_scaled_mm"}
	rowFA4      = forwardRow{plan.PrimAttentionDecode, "vllm-flash-attn", "cute.flash_attn_varlen_func[jit]"}
)

var fp8CacheFormat = units.QuantFormat{PayloadBits: 8}

// fa4NativeHeadSizes is FA4_SM90_FP8_HEAD_SIZES (vllm/v1/attention/backends/fa_utils.py:13-15@3b3ffc97):
// at these head sizes the query is quantized to fp8 before attention.
var fa4NativeHeadSizes = map[int]bool{64: true, 96: true, 128: true, 192: true, 256: true}

func fp8PerChannel(k int) units.QuantFormat {
	return units.QuantFormat{PayloadBits: 8, ScaleBits: 32, BlockElements: k}
}

// gemma4Layer returns the layer function of a Gemma 4 pool at tensor parallelism tp with KV element
// bytes kvBytes, refusing what round 3 did not analyse.
func gemma4Layer(tp int, kvBytes float64) (layerFunc, error) {
	if tp != 1 {
		return nil, fmt.Errorf("layer 6 (engine lowering): the layered forward of Gemma 4 is lowered at tensor parallelism 1, not %d", tp)
	}
	if kvBytes != 1 {
		return nil, fmt.Errorf("layer 6 (engine lowering): the layered forward of Gemma 4 is lowered for an fp8 KV cache (a bf16 cache runs an FA3/FA4 mix)")
	}
	return func(f *forwardBuilder, i int, kind *model.LayerKind) error {
		f.base = []forwardRow{rowInductor, rowScaledMM, rowKVWrite, rowFA4, rowAten}
		att := nodeOf(kind, model.Op("Attention"), "")
		qkv, gu, dn := nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "mlp_gate_up"), nodeOf(kind, model.Op("GEMM"), "mlp_down")
		if att == nil || qkv == nil || gu == nil || dn == nil {
			return fmt.Errorf("layer 6 (engine lowering): Gemma 4 layer kind %q lacks its attention, qkv_proj or MLP", kind.ID)
		}
		H, entry := f.H, f.entry
		hq, hk, d := att.NumQHeads, max(att.NumKVHeads, 1), att.HeadDim
		qType := plan.DtypeBF16
		if fa4NativeHeadSizes[d] {
			qType = plan.DtypeFP8
		}
		inter := gu.N / 2
		entry(i, plan.RoleNormQuant, rowInductor, plan.PrimitiveShape{N: H}, false, false)
		entry(i, plan.RoleLinear, rowScaledMM, plan.PrimitiveShape{N: qkv.N, K: H, Format: fp8PerChannel(H)}, false, false)
		entry(i, plan.RoleQKVNormRope, rowInductor, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, K: d, Dtype: qType}, false, false)
		entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: fp8CacheFormat}, false, false)
		entry(i, plan.RoleAttention, rowFA4, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Window: att.Window, Dtype: plan.DtypeFP8}, false, false)
		entry(i, plan.RoleActQuant, rowInductor, plan.PrimitiveShape{K: hq * d}, false, false)
		entry(i, plan.RoleLinear, rowScaledMM, plan.PrimitiveShape{N: H, K: hq * d, Format: fp8PerChannel(hq * d)}, false, false)
		entry(i, plan.RoleNormQuant, rowInductor, plan.PrimitiveShape{N: H}, false, false)
		entry(i, plan.RoleLinear, rowScaledMM, plan.PrimitiveShape{N: gu.N, K: gu.K, Format: fp8PerChannel(gu.K)}, false, false)
		entry(i, plan.RoleActMulQuant, rowInductor, plan.PrimitiveShape{N: inter}, false, false)
		entry(i, plan.RoleLinear, rowScaledMM, plan.PrimitiveShape{N: dn.N, K: dn.K, Format: fp8PerChannel(dn.K)}, false, false)
		f.head = func(last, vocab int) {
			entry(last, plan.RoleLogitSoftcap, rowAten, plan.PrimitiveShape{N: vocab}, false, true)
		}
		return nil
	}, nil
}
