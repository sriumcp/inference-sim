// Original to blis-sglang.

package lower

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// draftContextGather is the all-gather that rebuilds a row of the MiniMax drafter's context after its column-parallel
// fc (MultimemAllGatherer over the hidden width in bfloat16, models/dspark_minimax.py:148-164, 197-203@c4af57ff). The
// graph states no node for it: vLLM's fc is replicated.
func draftContextGather(draft *model.Graph, attnTP int) []plan.AddedCollective {
	if draft == nil || attnTP <= 1 || draft.Global.Architecture != "DSparkMiniMaxDraftModel" {
		return nil
	}
	return []plan.AddedCollective{{Section: plan.LayerSection(plan.DraftKindPrefix + "dspark_context"), Op: string(model.OpAllGather),
		BytesPerToken: 2 * draft.Global.HiddenSize}}
}
