// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// eagle3Context is what an EAGLE-3 drafter adds to the target's pass: the projection of the target's auxiliary hidden
// states to one (combine_hidden_states, a replicated linear run eagerly over the step's rows, target_dependent_ar/
// speculator.py propose@3b3ffc97), and the statement of which rows the drafter's first pass runs over.
func eagle3Context(f *forwardBuilder, p *plan.PoolPlan, draft *model.Graph, last int) error {
	s := f.eng.Speculative
	if s == nil || s.Method != "eagle3" || draft == nil || draft.Global.Architecture != "LlamaForCausalLMEagle3" || draft.Speculator == nil ||
		p.Drafts.Chain <= 0 || p.Drafts.Adaptive || draft.Speculator.ContextStack == nil {
		return fmt.Errorf("layer 6 (engine lowering): under speculative decoding the layered forward is lowered for a chain of an EAGLE-3 Llama drafter in a checkpoint of its own")
	}
	p.Drafts.FirstPassRows, p.Drafts.PassRequests = plan.FirstPassScheduled, plan.PassRequestsAll // vllmsettings.DraftPasses
	for _, id := range draft.Speculator.ContextStack.Expand() {
		kind := kindOf(draft, id)
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): the drafter's context kind %q is not in its graph", id)
		}
		for j := range kind.Nodes {
			switch n := &kind.Nodes[j]; n.Op {
			case model.Op("GEMM"):
				f.entry(last, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: n.N, K: n.K, Format: bf16Format}, false, true)
			case model.Op("Elementwise"):
				f.entry(last, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: n.BytesPerToken / 4, K: n.BytesPerToken / 2, M: n.BytesPerToken / 2, Heads: draftNormOps}, false, true)
			default:
				return fmt.Errorf("layer 6 (engine lowering): the drafter's context node %s is not lowered", n.Op)
			}
		}
	}
	return nil
}

// draftNormOps is an RMSNorm's CUDA-core operations per element (square, sum, scale, weight, add).
const draftNormOps = 5

// eagle3Drafter is one pass of Eagle3LlamaForCausalLM (model_executor/models/llama_eagle3.py@3b3ffc97) in bf16: the
// embedding, the two input norms and their concatenation, each Llama layer (attention over a bf16 cache, the gated MLP, the
// two all-reduces), the final norm, the head over the sampled rows and the drafted token.
func eagle3Drafter(f *forwardBuilder, draft *model.Graph) error {
	H, V, tp := draft.Global.HiddenSize, draft.Global.VocabSize, f.tp
	att := f.draftAttention()
	f.addBase(att)
	f.entry(0, plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: H}, true, false)
	norm := func(i int) {
		f.entry(i, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: H, K: 2 * H, M: 2 * H, Heads: draftNormOps}, false, false)
	}
	norm(0)
	norm(0)
	f.entry(0, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: 2 * H, K: 4 * H, M: 4 * H, Heads: 1}, false, false)
	ids := draft.Speculator.Stack.Expand()
	for i, id := range ids {
		kind := kindOf(draft, id)
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): the drafter's layer %d kind %q is not in its graph", i, id)
		}
		a, qkv, o, gu, down := nodeOf(kind, model.Op("Attention"), ""), nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj"),
			nodeOf(kind, model.Op("GEMM"), "mlp_gate_up"), nodeOf(kind, model.Op("GEMM"), "mlp_down")
		if a == nil || qkv == nil || o == nil || gu == nil || down == nil || a.NumQHeads%tp != 0 || gu.N%(2*tp) != 0 {
			return fmt.Errorf("layer 6 (engine lowering): the drafter's layer kind %q is not a Llama layer over %d ranks", id, tp)
		}
		hq, hk, d := a.NumQHeads/tp, max(a.NumKVHeads/tp, 1), a.HeadDim
		f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: (hq + 2*hk) * d, K: qkv.K, Format: bf16Format}, false, false)
		f.entry(i, plan.RoleRotary, rowInductor, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d}, false, false)
		f.entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: bf16Format}, false, false)
		f.entry(i, plan.RoleAttention, att, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Dtype: plan.DtypeBF16}, false, false)
		f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: hq * d, Format: bf16Format}, false, false)
		f.entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: H}, true, false)
		f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: gu.N / tp, K: H, Format: bf16Format}, false, false)
		w := gu.N / 2 / tp
		f.entry(i, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: w, K: 4 * w, M: 2 * w, Heads: 2, KVHeads: 1}, false, false)
		f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: w, Format: bf16Format}, false, false)
		f.entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: H}, true, false)
	}
	last := len(ids) - 1
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: H, Format: bf16Format}, false, false)
	if tp > 1 {
		f.addBase(rowGather)
		f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true, false)
	}
	f.entry(last, plan.RoleSampler, rowTritonEW, plan.PrimitiveShape{N: V}, false, false)
	return nil
}

// draftAttention is the drafter's attention row: speculative_config.attention_backend where stated (flash attention),
// else the platform's default over a bf16 cache.
func (f *forwardBuilder) draftAttention() forwardRow {
	if b, err := parseAttentionBackend(f.eng.Speculative.AttentionBackend); err == nil && b != "" && b != backendFlashInfer {
		return rowFA3
	}
	if computeCapability10(f.arch) {
		return rowTRTAttn
	}
	return rowFA3
}

func kindOf(g *model.Graph, id string) *model.LayerKind {
	for i := range g.LayerKinds {
		if g.LayerKinds[i].ID == id {
			return &g.LayerKinds[i]
		}
	}
	return nil
}
