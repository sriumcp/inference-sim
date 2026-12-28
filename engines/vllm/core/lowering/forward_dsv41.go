// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lowering

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// DeepSeek-V4.1's decoder layers and its DSpark drafter (vllm/models/deepseek_v41 at 3b3ffc97: attention.py, compressor.py,
// nvidia/model.py, nvidia/dspark.py). What differs from DeepSeek-V4 (forward_dsv4.go):
//
//   - The compressed keys cover 2 tokens or 1, and only the first layer of a run writes them; the layers after it read its
//     cache. The indexer runs in some layers alone, and the others attend the keys it chose.
//   - One indexer publishes the best blocks of keys, and the ones after it score those blocks alone.
//   - The compressor keeps no state in GPU memory: it pools the step's rows, then writes them.
//   - Two layers add an n-gram table lookup (Engram) between the two halves of their hyper-connection mix.
//   - The drafter is three layers that run once a step over a block of queries, and a small matrix that samples the block's
//     tokens one after another.
//
// The kernels are DeepSeek-V4's where the two share them. Stated simplifications, each priced on those kernels:
//
//   - FlashInfer's and FlashMLA's one-launch attention (flashinfer_mla_sparse, flashmla_mega_attn) as FlashMLA's launches.
//   - The kernels that fuse the hyper-connection mix with the all-reduce before it (mhc_all_reduce_ready) as the two apart.
//   - The first mix of the stack at the width of the four streams, though its input is one stream repeated.
//   - An indexer whose keys all fit in its top-k still scores them.
//   - The drafter's block in the graph of a pure decode step only; in any other step its launches are issued one by one.

// The Engram lookup.
const (
	// engramRowLinkBytes is what one row brings over the host link: 256 values and, from a table of their own, 8 scales of
	// one byte, which cost the link's 32-byte sector.
	engramRowLinkBytes = 256 + 32
	// engramGateOps is the CUDA-core operations per element of the gated addition of the looked-up value to the streams.
	engramGateOps = 8
)

// The streams a V4.1 layer opens beside the default one.
const (
	dsv41CompressorLane = 1
	dsv41IndexerLane    = 2
	dsv41EngramLane     = 3
)

// dsv41 is what the layers of one deployment share.
type dsv41 struct {
	p       *plan.PoolPlan
	stack   []*model.LayerKind
	indexer units.QuantFormat // the compressed keys' element format as the indexer reads it
}

// The candidate restriction of the checkpoint's config.json (candidate_block_size, candidate_topk_blocks): counts the graph
// does not carry.
const (
	dsv41CandidateBlock = 8
	dsv41CandidateKept  = 2048
)

// dsv41Layer lowers DeepSeek-V4.1's layers for a pool.
func dsv41Layer(p *plan.PoolPlan, g *model.Graph, eng vllmsettings.Settings) (layerFunc, error) {
	d := &dsv41{p: p}
	for _, id := range g.Stack.Expand() {
		kind := kindOf(g, id)
		if kind == nil {
			return nil, fmt.Errorf("layer 6 (engine lowering): layer kind %q is not in the graph", id)
		}
		d.stack = append(d.stack, kind)
	}
	if eng.IndexerKVDType == "mxfp4" {
		d.indexer = mxfp4Format
	}
	return func(f *forwardBuilder, i int, kind *model.LayerKind) error {
		return d.layer(f, f.entry, i, kind, i == 0, false)
	}, nil
}

// record is the bytes a token's cached key takes, averaged over the window and the chosen compressed keys where the two
// caches differ.
func (d *dsv41) record(att *model.Node) (int, error) {
	bytes := func(c model.Cache) int {
		if b := c.BytesByCacheDType[d.p.Cache.Record]; b > 0 {
			return b
		}
		return c.BytesPerEntry
	}
	window, compressed := 0, 0
	for _, c := range att.Caches {
		switch c.Kind {
		case model.CacheWindow:
			window = bytes(c)
		case model.CacheKV:
			compressed = bytes(c)
		}
	}
	if window <= 0 || att.CompressRatio > 0 && compressed <= 0 {
		return 0, fmt.Errorf("layer 6 (engine lowering): a DeepSeek-V4.1 layer states no bytes for its window or its compressed cache")
	}
	if att.CompressRatio <= 0 {
		return window, nil
	}
	keys := att.Window + att.IndexTopK
	return (window*att.Window + compressed*att.IndexTopK + keys - 1) / keys, nil
}

