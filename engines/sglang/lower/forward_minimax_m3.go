// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6). The forward of
// MiniMax-M3.1-Flash in its NVFP4 form on the layered core, on compute capability 10, by code analysis of SGLang
// v1.0.0+c4af57ff93f3 (python/sglang/srt/models/minimax_m3.py, M3 below; layers/layer_boundary/, LB;
// layers/attention/minimax_sparse_nvfp4_backend.py and minimax_sparse_ops/msa_plan.py, MSA; models/dspark.py and
// dspark_minimax.py, DSP; speculative/dspark_components/, SPK).

package lower

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// mxfp8Format is e4m3 with an e8m0 scale per 32 elements.
var mxfp8Format = units.QuantFormat{PayloadBits: 8, ScaleBits: 8, BlockElements: 32}

const (
	pushPlaneBytes    = 4 << 20 // one slot of the fused all-reduce's workspace (M3 precompile_kernels_after_loading)
	nativeSparseHeads = 16      // query heads per key-value head the kernels that read a packed cache take (MSA qmul4)
	blockTopK         = 16      // the blocks a query reads (MSA _TOPK)
	markovOps         = 8       // the bias, the noise and the comparison of a drafted token's logits, per element
	markovBlock       = 1024    // the vocabulary block each of whose best candidates the ranks exchange (kernels/ops/speculative/dspark/markov_sample.py)
	candidateElements = 4       // a candidate's value and index, in bf16 elements
)

// minimaxM3Forward is what MiniMax-M3's layers and its DSpark drafter's share.
type minimaxM3Forward struct {
	deepseekForward
	mega bool // the routed experts run on DeepGEMM's MegaMoE, over hidden rows split across the ranks
	// handed is what the layer before handed over for the next all-reduce to add (shapeflag.HandsOverRows): M and KVHeads.
	handed plan.PrimitiveShape
}

// lowerMiniMaxM3 states the forward of a tensor-parallel pool of MiniMax-M3 under quantization minimax_m3_nvfp4: MXFP8
// projections, a packed NVFP4 cache, block-sparse attention, and NVFP4 experts on FlashInfer's TRT-LLM kernel behind SGLang's
// own routing, or on MegaMoE; the decode in a full graph, the prefill in pieces or eager, and DSpark's block drafter.
func lowerMiniMaxM3(p *plan.PoolPlan, a *config.ServerArgs, g, draft *model.Graph, chip *hardware.Chip, rel config.Release) error {
	arch, tp, par := g.Global.Architecture, a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + arch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	major, _ := chip.CapabilityMajor()
	mega := a2aBackend(a) == "megamoe"
	runner := a.MoeRunnerBackend
	switch {
	case a.Quantization == nil || *a.Quantization != "minimax_m3_nvfp4" || major != 10:
		return refuse("outside quantization minimax_m3_nvfp4 on compute capability 10 (capability %d)", major)
	case a.PpSize > 1 || a.AttnCpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp || a.MoeDenseTpSize != nil:
		return refuse("beyond tensor parallelism (pp %d, cp %d, attention dp %t)", a.PpSize, a.AttnCpSize, par.AttnDPEnabled)
	case mega && (a.EpSize != tp || runner != "deep_gemm" || tp < 2) || !mega && (a2aBackend(a) != "none" || runner != "flashinfer_trtllm_routed" || a.EpSize != 1 && a.EpSize != tp):
		return refuse("with moe_runner_backend %s, a2a %s, ep %d of %d", runner, a2aBackend(a), a.EpSize, tp)
	case a.SpeculativeAlgorithm != nil && (!draftsBlock(a) || draft == nil || draft.Speculator == nil || len(draft.Speculator.Stack.Expand()) == 0):
		return refuse("under speculative decoding %s", *a.SpeculativeAlgorithm)
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchGraph:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	const sm = "sm_100a"
	f := minimaxM3Forward{mega: mega}
	f.deepseekForward = deepseekForward{into: &p.Forward, p: p, tp: tp, attnTP: tp, ep: a.EpSize, rel: rel, stored: g.Global.WeightDType, H: g.Global.HiddenSize}
	if n := len(p.Graphs.Buckets); n > 0 {
		f.decodeMax = p.Graphs.Buckets[n-1] * (p.Drafts.Chain + 1) // a verify brings a request's drafts and its last token
	}
	f.row = func(r forwardRow) plan.KernelImpl {
		k, err := blissglang.LayeredImplementation(string(r.prim), r.lib, r.variant, sm)
		if err != nil && f.err == nil {
			f.err = err
		}
		return k
	}
	kinds := kindsOf(g)
	stack, V, H := g.Stack.Expand(), g.Global.VocabSize, f.H
	last := len(stack) - 1
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: H}, true)
	split := false // the layer before left its output split over the ranks
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		f.input(i, i == 0, split)
		if err := f.attention(i, kinds[id]); err != nil {
			return err
		}
		var err error
		if split, err = f.mlp(i, kinds[id]); err != nil {
			return err
		}
	}
	f.input(last, false, split) // the final norm is a boundary like the others (LB install_terminal_finalize)
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: H, Format: bf16Format}, false)
	if tp > 1 {
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true)
	}
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: V}, false).Eager = true
	f.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	if p.Drafts.Chain > 0 {
		f.into = &p.DraftLayers
		if err := f.dspark(a, draft, kindsOf(draft)); err != nil {
			return err
		}
	}
	seen := map[plan.KernelImpl]bool{}
	for _, r := range auxRows {
		if k := f.row(r); f.err == nil && !seen[k] {
			seen[k] = true
			p.ForwardRows = append(p.ForwardRows, k)
		}
	}
	if p.Graphs.Other == plan.LaunchPiecewise {
		p.HostActions = hostActions(a, len(stack))
	} else {
		p.HostActions = hostActions(a, 0)
		p.HostActions.Pieces, p.HostActions.PieceGlue = 0, plan.HostCount{}
	}
	p.Launches = nil
	return f.err
}

