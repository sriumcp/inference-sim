// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// DeepSeek-V4's forward on the layered core, on compute capabilities 9 and 10, by code analysis of SGLang v0.5.12 to v0.5.20
// (python/sglang/srt/models/deepseek_v4.py and deepseek_v4_nextn.py; layers/attention/deepseek_v4_backend.py and dsv4/;
// layers/quantization/mxfp4.py; jit_kernel/deepseek_v4.py, jit_kernel/dsv4 from v0.5.13). v0.5.11 has no DeepSeek-V4: a run
// labelled with it used an image of the branch the model was merged from (lmsysorg/sglang:deepseek-v4-hopper, -blackwell, -b300),
// whose own source says which launches it makes apart (config.Release.ApartDeepSeekV4).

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

var (
	deepseekV4Archs  = map[string]bool{"DeepseekV4ForCausalLM": true}
	mxfp4Format      = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 32}
	rowReduceScatter = forwardRow{plan.PrimReduceScatter, "nccl", "ncclDevKernel"}
)

const (
	// dsv4StreamTokens are the most tokens a captured step runs its attention inputs on four streams for, by compute capability.
	dsv4StreamTokens10, dsv4StreamTokens9 = 128, 64
	dsv4CacheBytes                        = 584 // a cached token or record: 448 fp8, 64 bf16 rotary, 7 scale and 1 pad byte
	dsv4Rope                              = 64  // the rotary part of a 512-wide head
	dsv4RotateOps, dsv4StoreOps           = 3, 8
	hadamardOps                           = 8  // log2(128) additions an element and the scale
	flashMLAHeads                         = 64 // FlashMLA takes 64 or 128 query heads
)