// layer lowers one decoder layer (DeepseekV4DecoderLayer.forward), first the first of its stack and draft one of the
// drafter's, which attends its window alone.
func (d *dsv41) layer(f *forwardBuilder, entry entryFunc, i int, kind *model.LayerKind, first, draft bool) error {
	for _, r := range append(append([]forwardRow(nil), dsv4Rows...), fp8LinearRows[0]) {
		f.addBase(r)
	}
	n := func(role string) *model.Node { return roleNode(kind, role) }
	att, wqa, wqb, woa, wob, mix := attentionNode(kind), n("fused_wqa_wkv"), n("wq_b"), n("wo_a"), n("wo_b"), n("hc_ffn_fn")
	if att == nil || wqa == nil || wqb == nil || woa == nil || wob == nil || mix == nil || mix.K%f.H != 0 {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4.1 layer kind %q lacks a node the layered forward reads", kind.ID)
	}
	x, err := f.dsv4Experts(false, false)
	if err != nil {
		return err
	}
	record, err := d.record(att)
	if err != nil {
		return err
	}
	tp, H, hc, hd, fp8 := f.tp, f.H, mix.K/f.H, att.HeadDim, fp8BlockFormat
	hl, hp := att.NumQHeads/tp, 64
	if hl > hp {
		hp = 128 // FlashMLA's query heads, padded
	}
	groups := att.NumQHeads * hd / woa.K
	if hl <= 0 || groups <= 0 || groups%tp != 0 || woa.N%groups != 0 {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4.1 layer kind %q: %d heads and %d output groups over %d GPUs", kind.ID, att.NumQHeads, groups, tp)
	}
	stream := func(elems, read, write, ops int) {
		entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: elems, K: read, M: write, Heads: ops}, false, false)
	}
	bf16 := func(nd *model.Node, lane int) {
		entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: nd.N, K: nd.K, Format: bf16Format}, false, false)
		f.lane(lane, dsv4GemmStreamMax)
	}
	hyper := plan.PrimitiveShape{N: H, K: hc, M: dsv4SinkhornIters, Window: shapeflag.NormFused}

	engram := n("engram_wkv") != nil
	if engram {
		// The lookup sits between the mix after the last sub-block and the one before this layer's attention.
		entry(i, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: H, K: hc, M: shapeflag.HeadFinalPost}, false, false)
		f.join()
		if err := d.engram(f, entry, i, kind, hc); err != nil {
			return err
		}
	}
	if first || engram {
		hyper.Heads = 1 // nothing to mix after
	}
	entry(i, plan.RoleHyperConn, rowTileLang, hyper, false, false)
	f.join()

	// The input GEMMs, those of the compressor and the indexer on streams of their own (_run_parallel_input_projections),
	// then the fused norm of q and kv.
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: wqa.N, K: H, Format: fp8}, false, false)
	f.join()
	compressor, scorer := n("compressor_fused_wkv_wgate"), n("block_index_scores")
	if compressor != nil {
		bf16(compressor, dsv41CompressorLane)
	}
	if scorer != nil {
		w := n("index_weights_proj")
		if w == nil {
			return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4.1 layer kind %q has an indexer without its weights", kind.ID)
		}
		bf16(w, dsv41IndexerLane)
	}
	stream(wqa.N, wqa.N*2, wqa.N*2, dsv4NormOps)
	f.join()

	// _prepare_and_attn: the query and the window's cache write beside the compressor's pooling, then the indexer's query and
	// keys beside the compressor's cache write.
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: hl * hd, K: wqb.K, Format: fp8}, false, false)
	f.join()
	entry(i, plan.RoleTokenStream, rowLamportQK, plan.PrimitiveShape{N: hl*hd + hd, K: hl*hd*2 + hd*2, M: hp*hd*2 + record, Heads: 8}, false, false)
	if compressor != nil {
		pool, insert := n("compressor_pool_norm"), n("compressor_rope_quant_insert")
		if pool == nil || insert == nil || att.CompressRatio <= 0 {
			return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4.1 layer kind %q has a compressor without its pooling or its cache write", kind.ID)
		}
		written := compressor.N * 2 / att.CompressRatio // one pooled key a ratio's tokens
		if read := pool.BytesPerToken - written; read <= 0 {
			return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4.1 layer kind %q: the compressor's pooling moves %d bytes a token", kind.ID, pool.BytesPerToken)
		}
		stream(compressor.N, pool.BytesPerToken-written, written, dsv4NormOps)
		f.lane(dsv41CompressorLane, 0)
	}
	if err := d.indexerInputs(f, entry, i, kind, scorer, stream); err != nil {
		return err
	}
	if insert := n("compressor_rope_quant_insert"); insert != nil {
		stream(hd/att.CompressRatio, insert.BytesPerToken/att.CompressRatio, record/att.CompressRatio, 8)
		if scorer != nil {
			f.lane(dsv41CompressorLane, 0)
		}
	}

	// The indexer's scores and choice, then the attention over the window and the chosen keys (_sparse_indexer_and_attn).
	if scorer != nil {
		keys := plan.PrimitiveShape{Heads: scorer.NumQHeads, HeadDim: scorer.HeadDim, M: att.IndexTopK, K: max(scorer.CompressRatio, 1), Window: f.pairedRows(), Format: d.indexer}
		blocks := plan.PrimitiveShape{K: keys.K, N: dsv41CandidateBlock, M: dsv41CandidateKept, Window: int(d.p.MaxContext)}
		entry(i, plan.RoleSparseIndexer, rowDeepGEMM, keys, false, false)
		f.join()
		switch {
		case n("candidate_mask") != nil:
			blocks.Heads = shapeflag.CandidateMask
		case n("candidate_block_scores") != nil:
			blocks.Heads = shapeflag.CandidateScores
		}
		if blocks.Heads != 0 {
			entry(i, plan.RoleCandidateBlocks, rowTritonEW, blocks, false, false)
		}
	}
	attn := plan.PrimitiveShape{Heads: hp, HeadDim: hd, Window: att.Window, N: record}
	if att.CompressRatio > 0 {
		attn.K, attn.M = att.CompressRatio, att.IndexTopK
	}
	entry(i, plan.RoleSparseMLA, rowFlashMLA, attn, false, false)
	f.join()
	ol, gl := woa.N/groups, groups/tp
	entry(i, plan.RoleGroupedOProj, rowDeepGEMM, plan.PrimitiveShape{Heads: hl, HeadDim: hd, Experts: gl, N: ol}, false, false)
	f.join()
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: wob.N, K: gl * ol, Format: fp8}, false, false)
	entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: H}, true, false)
	f.join()

	var beside func()
	if !draft && i+1 < len(d.stack) {
		beside = d.lookahead(f, entry, i)
	}
	if err := f.dsv4FFN(entry, i, kind, x, dsv4Mix{hc: hc, norm: 1}, beside); err != nil {
		return err
	}
	if draft {
		return nil
	}
	entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if l := f.last(); l != nil {
		l.EagerHost = new(dsv41EagerHost(compressor != nil, scorer != nil, engram, first, f.ep > 1 && tp == 1, f.eagerMin))
	}
	if first {
		entry(i, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: H, K: hc}, false, false)
		f.join()
		entry(i, plan.RoleSparseMetadata, rowTritonEW, plan.PrimitiveShape{Window: att.Window, M: dsv41CompressedTypes}, false, true)
		f.join()
	}
	return nil
}

