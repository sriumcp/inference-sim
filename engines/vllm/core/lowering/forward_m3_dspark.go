// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// MiniMax-M3.1-Flash's DSpark drafter, by code analysis of vLLM 3b3ffc97. M3 is vllm/models/minimax_m3, SPEC
// vllm/v1/worker/gpu/spec_decode.
//
// The drafter drafts a block in one pass and then samples its tokens one after another:
//
//   - The context (SPEC/dflash/speculator.py _store_hidden_states and _precompute_context_kv): for every token the target
//     scheduled, the target's hidden states of five layers side by side, projected to one (a bf16 linear, whole on each rank),
//     normed, projected to every draft layer's keys and values at once (_make_mxfp8_context_kv_proj,
//     vllm/model_executor/models/qwen3_dflash.py) and written to their caches by one kernel (M3/common/ops/dspark_context_kv.py).
//   - The block (M3/common/dspark.py MiniMaxM3DSparkModel): one query row for each token to draft. A layer is a norm, one
//     projection, one kernel that norms and rotates the queries and keys and writes the block's keys and values, attention
//     both ways over the window before the block and the block, the output projection, and a dense MLP; the ranks' outputs are
//     added in launches of their own. Then the last norm and the target's head.
//   - The sampling (SPEC/dspark/speculator.py _sample_markov_chain): for each drafted token the row of the one before it and
//     its product with the vocabulary, both whole on each rank, and the token drawn. A probabilistic drafter adds the product
//     inside the draw (_fuse_markov_bias) and keeps its logits for the verification; a greedy one adds it before the argmax.
//
// The context runs inside the graph of a decode step (_prepare_graph_replay) and by itself in any other.
//
// The attention is FlashAttention: 3 on compute capability 9.0 and 4 on 10 (vllm/v1/attention/backends/fa_utils.py
// get_flash_attn_version). Automatic selection prefers it for a layer that attends both ways, which FlashInfer's does not
// run over a packed cache (vllm/platforms/cuda.py _get_backend_priorities, flashinfer.py _get_prefill_wrapper).

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// archM3DSpark is the drafter's architecture.
const archM3DSpark = "DSparkMiniMaxDraftModel"

// The CUDA-core and exponential-unit operations per logit of the draw (SPEC's sample/gumbel.py), those of the target's.
const m3DrawOps, m3DrawExps = 12, 2

// m3DraftAttention is the backend a stated speculative_config.attention_backend builds the drafter's layers with, read from
// vLLM's selector and the backend's own checks (vllm/v1/attention/backend.py validate_configuration, backends/flash_attn.py
// FlashAttentionBackend: head sizes up to 512, blocks of a multiple of 16, windows, attention both ways).
func m3DraftAttention(kinds []model.LayerKind, stated, field, capability string) ([]attnLayerKind, error) {
	if stated != backendFlashAttn {
		return nil, fmt.Errorf("%s %s for MiniMax-M3.1-Flash's drafter is not modelled: its layers attend both ways, which is lowered "+
			"on FLASH_ATTN alone (%s)", field, stated, attentionBackendIssue)
	}
	if capability != "9.0" && capability != "10.0" && capability != "10.3" {
		return nil, fmt.Errorf("%s %s for MiniMax-M3.1-Flash's drafter is lowered on compute capability 9.0, 10.0 and 10.3, not %q", field, stated, capability)
	}
	var out []attnLayerKind
	for _, k := range kinds {
		for i := range k.Nodes {
			if k.Nodes[i].ReadsEngineKV() {
				out = append(out, attnLayerKind{Drafter: true, Kind: k.ID, Stated: stated, Runs: backendFlashAttn, Auto: backendFlashAttn})
				break
			}
		}
	}
	return out, nil
}