// kindsOf is a graph's layer kinds by name.
func kindsOf(g *model.Graph) map[string]*model.LayerKind {
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	return kinds
}

// stream is a streaming kernel over n elements a token, rd bytes read and wr written.
func (f *minimaxM3Forward) stream(i int, r forwardRow, n, rd, wr, ops int) *plan.LoweredLayer {
	return f.entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops}, false)
}

// dense is a projection, in MXFP8 where its weight states no other type.
func (f *minimaxM3Forward) dense(i, N, K int, d model.DType) {
	r, format := rowFP4Linear, mxfp8Format
	if d == model.DTypeBF16 {
		r, format = rowCublas, bf16Format
	}
	f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: N, K: K, Format: format}, false)
}

// pushes is whether the ranks sum on the push plane (minimax_m3.py _uses_push_plane_fusion wants no all-to-all backend), and
// mostFused the most tokens a slot of it holds.
func (f *minimaxM3Forward) pushes() bool   { return !f.mega && f.tp > 1 }
func (f *minimaxM3Forward) mostFused() int { return pushPlaneBytes / (f.H * bf16Bytes) }

// boundary is the sum of the ranks' partial outputs, the residual and the next norm (LB fusions/custom_all_reduce_fusion.py):
// one kernel for a decode or a verify whose rows fit its workspace, and an all-reduce and a norm otherwise.
//
// Where the layer before handed its experts' rows over (handOver), that kernel adds them too (moe_finalize_all_reduce_residual_norm).
func (f *minimaxM3Forward) boundary(i int) {
	most := f.mostFused()
	on := func(r forwardRow, w plan.StepWhen) {
		f.entry(i, plan.RoleAllReduceNorm, r, plan.PrimitiveShape{N: f.H}, true).When = w
	}
	if !f.pushes() {
		on(rowJITAR, plan.StepWhen{})
		return
	}
	joins := f.opens
	on(rowARFusion, plan.StepWhen{NoPrompt: true, MaxTokens: most})
	if f.handed.M > 0 {
		l := &(*f.into)[len(*f.into)-1]
		l.Shape.M, l.Shape.KVHeads = f.handed.M, f.handed.KVHeads
		f.handed, f.opens = plan.PrimitiveShape{}, joins
	}
	on(rowJITAR, plan.StepWhen{NoPrompt: true, MinTokens: most + 1})
	on(rowJITAR, plan.StepWhen{Prompt: true})
}

// input is the boundary before layer i's attention, or before the head. Where the layer before left each rank its share of
// the rows, the norm runs on the share and the shares are gathered (LB prepare.py _update_read and attn_tp_gather_input).
func (f *minimaxM3Forward) input(i int, first, split bool) {
	switch {
	case first:
		f.entry(i, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: f.H}, false)
	case split:
		f.entry(i, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: f.H}, false).Ranks = f.tp
		f.entry(i, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: f.H / f.tp}, true) // a rank's rows to every peer
	default:
		f.boundary(i)
	}
}

