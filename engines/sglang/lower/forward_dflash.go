// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6). A DFlash2
// drafter's forward on the layered core, by code analysis of SGLang v1.0.0+c4af57ff93f3
// (python/sglang/srt/models/dflash.py, DFL below; speculative/dflash_worker_v2.py, DFW; dflash_utils.py).

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

const (
	convOps   = 4  // the grouped convolution's two taps: a product and a sum each, per element
	candidate = 12 // bytes of a gathered candidate: an fp32 score and a 64-bit id
	edgeOps   = 2  // a product and a sum per rank of the selector's codebooks
)

// dflash states the two parts of a step of g, a DFlash2 drafter, in f's fields for the ranks it shares with the target:
//   - the context, over every row the target ran (DFW _append_target_hidden_fused): the captured layers' hidden states
//     projected to one, its norm, and every draft layer's keys and values in one product, normed, rotated and stored;
//   - the block, one pass over a request's last token and its mask tokens (DFlashDecoderLayer.forward): in each layer a
//     convolution around the attention and one around the MLP, both of whose kernels one projection yields; then the
//     target's head over the masks, its best candidates gathered from the ranks and the path through their transitions
//     (DFlash2DraftModel, CandidateSelector), all inside the draft's graph.
//
// Taken as the TRT-LLM generation kernel: the block's attention, on whatever backend the drafter states. No public timing
// covers FlashAttention 4 at eight rows a request on compute capability 10, and both kernels read the window once a request.
func (f *deepseekForward) dflash(g *model.Graph, cache plan.Dtype) error {
	s, kinds := g.Speculator, map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	lack := func(what string) error {
		return fmt.Errorf("layer 6 (engine lowering): the DFlash drafter lacks %s", what)
	}
	if s == nil || s.ContextStack == nil || s.ContextStack.Layers() != 1 {
		return lack("its one context layer")
	}
	ctx := kinds[s.ContextStack.Expand()[0]]
	if ctx == nil {
		return lack("its context layer's kind")
	}
	fc, kv := nodeOf(ctx, model.Op("GEMM"), "dflash_fc"), nodeOf(ctx, model.Op("GEMM"), "dflash_context_kv")
	var project, codebooks *model.Node
	for i := range s.Head {
		switch n := &s.Head[i]; n.Role {
		case "selector_hidden_projection":
			project = n
		case "selector_codebooks":
			codebooks = n
		}
	}
	switch {
	case fc == nil || kv == nil || fc.N != kv.K || kv.N%f.tp != 0:
		return lack("its context projections, or they do not shard over the ranks")
	case project == nil || codebooks == nil || codebooks.RowsPerToken < 2:
		return lack("its candidate selector")
	}
	H, V, stack := fc.N, g.Global.VocabSize, s.Stack.Expand()
	last := len(stack) - 1
	stream := func(i, n, rd, wr, ops int) *plan.LoweredLayer {
		return f.entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops}, false)
	}
	dense := func(i, N, K int) *plan.LoweredLayer {
		return f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: N, K: K, Format: bf16Format}, false)
	}

	from, width := len(*f.into), kv.N/f.tp
	dense(0, fc.N, fc.K)
	stream(0, H, H*bf16Bytes, H*bf16Bytes, normOps)
	dense(0, width, kv.K)
	stream(0, width, width*bf16Bytes, width*cache.Bits()/8, normOps+streamOps)
	for i := from; i < len(*f.into); i++ {
		(*f.into)[i].DraftPart = plan.DraftContext
	}

	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: H}, false) // a whole copy on every rank
	for i, id := range stack {
		kind := kinds[id]
		if kind == nil {
			return lack("the kind of layer " + fmt.Sprint(i))
		}
		gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
		att, qkv, o, up, down := cacheAttention(kind), gemm("qkv_proj"), gemm("o_proj"), gemm("mlp_gate_up"), gemm("mlp_down")
		before, around := gemm("attention_conv_kernel_projection"), gemm("mlp_conv_kernel_projection")
		if att == nil || qkv == nil || o == nil || up == nil || down == nil || before == nil || around == nil ||
			qkv.N%f.tp != 0 || att.NumQHeads%f.tp != 0 || up.N%(2*f.tp) != 0 || down.K%f.tp != 0 {
			return lack(fmt.Sprintf("a projection of layer kind %q, or one does not shard over %d ranks", id, f.tp))
		}
		norm := func() { stream(i, H, 2*H*bf16Bytes, 2*H*bf16Bytes, normOps+1) } // the residual's sum, then the norm
		conv := func(n *model.Node) { stream(i, H, (H+n.N/2)*bf16Bytes, H*bf16Bytes, convOps) }
		norm()
		dense(i, before.N, before.K)
		conv(before)
		dense(i, qkv.N/f.tp, qkv.K)
		stream(i, qkv.N/f.tp, qkv.N/f.tp*bf16Bytes, qkv.N/f.tp*bf16Bytes, normOps+streamOps)
		f.entry(i, plan.RoleAttention, rowTRTAttention, plan.PrimitiveShape{Heads: att.NumQHeads / f.tp, KVHeads: max(att.NumKVHeads/f.tp, 1), HeadDim: att.HeadDim, Window: att.Window, Dtype: cache}, false)
		dense(i, o.N, o.K/f.tp)
		f.entry(i, plan.RoleAllReduce, f.arRow, plan.PrimitiveShape{N: H}, true)
		conv(before)
		norm()
		dense(i, around.N, around.K)
		conv(around)
		dense(i, up.N/f.tp, up.K)
		stream(i, up.N/2/f.tp, up.N/f.tp*bf16Bytes, up.N/2/f.tp*bf16Bytes, streamOps)
		dense(i, down.N, down.K/f.tp)
		f.entry(i, plan.RoleAllReduce, f.arRow, plan.PrimitiveShape{N: H}, true)
		conv(around)
	}
	stream(last, H, 2*H*bf16Bytes, H*bf16Bytes, normOps+1)

	k := codebooks.RowsPerToken / 2 // a row of each codebook a candidate
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / f.tp, K: H, Format: bf16Format}, false)
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: V / f.tp}, false) // the radix top-k reads the rank's logits
	if f.tp > 1 {
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: f.tp * k * candidate / bf16Bytes}, true)
	}
	dense(last, project.N, project.K)
	stream(last, k*k*project.N, codebooks.OutBytesPerToken+k*fp32Bytes, k*k*fp32Bytes, edgeOps)
	stream(last, k*k, k*k*fp32Bytes, k*fp32Bytes, streamOps) // the walk
	return nil
}
