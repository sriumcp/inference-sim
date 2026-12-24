package lower

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts"
)

// GLM-5.3-Flash lowers: its facts are the ones models/glm5_next.py and configs/glm5_next.py state, and its Kimi delta
// attention state is KimiLinearStateShape's (configs/mamba_utils.py:323-367@c4af57ff).
func TestGlm5NextFactsAndState(t *testing.T) {
	g, err := contracts.LoadModelGraph("../../../substrate/catalog/models/glm-5.3-flash/graph.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f, err := ModelFactsOf(g)
	if err != nil {
		t.Fatal(err)
	}
	if !f.IsDeepseekDSA || f.DSAIndexKpool == nil || *f.DSAIndexKpool != 4 || !f.UsesKDAAttention || f.HasAsymmetricKV || f.AttentionArch != "MLA" {
		t.Errorf("facts %+v", f)
	}
	for _, tp := range []int{1, 2, 4, 8} {
		// 34 layers: a window of 3 rows of q, k and v (8192 each) in bf16, and 64 heads of 128 x 128 fp32.
		want := int64(34*(3*8192*3*2+64*128*128*4)) / int64(tp)
		if got, err := StatePerRequestBytes(g, tp, nil); err != nil || got != want {
			t.Errorf("tp %d: state %d (%v), want %d", tp, got, err, want)
		}
	}
	for role, want := range map[string]string{"kda_q_proj": "column", "kda_f_a_proj": "replicated", "kda_o_proj": "row", "hc_attn_fn": "replicated"} {
		if got := decoderTPByArch[g.Global.Architecture]["GEMM/"+role]; string(got) != want {
			t.Errorf("%s: %q, want %q", role, got, want)
		}
	}
}