// lowerDeepseekV4 states the forward of a pool that serves DeepSeek-V4: tensor parallel, or attention data parallel with the
// experts over the ranks' gathered tokens or, where the experts are split over the ranks, on DeepGEMM's MegaMoE; the decode
// in a full graph; an EAGLE chain, or DSpark's block, on the checkpoint's own drafter.
//
// Under attention data parallelism without an all-to-all every rank gathers the ranks' rows. Where the experts are split too,
// a rank runs its own over all of them, and one reduce-scatter adds the shares (config.Release.MegaMoEUnstated: up to v0.5.14
// such a pool is taken to run MegaMoE). Not priced: the gather of the step's token ids, eight bytes a row once a step, which
// only a hash-routed layer reads.
func lowerDeepseekV4(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip, rel config.Release) error {
	arch, tp, par := g.Global.Architecture, a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + arch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	dp, major := par.AttnDPEnabled, 0
	major, _ = chip.CapabilityMajor()
	a2a := a2aBackend(a)
	mega := a2a == "megamoe" || rel.MegaMoEUnstated && dp && a.EpSize > 1
	switch {
	case major != 10 && major != 9:
		return refuse("on compute capability %d", major)
	case a.PpSize > 1 || a.AttnCpSize > 1 || a.MoeDenseTpSize != nil || !dp && (par.AttnTPSize != tp || a.EpSize > 1):
		return refuse("beyond tensor parallelism (pp %d, cp %d, ep %d, attention dp %t)", a.PpSize, a.AttnCpSize, a.EpSize, dp)
	case dp && (par.AttnTPSize != 1 || par.NumDPRanks != tp || major != 10 || a.EpSize > 1 && a.EpSize != tp):
		return refuse("under attention data parallelism of %d ranks at attention tp %d, ep %d", par.NumDPRanks, par.AttnTPSize, a.EpSize)
	case mega && (!dp || a.EpSize != tp):
		return refuse("on MegaMoE without its experts split over data-parallel ranks (attention dp %t, ep %d of %d)", dp, a.EpSize, tp)
	case a2a == "megamoe" && rel.MegaTiles == config.MegaTilesV026:
		return refuse("on the MegaMoE of v0.5.21 and later, whose gate and shared expert run inside it")
	case a.SpeculativeAlgorithm != nil && !chainDrafts(a, g, p) && !blockDrafts(a, g, p):
		return refuse("under speculative decoding %s (an EAGLE/NEXTN chain at top-k 1 or a DSpark block, on the checkpoint's own speculator, are lowered)", *a.SpeculativeAlgorithm)
	case p.Drafts.BlockQueries > 0 && dp && !a.EnableDpLmHead:
		return refuse("under DSpark on data-parallel ranks that share the vocabulary, whose block logits no rank gathers")
	case a.KvCacheDtype != "auto" && a.KvCacheDtype != "fp8_e4m3":
		return refuse("over a %s cache", a.KvCacheDtype)
	case a.MoeRunnerBackend != map[int]string{9: "marlin", 10: "flashinfer_mxfp4"}[major] && (!mega || a.MoeRunnerBackend != "auto") || a2a != "none" && a2a != "megamoe" || a.Fp8GemmRunnerBackend != "auto":
		return refuse("on compute capability %d with moe_runner_backend %s, a2a %s, fp8_gemm_runner_backend %s", major, a.MoeRunnerBackend, a2a, a.Fp8GemmRunnerBackend)
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchGraph:
		return refuse("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other)
	}
	sm := map[int]string{9: "sm_90a", 10: "sm_100a"}[major]
	f := deepseekV4Forward{rel: rel, V: g.Global.VocabSize, major: major, mega: mega, streamMax: dsv4StreamTokens10, rows: shapeflag.PromptRows}
	if rel.PromptsAsDecodes {
		f.rows = shapeflag.TokenRows
	}
	if a.EnableDeepseekV4Fp4Indexer {
		f.keys = mxfp4Format
	}
	f.deepseekForward = deepseekForward{into: &p.Forward, mode: shapeflag.SeparateSelection, aligned: shapeflag.ActFP8Group, expertsRow: rowTRTExperts, p: p, tp: tp, attnTP: par.AttnTPSize,
		dp: dp, ep: max(a.EpSize, 1), fp8Row: rowDeepGEMM, stored: g.Global.WeightDType, H: g.Global.HiddenSize}
	if major == 10 && !rel.ScoresKeysInPairs {
		f.scoring = shapeflag.SplitKeys
	}
	if f.ep > 1 && !mega {
		f.mode |= shapeflag.OwnTokens
		f.scatter = shapeflag.ScattersInOne
	}
	if major == 9 {
		f.mode, f.aligned, f.expertsRow, f.streamMax = 0, 0, rowJITMoE, dsv4StreamTokens9
	}
	if mega {
		f.megaMode = shapeflag.MegaMoE | map[config.MegaTiles]int{config.MegaTilesV020: shapeflag.MegaTilesV020, config.MegaTilesV026: shapeflag.MegaTilesV026}[rel.MegaTiles]
		if a.EnableW4a4Mxfp4Megamoe {
			f.aligned = shapeflag.ActMXFP4
		}
	}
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
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack := g.Stack.Expand()
	if err := f.target(stack, kinds, a.EnableDpLmHead); err != nil {
		return err
	}
	last := len(stack) - 1
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: f.V}, false).Eager = true
	f.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	if p.Drafts.Chain > 0 {
		f.into = &p.DraftLayers
		draft := func() error { return f.drafter(g.Speculator.Stack.Expand(), kinds, a.EnableDpLmHead) }
		if p.Drafts.BlockQueries > 0 {
			draft = func() error { return f.dspark(g, kinds, a.EnableDpLmHead) }
		}
		if err := draft(); err != nil {
			return err
		}
	}
	seen := map[plan.KernelImpl]bool{}
	for _, r := range append([]forwardRow{rowDeepGEMM, rowFlashMLA}, auxRows...) {
		if k := f.row(r); f.err == nil && !seen[k] {
			seen[k] = true
			p.ForwardRows = append(p.ForwardRows, k)
		}
	}
	if p.Graphs.Other == plan.LaunchPiecewise {
		p.HostActions = hostActions(a, len(stack))
	} else { // an eager prefill has no graph pieces
		p.HostActions = hostActions(a, 0)
		p.HostActions.Pieces, p.HostActions.PieceGlue = 0, plan.HostCount{}
	}
	p.Launches = nil
	return f.err
}

// deepseekV4Forward is the DeepSeek family's MLPs beside compressed sparse attention, between hyper-connections.
type deepseekV4Forward struct {
	deepseekForward
	rel       config.Release
	V         int
	hc        int  // hyper-connection streams
	apartMix  bool // the mixes run apart, each before a norm of its own (a DSpark stage)
	streamMax int
	major     int               // the GPU's compute capability, 9 or 10
	mega      bool              // the routed experts run on MegaMoE, split over the data-parallel ranks
	megaMode  int               // MegaMoE's bits of the experts' entry
	scoring   int               // the kernel that scores the index's cached keys (shapeflag.SplitKeys)
	rows      int               // which new tokens are query rows of their own (shapeflag.TokenRows, PromptRows)
	keys      units.QuantFormat // the index's cached keys, where they are 4-bit (enable_deepseek_v4_fp4_indexer)
}