// dsv41CompressedTypes is how many kinds of compressed cache the stack reads, one attention schedule each: keys of 2 tokens
// and keys of 1.
const dsv41CompressedTypes = 2

// indexerInputs is the indexer's query and, where the layer writes the compressed cache, its keys (prepare_indexer).
func (d *dsv41) indexerInputs(f *forwardBuilder, entry entryFunc, i int, kind *model.LayerKind, scorer *model.Node, stream func(elems, read, write, ops int)) error {
	if scorer == nil {
		return nil
	}
	wq, wk := roleNode(kind, "index_wq_b"), roleNode(kind, "index_wk")
	if wq == nil {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4.1 layer kind %q has an indexer without its query", kind.ID)
	}
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: wq.N, K: wq.K, Format: fp8BlockFormat}, false, false)
	f.join()
	entry(i, plan.RoleIndexerQuery, rowTritonEW, plan.PrimitiveShape{Heads: scorer.NumQHeads, HeadDim: scorer.HeadDim}, false, false)
	if wk != nil {
		entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: wk.N, K: wk.K, Format: bf16Format}, false, false)
		stream(scorer.HeadDim, scorer.HeadDim*2, scorer.HeadDim, dsv4NormOps)
	}
	return nil
}

// engram is a layer's n-gram memory after its rows are looked up: the rows gathered across the ranks that split the table,
// their projection, gathered across the tensor-parallel ranks that split it, and the gated addition to the streams.
func (d *dsv41) engram(f *forwardBuilder, entry entryFunc, i int, kind *model.LayerKind, hc int) error {
	rows, wkv := roleNode(kind, "engram_lookup"), roleNode(kind, "engram_wkv")
	if rows == nil {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4.1 layer kind %q has an Engram projection without its table", kind.ID)
	}
	gather := func(bytes, ranks int) {
		if ranks < 2 {
			return
		}
		f.addBase(rowGather)
		entry(i, plan.RoleAllGather, rowGather, plan.PrimitiveShape{N: bytes / 2}, false, false)
		if l := f.last(); l != nil {
			l.Collective = &plan.Collective{Group: ranks}
		}
	}
	gather(rows.OutBytesPerToken, d.p.Engram.Shards)
	entry(i, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: wkv.N / f.tp, K: wkv.K, Format: fp8BlockFormat}, false, false)
	gather(wkv.N*2, f.tp)
	streams := hc * f.H * 2
	entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: wkv.N, K: wkv.N*2 + streams, M: streams, Heads: engramGateOps}, false, false)
	return nil
}

