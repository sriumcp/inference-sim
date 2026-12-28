// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// The GLM-5 family's built-in draft layer at vLLM 3b3ffc97 (vllm/models/deepseek_v32/nvidia/mtp.py DeepseekV32MTP, driven by
// v1/worker/gpu/spec_decode/{mtp,target_dependent_ar,autoregressive}/speculator.py):
//
//   - The one layer runs once a drafted token. Its first pass runs over every token the target scheduled, padding included, and
//     replays what the target's step replays; each later pass runs one token a request, in a graph of its own whatever the
//     target's step was (init_cudagraph_manager: the draft decodes' mode is FULL_DECODE_ONLY), all of them captured as one.
//   - It is a decoder layer of the target's kind with an indexer. Its tokens and its prompts' attention are never split over
//     the ranks (model.py:80, attention.py shardq_eligible).
//   - Where the checkpoint says so (index_share_for_mtp_iteration), the passes after the first read the rows of the cache that
//     the first chose for the request's last token: no projection of the index, no score, no choice.
//
// Not stated: the gather of those rows to the front of their buffer (compact_topk_indices, 8 KB a request once a step), and
// the step's bookkeeping kernels over one value a request.

// glmDraftContext states the drafter's passes and the copy of the target's hidden states to its input buffer, or refuses a
// drafter that is not the checkpoint's own layer.
func glmDraftContext(f *forwardBuilder, p *plan.PoolPlan, g *model.Graph) error {
	s := f.eng.Speculative
	if s == nil || s.Method != "mtp" || g.Speculator == nil || g.Speculator.Method != "mtp" || p.Drafts.Chain <= 0 || p.Drafts.Adaptive ||
		len(g.Speculator.Stack.Expand()) != 1 {
		return fmt.Errorf("layer 6 (engine lowering): under speculative decoding " + glmFamily + " layered forward is lowered for a chain of the checkpoint's own draft layer (method mtp)")
	}
	p.Drafts.FirstPassRows, p.Drafts.PassRequests = plan.FirstPassScheduled, plan.PassRequestsAll // vllmsettings.DraftPasses
	p.Drafts.LaterPassesCaptured = p.Graphs.Decode == plan.LaunchGraph
	f.entry(len(g.Stack.Expand())-1, plan.RoleTokenStream, rowAten, cloneShape(f.H), false, true)
	return nil
}

// glmSharesChoice is index_share_for_mtp_iteration. The graph does not carry it. The checkpoints that state it are those whose
// target layers share their choices too, which the graph states as layers without an indexer.
func glmSharesChoice(g *model.Graph) bool {
	for _, id := range g.Stack.Expand() {
		if k := kindOf(g, id); k != nil && roleNode(k, "block_index_scores") == nil {
			return true
		}
	}
	return false
}

// glmDrafter is one pass of the draft layer, with its head and the drafted token.
func glmDrafter(f *forwardBuilder, g *model.Graph) error {
	kind := kindOf(g, g.Speculator.Stack.Expand()[0])
	if kind == nil {
		return fmt.Errorf("layer 6 (engine lowering): the draft layer's kind is not in the graph")
	}
	eh, att := roleNode(kind, "mtp_eh_proj"), attentionNode(kind)
	if eh == nil || eh.K != 2*f.H || att == nil || roleNode(kind, "block_index_scores") == nil {
		return fmt.Errorf("layer 6 (engine lowering): "+glmFamily+" draft layer kind %q lacks its input projection or its indexer", kind.ID)
	}
	row, _, err := f.glmAttention()
	if err != nil {
		return err
	}
	H, V := f.H, g.Global.VocabSize
	b := &glmBlock{f: f, draft: true, firstPass: plan.StepWhen{FirstPass: glmSharesChoice(g)}}
	b.schedule(row, att.IndexTopK, 0)
	b.entry(plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: H}, true)
	b.stream(rowTritonEW, 2*H, 2*H*bf16Bytes, 2*H*bf16Bytes, rmsNormOps) // fused_eh_norm: both inputs' norms, side by side
	b.entry(plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: eh.N, K: eh.K, Format: bf16Format}, false)
	if err := b.layer(kind); err != nil {
		return err
	}
	b.boundary() // the final norm; the head reads its output, and so does the next pass
	b.entry(plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / f.tp, K: H, Format: bf16Format}, false)
	f.addBase(rowGather)
	b.entry(plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true)
	b.entry(plan.RoleSampler, rowTritonEW, plan.PrimitiveShape{N: V}, false)
	return nil
}
