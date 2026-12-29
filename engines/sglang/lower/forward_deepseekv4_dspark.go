// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6). The DSpark
// drafter inside DeepSeek-V4's checkpoints on the layered core, by code analysis of SGLang v0.5.18 and v0.5.19
// (python/sglang/srt/models/deepseek_v4_dspark.py, DSV below; speculative/dspark_components/; kernels/ops/speculative/dspark/).

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

const (
	sampleOps  = 8  // an element of a drafted token's draw: the temperature, the tile's maximum, the exponential, the noise, the comparison
	philoxOps  = 24 // an exponential draw: Philox's ten rounds make four words at once, then the logarithm and its scale
	tokenBytes = 8  // a drafted token, which rank 0 broadcasts (SpecTpSync, on at every site)
)

// blockDrafts is whether the pool drafts with the checkpoint's own DSpark block, sampled from its anchor: gamma query rows a
// request.
func blockDrafts(a *config.ServerArgs, g *model.Graph, p *plan.PoolPlan) bool {
	return *a.SpeculativeAlgorithm == "DSPARK" && g.Speculator != nil && g.Speculator.Method == "dspark" && p.Drafts.Chain > 0 && p.Drafts.BlockQueries == p.Drafts.Chain
}

// dspark is the drafter's three parts (DSV DeepseekV4ForCausalLMDSpark).
//
// The context, over every row the target ran: the finished streams of each captured layer averaged (deepseek_v4.py
// DeepseekV4Model.forward), their projection and norm, one projection to every draft layer's key, and each key's norm,
// rotation and cache write (write_target_hidden_kv, CommitKvProj).
//
// The block, a request's gamma query rows: the shared embedding repeated over the streams, the stages, the head of the
// streams in PyTorch, the norm and the rank's share of the target's head (forward, compute_base_logits).
//
// The sampling, a token at a time: the last token's row, its product with the rank's share of the vocabulary, the sum with the
// block's logits, the ranks' logits gathered, the noise, the draw and its broadcast, and the logits kept for the acceptance
// (dspark_draft_sampler.py; deepseek_v4_dspark.py _apply_step_logits_sharded). Taken as folded with sampling, which SGLang does
// while a gigabyte is free beside the logits it keeps.
//
// Not priced: the acceptance (accept_greedy_triton) and its broadcast, once a step.
func (f *deepseekV4Forward) dspark(g *model.Graph, kinds map[string]*model.LayerKind, wholeHead bool) error {
	const width = bf16Bytes
	sp := g.Speculator
	stack := sp.Stack.Expand()
	var project, keys, bias *model.Node
	if sp.ContextStack != nil {
		for _, id := range sp.ContextStack.Expand() {
			if k := kinds[id]; k != nil {
				project, keys = nodeOf(k, model.Op("GEMM"), "dspark_main_proj"), nodeOf(k, model.Op("GEMM"), "dspark_context_wkv")
			}
		}
	}
	for i := range sp.SequentialHead {
		if n := &sp.SequentialHead[i]; n.Role == "markov_w2" {
			bias = n
		}
	}
	if project == nil || keys == nil || bias == nil || len(stack) == 0 || keys.N%len(stack) != 0 || project.K%f.H != 0 {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4's DSpark drafter lacks its layers, its context projections or its Markov head")
	}
	from := len(*f.into)
	as := func(p plan.DraftPart) {
		for ; from < len(*f.into); from++ {
			(*f.into)[from].DraftPart = p
		}
	}
	captured, last, d, whole := project.K/f.H, len(stack)-1, keys.N/len(stack), f.hc*f.H
	fp8 := func(n *model.Node) error {
		r, format, err := f.linear(n)
		f.entry(0, plan.RoleLinear, r, plan.PrimitiveShape{N: n.N, K: n.K, Format: format}, false)
		return err
	}

	f.opens = false
	for range captured {
		if !f.rel.SplitHyperMix { // the layer left its post-mix to the next layer's launch
			f.entry(0, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: f.H, K: f.hc, M: shapeflag.HeadFinalPost}, false)
		}
		f.stream(0, rowAt, whole, whole*width, f.H*width, 1)
	}
	f.stream(0, rowAt, project.K, project.K*width, project.K*width, 0) // the layers side by side
	if err := fp8(project); err != nil {
		return err
	}
	f.stream(0, rowJIT, f.H, f.H*width, f.H*width, normOps)
	if err := fp8(keys); err != nil {
		return err
	}
	f.stream(0, rowAt, keys.N, keys.N*width, keys.N*width, 0)
	for range stack {
		f.stream(0, rowJIT, d, d*width, dsv4CacheBytes, dsv4StoreOps)
	}
	as(plan.DraftContext)

	att := cacheAttention(kinds[stack[0]])
	if att == nil {
		return fmt.Errorf("layer 6 (engine lowering): the drafter's kind %q lacks its attention", stack[0])
	}
	f.entry(0, plan.RoleSparseMetadata, rowTritonEW, plan.PrimitiveShape{Window: att.Window, M: 1, Heads: 1, KVHeads: f.rows}, false).Eager = true
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, !f.dp)
	f.stream(0, rowAt, whole, f.H*width, whole*width, 0)
	f.apartMix = true
	defer func() { f.apartMix = false }()
	for i, id := range stack {
		kind := kinds[id]
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): the drafter's layer %d kind %q is not in the graph", i, id)
		}
		if err := f.blockWith(i, kind, f.windowed); err != nil {
			return err
		}
	}
	if !f.dp {
		f.entry(last, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: f.H}, true)
	}
	f.entry(last, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: f.H, K: f.hc, M: shapeflag.HeadFinalPost}, false)
	f.stream(last, rowAt, whole, whole*width, f.H*width, 2*f.hc)
	f.stream(last, rowJIT, f.H, f.H*width, f.H*width, normOps)
	ranks := f.tp
	if f.dp && wholeHead {
		ranks = 1
	}
	own := (f.V + ranks - 1) / ranks
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: own, K: f.H, Format: bf16Format}, false)
	as(plan.DraftBlock)

	f.stream(last, rowAt, bias.K, bias.K*width, bias.K*width, 1)
	f.entry(last, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: own, K: bias.K, Format: bf16Format}, false)
	f.stream(last, rowTritonEW, own, 2*own*width, own*fp32Bytes, 1)
	if ranks > 1 {
		// fp32 logits from every rank, stated in the gather's bf16 elements.
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: f.V * fp32Bytes / width}, true)
	}
	f.stream(last, rowAt, f.V, 0, f.V*fp32Bytes, philoxOps)
	f.stream(last, rowTritonEW, f.V, 2*f.V*fp32Bytes, tokenBytes, sampleOps)
	if ranks > 1 {
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: ranks * tokenBytes / width}, true)
	}
	f.stream(last, rowAt, f.V, f.V*fp32Bytes, f.V*fp32Bytes, 0)
	f.stream(last, rowAt, f.V, f.V*fp32Bytes, f.V*width, 1)
	as(plan.DraftSequential)
	return nil
}