// m3DraftContext states the drafter's passes, or refuses a drafter that is not lowered.
func m3DraftContext(f *forwardBuilder, p *plan.PoolPlan, draft *model.Graph) error {
	s := f.eng.Speculative
	if s == nil || s.Method != "dspark" || draft == nil || draft.Speculator == nil || draft.Speculator.ContextStack == nil || p.Drafts.Adaptive ||
		p.Drafts.Chain <= 0 || p.Drafts.BlockQueries != p.Drafts.Chain {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3.1-Flash's drafter is lowered for method dspark, one query row a drafted token and no adaptive verification")
	}
	p.Drafts.FirstPassRows, p.Drafts.PassRequests = "", plan.PassRequestsAll // vllmsettings.DraftPasses
	return nil
}

// m3DraftCache is the drafter's cache: its own dtype, or the target's (SpeculativeConfig.kv_cache_dtype).
func (f *forwardBuilder) m3DraftCache() (plan.Dtype, int, error) {
	stated := f.eng.Speculative.KVCacheDType
	if stated == "" {
		if stated = f.eng.CacheDType; stated == "nvfp4" {
			return "", 0, fmt.Errorf("layer 6 (engine lowering): the drafter has the target's nvfp4 cache where speculative_config.kv_cache_dtype " +
				"states none, and no vLLM backend attends both ways over it (FlashAttentionBackend.supports_kv_cache_dtype; " +
				"FlashInferImpl._get_prefill_wrapper raises, vllm/v1/attention/backends/flashinfer.py:1652-1656@3b3ffc97); state fp8")
		}
	}
	switch stated {
	case "fp8", "fp8_e4m3":
		return plan.DtypeFP8, 1, nil
	case "", "auto", "bfloat16":
		if !computeCapability10(f.arch) {
			return plan.DtypeBF16, bf16Bytes, nil
		}
	}
	return "", 0, fmt.Errorf("layer 6 (engine lowering): MiniMax-M3.1-Flash's drafter is lowered over an fp8 cache, or a bf16 one on compute capability 9.0, not kv_cache_dtype %q", stated)
}

