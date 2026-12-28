// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). DeepSeek-V4's decoder layers on the layered forward (forward.go), lowered as round 3's
// layer builder states them (step/recipes/_arch_deepseek_v4.py layers_deepseek_v4, its v0.25.1 branch,
// 88021c79a; code analysis of vllm@v0.25.1). Cites are vllm@v0.25.1 unless marked @3b3ffc97.
//
// Where the pin differs from v0.25.1 (read at 3b3ffc97, not lowered; engines/vllm/kernels/BASIS.md):
// the mHC kernels gained a delayed and a residual-reusing post+pre (model_executor/kernels/mhc/
// tilelang.py:251,1012@3b3ffc97, split selection internal :696); the MLA compressor (head 512), the
// indexer query quantization and the prefill KV gather run CuTe DSL kernels where CuTe DSL is present
// (models/deepseek_v4/compressor.py:390,541-545, attention.py:458-459,940-941@3b3ffc97), priced here on
// the Triton row as v0.25.1's. The attention class is FlashMLA's on sm90
// (models/deepseek_v4/nvidia/model.py:545-576@3b3ffc97).

package lowering

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// The rows DeepSeek-V4's forward adds (kernel_impls_layered.json; their kernel regexes cover the
// launches below, kernels/coverage.json).
var (
	rowTileLang = forwardRow{plan.PrimElementwise, "vllm-csrc", "mhc.tilelang[jit]"}
	rowDeepGEMM = forwardRow{plan.PrimGEMM, "deep_gemm", "fp8_gemm_nt[jit]"}
	rowFlashMLA = forwardRow{plan.PrimAttentionDecode, "flashmla", "flash_mla_with_kvcache"}
	// rowReduceScatter is NCCL's reduce-scatter (the naive expert dispatch's combine, all2all.py:125-137).
	rowReduceScatter = forwardRow{plan.PrimReduceScatter, "nccl", "ncclDevKernel"}
	dsv4Rows         = []forwardRow{rowCustomAR, rowTritonEW, rowAten, rowLamportQK, rowDeepGEMM, rowFlashMLA, rowTileLang,
		rowMoERouting, rowActAndMul, fp8LinearRows[1]}
)

const (
	// dsv4SinkhornIters is hc_sinkhorn_iters (20) of the checkpoint's config.json (the catalog graph's
	// derived_from sha256 5fe4568d): a count the graph does not carry (a graph gap, like MiniMax's
	// rotary_dim).
	dsv4SinkhornIters = 20
	// dsv4GemmStreamMax is VLLM_MULTI_STREAM_GEMM_TOKEN_THRESHOLD (envs.py:1854-1856; 1024 at
	// envs.py:339,2337-2338@3b3ffc97): at most this many tokens, the attention input GEMMs run on aux streams.
	dsv4GemmStreamMax = 1024
	// dsv4SharedStreamMax is VLLM_SHARED_EXPERTS_STREAM_TOKEN_THRESHOLD (envs.py:1843-1845; 256 at
	// envs.py:338@3b3ffc97): the shared expert's aux-stream ceiling (runner/shared_experts.py:89-109).
	dsv4SharedStreamMax = 256
	// dsv4CacheBytes is the fp8_ds_mla token record: 448 fp8 nope + 64 bf16 rope + 7 scale + 1 pad
	// (the graph's caches bytes_per_entry).
	dsv4CacheBytes = 584
)

// dsv4Layer: one DeepSeek-V4 decoder layer (nvidia/model.py:866-938): mHC before attention (the
// attention RMSNorm fused into the big fuse, kernels/mhc/tilelang.py:90-257,326-554); the input GEMMs
// (attention.py:372-430: fused_wqa_wkv on the default stream, the compressor's and the indexer's
// bf16 GEMMs on aux streams 1-3 at <= 1024 tokens); the fused q/kv RMSNorm (:345-352); attention_impl
// (:432-511: wq_b and the fused q-norm/RoPE/kv-quant/insert on the default stream; with an indexer the
// indexer on aux 1, the MLA compressor on aux 2, the indexer's compressor on aux 3, else the MLA
// compressor on aux 1); FlashMLA sparse attention (nvidia/flashmla.py:145-347); the grouped o_proj
// (nvidia/ops/o_proj.py:13-70) and wo_b; the attention all-reduce; mHC before the FFN; the MoE
// (nvidia/model.py:511-752: the bf16 router GEMM, the MXFP4 experts on sm90 on Humming at auto or on
// Marlin by select_deepseek_v4_mxfp4_moe_backend, the fp8 shared expert on aux 1 at <= 256 tokens) and its all-reduce.
func dsv4Layer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	return dsv4Block(f, i, kind, nil)
}