// attention is MiniMaxM3Attention.forward in its NVFP4 form: one MXFP8 projection to the query, key, value and index heads,
// one kernel for their norms and rotation that leaves the queries in FP8, one that packs the keys, values and index key into
// the cache, the block-sparse attention, and the output projection.
func (f *minimaxM3Forward) attention(i int, kind *model.LayerKind) error {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	att, qkv, index, o := cacheAttention(kind), gemm("qkv_proj"), gemm("index_qk_proj"), gemm("o_proj")
	if att == nil || qkv == nil || index == nil || o == nil || att.HeadDim <= 0 || att.Window <= 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its block-sparse attention or projections", kind.ID)
	}
	d := att.HeadDim
	hq, hk, hi := att.NumQHeads/f.tp, max(att.NumKVHeads/f.tp, 1), max((index.N/d-1)/f.tp, 1)
	if att.NumQHeads%f.tp != 0 || hq != hk*nativeSparseHeads {
		return &NotLowered{Name: fmt.Sprintf("MiniMax-M3's packed cache at %d query and %d key-value heads a rank on the layered core (the kernels that read it take %d to 1)", hq, hk, nativeSparseHeads), Issue: issueLower}
	}
	f.dense(i, (hq+2*hk+hi+1)*d, f.H, qkv.WeightDType)
	normed, stored := (hq+hk+hi+1)*d, (2*hk+1)*d
	f.stream(i, rowJIT, normed, normed*bf16Bytes, (hq+hi)*d+(hk+1)*d*bf16Bytes, normOps+streamOps)
	f.stream(i, rowJIT, stored, stored*bf16Bytes, stored*packedGroupBytes/packedGroup, fp4QuantOps)
	f.entry(i, plan.RoleBlockSparseAttention, rowJIT, plan.PrimitiveShape{M: shapeflag.ScoreBuffer, K: d * packedGroupBytes / packedGroup, Heads: hq, KVHeads: hk,
		HeadDim: d, Window: blockTopK, Dtype: plan.DtypeNVFP4}, false)
	f.dense(i, f.H, hq*d, o.WeightDType)
	return nil
}

