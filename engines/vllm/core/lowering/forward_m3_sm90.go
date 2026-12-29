// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// MiniMax-M3's layers on compute capability 9.0 at the pin, by code analysis of vLLM 3b3ffc97. M3 below is
// vllm/models/minimax_m3.
//
// The layer's order is minimaxM3Layer's. Its launches:
//
//   - Linears. Over bf16 weights cuBLAS: the one kernel vLLM has of its own for them is planned for compute capability 10 and
//     12.1 alone (kernels/linear/cute_dsl/skinny_gemm_plans.py SKINNY_GEMM_PLANS_BY_CAPABILITY). Over MXFP8 weights Marlin's
//     dense GEMM, with bf16 activations (kernels/linear/__init__.py _POSSIBLE_MXFP8_KERNELS: FlashInfer's two need compute
//     capability 10).
//   - The norms, rotary embedding and cache writes in one kernel (M3/nvidia/model.py fused_minimax_m3_qknorm_rope_kv_insert);
//     the fused epilogue of the first product needs compute capability 10 (_supports_qkv_fused_epilogue).
//   - Block-sparse attention. The Triton indexer and attention, unless the main and the index cache are both fp8, which run
//     FlashInfer's MSA kernels (M3/common/sparse_attention.py minimax_m3_use_flashinfer_msa, common/indexer.py
//     select_indexer_impl_cls). Decode rows run the split-K kernels; a prompt's rows attend in tiles of 16
//     (M3/nvidia/ops/sparse_prefill.py). They are in the graph of a uniform decode and outside every other.
//   - The first layers' attention, FlashAttention 3 (platforms/cuda.py _get_backend_priorities).
//   - The gate: the fp32 kernel up to 24 tokens, the bf16x3 one above (fused_moe/router/gate_linear.py:545-591).
//   - The experts. Over bf16 weights FlashInfer's CuTe DSL MoE (fused_moe/oracle/unquantized.py:75-90), whose first product
//     applies the clamped SwiGLU; over MXFP8 ones Marlin's (oracle/mxfp8.py: the kernels ranked above it need compute
//     capability 10).
//   - The shared expert beside them, two products around _C.silu_and_mul_with_clamp (layers/activation.py), and the sum.
//   - Both all-reduces of the layer fused with the norm after them (layers/fused_allreduce_gemma_rms_norm.py).
//
// The Python at the attention's break is that of the same classes at 93d8f834 (m3TritonBreak).

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// m3Hopper is what the kernels of one deployment's layers on compute capability 9.0 are.
type m3Hopper struct {
	linear  forwardRow
	weights units.QuantFormat
	cache   units.QuantFormat
	dtype   plan.Dtype
	bytes   int // of a cached element
	index   int // of a cached index key
}