// windowed is a stage's attention (DSV DSparkAttention.forward), which reads its window alone: the query's projections, its norm
// and rotation beside the key's projection and cache write, on a stream of their own in a captured step of few rows; the
// attention; the inverse rotation; torch.einsum over bf16 weights, whatever the checkpoint's; and wo_b.
func (f *deepseekV4Forward) windowed(i int, kind *model.LayerKind) error {
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	att, qkv, qB, oA, oB := cacheAttention(kind), gemm("fused_wqa_wkv"), gemm("wq_b"), gemm("wo_a"), gemm("wo_b")
	if att == nil || qkv == nil || qB == nil || oA == nil || oB == nil || att.CompressRatio > 0 {
		return fmt.Errorf("layer 6 (engine lowering): the drafter's layer kind %q lacks its window attention or projections", kind.ID)
	}
	s, err := f.split(kind.ID, att, qB, oA)
	if err != nil {
		return err
	}
	d, q := att.HeadDim, s.heads*att.HeadDim
	latent := qkv.N - qB.K
	if latent != d {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q projects %d values to a latent query of %d and a key of %d", kind.ID, qkv.N, qB.K, d)
	}
	linear := func(n *model.Node, N, K int) error {
		r, format, err := f.linear(n)
		f.entry(i, plan.RoleLinear, r, plan.PrimitiveShape{N: N, K: K, Format: format}, false)
		return err
	}
	beside := func() {
		l := &(*f.into)[len(*f.into)-1]
		l.Stream, l.StreamMaxTokens = 1, f.streamMax
	}
	if err := linear(qkv, d, qkv.K); err != nil {
		return err
	}
	beside()
	f.stream(i, rowJIT, d, d*bf16Bytes, dsv4CacheBytes, dsv4StoreOps)
	beside()
	if err := linear(qkv, qB.K, qkv.K); err != nil {
		return err
	}
	f.entry(i, plan.RoleMLANorms, rowRMSNorm, plan.PrimitiveShape{N: qB.K}, false)
	if err := linear(qB, q, qB.K); err != nil {
		return err
	}
	f.stream(i, rowJIT, q, q*bf16Bytes, q*bf16Bytes, dsv4StoreOps)
	f.opens = true
	f.entry(i, plan.RoleSparseMLA, rowFlashMLA, plan.PrimitiveShape{Heads: s.padded, HeadDim: d, KVHeads: f.rows, Window: att.Window, N: dsv4CacheBytes}, false)
	f.stream(i, rowJIT, s.heads*dsv4Rope, s.heads*dsv4Rope*bf16Bytes, s.heads*dsv4Rope*bf16Bytes, dsv4RotateOps)
	out := s.groups * s.latent
	f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: out, K: s.heads / s.groups * d, Format: bf16Format}, false)
	f.stream(i, rowAt, out, out*bf16Bytes, out*bf16Bytes, 0) // einsum's rows made contiguous for wo_b
	return linear(oB, oB.N, out)
}