// mlp is a layer's boundary after its attention and its dense MLP or MiniMaxM3MoE: the bf16 gate (SGLANG_OPT_USE_BF16_ROUTER_GEMM, on in every release that has the model), SGLang's own top-k and the
// routed experts, and the shared expert, which a captured decode runs beside them on a second stream. It reports whether the
// output stays split over the ranks. Under MegaMoE the attention's output is scattered as it is summed, each rank routes its
// share of the rows and runs the shared expert whole on them, and the launch sends every token to the ranks that hold its
// experts and back; no public timing says how far it overlaps its parts, so they are priced one after another.
func (f *minimaxM3Forward) mlp(i int, kind *model.LayerKind) (split bool, err error) {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	if ex == nil {
		up := gemm("mlp_gate_up")
		if up == nil || up.N%(2*f.tp) != 0 {
			return false, fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its dense MLP, or does not shard over %d ranks", kind.ID, f.tp)
		}
		f.boundary(i)
		f.entry(i, plan.RoleGatedMLP, rowFP4Linear, plan.PrimitiveShape{N: up.N / 2 / f.tp, K: f.H, Format: mxfp8Format}, false)
		return false, nil
	}
	router, shared := gemm("router"), gemm("shared_gate_up")
	if router == nil || shared == nil || ex.TopK <= 0 || ex.WeightDType != model.DTypeNVFP4 || ex.N%f.tp != 0 || shared.N%(2*f.tp) != 0 {
		return false, fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its router, its nvfp4 experts or its shared expert, or does not shard over %d ranks", kind.ID, f.tp)
	}
	own := func(l *plan.LoweredLayer) *plan.LoweredLayer {
		if f.mega {
			l.Ranks = f.tp
		}
		return l
	}
	width, side := shared.N/2/f.tp, f.decodeMax
	n, heads := ex.N/f.tp, shapeflag.SeparateSelection
	if f.ep > 1 { // a rank holds its share of the experts whole
		n, heads = ex.N, heads|shapeflag.OwnTokens
	}
	if f.mega {
		width, side, heads = shared.N/2, (f.decodeMax+f.tp-1)/f.tp, shapeflag.SeparateSelection
		own(f.entry(i, plan.RoleMoECombine, rowReduceScatter, plan.PrimitiveShape{N: f.H}, true))
		own(f.entry(i, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: f.H}, false))
	} else {
		f.boundary(i)
	}
	var above plan.StepWhen
	if tiny := tinyGate(f.rel, router.N, f.H); tiny != 0 && !f.rel.M3WholeGate { // minimax_m3.py _router_logits
		f.opens = true
		own(f.entry(i, plan.RoleGateFP32, rowJIT, plan.PrimitiveShape{M: smallRouterTokens, N: router.N, K: f.H, Heads: tiny, Format: bf16Format}, false)).When.MaxTokens = smallRouterTokens
		above.MinTokens = smallRouterTokens + 1
	}
	f.opens = true
	own(f.entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: f.H, Format: bf16Format}, false)).When = above
	if f.mega {
		own(f.entry(i, plan.RoleMoEDispatch, rowGather, plan.PrimitiveShape{N: f.H, M: ex.TopK, Format: nvfp4Format}, true))
	}
	experts := plan.PrimitiveShape{M: ex.TopK, N: n, K: f.H, Heads: heads, KVHeads: f.ep,
		Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: nvfp4Format}
	fused := plan.StepWhen{NoPrompt: true, MaxTokens: f.mostFused()}
	handsOver := f.pushes() && !f.rel.M3FinalizesApart
	if handsOver {
		last := experts
		last.Heads |= shapeflag.HandsOverRows
		f.entry(i, plan.RoleExperts, rowTRTExperts, last, false).When = fused
		f.entry(i, plan.RoleExperts, rowTRTExperts, experts, false).When = plan.StepWhen{NoPrompt: true, MinTokens: fused.MaxTokens + 1}
		f.entry(i, plan.RoleExperts, rowTRTExperts, experts, false).When.Prompt = true
	} else {
		own(f.entry(i, plan.RoleExperts, rowTRTExperts, experts, false))
	}
	if f.mega {
		own(f.entry(i, plan.RoleMoECombine, rowReduceScatter, plan.PrimitiveShape{N: f.H}, true))
	}
	own(f.entry(i, plan.RoleGatedMLP, rowFP4Linear, plan.PrimitiveShape{N: width, K: f.H, M: side, Format: mxfp8Format}, false))
	sum := func() *plan.LoweredLayer {
		f.opens = true
		return own(f.stream(i, rowAt, f.H, 2*f.H*bf16Bytes, f.H*bf16Bytes, 1))
	}
	if !handsOver {
		sum()
		return f.mega, nil
	}
	sum().When.Prompt = true
	sum().When = plan.StepWhen{NoPrompt: true, MinTokens: fused.MaxTokens + 1}
	f.handed, f.opens = plan.PrimitiveShape{M: ex.TopK, KVHeads: f.ep}, true
	return f.mega, nil
}