// newM3Hopper reads the deployment, or says why it is not lowered.
func (f *forwardBuilder) newM3Hopper(kind *model.LayerKind) (*m3Hopper, error) {
	refuse := func(format string, a ...any) (*m3Hopper, error) {
		return nil, fmt.Errorf("layer 6 (engine lowering): MiniMax-M3 on compute capability 9.0 is lowered "+format, a...)
	}
	h := &m3Hopper{linear: rowCublas, weights: bf16Format, cache: bf16Format, dtype: plan.DtypeBF16, bytes: bf16Bytes}
	switch f.weights {
	case model.DTypeBF16:
	case model.DTypeFP8: // MXFP8, the one fp8 format of the family's checkpoints
		h.linear, h.weights = rowMarlinLinear, mxfp8Format
	default:
		return refuse("over bf16 and MXFP8 weights, not %q", f.weights)
	}
	switch f.kvBytes {
	case bf16Bytes:
	case 1:
		h.cache, h.dtype, h.bytes = fp8CacheFormat, plan.DtypeFP8, 1
	default:
		return refuse("over a bf16 or fp8 KV cache, not one of %g bytes an element", f.kvBytes)
	}
	if f.ep > 1 && f.ep != f.tp && f.weights == model.DTypeBF16 {
		return refuse("over bf16 experts split inside one tensor-parallel group, not over %d expert ranks at tensor parallelism %d", f.ep, f.tp)
	}
	if f.eng.DBO != nil || f.eng.EPLB != nil {
		return refuse("without expert load balancing or dual-batch overlap")
	}
	if f.eng.CPUOffloadGB > 0 {
		return refuse("with every weight in GPU memory, not with cpu_offload_gb %g: the layered core does not price kernels that read weights from host memory", f.eng.CPUOffloadGB)
	}
	ix := nodeOf(kind, model.Op("Attention"), "block_index_scores")
	if ix == nil {
		for _, s := range []string{f.eng.AttentionBackend, f.eng.AttentionConfigBackend} {
			if b, err := parseAttentionBackend(s); err != nil || b != "" && b != backendFlashAttn {
				return refuse("with FlashAttention in the layers without an index, not attention_backend %q", s)
			}
		}
		return h, nil
	}
	if len(ix.Caches) != 1 {
		return refuse("with one index cache, not %d", len(ix.Caches))
	}
	h.index = ix.Caches[0].BytesPerEntry // bf16 where none is stated (M3/nvidia/model.py resolve_indexer_kv_dtype)
	switch t := f.eng.IndexerKVDType; t {
	case "", "auto", "bf16", "bfloat16":
	case "fp8", "fp8_e4m3":
		if h.bytes == 1 {
			return refuse("on the Triton indexer and attention, not on FlashInfer's MSA kernels, which an fp8 cache beside an fp8 index takes")
		}
		h.index = ix.HeadDim
	default:
		return refuse("with a bf16 or fp8 index cache, not indexer_kv_dtype %q", t)
	}
	return h, nil
}

// minimaxM3HopperLayer is one layer.
func minimaxM3HopperLayer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	h, err := f.newM3Hopper(kind)
	if err != nil {
		return err
	}
	f.base = []forwardRow{rowCustomAR, rowTritonEW, h.linear, rowInductor, rowMoERouting, rowActAndMul, rowAten}
	qkv, out, att := nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj"), engineAttention(kind)
	if att == nil || qkv == nil || out == nil || att.NumQHeads%f.tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3 layer kind %q lacks its attention or projections, or does not shard over %d ranks", kind.ID, f.tp)
	}
	hq, hk, d := att.NumQHeads/f.tp, max(att.NumKVHeads/f.tp, 1), att.HeadDim
	linear := func(n, k int) {
		f.entry(i, plan.RoleLinear, h.linear, plan.PrimitiveShape{N: n, K: k, Format: h.weights}, false, false)
	}
	if att.Window > 0 {
		w := (hq + 2*hk + hk + 1) * d // the query, key and value heads, an index query head a key head, one index key head
		linear(w, f.H)
		f.entry(i, plan.RoleTokenStream, rowLamportQK, plan.PrimitiveShape{N: w, K: bf16Bytes * w, M: bf16Bytes*w + 2*hk*d*h.bytes + h.index, Heads: 8, KVHeads: 1}, false, false)
		f.entry(i, plan.RoleBlockSparseAttention, rowTritonEW, plan.PrimitiveShape{M: shapeflag.TritonBlocks | shapeflag.TritonTiled, K: h.index,
			Heads: hq, KVHeads: hk, HeadDim: d, Window: m3TopKBlocks, Dtype: h.dtype}, false, false)
		f.eagerAttention = &m3TritonAttention
		if l := f.last(); l != nil && f.eagerMin > 0 {
			l.EagerHost = &[]plan.HostTerm{{Count: m3TritonBreak}, {Count: m3TritonBreakDecode, Decode: true}, {Count: m3TritonBreakPrefill, Prefill: true}}
		}
	} else {
		w := (hq + 2*hk) * d
		linear(w, f.H)
		f.entry(i, plan.RoleTokenStream, rowLamportQK, plan.PrimitiveShape{N: w, K: bf16Bytes * w, M: bf16Bytes * w, Heads: 8, KVHeads: 1}, false, false)
		f.entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: h.cache}, false, false)
		f.extra[rowFA3] = true
		f.entry(i, plan.RoleAttention, rowFA3, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Dtype: h.dtype}, false, false)
	}
	linear(f.H, hq*d)
	f.entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: f.H}, true, false)
	if ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts"); ex != nil {
		err = h.experts(f, i, kind, ex)
	} else {
		gu := nodeOf(kind, model.Op("GEMM"), "mlp_gate_up")
		if gu == nil || gu.N%(2*f.tp) != 0 {
			return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3 layer kind %q lacks its dense MLP, or does not shard over %d ranks", kind.ID, f.tp)
		}
		f.entry(i, plan.RoleGatedMLP, h.linear, plan.PrimitiveShape{N: gu.N / 2 / f.tp, K: f.H, Format: h.weights}, false, false)
	}
	if err != nil {
		return err
	}
	f.entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: f.H}, true, false)
	if f.eagerMin > 0 {
		f.entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
		if l := f.last(); l != nil {
			l.EagerHost = &[]plan.HostTerm{{Count: m3EagerHost, MinTokens: f.eagerMin}}
		}
	}
	return nil
}