// m3Drafter is the drafter's three parts.
func m3Drafter(f *forwardBuilder, p *plan.PoolPlan, draft *model.Graph) error {
	dtype, cached, err := f.m3DraftCache()
	if err != nil {
		return err
	}
	H, V, tp, part := draft.Global.HiddenSize, draft.Global.VocabSize, f.tp, plan.DraftContext
	entry := func(i int, role string, r forwardRow, s plan.PrimitiveShape, coll bool) {
		f.entry(i, role, r, s, coll, false)
		if l := f.last(); l != nil {
			l.DraftPart = part
		}
	}
	stream := func(i int, r forwardRow, elems, read, write, ops, exps int) {
		entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: elems, K: read, M: write, Heads: ops, KVHeads: exps}, false)
	}
	dense, attention := rowMarlinLinear, rowFA3
	if computeCapability10(f.arch) {
		dense, attention = rowCuteDSLLinear, rowFA4
	}
	for _, r := range []forwardRow{rowCustomAR, rowTritonEW, dense, attention, rowActAndMul, rowAten, rowCublas} {
		f.addBase(r)
	}
	var context *model.LayerKind
	if ids := draft.Speculator.ContextStack.Expand(); len(ids) == 1 {
		context = kindOf(draft, ids[0])
	}
	var bias *model.Node
	for j := range draft.Speculator.SequentialHead {
		if n := &draft.Speculator.SequentialHead[j]; n.Role == "markov_w2" {
			bias = n
		}
	}
	ids := draft.Speculator.Stack.Expand()
	if context == nil || bias == nil || len(ids) == 0 {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M3.1-Flash's drafter lacks its context projection, its layers or its sampling matrix")
	}
	layers := make([]*model.LayerKind, len(ids))
	for i, id := range ids {
		if layers[i] = kindOf(draft, id); layers[i] == nil || engineAttention(layers[i]) == nil {
			return fmt.Errorf("layer 6 (engine lowering): the drafter's layer kind %q is not in its graph or has no attention", id)
		}
	}
	first := engineAttention(layers[0])
	fc, kv := nodeOf(context, model.Op("GEMM"), "dspark_fc"), nodeOf(context, model.Op("GEMM"), "dspark_context_kv")
	if fc == nil || kv == nil || kv.N != 2*len(ids)*first.NumKVHeads*first.HeadDim || first.HeadDim != 128 {
		return fmt.Errorf("layer 6 (engine lowering): the drafter's context does not project the keys and values of its %d layers", len(ids))
	}
	// The context.
	all := 2 * len(ids) * max(first.NumKVHeads/tp, 1) * first.HeadDim // this rank's keys and values
	stream(0, rowAten, fc.K, fc.K*bf16Bytes, fc.K*bf16Bytes, 0, 0)    // torch.cat
	entry(0, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: fc.N, K: fc.K, Format: bf16Format}, false)
	stream(0, rowAten, H, H*bf16Bytes, H*bf16Bytes, 0, 0) // into the drafter's buffer
	stream(0, rowTritonEW, H, H*bf16Bytes, H*bf16Bytes, draftNormOps, 0)
	entry(0, plan.RoleLinear, dense, plan.PrimitiveShape{N: all, K: H, Format: mxfp8Format}, false)
	entry(0, plan.RoleTokenStream, rowLamportQK, plan.PrimitiveShape{N: all, K: all * bf16Bytes, M: all * cached, Heads: 8, KVHeads: 1}, false)
	// The block.
	part = plan.DraftBlock
	entry(0, plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: H}, true)
	reduce := func(i int) {
		if tp > 1 {
			entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: H}, true)
		}
	}
	norm := func(i, rows int) { // MiniMAXGemmaRMSNorm over rows of the residual and, after the first, the sub-block's output
		stream(i, rowTritonEW, H, rows*H*bf16Bytes, rows*H*bf16Bytes, draftNormOps, 0)
	}
	for i, kind := range layers {
		a, qkv, o, gu := engineAttention(kind), nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj"), nodeOf(kind, model.Op("GEMM"), "mlp_gate_up")
		if qkv == nil || o == nil || gu == nil || a.NumQHeads%tp != 0 || gu.N%(2*tp) != 0 || a.Window <= 0 {
			return fmt.Errorf("layer 6 (engine lowering): the drafter's layer kind %q lacks its windowed attention, its projections or its MLP, or does not shard over %d ranks", kind.ID, tp)
		}
		hq, hk, d := a.NumQHeads/tp, max(a.NumKVHeads/tp, 1), a.HeadDim
		norm(i, min(i+1, 2))
		w := (hq + 2*hk) * d
		entry(i, plan.RoleLinear, dense, plan.PrimitiveShape{N: w, K: H, Format: mxfp8Format}, false)
		entry(i, plan.RoleTokenStream, rowLamportQK, plan.PrimitiveShape{N: w, K: w * bf16Bytes, M: (hq*d + 2*hk*d) * cached, Heads: 8, KVHeads: 1}, false)
		entry(i, plan.RoleAttention, attention, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Window: a.Window, Dtype: dtype}, false)
		entry(i, plan.RoleLinear, dense, plan.PrimitiveShape{N: H, K: hq * d, Format: mxfp8Format}, false)
		reduce(i)
		norm(i, 2)
		entry(i, plan.RoleGatedMLP, dense, plan.PrimitiveShape{N: gu.N / 2 / tp, K: H, Format: mxfp8Format}, false)
		reduce(i)
	}
	last := len(layers) - 1
	norm(last, 2)
	entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: H, Format: bf16Format}, false)
	if tp > 1 {
		f.addBase(rowGather)
		entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true)
	}
	// The sampling.
	part = plan.DraftSequential
	stream(last, rowAten, bias.K, bias.K*bf16Bytes, bias.K*bf16Bytes, 0, 0)
	entry(last, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: V, K: bias.K, Format: bf16Format}, false)
	if f.eng.Speculative.Probabilistic {
		stream(last, rowTritonEW, V, 2*V*bf16Bytes, V*bf16Bytes, m3DrawOps, m3DrawExps)
	} else {
		stream(last, rowAten, V, 2*V*bf16Bytes, V*bf16Bytes, 1, 0)
		entry(last, plan.RoleGreedySampler, rowAten, plan.PrimitiveShape{N: V}, false)
	}
	return nil
}