// lookahead places the table lookups beside the experts of the layers before them: the model starts them on a stream of their
// own when the step starts (prefetch, nvidia/model.py engram_prefetch_stream) and each waits for its layer. The first runs
// beside layer 0 and each later one beside the layer after the lookup before it, so none shares its time with another.
func (d *dsv41) lookahead(f *forwardBuilder, entry entryFunc, i int) func() {
	seen := 0
	for _, kind := range d.stack {
		rows := roleNode(kind, "engram_lookup")
		if rows == nil {
			continue
		}
		if seen == i {
			perToken := (rows.RowsPerToken + max(d.p.Engram.Shards, 1) - 1) / max(d.p.Engram.Shards, 1)
			return func() {
				if d.p.Engram.Host {
					entry(i, plan.RoleHostGather, rowTritonEW, plan.PrimitiveShape{N: perToken, K: engramRowLinkBytes}, false, false)
				} else {
					bytes := perToken * rows.RowBytes
					entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: bytes, K: bytes, M: bytes, Heads: 1}, false, false)
				}
				f.lane(dsv41EngramLane, 0)
			}
		}
		seen++
	}
	return nil
}

// dsv41EagerHost is a layer's Python host work in a step outside the decode graph, from the calls DeepSeek-V4's counts are
// made of (dsv4EagerHost). Only the indexer's scoring and the attention sit in the graph's break, so where other steps have
// piecewise graphs the rest of the layer runs in Python above the capture ceiling alone.
func dsv41EagerHost(compressor, indexer, engram, first, dpEP bool, eagerMin int) []plan.HostTerm {
	when := func(on bool, c plan.HostCount) plan.HostCount {
		if on {
			return c
		}
		return plan.HostCount{}
	}
	lanes := 0
	for _, on := range []bool{compressor, indexer} {
		if on {
			lanes++
		}
	}
	mhc := ehSum(ehCop, ehV(19), plan.HostCount{Frames: 3}, ehTL)
	broken := ehSum(ehMod, ehV(2), when(indexer, ehSum(ehMod, ehV(4))))
	rest := ehSum(mhc, mhc, ehMod,
		ehV(8), ehLin, ehV(2), ehV(9), ehTri, ehV(3), ehLin, ehV(14), // the input GEMM, the norm, the query and its insert
		when(compressor, ehSum(ehMod, ehV(5), ehCop, ehTri, ehV(6), ehTri, ehV(5))),
		when(indexer, ehSum(ehMod, ehCop, ehLin, ehV(1), ehTri, ehV(4))),
		ehMod, ehV(2), ehCop, ehV(6), ehTri, ehV(1), ehCop, ehDG, ehV(1), ehLin, // the output projection
		ehMod, ehV(1), ehMod, ehV(2), ehMoE, ehMod, ehLin, ehLin, ehMod, ehV(7), // the MoE
		when(engram, ehSum(ehMod, ehTL, ehTri, ehAR, ehLin, ehAR, ehTri, ehV(12))))
	if dpEP {
		rest = rest.Add(ehDP)
	} else {
		rest = ehSum(rest, ehAR, ehAR)
	}
	perChunk := ehSum(ehV(5), ehTri, ehV(4), ehV(5), ehTri, ehV(4), ehV(4), ehV(6), ehTri, ehV(8))
	t := []plan.HostTerm{
		{Count: broken},
		{Count: rest, MinTokens: eagerMin},
		{Count: ehSum(ehTL, ehTL), MinTokens: eagerMin, MaxTokens: dsv4MHCMaxFused},
		{Count: ehSum(ehTL, ehTL, ehDG, ehTL, ehTL, ehDG), MinTokens: max(eagerMin, dsv4MHCMaxFused+1)},
		{Count: ehV(1 + 8*lanes), MinTokens: eagerMin, MaxTokens: dsv4GemmStreamMax},
		{Count: ehV(8), MinTokens: eagerMin, MaxTokens: dsv4SharedStreamMax},
		{Count: when(indexer, ehV(27)), Prefill: true},
		{Count: when(indexer, ehV(19)), Decode: true},
		{Count: ehV(12), Prefill: true},
		{Count: perChunk, Prefill: true, PerChunk: dsv4ChunkReqs},
		{Count: ehSum(ehV(4), when(indexer, ehSum(ehV(3), ehTri, ehV(3))), ehV(8)), Decode: true},
	}
	if first {
		t = append(t, plan.HostTerm{Count: ehSum(ehMod, ehMod, ehV(6), ehAR, ehV(2), ehCop, ehV(5), ehTL, ehV(12), ehNorm), MinTokens: eagerMin})
	}
	return t
}

