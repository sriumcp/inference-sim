// Original to blis-sglang.

package lower

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
)

// GIVEN a pool whose drafter takes one pass a token, one whose drafter drafts a block, and one that does not speculate
// WHEN each is lowered for the releases around the one that fused the work after a verify
// THEN the time of that eager work is asked for in the first pool alone, up to v0.5.21; afterwards the plan's own
// kernels are all of it.
func TestOnlyReleasesWithoutFusedCommitsSettleEagerly(t *testing.T) {
	const m3 = "moe_runner_backend: flashinfer_trtllm_routed\n"
	for _, c := range []struct {
		model, draft, args, build string
		want                      bool
	}{
		{"glm-5.2-fp8", "", eagleChain, "v0.5.18", true}, {"glm-5.2-fp8", "", eagleChain, "v0.5.21", true},
		{"glm-5.2-fp8", "", eagleChain, "v0.5.22", false}, {"glm-5.2-fp8", "", eagleChain, "v1.0.0", false},
		{"glm-5.2-fp8", "", "", "v0.5.21", false},
		{"minimax-m3.1-flash", "minimax-m3.1-flash-dspark", m3 + "speculative_algorithm: DSPARK\nspeculative_dspark_block_size: 7\n", "v0.5.21", false},
	} {
		tp, extra := 8, "mem_fraction_static: 0.85\n"
		if c.draft != "" {
			tp, extra = 4, ""
		}
		d := pool(t, tp, extra+c.args+"sglang_build: "+c.build+"\n")
		d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
		in := PoolInput{Deployment: d, Model: catalogGraph(t, c.model), Chip: chipFile(t, "b200")}
		if c.draft != "" {
			in.Draft = catalogGraph(t, c.draft)
		}
		l, err := Pool(in)
		if err != nil {
			t.Fatalf("%s %s: %v", c.model, c.build, err)
		}
		if got := l.Plan.Drafts.SettlesOnDevice; got != c.want {
			t.Errorf("%s %q on %s: settles eagerly %v, want %v", c.model, c.args, c.build, got, c.want)
		}
	}
}