func (f *deepseekV4Forward) stream(i int, r forwardRow, n, rd, wr, ops int) {
	f.entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops}, false)
}

// reduceMix is the all-reduce of the sub-block before (all but the first) where its ranks share a tensor, its post-mix and
// the pre-mix with the next one's norm, in one launch up to some tokens where the release fuses them (config.Release.SplitHyperMix).
func (f *deepseekV4Forward) reduceMix(i int, second bool) {
	s := plan.PrimitiveShape{N: f.H, K: f.hc, M: sinkhornIters, Window: shapeflag.NormFused, Heads: shapeflag.FusedMix}
	apart := f.rel.ApartDeepSeekV4 || f.apartMix
	if f.rel.SplitHyperMix || apart {
		s.Heads = shapeflag.SeparateMix
	}
	if i == 0 && !second {
		s.Heads = shapeflag.FirstBlock
	} else if !f.dp {
		f.entry(i, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: f.H}, true)
	}
	if apart {
		s.Window = 0
	}
	f.entry(i, plan.RoleHyperConn, rowTileLang, s, false)
	if apart {
		f.entry(i, plan.RoleMLANorms, rowRMSNorm, plan.PrimitiveShape{N: f.H}, false)
	}
	f.opens = true // the sub-block's own streams run beside one another, not beside the mix
}

// streams reads the hyper-connection streams of a layer kind.
func (f *deepseekV4Forward) streams(kind *model.LayerKind) error {
	mix := nodeOf(kind, model.Op("GEMM"), "hc_ffn_fn")
	if mix == nil || mix.K%f.H != 0 || mix.N != (2+mix.K/f.H)*(mix.K/f.H) {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its hyper-connections", kind.ID)
	}
	f.hc = mix.K / f.H
	return nil
}

// target is DeepseekV4Model.forward with the head.
func (f *deepseekV4Forward) target(stack []string, kinds map[string]*model.LayerKind, wholeHead bool) error {
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, !f.dp)
	first := kinds[stack[0]]
	if first == nil {
		return fmt.Errorf("layer 6 (engine lowering): layer 0's kind %q is not in the graph", stack[0])
	}
	att := cacheAttention(first)
	if att == nil {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its attention", first.ID)
	}
	// Once a step: the window's indices, the paged logits' schedule and FlashMLA's tile plan for each compression ratio.
	f.entry(0, plan.RoleSparseMetadata, rowTritonEW, plan.PrimitiveShape{Window: att.Window, M: 2, KVHeads: f.rows}, false).Eager = true
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if err := f.block(i, kinds[id]); err != nil {
			return err
		}
	}
	last := len(stack) - 1
	if !f.dp {
		f.entry(last, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: f.H}, true)
	}
	f.entry(last, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: f.H, K: f.hc}, false) // the last post-mix and hc_head
	f.stream(last, rowJIT, f.H, f.H*bf16Bytes, f.H*bf16Bytes, normOps)
	f.head(last, wholeHead)
	return nil
}

// head is the vocabulary-parallel head over the sampled rows and the logits all-gather; under attention data parallelism
// over the ranks' gathered rows, unless every rank keeps the whole vocabulary (enable_dp_lm_head).
func (f *deepseekV4Forward) head(last int, whole bool) {
	tp, gathered := f.tp, f.dp && !whole
	if f.dp && whole {
		tp = 1
	}
	if gathered {
		f.entry(last, plan.RoleDPGather, rowJITAR, plan.PrimitiveShape{N: f.H, M: 1}, true)
	}
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: f.V / tp, K: f.H, Format: bf16Format}, false)
	if tp > 1 {
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: f.V}, true)
	}
	if gathered {
		f.entry(last, plan.RoleDPScatter, rowJITAR, plan.PrimitiveShape{N: f.V, M: 1}, true)
	}
}

// block is one decoder layer (DeepseekV4DecoderLayer): the mix, the attention, the mix and the experts.
func (f *deepseekV4Forward) block(i int, kind *model.LayerKind) error {
	return f.blockWith(i, kind, f.attention)
}

func (f *deepseekV4Forward) blockWith(i int, kind *model.LayerKind, attention func(int, *model.LayerKind) error) error {
	if err := f.streams(kind); err != nil {
		return err
	}
	f.boundary = f.reduceMix
	f.join(i, false)
	if err := attention(i, kind); err != nil {
		return err
	}
	if f.mega {
		return f.megaMoE(i, kind)
	}
	return f.mlp(i, kind)
}