// dsv4Block is a decoder layer of the target (draft nil) or the one inside the draft layer (forward_dsv4_mtp.go). The draft
// layer's attends its sliding window alone: it has no compressor and no indexer, so its input GEMM, its cache write
// and its attention stay on the default stream (SWA-only branch, attention.py attention_impl).
func dsv4Block(f *forwardBuilder, i int, kind *model.LayerKind, draft *dsv4Draft) error {
	f.base = dsv4Rows
	f.base = append(f.base, fp8LinearRows[0])
	n := func(role string) *model.Node { return roleNode(kind, role) }
	att := attentionNode(kind)
	wqa, wqb, cmp, woa, wob := n("fused_wqa_wkv"), n("wq_b"), n("compressor_fused_wkv_wgate"), n("wo_a"), n("wo_b")
	hcAttn := n("hc_attn_fn")
	if hcAttn == nil {
		hcAttn = n("hc_attn_fn_broadcast")
	}
	ex, router, sgu, sdn := n("experts"), n("router"), n("shared_gate_up"), n("shared_down")
	save := n("compressor_save_state")
	if att == nil || wqa == nil || wqb == nil || woa == nil || wob == nil || hcAttn == nil || ex == nil ||
		router == nil || sgu == nil || sdn == nil || (cmp == nil || save == nil) != (draft != nil) {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4 layer kind %q lacks a node the layered forward reads", kind.ID)
	}
	// The layer by release: up to v0.21 the attention and FFN RMSNorms are launches of their own (from v0.22 the mHC kernels
	// take norm_weight), and v0.20 has neither mhc_fused_post_pre nor the parallel input GEMMs (layers/mhc.py,
	// models/deepseek_v4.py, layers/deepseek_v4_attention.py at v0.20.0 and v0.21.0).
	v20, v21 := f.eng.VLLMBuild == engineconfig.BuildDeepSeekV4v020, f.eng.VLLMBuild == engineconfig.BuildDeepSeekV4v021
	normFused, mix := shapeflag.NormFused, 0
	if v20 || v21 {
		normFused = 0
	}
	if v20 {
		mix = shapeflag.SeparateMix
	}
	jitCache := 0
	if v20 || v21 {
		jitCache = shapeflag.TritonCache
	}
	experts, err := f.dsv4Experts(v20, v21)
	if err != nil {
		return err
	}
	tp, H, entry := f.tp, f.H, f.entry
	if draft != nil {
		entry = draft.entry
	}
	r := att.CompressRatio
	hq, d := att.NumQHeads, att.HeadDim
	hl := hq / tp
	hp := 64
	if hl > 64 {
		hp = 128 // FlashMLA's h_q pad (nvidia/flashmla.py:58-66)
	}
	ql := wqb.K
	groups := hq * d / woa.K // wo_a: [groups x o_lora] x [heads per group x head dim]
	if r <= 0 != (draft != nil) || hl <= 0 || groups <= 0 || groups%tp != 0 || woa.N%groups != 0 || hcAttn.K%H != 0 {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4 layer kind %q: ratio %d, heads %d/%d, o groups %d", kind.ID, r, hl, tp, groups)
	}
	ol, gl, hc := woa.N/groups, groups/tp, hcAttn.K/H
	idx, iwq, iwp, icmp := n("block_index_scores"), n("index_wq_b"), n("index_weights_proj"), n("index_compressor_fused_wkv_wgate")
	c4 := idx != nil
	if c4 && (draft != nil || iwq == nil || iwp == nil || icmp == nil || att.IndexTopK <= 0) {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4 layer kind %q has an indexer without its projections or top-k", kind.ID)
	}
	recBytes := 0
	if x := n("compressor_compress_store"); x != nil {
		recBytes = x.BytesPerToken
	} else if a, b := n("compressor_compress"), n("compressor_store"); a != nil && b != nil {
		recBytes = a.BytesPerToken + b.BytesPerToken
	}
	if recBytes <= 0 && draft == nil {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4 layer kind %q states no compressor record bytes", kind.ID)
	}
	fp8 := fp8BlockFormat
	// mHC before attention; the first layer runs mhc_pre (no post-mapping).
	first := mix
	if i == 0 { // the draft layer's block too: its pre-mix has nothing to fuse with
		first = shapeflag.FirstBlock
	}
	entry(i, plan.RoleHyperConn, rowTileLang, plan.PrimitiveShape{N: H, K: hc, M: dsv4SinkhornIters, Heads: first, Window: normFused}, false, false)
	f.join()
	// The input GEMMs. The attention op holds them at v0.21, starts at the q/kv RMSNorm at v0.20 and at wq_b from v0.22.
	if v21 {
		draft.attention(true)
	}
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: wqa.N, K: H, Format: fp8}, false, false)
	f.join()
	// linear puts one bf16 projection of the hidden states on stream lane at most max tokens (0: always).
	linear := func(w, lane, max int) {
		entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: w, K: H, Format: bf16Format}, false, false)
		f.lane(lane, max)
	}
	if !v20 && draft == nil {
		linear(cmp.N, 1, dsv4GemmStreamMax)
		if c4 {
			linear(iwp.N, 2, dsv4GemmStreamMax)
			linear(icmp.N, 3, dsv4GemmStreamMax)
		}
	}
	// The fused q/kv RMSNorm (Triton).
	if v20 {
		draft.attention(true)
	}
	qkv := wqa.N
	entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: qkv, K: qkv * 2, M: qkv * 2, Heads: 5}, false, false)
	f.join()
	// attention_impl: wq_b and the fused insert on the default stream, the compressors and the indexer beside them. At v0.20
	// wq_b runs first; then the indexer, its own GEMMs and scoring included, holds the default stream and the insert and the MLA
	// compressor the auxiliary one (without an indexer, the compressor and the insert).
	insertLane, cmpLane, idxLane, idxCmpLane := 0, 1, 1, 3
	if c4 {
		cmpLane = 2
	}
	if v20 && draft == nil {
		insertLane, cmpLane, idxLane, idxCmpLane = 1, 0, 0, 0
		if c4 {
			cmpLane = 1
		}
	}
	// At v0.21 an indexer layer has two streams (layers/deepseek_v4_attention.py wq_b_kv_insert_and_compress): the default
	// one runs wq_b, the insert and the MLA compressor, the auxiliary one the whole indexer, its scoring included.
	if v21 && c4 {
		cmpLane, idxLane, idxCmpLane = 0, 1, 1
	}
	draft.attention(true)
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: hl * d, K: ql, Format: fp8}, false, false)
	f.join()
	// From v0.22 the insert writes the query padded to FlashMLA's heads; before, in place, and F.pad follows it.
	insertHeads, padAfter := hp, (v20 || v21) && hl < hp
	if v20 || v21 {
		insertHeads = hl
	}
	entry(i, plan.RoleTokenStream, rowLamportQK, plan.PrimitiveShape{N: hl*d + d, K: hl*d*2 + d*2, M: insertHeads*d*2 + dsv4CacheBytes, Heads: 8}, false, false)
	f.lane(insertLane, 0)
	if v20 && draft == nil {
		f.join() // the region starts after wq_b
		linear(cmp.N, cmpLane, 0)
	}
	if c4 {
		ih, idd := idx.NumQHeads, idx.HeadDim
		entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: iwq.N, K: ql, Format: fp8}, false, false)
		f.lane(idxLane, 0)
		if v20 {
			linear(icmp.N, idxCmpLane, 0)
			linear(iwp.N, idxLane, 0)
		}
		entry(i, plan.RoleIndexerQuery, rowTritonEW, plan.PrimitiveShape{Heads: ih, HeadDim: idd}, false, false)
		f.lane(idxLane, 0)
		isave, istore := n("index_compressor_save_state"), n("index_compressor_compress_store")
		if isave == nil || istore == nil {
			return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4 layer kind %q lacks the indexer compressor's state or store", kind.ID)
		}
		entry(i, plan.RoleCompressor, rowTritonEW, plan.PrimitiveShape{HeadDim: idd, N: isave.BytesPerToken, K: istore.BytesPerToken, Window: idx.CompressRatio}, false, false)
		f.lane(idxCmpLane, 0)
	}
	if draft == nil {
		entry(i, plan.RoleCompressor, rowTritonEW, plan.PrimitiveShape{HeadDim: d, N: save.BytesPerToken, K: recBytes, Window: r, M: jitCache}, false, false)
		f.lane(cmpLane, 0)
	}
	// The indexer's scoring and top-k (indexer_op) run after the join, on the default stream, ahead of
	// FlashMLA: _sparse_indexer_and_attn (attention.py:699-723@3b3ffc97) calls indexer.indexer_op then
	// forward_mqa once execute_in_parallel has waited on every aux done event (multi_stream_utils.py:
	// 138-139); the indexer's aux-stream forward returns only q, its scale and weights (:1069-1130).
	topk := 0
	if c4 {
		topk = att.IndexTopK
		entry(i, plan.RoleSparseIndexer, rowDeepGEMM, plan.PrimitiveShape{Heads: idx.NumQHeads, HeadDim: idx.HeadDim, M: att.IndexTopK, Window: f.pairedRows()}, false, false)
		switch { // up to v0.21 the indexer scores inside its own call, beside the other stream
		case v21:
			f.lane(idxLane, 0)
		case !v20:
			f.join()
		}
	}
	if padAfter { // F.pad(q, value=0.0): a fill of the padded query, then a copy of the ranks' heads into it
		entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: hp * d, M: hp * d * 2}, false, false)
		f.join()
		entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: hl * d, K: hl * d * 2, M: hl * d * 2}, false, false)
	}
	// FlashMLA sparse attention.
	entry(i, plan.RoleSparseMLA, rowFlashMLA, plan.PrimitiveShape{Heads: hp, HeadDim: d, Window: att.Window, K: r, M: topk, N: dsv4CacheBytes, KVHeads: jitCache}, false, false)
	f.join()
	draft.attention(false)
	// The grouped o_proj and wo_b (RowParallel), then the all-reduce.
	entry(i, plan.RoleGroupedOProj, rowDeepGEMM, plan.PrimitiveShape{Heads: hl, HeadDim: d, Experts: gl, N: ol}, false, false)
	f.join()
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: wob.N, K: gl * ol, Format: fp8}, false, false)
	entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: H}, true, false)
	f.join()
	across := f.ep > 1 && tp == 1
	if across && draft != nil {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4's draft layer is lowered inside one tensor-parallel group; its experts across data-parallel ranks are not")
	}
	if err := f.dsv4FFN(entry, i, kind, experts, dsv4Mix{hc: hc, heads: mix, norm: normFused}, nil); err != nil {
		return err
	}
	if draft != nil {
		return nil // the drafter states its own mixes, head and host work
	}
	// The layer's Python host work in a step outside the decode graph: the eager_host entry carries
	// it (dsv4EagerHost); it has no launch, so it joins no region's device time.
	entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if l := f.last(); l != nil {
		l.EagerHost = new(dsv4EagerHost(c4, i == 0, across, v20, v21, padAfter, f.eagerMin))
	}
	if i == 0 {
		// Once a step (nvidia/model.py:1061-1130): the hc stream's expansion and head; the attention
		// metadata built before the forward (sparse_swa.py:391-631, sparse_mla.py:197-300,
		// nvidia/flashmla.py:195-217), its tile planner once per compressed layer type.
		entry(i, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: H, K: hc}, false, false)
		f.join()
		entry(i, plan.RoleSparseMetadata, rowTritonEW, plan.PrimitiveShape{Window: att.Window, M: 2}, false, true)
		f.join()
	}
	return nil
}