// dsv41DraftContext states the drafter's passes, or refuses a drafter that is not the checkpoint's own DSpark block.
func dsv41DraftContext(f *forwardBuilder, p *plan.PoolPlan, g *model.Graph) error {
	s := f.eng.Speculative
	if s == nil || s.Method != "dspark" || g.Speculator == nil || g.Speculator.Method != "dspark" || p.Drafts.Chain <= 0 || p.Drafts.BlockQueries < p.Drafts.Chain ||
		g.Speculator.ContextStack == nil {
		return fmt.Errorf("layer 6 (engine lowering): under speculative decoding DeepSeek-V4.1's layered forward is lowered for the checkpoint's own drafter (method dspark)")
	}
	p.Drafts.FirstPassRows, p.Drafts.PassRequests = "", plan.PassRequestsAll // vllmsettings.DraftPasses
	return nil
}

// dsv41Drafter is the DSpark drafter (nvidia/dspark.py, v1/worker/gpu/spec_decode/dspark/speculator.py): its context pass,
// which projects the target's hidden states of every scheduled token into the three layers' windows; its block, one row for
// each token to draft; and its sampling, one token at a time, each with a bias read from the one before.
func dsv41Drafter(f *forwardBuilder, p *plan.PoolPlan, g *model.Graph) error {
	H, V, tp, part := f.H, g.Global.VocabSize, f.tp, plan.DraftContext
	entry := func(i int, role string, r forwardRow, s plan.PrimitiveShape, coll, eager bool) {
		f.entry(i, role, r, s, coll, eager)
		if l := f.last(); l != nil {
			l.DraftPart = part
		}
	}
	stream := func(i, elems, read, write, ops int) {
		entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: elems, K: read, M: write, Heads: ops}, false, false)
	}
	kinds := g.Speculator.Stack.Expand()
	var project *model.Node
	for _, id := range g.Speculator.ContextStack.Expand() {
		if kind := kindOf(g, id); kind != nil && project == nil {
			project = roleNode(kind, "dspark_main_proj")
		}
	}
	bias := (*model.Node)(nil)
	for j := range g.Speculator.SequentialHead {
		if nd := &g.Speculator.SequentialHead[j]; nd.Role == "markov_w2" {
			bias = nd
		}
	}
	if project == nil || bias == nil || len(kinds) == 0 {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4.1's drafter lacks its context projection, its layers or its sampling matrix")
	}
	d := &dsv41{p: p}
	layers := make([]*model.LayerKind, len(kinds))
	for i, id := range kinds {
		if layers[i] = kindOf(g, id); layers[i] == nil || attentionNode(layers[i]) == nil {
			return fmt.Errorf("layer 6 (engine lowering): the drafter's layer kind %q is not in the graph or has no attention", id)
		}
	}
	att := attentionNode(layers[0])
	record, err := d.record(att)
	if err != nil {
		return err
	}
	// The context: the hidden states of the target's last layers, stacked, projected and normed, then every layer's key in one
	// projection (context_wkv_proj, on every rank whole).
	stream(0, project.K, project.K*2, project.K*2, 0)
	entry(0, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: project.N, K: project.K, Format: fp8BlockFormat}, false, false)
	stream(0, H, 2*H, 2*H, dsv4NormOps)
	entry(0, plan.RoleLinear, f.blockFP8Row(), plan.PrimitiveShape{N: len(kinds) * att.HeadDim, K: H, Format: fp8BlockFormat}, false, false)
	for range kinds {
		stream(0, att.HeadDim, 2*att.HeadDim, 2*att.HeadDim, dsv4NormOps)
		stream(0, att.HeadDim, 2*att.HeadDim, record, 8)
	}
	// The block.
	part = plan.DraftBlock
	entry(0, plan.RoleSparseMetadata, rowTritonEW, plan.PrimitiveShape{Window: att.Window, M: 1, Heads: 1}, false, true)
	entry(0, plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: H}, true, false)
	for i, kind := range layers {
		if err := d.layer(f, entry, i, kind, i == 0, true); err != nil {
			return err
		}
	}
	last, mix := len(layers)-1, roleNode(layers[0], "hc_ffn_fn")
	hc := mix.K / H
	entry(last, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: H, K: hc, M: shapeflag.HeadFinalPost}, false, false)
	f.join()
	stream(last, hc*H, 2*hc*H, 2*H, 2)
	stream(last, H, 2*H, 2*H, dsv4NormOps)
	logits := func(k int) {
		entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: k, Format: bf16Format}, false, false)
		if tp > 1 {
			f.addBase(rowGather)
			entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true, false)
		}
	}
	logits(H)
	// The sampling: the last token's row, its product with the vocabulary, and the token of the two logits' sum.
	part = plan.DraftSequential
	stream(last, bias.K, 2*bias.K, 2*bias.K, 0)
	logits(bias.K)
	entry(last, plan.RoleGreedySampler, rowAten, plan.PrimitiveShape{N: V}, false, false)
	return nil
}
