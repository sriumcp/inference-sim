// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lowering

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// mxfp8Format is e4m3 with an e8m0 scale per 32 elements.
var mxfp8Format = units.QuantFormat{PayloadBits: 8, ScaleBits: 8, BlockElements: 32}

// m3EagerAttention is one MiniMax-M3 layer's Python work at its eager break in a step of decodes (nvidia/model.py
// _run_attention@4080263b): m3Break, and m3BreakDecode, the CuTe DSL score call and the implementation's two Triton
// launches (common/ops/sparse_attn.py minimax_m3_sparse_attn_decode). m3Break runs whatever the rows: the indexer module,
// sparse_topk_select and the implementation's forward.
var (
	m3EagerAttention = m3Break.Add(m3BreakDecode)
	m3Break          = ehSum(plan.HostCount{Frames: 7}, ehMod, ehV(15), plan.HostCount{Ops: 1, Views: 8, Frames: 8}, plan.HostCount{Views: 12, Frames: 4})
	m3BreakDecode    = ehSum(plan.HostCount{Ops: 1, Views: 10, Frames: 12}, ehTri, ehTri)
)

// m3BreakPrefill is what a step with prefill rows runs at the break beyond m3Break (nvidia/indexer_msa.py and
// sparse_attention_msa.py forward@4080263b, and MSA@890aaa1a python/fmha_sm100): the score call _fmha_sm100, build_k2q_csr,
// which checks its inputs, allocates 6 tensors and launches 5 kernels, and sparse_atten_func, which checks them again,
// allocates 3 and launches the attention and the combine. m3BreakPrefillV024 is v0.24.0's (@93d8f834, MSA@fee78315), whose
// top-k is a Triton kernel. Counted by running that Python on a CPU, the compiled launches replaced: 18 operations, 241
// metadata reads and views and 172 frames a layer with one prefill, less m3Break; the same for 1, 2 or 4 key-value heads and
// for 1 or 8 prompts. No line of a layer waits for the device: the step's two device-to-host copies are in the metadata builder.
var (
	m3BreakPrefill     = plan.HostCount{Ops: 17, Views: 206, Frames: 150}
	m3BreakPrefillV024 = plan.HostCount{Ops: 18, Views: 223, Frames: 147}
)

// The Triton path of compute capability 9.0 at the break (common/indexer.py and common/sparse_attention.py forward@93d8f834):
// m3TritonBreak whatever the rows, then what decode rows and what prefill rows add. Counted by running that Python on a CPU
// with the launches replaced, the same for 1 or 4 key-value heads and for 1 or 4 tokens a request: 38 frames, 5 allocations,
// 5 launches and 50 metadata reads a layer with decode rows alone, 44, 1, 3 and 45 with prefill rows alone, and 80, 6, 8 and
// 89 with both; the eager break, the module calls and each launch's own Python are added as the MSA path's are.
var (
	m3TritonBreak        = ehSum(plan.HostCount{Frames: 7}, ehMod, ehV(15), plan.HostCount{Views: 6, Frames: 2})
	m3TritonBreakDecode  = ehSum(plan.HostCount{Ops: 5, Views: 44, Frames: 36}, ehTri, ehTri, ehTri, ehTri, ehTri)
	m3TritonBreakPrefill = ehSum(plan.HostCount{Ops: 1, Views: 39, Frames: 42}, ehTri, ehTri, ehTri)
	m3TritonAttention    = m3TritonBreak.Add(m3TritonBreakDecode)
)

// m3EagerHost is a layer's other Python work in a step outside its CUDA graphs: the four linears (the shared expert's two
// among them), the fused normalization, rotary and cache insert, the experts, the activation and the two all-reduces.
var m3EagerHost = ehSum(ehMod, ehLin, ehLin, ehLin, ehLin, ehCop, ehV(22), ehMoE, ehCop, ehV(4), ehAR, ehAR, ehNorm, ehNorm)