// dsv4ExpertsKernel is the kernel a DeepSeek-V4 family layer's routed experts run: its row and what its entry states of it.
type dsv4ExpertsKernel struct {
	row   forwardRow
	shape plan.PrimitiveShape
	mega  bool // MegaMoE
}

// dsv4Experts is the experts' kernel of the DeepSeek-V4 family at a release.
func (f *forwardBuilder) dsv4Experts(v20, v21 bool) (dsv4ExpertsKernel, error) {
	// MegaMoE is one DeepGEMM launch of the group's dispatch, both GEMMs and the combine, on MXFP4 weights and block-FP8
	// activations as FlashInfer's are (deep_gemm csrc/jit_kernels/heuristics/mega_moe.hpp). The launch exchanges the group's
	// tokens itself (shapeflag.MegaMoE).
	mega := runsMegaMoEBackend(f.eng)
	if mega && (!computeCapability10(f.arch) || f.ep < 2 || f.tp != 1) {
		return dsv4ExpertsKernel{}, fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4's MegaMoE experts are lowered for expert parallelism across " +
			"data-parallel ranks on compute capability 10")
	}
	if !mega && f.eng.MoEBackend != "" && f.eng.MoEBackend != "marlin" && f.eng.MoEBackend != "humming" && f.eng.MoEBackend != "auto" {
		return dsv4ExpertsKernel{}, fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4's experts are lowered on Humming or Marlin (sm90); moe_backend %q is not", f.eng.MoEBackend)
	}
	// The experts' kernel: the plan's MXFP4 selection (Humming at auto on sm90, oracle/mxfp4.py:501-526,
	// humming/priority.py:9,23@3b3ffc97), else Marlin. Humming runs the checkpoint's default MXFP8 MoE
	// activations as block FP8 in groups of 128 on Hopper (_humming_input_schema, oracle/mxfp4.py:644-667;
	// quant_config.py:230-235), an indexed GEMM without expert parallelism and a grouped one with it, whose activations are
	// quantized ahead of the dispatch (get_humming_moe_gemm_type, fused_humming_moe.py:123-137, 524-541).
	moe, moeShape := rowMarlinMoE, plan.PrimitiveShape{}
	switch f.mxfp4 {
	case "", mxfp4Marlin, megaMoEBackend:
		if computeCapability10(f.arch) && (mega || f.eng.MoEBackend == "" || f.eng.MoEBackend == "auto") {
			// FLASHINFER_TRTLLM_MXFP4_MXFP8 leads the list on compute capability 10 (oracle/mxfp4.py:292-303,587-655 at
			// v0.22.0; trtllm_mxfp4_moe.py _supports_current_device), with block-FP8 activations.
			moe, moeShape.HeadDim = rowTRTLLMMoE, shapeflag.ActFP8Group
			// No monolithic class takes the checkpoint's sqrtsoftplus scoring (config.json scoring_func).
			moeShape.Heads = shapeflag.SeparateSelection
			if mega {
				moeShape.Heads |= shapeflag.MegaMoE
			}
			if (v21 || v20) && !mega {
				moeShape.Heads |= shapeflag.PackInTorch
			}
			// v0.21.0 leaves FlashInfer's start-up tuning off (config/vllm.py enable_flashinfer_autotune False at levels 0
			// to 2, kernel_warmup.py); v0.20's FlashInfer 0.6.8 times the powers of two up to the capture ceiling
			// (tune_max_num_tokens, trtllm_mxfp4_moe.py) and serves a step at the one below its tokens.
			if v21 && !mega {
				moeShape.Heads |= shapeflag.Untuned
			}
			if v20 && !mega {
				moeShape.Heads |= shapeflag.TunedBelow
				moeShape.Window = max(f.eagerMin-1, 0)
			}
		}
	case mxfp4Humming:
		if f.ep > 1 && (v20 || v21) {
			return dsv4ExpertsKernel{}, fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4's experts on Humming's grouped GEMM under expert parallelism are lowered at the pin only")
		}
		moe, moeShape.HeadDim = rowHumming, shapeflag.ActFP8Group
		f.base = append(f.base, rowHumming)
	default:
		return dsv4ExpertsKernel{}, fmt.Errorf("layer 6 (engine lowering): at the pin DeepSeek-V4's MXFP4 experts on this part run the %s backend, which the "+
			"layered forward does not price; it lowers Humming and Marlin", f.mxfp4)
	}
	return dsv4ExpertsKernel{row: moe, shape: moeShape, mega: mega}, nil
}