// heads is a layer's attention on one rank: its query heads and those FlashMLA is handed, and the groups of the output's
// product with each group's columns.
type heads struct{ heads, padded, groups, latent int }

func (f *deepseekV4Forward) split(id string, att, qB, oA *model.Node) (heads, error) {
	groups := att.NumQHeads * att.HeadDim / oA.K
	if att.NumQHeads%f.attnTP != 0 || groups <= 0 || groups%f.attnTP != 0 || oA.N%groups != 0 || qB.N != att.NumQHeads*att.HeadDim {
		return heads{}, fmt.Errorf("layer 6 (engine lowering): layer kind %q: %d heads of %d in %d output groups over %d ranks", id, att.NumQHeads, att.HeadDim, groups, f.attnTP)
	}
	s := heads{att.NumQHeads / f.attnTP, 2 * flashMLAHeads, groups / f.attnTP, oA.N / groups}
	if s.heads <= flashMLAHeads && !f.rel.PadsAllHeads {
		s.padded = flashMLAHeads
	}
	return s, nil
}

// attention is the compressed sparse attention (DeepseekV4Attention._forward_prepare and forward). A captured step of few
// tokens runs four streams at once: the query's projections; the latent key-value's norm, rotation and cache write; the
// compressor; and the index with its compressor, its logits and its top-k. Larger and eager steps run them one after another.
// Every new token is a query row of its own, a prompt's too. A kind with no compressor (the drafter's) attends its window alone.
//
// Taken as serial: the index's weights and queries, which run on two streams of their own beside its compressor.
func (f *deepseekV4Forward) attention(i int, kind *model.LayerKind) error {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	state := func(role string) int {
		if n := nodeOf(kind, model.Op("Elementwise"), role); n != nil {
			return n.BytesPerToken
		}
		return 0
	}
	att, qkvA, qB, oA, oB := cacheAttention(kind), gemm("fused_wqa_wkv"), gemm("wq_b"), gemm("wo_a"), gemm("wo_b")
	if att == nil || qkvA == nil || qB == nil || oA == nil || oB == nil || att.HeadDim <= dsv4Rope || att.Window <= 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its sparse attention or projections", kind.ID)
	}
	s, err := f.split(kind.ID, att, qB, oA)
	if err != nil {
		return err
	}
	d, ql, hl, gl, ol, padded := att.HeadDim, qB.K, s.heads, s.groups, s.latent, s.padded
	drafting := f.into == &f.p.DraftLayers
	on := func(lane int, l *plan.LoweredLayer) {
		if !drafting { // the drafter's layer has no streams (alt_streams None)
			l.Stream, l.StreamMaxTokens = lane, f.streamMax
		}
	}
	linear := func(lane int, n *model.Node, N int) error {
		r, format, err := f.linear(n)
		if err == nil {
			on(lane, f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: N, K: n.K, Format: format}, false))
		}
		return err
	}
	const query, latent, records, index = 0, 1, 2, 3
	if err := linear(query, qkvA, qkvA.N); err != nil {
		return err
	}
	f.entry(i, plan.RoleMLANorms, rowRMSNorm, plan.PrimitiveShape{N: ql}, false)
	// The side streams start on what the fused projection and its norm made (wait_event qkv_a_ready, q_lora_ready).
	f.opens = !drafting
	if err := linear(query, qB, hl*d); err != nil {
		return err
	}
	// launch is one pass over n elements a token on a lane.
	launch := func(lane int, r forwardRow, n, rd, wr, ops int) {
		on(lane, f.entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops}, false))
	}
	// The queries' norm and rotation, written in the padded buffer, and the latent key's, written in the cache.
	if q := hl * d; f.rel.ApartDeepSeekV4 {
		launch(query, rowJIT, q, q*bf16Bytes, q*bf16Bytes, normOps)
		launch(query, rowJIT, hl*dsv4Rope, hl*dsv4Rope*bf16Bytes, hl*dsv4Rope*bf16Bytes, dsv4RotateOps)
		if f.attnTP > 1 {
			launch(query, rowAt, q, q*bf16Bytes, q*bf16Bytes, 0)
		}
		launch(latent, rowJIT, d, d*bf16Bytes, d*bf16Bytes, normOps)
		launch(latent, rowJIT, dsv4Rope, dsv4Rope*bf16Bytes, dsv4Rope*bf16Bytes, dsv4RotateOps)
	} else {
		launch(query, rowJIT, q, q*bf16Bytes, q*bf16Bytes, dsv4StoreOps)
	}
	launch(latent, rowJIT, d, d*bf16Bytes, dsv4CacheBytes, dsv4StoreOps)
	if ix := nodeOf(kind, model.Op("Attention"), "block_index_scores"); ix != nil {
		wq, weights, wkv := gemm("index_wq_b"), gemm("index_weights_proj"), gemm("index_compressor_fused_wkv_wgate")
		save, store := state("index_compressor_save_state"), state("index_compressor_compress_store")
		if wq == nil || weights == nil || wkv == nil || att.IndexTopK <= 0 || save <= 0 || store <= 0 {
			return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its indexer", kind.ID)
		}
		for _, n := range []*model.Node{weights, wq} {
			if err := linear(index, n, n.N); err != nil {
				return err
			}
		}
		if q := ix.NumQHeads * ix.HeadDim; f.rel.ApartDeepSeekV4 { // the rotation, the Hadamard transform and the quantizer; the weights' scale
			launch(index, rowJIT, ix.NumQHeads*dsv4Rope, ix.NumQHeads*dsv4Rope*bf16Bytes, ix.NumQHeads*dsv4Rope*bf16Bytes, dsv4RotateOps)
			launch(index, rowJIT, q, q*bf16Bytes, q*bf16Bytes, hadamardOps)
			launch(index, rowJIT, q, q*bf16Bytes, q, dsv4StoreOps)
			launch(index, rowJIT, ix.NumQHeads, 2*ix.NumQHeads*fp32Bytes, ix.NumQHeads*fp32Bytes, 2)
		} else {
			on(index, f.entry(i, plan.RoleIndexerQuery, rowJIT, plan.PrimitiveShape{Heads: ix.NumQHeads, HeadDim: ix.HeadDim}, false))
		}
		if err := linear(index, wkv, wkv.N); err != nil {
			return err
		}
		on(index, f.entry(i, plan.RoleCompressor, rowJIT, plan.PrimitiveShape{HeadDim: ix.HeadDim, N: save, K: store, Window: ix.CompressRatio}, false))
		// Between the state's launch and the cache write: the record's norm with its rotation and its Hadamard transform
		// (compressor.py forward_compress).
		launch(index, rowJIT, ix.HeadDim, ix.HeadDim*bf16Bytes, ix.HeadDim*bf16Bytes, dsv4StoreOps)
		launch(index, rowJIT, ix.HeadDim, ix.HeadDim*bf16Bytes, ix.HeadDim*bf16Bytes, hadamardOps)
		on(index, f.entry(i, plan.RoleSparseIndexer, rowDeepGEMM, plan.PrimitiveShape{Heads: ix.NumQHeads, HeadDim: ix.HeadDim, M: att.IndexTopK, Window: f.scoring, KVHeads: f.rows, Format: f.keys}, false))
	}
	if att.CompressRatio > 0 {
		wkv, save := gemm("compressor_fused_wkv_wgate"), state("compressor_save_state")
		store := state("compressor_compress_store") + state("compressor_compress") + state("compressor_store")
		if wkv == nil || save <= 0 || store <= 0 {
			return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its compressor", kind.ID)
		}
		if err := linear(records, wkv, wkv.N); err != nil {
			return err
		}
		on(records, f.entry(i, plan.RoleCompressor, rowJIT, plan.PrimitiveShape{HeadDim: d, N: save, K: store, Window: att.CompressRatio}, false))
		launch(records, rowJIT, d, d*bf16Bytes, d*bf16Bytes, dsv4StoreOps)
	}
	f.opens = true
	f.entry(i, plan.RoleSparseMLA, rowFlashMLA, plan.PrimitiveShape{Heads: padded, HeadDim: d, KVHeads: f.rows, Window: att.Window, K: att.CompressRatio, M: att.IndexTopK, N: dsv4CacheBytes}, false)
	// The output: the inverse rotation in place, the grouped product, and wo_b. On compute capability 10 the product is DeepGEMM's
	// over block-FP8 numbers the engine quantizes first (SGLANG_OPT_FP8_WO_A_GEMM); on 9 the server turns that off and the product
	// is torch.einsum over bf16 weights (server_args.py _handle_cache_compatibility's caller, deepseek_v4.py@v0.5.12).
	f.stream(i, rowJIT, hl*dsv4Rope, hl*dsv4Rope*bf16Bytes, hl*dsv4Rope*bf16Bytes, dsv4RotateOps)
	if f.major == 9 {
		f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: gl * ol, K: hl / gl * d, Format: bf16Format}, false)
		f.stream(i, rowAt, gl*ol, gl*ol*bf16Bytes, gl*ol*bf16Bytes, 0) // einsum's rows made contiguous for wo_b
	} else {
		o := plan.PrimitiveShape{Heads: hl, HeadDim: d, Experts: gl, N: ol}
		if f.rel.PacksOutputScales {
			o.KVHeads = padded
		}
		f.entry(i, plan.RoleGroupedOProj, rowDeepGEMM, o, false)
	}
	r, format, err := f.linear(oB)
	if err != nil {
		return err
	}
	f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: oB.N, K: gl * ol, Format: format}, false)
	return nil
}