// minimaxM3Layer: MiniMaxM3SparseForConditionalGeneration (vllm/models/minimax_m3/nvidia/model.py@4080263b) on compute
// capability 10. A layer is one fused projection to the query, key, value and index heads; one fused kernel for their
// normalization, rotary embedding and cache writes; the block-sparse attention, outside the
// piecewise graphs and inside the full graph of a uniform decode (compilation/breakable_cudagraph.py eager_break_during_capture); the output projection; the two all-reduces, each fused with the next normalization; an
// fp32 gate; the routed experts on FlashInfer's TRT-LLM kernels; and the shared expert. The first three layers have
// ordinary attention and a dense MLP. The linears are MXFP8 in both checkpoints; the experts are MXFP8 or NVFP4.
// Compute capability 9.0 at the pin is minimaxM3HopperLayer (forward_m3_sm90.go).
//
// On compute capability 9.0 (read at 93d8f834) the layer is the same but for the kernels: the linears run Marlin's dense GEMM
// (kernels/linear: the CuTe DSL and FlashInfer MXFP8 kernels need compute capability 10), the block-sparse attention and its index
// Triton kernels (common/sparse_attention.py select_main_impl_cls, common/indexer.py select_indexer_impl_cls), the first
// layers' attention FlashAttention 3 (platforms/cuda.py _get_backend_priorities) and the experts Marlin's grouped GEMM.
func minimaxM3Layer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	if f.arch == "sm_90a" && f.eng.VLLMBuild == "" {
		return minimaxM3HopperLayer(f, i, kind)
	}
	june11, june18 := f.eng.VLLMBuild == engineconfig.BuildMiniMaxM3June11, f.eng.VLLMBuild == engineconfig.BuildMiniMaxM3June18
	v024 := june11 || f.eng.VLLMBuild == engineconfig.BuildMiniMaxM3v024
	old := v024 || june18
	hopper, dense := !computeCapability10(f.arch), rowCuteDSLLinear
	if hopper {
		if f.arch != "sm_90a" || !v024 {
			return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3 is lowered on compute capability 10, and on sm_90a in the build %q, not on %s in the build %q",
				engineconfig.BuildMiniMaxM3v024, f.arch, f.eng.VLLMBuild)
		}
		dense = rowMarlinLinear
	}
	f.base = []forwardRow{rowCustomAR, rowTritonEW, dense, rowInductor, rowMoERouting, rowActAndMul, rowAten}
	qkv, out := nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj")
	var att *model.Node
	for j := range kind.Nodes {
		if n := &kind.Nodes[j]; n.Op == model.Op("Attention") && n.HoldsEngineKV != nil && *n.HoldsEngineKV {
			att = n
		}
	}
	if att == nil || qkv == nil || out == nil {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3 layer kind %q lacks its attention or projections", kind.ID)
	}
	tp, H, entry := f.tp, f.H, f.entry
	hq, hk, d := att.NumQHeads/tp, max(att.NumKVHeads/tp, 1), att.HeadDim
	cache, cacheDtype, cacheBytes := bf16Format, plan.DtypeBF16, 2
	if f.kvBytes == 1 {
		cache, cacheDtype, cacheBytes = fp8CacheFormat, plan.DtypeFP8, 1
	}
	packed, err := f.m3Packed(kind, hq, hk)
	if err != nil {
		return err
	}
	kernels := shapeflag.ScoreBuffer | shapeflag.TritonDecode
	if packed {
		kernels, cacheDtype = m3PackedKernels, plan.DtypeNVFP4
	} else if hopper {
		kernels = shapeflag.TritonBlocks
	} else if june11 {
		kernels = shapeflag.TritonScore | shapeflag.TritonDecode
	} else if old {
		kernels = shapeflag.LibraryBlocks | shapeflag.TritonDecode
	}
	if att.Window > 0 { // block-sparse: index heads as many as the key-value heads, one index key head
		w, key := (hq+2*hk+hk+1)*d, 0
		if ix := nodeOf(kind, model.Op("Attention"), "block_index_scores"); ix != nil && len(ix.Caches) == 1 {
			key = ix.Caches[0].BytesPerEntry // of bf16, attention_config.indexer_kv_dtype auto
			if t := f.eng.IndexerKVDType; t == "fp8" || t == "fp8_e4m3" {
				key = ix.HeadDim // common/indexer.py MiniMaxM3IndexerCache: the same values in fp8, no scale
			}
		}
		entry(i, plan.RoleLinear, dense, plan.PrimitiveShape{N: w, K: H, Format: mxfp8Format}, false, false)
		written := 2*w + 2*hk*d*cacheBytes + 2*d
		if packed {
			key = packedBytes(d)
			written = (hq+hk)*d + (2*hk+1)*key // the queries in fp8, the rest packed (write_qkv is false)
		}
		entry(i, plan.RoleTokenStream, rowLamportQK, plan.PrimitiveShape{N: w, K: 2 * w, M: written, Heads: 8, KVHeads: 1}, false, false)
		if kernels&shapeflag.ScoreBuffer != 0 && !hopper && !old && !packed && !f.scoresFilled {
			f.scoresFilled = true
			kernels |= shapeflag.FillsBuffer // indexer_msa.py MiniMaxM3IndexerMSAMetadataBuilder.build, once a step
		}
		entry(i, plan.RoleBlockSparseAttention, rowTritonEW, plan.PrimitiveShape{M: kernels, K: key, Heads: hq, KVHeads: hk, HeadDim: d,
			Window: m3TopKBlocks, Dtype: cacheDtype}, false, false)
		all, decode, prefill := m3Break, m3BreakDecode, m3BreakPrefill
		f.eagerAttention = &m3EagerAttention
		if hopper {
			all, decode, prefill = m3TritonBreak, m3TritonBreakDecode, m3TritonBreakPrefill
			f.eagerAttention = &m3TritonAttention
		} else if old {
			decode, prefill = m3TritonBreakDecode, m3BreakPrefillV024 // the same launchers score, select and attend the decode rows
		}
		if l := f.last(); l != nil && f.eagerMin > 0 {
			l.EagerHost = &[]plan.HostTerm{{Count: all}, {Count: decode, Decode: true}, {Count: prefill, Prefill: true}}
		}
	} else {
		w := (hq + 2*hk) * d
		entry(i, plan.RoleLinear, dense, plan.PrimitiveShape{N: w, K: H, Format: mxfp8Format}, false, false)
		entry(i, plan.RoleTokenStream, rowLamportQK, plan.PrimitiveShape{N: w, K: 2 * w, M: 2 * w, Heads: 8, KVHeads: 1}, false, false)
		entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: cache}, false, false)
		attention := rowTRTAttn
		if hopper {
			attention = rowFA3
		}
		f.extra[attention] = true
		entry(i, plan.RoleAttention, attention, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Dtype: cacheDtype}, false, false)
	}
	entry(i, plan.RoleLinear, dense, plan.PrimitiveShape{N: H, K: hq * d, Format: mxfp8Format}, false, false)
	entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: H}, true, false)
	ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	if ex != nil {
		if err := m3Experts(f, i, kind, ex, dense); err != nil {
			return err
		}
	} else {
		gu := nodeOf(kind, model.Op("GEMM"), "mlp_gate_up")
		if gu == nil || gu.N%(2*tp) != 0 {
			return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3 layer kind %q lacks its dense MLP, or does not shard over %d ranks", kind.ID, tp)
		}
		entry(i, plan.RoleGatedMLP, dense, plan.PrimitiveShape{N: gu.N / 2 / tp, K: H, Format: mxfp8Format}, false, false)
	}
	if v024 && ex != nil {
		entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: H}, true, false)
		f.extra[rowGemmaNorm] = true
		entry(i, plan.RoleTokenStream, rowGemmaNorm, plan.PrimitiveShape{N: H, K: 4 * H, M: 4 * H, Heads: 5}, false, false)
	} else {
		entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: H}, true, false)
	}
	if f.eagerMin > 0 {
		entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
		if l := f.last(); l != nil {
			l.EagerHost = &[]plan.HostTerm{{Count: m3EagerHost, MinTokens: f.eagerMin}}
		}
	}
	return nil
}