// dsv4Mix is a layer's hyper-connection mix: the streams, and an entry's Shape.Heads and Shape.Window (op/forward/csa hyperConn).
type dsv4Mix struct{ hc, heads, norm int }

// entryFunc appends one launch (lowerForward).
type entryFunc func(layer int, role string, r forwardRow, s plan.PrimitiveShape, coll, eager bool)

// dsv4FFN is the mixture-of-experts half of a DeepSeek-V4 family layer: the mHC before it, the MoE and its all-reduce. The
// entries beside states overlap the experts.
func (f *forwardBuilder) dsv4FFN(entry entryFunc, i int, kind *model.LayerKind, x dsv4ExpertsKernel, mix dsv4Mix, beside func()) error {
	H, tp := f.H, f.tp
	ex, router, sgu, sdn := roleNode(kind, "experts"), roleNode(kind, "router"), roleNode(kind, "shared_gate_up"), roleNode(kind, "shared_down")
	if ex == nil || router == nil || sgu == nil || sdn == nil {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4 layer kind %q lacks a node of its experts", kind.ID)
	}
	fp8 := fp8BlockFormat
	// mHC before the FFN, the MoE and its all-reduce.
	entry(i, plan.RoleHyperConn, rowTileLang, plan.PrimitiveShape{N: H, K: mix.hc, M: dsv4SinkhornIters, Heads: mix.heads, Window: mix.norm}, false, false)
	f.join()
	f.router(i, router.N, H, true, false)
	across := f.ep > 1 && tp == 1 && !x.mega // MegaMoE's launch exchanges the tokens itself
	if across {
		dispatched := units.QuantFormat{}
		if x.row == rowHumming {
			dispatched = units.QuantFormat{PayloadBits: 8, ScaleBits: 32, BlockElements: shapeflag.ActFP8Group}
		}
		// Expert parallelism across data-parallel ranks: prepare's dispatch gathers
		// the group's tokens, the experts hold e/ep each unsharded, finalize's combine reduce-scatters
		// (coll RoleMoEDispatch, RoleMoECombine; fused_moe/prepare_finalize/naive_dp_ep.py:112-208).
		entry(i, plan.RoleMoEDispatch, rowGather, plan.PrimitiveShape{N: H, M: ex.TopK, Format: dispatched}, false, false)
		f.last().Collective = &plan.Collective{Group: f.ep}
	}
	// The shared expert, enqueued on the aux stream before the gate GEMM (moe_runner.py:984-1003,
	// shared_experts.py:142-161@3b3ffc97), overlaps the router and the dispatch only: the Marlin MoE
	// launch that follows holds every SM's shared memory for its whole run (grid = sms x blocks_per_sm,
	// each CTA max_shared_mem / blocks_per_sm - 1024 bytes of the opt-in maximum, or all of it at one
	// block per SM: csrc/moe/marlin_moe_wna16/ops.cu:286-288,328-330,365-369; every CTA gets k-tile
	// stripes, marlin_template.h:344-365), so no shared-memory kernel of another stream is resident
	// beside it: its CTAs start once the SMs are free, and the experts open their own region (a join).
	// Under MegaMoE it runs after the launch, on the default stream (nvidia/model.py DeepseekV4MoE.forward).
	aux := 1
	if x.mega {
		aux = 0
	}
	is := sgu.N / 2
	isr := (is + 128*tp - 1) / (128 * tp) * 128 // block-fp8 TP pad (nvidia/model.py:100-107)
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: 2 * isr, K: H, Format: fp8}, false, false)
	f.lane(aux, dsv4SharedStreamMax)
	entry(i, plan.RoleTokenStream, rowActAndMul, plan.PrimitiveShape{N: isr, K: 2 * isr * 2, M: isr * 2, Heads: 6, KVHeads: 1}, false, false)
	f.lane(aux, dsv4SharedStreamMax)
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: H, K: isr, Format: fp8}, false, false)
	f.lane(aux, dsv4SharedStreamMax)
	if f.ep > 1 {
		if !across && !x.mega {
			// Inside one tensor-parallel group every rank holds every token: no dispatch runs
			// (fused_moe/config.py:1093-1096 use_all2all_kernels) and the layer's all-reduce adds the ranks' shares.
			if x.row != rowTRTLLMMoE {
				return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4's experts under expert parallelism inside one tensor-parallel " +
					"group are lowered on FlashInfer's TRT-LLM kernels only")
			}
			x.shape.Heads |= shapeflag.OwnTokens
		}
		entry(i, plan.RoleExperts, x.row, plan.PrimitiveShape{M: ex.TopK, N: ex.N, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: mxfp4Format,
			Heads: x.shape.Heads, HeadDim: x.shape.HeadDim, KVHeads: f.ep}, false, false)
		f.join()
		if across {
			entry(i, plan.RoleMoECombine, rowReduceScatter, plan.PrimitiveShape{N: H}, false, false)
			f.last().Collective = &plan.Collective{Group: f.ep}
		}
	} else {
		entry(i, plan.RoleExperts, x.row, plan.PrimitiveShape{M: ex.TopK, N: ex.N / tp, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: mxfp4Format,
			Heads: x.shape.Heads, HeadDim: x.shape.HeadDim}, false, false)
		f.join()
	}
	if beside != nil {
		beside()
	}
	steps := 2 // the scale and the sum; MegaMoE's router applies the scale
	if x.mega {
		steps = 1
	}
	f.addShared(i, H, rowAten, steps)
	entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: H}, true, false)
	f.join()
	return nil
}

