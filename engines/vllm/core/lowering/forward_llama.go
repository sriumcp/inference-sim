// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). The Llama decoder layer (LlamaForCausalLM) with ModelOpt FP8 or NVFP4 weights and an fp8 KV
// cache, read at vLLM v0.10.2, the release that serves it in the public runs:
//
//   - linears: ModelOpt FP8 states one weight scale and one static activation scale per layer
//     (quantization/modelopt.py ModelOptFp8LinearMethod). Fp8LinearOp takes CUTLASS scaled_mm on Hopper and
//     FlashInfer's generated fp8 GEMM on compute capability 10 (utils/w8a8_utils.py Fp8LinearOp). NVFP4
//     takes FlashInfer's scaled_fp4_mm behind a dynamic activation quantization (modelopt.py
//     ModelOptNvFp4LinearMethod), priced as the CuTe DSL linear with its quantization inside;
//   - the RMS norms, the SiLU gate and the static fp8 quantization are native under Inductor (no custom op or
//     fusion pass is on by default with the V1 engine, vllm/config/compilation.py), so a norm or a gate and
//     the quantization that reads it are one kernel;
//   - attention: FlashAttention 3 over the fp8 cache on Hopper and the generated TRT-LLM kernels on compute
//     capability 10 (platforms/cuda.py get_attn_backend_cls), both with the query quantized to fp8 first
//     (attention/backends/flash_attn.py, flashinfer.py: scaled_fp8_quant inside the attention op);
//   - tensor parallelism: an all-reduce after o_proj and after down_proj, apart from the next norm up to
//     v0.16.0 (engineconfig.BuildLlamaV016) and fused with it from v0.17.0 (allReduceNorm).
//
// Not charged: v0.10.2 converts a prefill's fp8 keys and values to bf16 before the generated prefill kernel
// (flashinfer.py trtllm_prefill_attn_kvfp8_dequant). At 8,192 tokens it moves 50 MB a layer, under 0.5% of
// that step.

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
)

// rowTRTLinear is FlashInfer's generated fp8 GEMM on compute capability 10 (flashinfer bmm_fp8).
var rowTRTLinear = forwardRow{plan.PrimGEMM, "flashinfer", "trtllm_gen_bmm"}

// A SiLU gate's CUDA-core and special-function operations per element: two conversions, the product with the
// input and with the up projection; one exponential.
const siluGateOps, siluGateSFU = 4, 1

// llamaForward is why a Llama pool has no layered forward yet, or nil.
func llamaForward(p *plan.PoolPlan, g *model.Graph) error {
	for i := range g.LayerKinds {
		if qkv := nodeOf(&g.LayerKinds[i], model.Op("GEMM"), "qkv_proj"); p.Cache.ElementBytes != 1 || qkv == nil || qkv.WeightDType != model.DTypeFP8 && qkv.WeightDType != model.DTypeNVFP4 {
			return fmt.Errorf("layer 6 (engine lowering): the layered forward of Llama is lowered for ModelOpt FP8 and NVFP4 weights and an fp8 KV cache")
		}
	}
	return nil
}

// llamaLayer lowers one decoder layer. graphs is the pool's graph policy: a piecewise graph runs the attention
// op, and with it the query's quantization, outside the captured pieces.
func llamaLayer(graphs plan.GraphPolicy) layerFunc {
	return func(f *forwardBuilder, i int, kind *model.LayerKind) error {
		att := nodeOf(kind, model.Op("Attention"), "")
		qkv, o, gu, dn := nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj"),
			nodeOf(kind, model.Op("GEMM"), "mlp_gate_up"), nodeOf(kind, model.Op("GEMM"), "mlp_down")
		if att == nil || qkv == nil || o == nil || gu == nil || dn == nil {
			return fmt.Errorf("layer 6 (engine lowering): Llama layer kind %q lacks its attention, its projections or its MLP", kind.ID)
		}
		blackwell := computeCapability10(f.arch)
		fp8 := qkv.WeightDType == model.DTypeFP8
		for _, n := range []*model.Node{qkv, o, gu, dn} {
			if n.WeightDType != qkv.WeightDType || !fp8 && n.WeightDType != model.DTypeNVFP4 {
				return fmt.Errorf("layer 6 (engine lowering): the layered forward of Llama is lowered for ModelOpt FP8 and NVFP4 weights, not %s %s", n.Role, n.WeightDType)
			}
		}
		if !fp8 && !blackwell {
			return fmt.Errorf("layer 6 (engine lowering): Llama's NVFP4 linears are lowered on compute capability 10 only")
		}
		row, attention := rowScaledMM, rowFA3
		switch {
		case !fp8:
			row = rowCuteDSLLinear
		case blackwell:
			row = rowTRTLinear
		}
		if blackwell {
			attention, f.eagerAttention = rowTRTAttn, &hostEagerAttentionXQA // FlashInfer's split operations
		}
		f.base = []forwardRow{rowInductor, row, rowKVWrite, attention, rowCustomAR, rowAten}
		tp, H, entry := f.tp, f.H, f.entry
		hq, hk, d, inter := att.NumQHeads/tp, max(att.NumKVHeads/tp, 1), att.HeadDim, dn.K/tp

		linear := func(n, k int) {
			format := nvfp4Format
			if fp8 {
				format = fp8PerChannel(k)
			}
			entry(i, plan.RoleLinear, row, plan.PrimitiveShape{N: n, K: k, Format: format}, false, false)
		}
		fused := tp > 1 && f.eng.VLLMBuild != engineconfig.BuildLlamaV016
		// norm is the residual add and the RMS norm, with the fp8 quantization that reads it.
		norm := func() {
			switch {
			case fused && i > 0 && fp8: // the all-reduce normalized already (reduce)
				entry(i, plan.RoleActQuant, rowInductor, plan.PrimitiveShape{K: H}, false, false)
			case fused && i > 0:
			case fp8:
				entry(i, plan.RoleNormQuant, rowInductor, plan.PrimitiveShape{N: H}, false, false)
			default:
				entry(i, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: H, K: 2 * H * bf16Bytes, M: 2 * H * bf16Bytes, Heads: rmsNormOps}, false, false)
			}
		}
		reduce := func() {
			switch {
			case fused:
				entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: H}, true, false)
			case tp > 1:
				entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: H}, true, false)
			}
		}
		norm()
		linear((hq+2*hk)*d, H)
		entry(i, plan.RoleRotary, rowInductor, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d}, false, false)
		entry(i, plan.RoleActQuant, rowInductor, plan.PrimitiveShape{K: hq * d}, false, graphs.Decode == plan.LaunchPiecewise)
		entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: fp8CacheFormat}, false, false)
		entry(i, plan.RoleAttention, attention, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Dtype: plan.DtypeFP8}, false, false)
		if fp8 {
			entry(i, plan.RoleActQuant, rowInductor, plan.PrimitiveShape{K: hq * d}, false, false)
		}
		linear(H, hq*d)
		reduce()
		if fused {
			if fp8 {
				entry(i, plan.RoleActQuant, rowInductor, plan.PrimitiveShape{K: H}, false, false)
			}
		} else {
			norm()
		}
		linear(2*inter, H)
		if fp8 {
			entry(i, plan.RoleActMulQuant, rowInductor, plan.PrimitiveShape{N: inter}, false, false)
		} else {
			entry(i, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: inter, K: 2 * inter * bf16Bytes, M: inter * bf16Bytes, Heads: siluGateOps, KVHeads: siluGateSFU}, false, false)
		}
		linear(H, inter)
		reduce()
		return nil
	}
}