// m3TopKBlocks is sparse_attention_config.sparse_topk_blocks (config.json), blocks of 128 keys.
const m3TopKBlocks = 16

// m3Experts is the routed half of a MoE layer: the fp32 gate, the experts and the shared expert beside them. Under expert
// parallelism inside one tensor-parallel group a rank holds e/ep whole experts; across data-parallel ranks the group's
// tokens are gathered before the experts and scattered after them (fused_moe/prepare_finalize/naive_dp_ep.py).
func m3Experts(f *forwardBuilder, i int, kind *model.LayerKind, ex *model.Node, dense forwardRow) error {
	router, sg := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GEMM"), "shared_gate_up")
	if router == nil || sg == nil || ex.TopK <= 0 || ex.N%f.tp != 0 || sg.N%(2*f.tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3 layer kind %q lacks its router or shared expert, or does not shard over %d ranks", kind.ID, f.tp)
	}
	marlin, row, backend := dense == rowMarlinLinear, rowTRTLLMMoE, "flashinfer_trtllm"
	if f.eng.VLLMBuild == engineconfig.BuildMiniMaxM3June11 && !marlin {
		// oracle/mxfp8.py tries the TRT-LLM kernels, which refuse M3's activation in this build, then DeepGEMM's, then Marlin's.
		if marlin = f.eng.MoEBackend == "marlin"; !marlin {
			row, backend = rowDeepGEMMMoE, "deep_gemm"
		}
	}
	if marlin {
		row, backend = rowMarlinMoE, "marlin" // fused_moe/oracle/mxfp8.py: the other two need compute capability 10
	}
	if b := f.eng.MoEBackend; b != "" && b != "auto" && b != backend {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3's experts are lowered on %s for %s; moe_backend %q is not", backend, f.arch, b)
	}
	n, heads, across := ex.N/f.tp, shapeflag.OwnTokens, f.ep > 1 && f.tp == 1
	if f.ep > 1 {
		n = ex.N
	}
	if across {
		heads = 0 // the group's tokens, not this rank's own
	}
	if f.eng.VLLMBuild == "" {
		// InferenceX's servers name the monolithic class at 93d8f834 and the modular one at 4080263b and 5e35a6fe.
		heads |= shapeflag.SeparateSelection
	}
	if across {
		// Across ranks the FP8 experts keep the monolithic class, whose call routes by the gathered scores; the NVFP4 class refuses
		// them there (trtllm_nvfp4_moe.py _supports_parallel_config), so vLLM's own top-k picks.
		heads |= f.paddingPicks(false)
		if ex.WeightDType == model.DTypeNVFP4 {
			heads = shapeflag.SeparateSelection | f.paddingPicks(true)
		}
	}
	if marlin {
		if heads = shapeflag.MarlinSigmoid; f.ep > 1 && !across {
			heads |= shapeflag.MarlinOwnTokens
		}
		if across {
			heads |= f.paddingPicks(true)
		}
		if ex.WeightDType == model.DTypeNVFP4 {
			return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3's NVFP4 experts are lowered on the TRT-LLM kernels, not Marlin's (%s, build %q)", f.arch, f.eng.VLLMBuild)
		}
	}
	if row == rowDeepGEMMMoE {
		if heads = shapeflag.MarlinSigmoid; f.ep > 1 && !across {
			heads |= shapeflag.MarlinOwnTokens
		}
		if ex.WeightDType == model.DTypeNVFP4 {
			return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3's NVFP4 experts are lowered on the TRT-LLM kernels, not DeepGEMM's (%s, build %q)", f.arch, f.eng.VLLMBuild)
		}
	}
	format := mxfp8Format // the TRT-LLM kernels tell it from fp32 block scales (Fp8QuantizationType.MxFp8)
	if ex.WeightDType == model.DTypeNVFP4 {
		format = nvfp4Format
	}
	linearGate, err := f.fp32LinearGate()
	if err != nil {
		return err
	}
	f.entry(i, plan.RoleGateFP32, rowFP32Router, plan.PrimitiveShape{M: 32, N: router.N, K: f.H, Heads: linearGate, Format: fp32Format}, false, false)
	if across {
		f.addBase(rowGather)
		f.addBase(rowReduceScatter)
		f.entry(i, plan.RoleMoEDispatch, rowGather, plan.PrimitiveShape{N: f.H, M: ex.TopK}, false, false)
		f.last().Collective = &plan.Collective{Group: f.ep}
	}
	f.entry(i, plan.RoleExperts, row, plan.PrimitiveShape{M: ex.TopK, N: n, K: f.H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(),
		Format: format, Heads: heads, KVHeads: f.ep}, false, false)
	if across {
		f.entry(i, plan.RoleMoECombine, rowReduceScatter, plan.PrimitiveShape{N: f.H}, false, false)
		f.last().Collective = &plan.Collective{Group: f.ep}
	}
	f.entry(i, plan.RoleGatedMLP, dense, plan.PrimitiveShape{N: sg.N / 2 / f.tp, K: f.H, M: sharedExpertSideStreamTokens, Format: mxfp8Format}, false, false)
	steps := 1
	if f.build.ScalesExperts {
		steps = 2
	}
	f.addShared(i, f.H, rowAten, steps) // moe_runner.py forward: no pass compiles the model
	return nil
}