// pairedRows is the indexer entry's Shape.Window: how DeepGEMM's paged logits score a verify's rows. vLLM hands Hopper one
// row at a time (v1/attention/backends/mla/indexer.py use_flattening) except for a verify of two; Blackwell's kernel takes them in pairs.
func (f *forwardBuilder) pairedRows() int {
	s := f.eng.Speculative
	if s == nil || s.NumSpecTokens <= 0 || !computeCapability10(f.arch) && s.NumSpecTokens != 1 {
		return 0
	}
	return shapeflag.PairedRows
}

// roleNode is the layer's node of role.
func roleNode(k *model.LayerKind, role string) *model.Node {
	for j := range k.Nodes {
		if k.Nodes[j].Role == role {
			return &k.Nodes[j]
		}
	}
	return nil
}

// attentionNode is the layer's primary attention node (the one that holds the engine's KV).
func attentionNode(k *model.LayerKind) *model.Node {
	for j := range k.Nodes {
		nd := &k.Nodes[j]
		if nd.Op == model.Op("Attention") && nd.HoldsEngineKV != nil && *nd.HoldsEngineKV {
			return nd
		}
	}
	return nil
}

// DeepSeek-V4's eager host work. Compilation mode is NONE for this architecture at the pin
// (vllm/config/vllm.py:99-113 lists DeepseekV4ForCausalLM among the breakable-cudagraph
// architectures; :936-959 then sets compilation_config.mode NONE) and, under FULL_DECODE_ONLY, a
// batch that is not a uniform decode replays no graph (config/compilation.py:172 (FULL, NONE);
// v1/worker/gpu/cudagraph_utils.py:283-370 dispatch): every prefill and mixed step runs the model's
// Python forward eagerly, and each torch/pybind binding call that launches nothing and each Python
// frame of library code is a host action (θ t_pyop, the step/compose.py convention C2). The counts
// per call are round 3's, read from vllm@v0.21.0 (step/recipes/_arch_deepseek_v4.py _U21 and
// layers_deepseek_v4's n_* functions, all guessed=1); the pin's forward makes the same calls
// (models/deepseek_v4/attention.py:475-700 execute_in_parallel / maybe_execute_in_parallel streams,
// the compressor, indexer and FlashMLA wrappers; nvidia/model.py:742-841) except that it fuses the
// attention and ffn RMSNorm into the mHC kernels (norm_weight, nvidia/model.py:761-841), so the
// two per-layer RMSNorm calls are counted for the builds up to v0.21.0 only.
//
// The counts are split into θ's three host classes (motif.Work HostOps, HostViews, HostFrames), as MiniMax-M2's are: an
// operation allocates or dispatches (one per launch), a view reads or rebinds tensor metadata, a frame is a Python call.
// Bind and frame counts are as stated at each call; a bare number in a sum below is metadata reads.
var (
	ehLin  = plan.HostCount{Ops: 1, Views: 22, Frames: 11}   // fp8 block linear: 23 binds + 11 frames (compose.py _EB lin)
	ehTri  = plan.HostCount{Ops: 1, Views: 22, Frames: 13}   // a Python-launched Triton kernel: 23 binds + 13 frames
	ehTL   = plan.HostCount{Ops: 1, Views: 1, Frames: 3}     // a tilelang JITKernel call: 2 binds + 3 frames
	ehDG   = plan.HostCount{Ops: 1, Views: 3, Frames: 3}     // a DeepGEMM call through vllm/utils/deep_gemm.py
	ehCop  = plan.HostCount{Ops: 1, Frames: 2}               // a torch.ops.vllm custom-op dispatch entry and its frame
	ehMod  = plan.HostCount{Frames: 3}                       // nn.Module __call__ and the forward frame
	ehDP   = plan.HostCount{Ops: 4, Views: 40, Frames: 72}   // naive DP-EP dispatch + combine: 4 pynccl collectives (step/shared.py EAGER_COUNTS dp)
	ehAR   = plan.HostCount{Ops: 1, Views: 14, Frames: 13}   // the TP8 symm-mem all-reduce: 15 binds + 13 frames (compose.py _EB ar_symm)
	ehPad  = plan.HostCount{Ops: 3, Views: 3, Frames: 2}     // F.pad: its frame and handler; the output's allocation, the fill, a view of it and the copy
	ehNorm = plan.HostCount{Ops: 1, Views: 1, Frames: 5}     // vLLM RMSNorm: module, CustomOp dispatch, wrapper, 2 binds
	ehMoE  = plan.HostCount{Ops: 10, Views: 87, Frames: 157} // FusedMoE runner, routing and modular kernel (219) + the experts body (35), split as MiniMax-M2's counted layer is (forward_arch.go minimaxEagerTriton)
)