// megaMoE is the experts split over the data-parallel ranks (DeepseekV2MoE.forward with DeepGEMM's MegaMoE): the gate and
// top-k, one launch of dispatch, both products and combine, and the shared expert, whole on every rank, beside it in a
// captured step.
func (f *deepseekV4Forward) megaMoE(i int, kind *model.LayerKind) error {
	router, ex, up := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GroupedGEMM"), "experts"), nodeOf(kind, model.Op("GEMM"), "shared_gate_up")
	if router == nil || ex == nil || up == nil || ex.WeightDType != model.DTypeMXFP4 || ex.TopK <= 0 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its router, its mxfp4 experts or its shared expert", kind.ID)
	}
	r, format, err := f.linear(up)
	if err != nil {
		return err
	}
	f.join(i, true)
	f.router(i, router.N, false)
	f.entry(i, plan.RoleExperts, f.expertsRow, plan.PrimitiveShape{M: ex.TopK, N: ex.N, K: f.H, Heads: f.mode | f.megaMode, HeadDim: f.aligned, KVHeads: f.tp,
		Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: mxfp4Format}, false)
	f.entry(i, plan.RoleGatedMLP, r, plan.PrimitiveShape{N: up.N / 2, K: f.H, M: f.decodeMax, Format: format}, false)
	f.addShared(i)
	return nil
}