// engineAttention is the layer's attention over the engine's KV cache.
func engineAttention(kind *model.LayerKind) *model.Node {
	for j := range kind.Nodes {
		if n := &kind.Nodes[j]; n.Op == model.Op("Attention") && n.HoldsEngineKV != nil && *n.HoldsEngineKV {
			return n
		}
	}
	return nil
}

// experts is the gate, the routed experts and the shared expert beside them.
func (h *m3Hopper) experts(f *forwardBuilder, i int, kind *model.LayerKind, ex *model.Node) error {
	router, sg := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GEMM"), "shared_gate_up")
	if router == nil || sg == nil || ex.TopK <= 0 || ex.N%f.tp != 0 || sg.N%(2*f.tp) != 0 || ex.Experts%f.ep != 0 {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3 layer kind %q lacks its router or shared expert, or does not shard over %d ranks", kind.ID, f.tp)
	}
	n, across := ex.N/f.tp, f.ep > 1 && f.tp == 1
	if f.ep > 1 {
		n = ex.N
	}
	s := plan.PrimitiveShape{M: ex.TopK, N: n, K: f.H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), KVHeads: f.ep}
	row, backend := rowMarlinMoE, "marlin"
	switch weights := ex.WeightDType; {
	case weights == "" && h.weights == bf16Format:
		row, backend = rowFICuteDSLMoE, "flashinfer_cutedsl"
		f.addBase(row)
		s.Format, s.Heads, s.HeadDim = bf16Format, shapeflag.ScoringSigmoidBias, shapeflag.ActivationClampedGLU
	case weights == "":
		s.Format, s.Heads = mxfp8Format, shapeflag.MarlinSigmoid
		if f.ep > 1 && !across {
			s.Heads |= shapeflag.MarlinOwnTokens
		}
	default:
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3's %s experts are not lowered on compute capability 9.0", weights)
	}
	if b := f.eng.MoEBackend; b != "" && b != "auto" && b != backend {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3's experts are lowered on %s on compute capability 9.0; moe_backend %q is not", backend, b)
	}
	f.entry(i, plan.RoleGateFP32, rowFP32Router, plan.PrimitiveShape{M: fp32GateMaxTokensSM90, N: router.N, K: f.H, Format: fp32Format}, false, false)
	f.addBase(rowCuteDSLLinear) // the gate above that
	if across {
		f.addBase(rowGather)
		f.addBase(rowReduceScatter)
		f.entry(i, plan.RoleMoEDispatch, rowGather, plan.PrimitiveShape{N: f.H, M: ex.TopK}, false, false)
		f.last().Collective = &plan.Collective{Group: f.ep}
	}
	f.entry(i, plan.RoleExperts, row, s, false, false)
	if across {
		f.entry(i, plan.RoleMoECombine, rowReduceScatter, plan.PrimitiveShape{N: f.H}, false, false)
		f.last().Collective = &plan.Collective{Group: f.ep}
	}
	f.entry(i, plan.RoleGatedMLP, h.linear, plan.PrimitiveShape{N: sg.N / 2 / f.tp, K: f.H, M: sharedExpertSideStreamTokens, Format: h.weights}, false, false)
	f.addShared(i, f.H, rowInductor, 1)
	return nil
}