// dspark is DSpark's drafter (DSP DSparkMiniMaxDraftModel; SPK dspark_draft_sampler.py), in its three parts. The context: the
// target's hidden states of several layers projected to one width, each rank a share of the columns, gathered and normed; one
// projection to every draft layer's keys and values; and their norm, rotation and cache write, in one kernel for a bf16 cache
// and layer by layer for an FP8 one. The block: the embedding, the layers over a request's query rows, which attend each
// other and a window of the context, and the target's head on the rank's share of the vocabulary. The sequential head: for
// each drafted token the Markov bias of the one before it, the draw on the rank's share, the ranks' candidates, and the
// logits the acceptance reads, gathered whole.
func (f *minimaxM3Forward) dspark(a *config.ServerArgs, g *model.Graph, kinds map[string]*model.LayerKind) error {
	sp := g.Speculator
	stack := sp.Stack.Expand()
	part := func(p plan.DraftPart, emit func() error) error {
		from := len(*f.into)
		err := emit()
		for i := from; i < len(*f.into); i++ {
			(*f.into)[i].DraftPart = p
		}
		return err
	}
	var context *model.LayerKind
	if sp.ContextStack != nil {
		if ids := sp.ContextStack.Expand(); len(ids) == 1 {
			context = kinds[ids[0]]
		}
	}
	var w2 *model.Node
	for i := range sp.SequentialHead {
		if n := &sp.SequentialHead[i]; n.Role == "markov_w2" {
			w2 = n
		}
	}
	if context == nil || w2 == nil || kinds[stack[0]] == nil {
		return fmt.Errorf("layer 6 (engine lowering): the DSpark drafter's graph lacks its layers, its context projection or its Markov head")
	}
	fc, kv, att := nodeOf(context, model.Op("GEMM"), "dspark_fc"), nodeOf(context, model.Op("GEMM"), "dspark_context_kv"), cacheAttention(kinds[stack[0]])
	if fc == nil || kv == nil || att == nil || kv.N != 2*len(stack)*att.NumKVHeads*att.HeadDim {
		return fmt.Errorf("layer 6 (engine lowering): the DSpark drafter's context does not project the keys and values of its %d layers", len(stack))
	}
	cache := plan.DtypeBF16
	if k := a.SpeculativeDraftKvCacheDtype; k != nil && kvFP8[*k] {
		cache = plan.DtypeFP8
	}
	H, V, last := f.H, g.Global.VocabSize, len(stack)-1
	hidden, layerKV := H*bf16Bytes, 2*max(att.NumKVHeads/f.tp, 1)*att.HeadDim
	err := part(plan.DraftContext, func() error {
		f.dense(0, fc.N/f.tp, fc.K, fc.WeightDType)
		f.entry(0, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: fc.N / f.tp}, true) // a rank's columns to every peer
		f.stream(0, rowJIT, H, hidden, hidden, normOps)
		all := len(stack) * layerKV
		f.dense(0, all, kv.K, kv.WeightDType)
		if cache == plan.DtypeBF16 {
			f.stream(0, rowTritonEW, all, all*bf16Bytes, all*bf16Bytes, normOps+streamOps)
			return nil
		}
		for i := range stack {
			f.stream(i, rowJIT, layerKV/2, layerKV/2*bf16Bytes, layerKV/2*bf16Bytes, normOps)
			f.stream(i, rowJIT, layerKV/2, layerKV/2*bf16Bytes, layerKV/2*bf16Bytes, streamOps)
			f.stream(i, rowAt, layerKV, layerKV*bf16Bytes, layerKV*cache.Bits()/8, 1)
		}
		return nil
	})
	if err != nil {
		return err
	}
	err = part(plan.DraftBlock, func() error {
		f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: H}, true)
		for i, id := range stack {
			if kinds[id] == nil {
				return fmt.Errorf("layer 6 (engine lowering): the drafter's layer %d kind %q is not in the graph", i, id)
			}
			f.input(i, i == 0, false)
			if err := f.windowed(i, kinds[id], cache); err != nil {
				return err
			}
			if _, err := f.mlp(i, kinds[id]); err != nil {
				return err
			}
		}
		f.boundary(last)
		f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / f.tp, K: H, Format: bf16Format}, false)
		return nil
	})
	if err != nil {
		return err
	}
	return part(plan.DraftSequential, func() error {
		own := V / f.tp
		f.stream(last, rowAt, w2.K, w2.K*bf16Bytes, w2.K*bf16Bytes, 1) // markov_w1's row
		f.entry(last, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: own, K: w2.K, Format: bf16Format}, false)
		f.stream(last, rowTritonEW, own, 2*own*bf16Bytes, own*bf16Bytes, markovOps)
		if f.tp > 1 {
			f.entry(last, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: f.tp * candidateElements * ((own + markovBlock - 1) / markovBlock)}, true)
			f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true)
		}
		return nil
	})
}

// windowed is a draft layer's attention: every query row of a block reads the window before the block and the whole block,
// as a one-token decode of its own (trtllm_mha_backend.py:2010-2034, ENCODER_ONLY under target verify).
func (f *minimaxM3Forward) windowed(i int, kind *model.LayerKind, cache plan.Dtype) error {
	att, qkv, o := cacheAttention(kind), nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj")
	if att == nil || qkv == nil || o == nil || att.NumQHeads%f.tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): the drafter's layer kind %q lacks its attention or projections, or does not shard over %d ranks", kind.ID, f.tp)
	}
	d, hq, hk := att.HeadDim, att.NumQHeads/f.tp, max(att.NumKVHeads/f.tp, 1)
	f.dense(i, (hq+2*hk)*d, f.H, qkv.WeightDType)
	qk, kv := (hq+hk)*d, 2*hk*d
	f.stream(i, rowJIT, qk, qk*bf16Bytes, qk*bf16Bytes, normOps+streamOps)
	f.stream(i, rowAt, kv, kv*bf16Bytes, kv*cache.Bits()/8, 1)
	f.entry(i, plan.RoleAttention, rowTRTAttention, plan.PrimitiveShape{M: shapeflag.RowsAlone, Heads: hq, KVHeads: hk, HeadDim: d, Window: att.Window, Dtype: cache}, false)
	f.dense(i, f.H, hq*d, o.WeightDType)
	return nil
}
