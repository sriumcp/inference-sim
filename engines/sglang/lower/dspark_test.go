// Original to blis-sglang.

package lower

import (
	"errors"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// GIVEN MiniMax-M3.1-Flash drafting with DSpark on one GPU and on four
// THEN on four its drafter's context projection is split by columns and gathered back whole, at two bytes for each of
// the 6144 hidden values (models/dspark_minimax.py:148-203@c4af57ff), its Markov bias covers this rank's share of the
// vocabulary (models/dspark.py:206-241), and one GPU gathers nothing.
func TestTheMiniMaxDSparkDraftersSplitsAreSGLangs(t *testing.T) {
	const block = "moe_runner_backend: flashinfer_trtllm_routed\nspeculative_algorithm: DSPARK\nspeculative_dspark_block_size: 7\n"
	for _, tp := range []int{1, 4} {
		low, err := Pool(PoolInput{Deployment: pool(t, tp, block), Model: catalogGraph(t, "minimax-m3.1-flash"),
			Draft: catalogGraph(t, "minimax-m3.1-flash-dspark"), Chip: chipFile(t, "b200")})
		if err != nil {
			t.Fatal(err)
		}
		gathered := 0
		for _, c := range low.Plan.Collectives.Added {
			if c.Section == plan.LayerSection(plan.DraftKindPrefix+"dspark_context") {
				gathered += c.BytesPerToken
			}
		}
		if want := map[int]int{1: 0, 4: 2 * 6144}[tp]; gathered != want {
			t.Errorf("tp %d: the context gathers %d bytes a token, want %d", tp, gathered, want)
		}
		split := 0
		for _, l := range low.Plan.Sharding {
			if l.TP == plan.TPColumn && (l.Section == plan.SectionDraftSeqHead || l.Section == plan.LayerSection(plan.DraftKindPrefix+"dspark_context")) {
				split++
			}
		}
		if split != 3 {
			t.Errorf("tp %d: %d of the context projection, the context keys and values, and the Markov bias are split by columns, want all 3", tp, split)
		}
	}
}

// FlashInfer ships the routed TRT-LLM experts kernel for Blackwell alone: a Hopper pool that names it is refused by
// that setting, and a Blackwell pool selects the experts apart from the kernel that runs them.
func TestRoutedTRTLLMExpertsRunOnBlackwellAlone(t *testing.T) {
	in := PoolInput{Deployment: pool(t, 4, "moe_runner_backend: flashinfer_trtllm_routed\n"), Model: catalogGraph(t, "minimax-m3.1-flash"), Chip: chipFile(t, "b200")}
	low, err := Pool(in)
	if err != nil {
		t.Fatal(err)
	}
	if low.Plan.MoE.Routing != plan.RoutingSeparate {
		t.Errorf("expert selection is %q, want its own launch", low.Plan.MoE.Routing)
	}
	in.Chip = h200(t)
	var nl *NotLowered
	if _, err := Pool(in); !errors.As(err, &nl) || !strings.Contains(nl.Name, "flashinfer_trtllm_routed") {
		t.Errorf("on h200: %v, want a refusal that names flashinfer_trtllm_routed", err)
	}
}