// ehV is n tensor-metadata reads; ehSum adds counts.
func ehV(n int) plan.HostCount { return plan.HostCount{Views: float64(n)} }

func ehSum(cs ...plan.HostCount) plan.HostCount {
	var t plan.HostCount
	for _, c := range cs {
		t = t.Add(c)
	}
	return t
}

const (
	// dsv4MHCMaxFused is the token count up to which mHC runs the one fused tilelang kernel
	// (mhc_fused_tilelang) instead of the post kernel, the prenorm GEMM and the big fuse.
	dsv4MHCMaxFused = 16
	// dsv4ChunkReqs is the sparse-MLA prefill chunk (PREFILL_CHUNK_SIZE 4 requests).
	dsv4ChunkReqs = 4
)

// dsv4EagerHost is one DeepSeek-V4 layer's eager host terms (round 3's n_mhc, n_in_gemms, N_QKV,
// n_attn_impl, n_mla, N_OPROJ, the two all-reduces and n_moe; with first the step's model-level
// work around the layers). Where non-uniform steps have piecewise graphs, a step below eagerMin padded tokens (the capture
// ceiling + 1; 0 without such graphs) runs in Python only what the attention op holds and replays the rest: attention_impl
// (attention.py@v0.25.0, @eager_break_during_capture; layers/deepseek_v4_attention.py@v0.20.0 and @v0.21.0, the
// deepseek_v4_attention op the graph is split at), with the q/kv RMSNorm up to v0.21 and the input GEMMs at v0.21 alone.
func dsv4EagerHost(c4, first, dpEP, v20, v21, pad bool, eagerMin int) []plan.HostTerm {
	b := func(c plan.HostCount) plan.HostCount {
		if c4 {
			return c
		}
		return plan.HostCount{}
	}
	nAux := 1
	if c4 {
		nAux = 3
	}
	mhc := ehSum(ehCop, ehV(19), plan.HostCount{Frames: 3}, ehTL)  // custom op, 19 views/shape reads/allocs, 3 frames, big fuse
	cmp := ehSum(ehMod, ehV(5), ehTri, ehV(6), ehTri, ehV(5))      // one compressor call
	gemms := ehSum(ehV(8), ehLin, ehV(2), b(ehSum(ehMod, ehV(5)))) // attention input GEMMs
	norm := ehSum(ehV(9), ehTri)                                   // fused q/kv RMSNorm
	attention := ehSum(
		ehV(3), ehLin, ehV(14), cmp, ehV(1), b(ehSum(ehMod, ehLin, ehV(1), cmp, ehV(4), ehTri, ehMod, ehV(1), ehCop, ehV(13))), // attention_impl
		ehMod, ehV(2)) // sparse MLA module
	rest := ehSum(mhc, mhc, ehMod, // mhc_attn (with the decoder-layer module call) and mhc_ffn
		ehMod, ehV(2), ehCop,
		ehV(6), ehTri, ehV(1), ehCop, ehDG, ehV(1), ehLin, // o_proj
		ehMod, ehV(1), ehMod, ehV(2), ehMoE, ehMod, ehLin, ehLin, ehMod, ehV(7)) // MoE
	if pad {
		attention = attention.Add(ehPad)
	}
	gemmStreams := eagerMin // the fewest tokens at which the input GEMMs' streams are opened in Python
	switch {
	case v21:
		attention, gemmStreams = ehSum(attention, gemms, norm), 0
	case v20:
		attention, rest = attention.Add(norm), rest.Add(gemms)
	default:
		rest = ehSum(rest, gemms, norm)
	}
	if dpEP {
		// At tensor-parallel size 1 neither all-reduce runs (tensor_model_parallel_all_reduce returns its
		// input for a group of one, distributed/communication_op.py); the naive dispatch and combine are
		// four pynccl collectives, round 3's EAGER_COUNTS dp (step/shared.py: 44 binds + 72 frames,
		// all2all.py:85-137).
		rest = ehSum(rest, ehDP)
	} else {
		rest = ehSum(rest, ehAR, ehAR)
	}
	if v20 || v21 {
		rest = ehSum(rest, ehNorm, ehNorm) // attn_norm and ffn_norm, up to v0.21
	}
	perChunk := ehSum(ehV(5), ehTri, ehV(4), ehV(5), ehTri, ehV(4), ehV(4), ehV(6), ehTri, ehV(8))
	t := []plan.HostTerm{
		{Count: attention},
		{Count: rest, MinTokens: eagerMin},
		{Count: ehSum(ehTL, ehTL), MinTokens: eagerMin, MaxTokens: dsv4MHCMaxFused},                     // mhc_fused_tilelang, twice
		{Count: ehSum(ehTL, ehTL, ehDG, ehTL, ehTL, ehDG), MinTokens: max(eagerMin, dsv4MHCMaxFused+1)}, // post + prenorm GEMM, twice
		{Count: ehV(1 + 8*nAux), MinTokens: gemmStreams, MaxTokens: dsv4GemmStreamMax},                  // the input GEMMs' aux streams
		{Count: ehV(8), MinTokens: eagerMin, MaxTokens: dsv4SharedStreamMax},                            // the shared expert's aux stream
		{Count: b(ehV(27)), Prefill: true},                                                              // the indexer's prefill rows
		{Count: b(ehV(19)), Decode: true},                                                               // the indexer's decode rows
		{Count: ehV(12), Prefill: true},                                                                 // sparse MLA prefill
		{Count: perChunk, Prefill: true, PerChunk: dsv4ChunkReqs},                                       // per prefill chunk
		{Count: ehSum(ehV(4), b(ehSum(ehV(3), ehTri, ehV(3))), ehV(8)), Decode: true},                   // sparse MLA decode
	}
	if first {
		t = append(t, plan.HostTerm{Count: ehSum(ehMod, ehMod, ehV(6), ehAR, ehV(2), ehCop, ehV(5), ehTL, ehV(12), ehNorm), MinTokens: eagerMin})
	}
	return t
}