// drafter is one pass of the checkpoint's MTP layer (DeepseekV4ForCausalLMNextN): the shared embedding, the norm and the
// projection of the target's hyper-connection streams, those of the embedding and their sum, one decoder layer that attends
// its window alone, the last post-mix, the streams' head in PyTorch, the norm and the shared head.
func (f *deepseekV4Forward) drafter(stack []string, kinds map[string]*model.LayerKind, wholeHead bool) error {
	if len(stack) != 1 || kinds[stack[0]] == nil {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4's drafter is one layer; the graph states %v", stack)
	}
	kind := kinds[stack[0]]
	e, h, att := nodeOf(kind, model.Op("GEMM"), "mtp_e_proj"), nodeOf(kind, model.Op("GEMM"), "mtp_h_proj"), cacheAttention(kind)
	if e == nil || h == nil || att == nil {
		return fmt.Errorf("layer 6 (engine lowering): the drafter's kind %q lacks its input projections or its attention", kind.ID)
	}
	if err := f.streams(kind); err != nil {
		return err
	}
	f.opens = false
	const width = bf16Bytes
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, !f.dp)
	f.entry(0, plan.RoleSparseMetadata, rowTritonEW, plan.PrimitiveShape{Window: att.Window, M: 1, Heads: 1, KVHeads: f.rows}, false).Eager = true
	for _, x := range []struct {
		n    *model.Node
		rows int
	}{{h, f.hc}, {e, 1}} {
		f.stream(0, rowJIT, x.rows*f.H, x.rows*f.H*width, x.rows*f.H*width, normOps)
		r, format, err := f.linear(x.n)
		if err != nil {
			return err
		}
		f.entry(0, plan.RoleLinear, r, plan.PrimitiveShape{M: x.rows, N: x.n.N, K: x.n.K, Format: format}, false)
	}
	f.stream(0, rowAt, f.hc*f.H, (f.hc+1)*f.H*width, f.hc*f.H*width, 1)
	if err := f.block(0, kind); err != nil {
		return err
	}
	if !f.dp {
		f.entry(0, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: f.H}, true)
	}
	f.entry(0, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: f.H, K: f.hc, M: shapeflag.HeadFinalPost}, false)
	f.stream(0, rowAt, f.hc*f.H, f.hc*f.H*width, f.H*width, 2*f.hc)
	f.stream(0, rowJIT, f.H, f.H*width, f.H*width, normOps)
	f.head(0, wholeHead)
	f.entry(0, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: f.V}, false)
	return nil
}
