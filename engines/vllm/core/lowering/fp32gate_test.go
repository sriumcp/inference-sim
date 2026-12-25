// Original to blis-vllm.

package lowering

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// GIVEN a router gate that runs F.linear over fp32 weights
// WHEN VLLM_FLOAT32_MATMUL_PRECISION varies
// THEN unset is vLLM's default (highest), high and medium both allow TF32, which is another kernel, and a value vLLM
// refuses at startup is refused.
func TestTheGatesProductsFollowTheMatmulPrecision(t *testing.T) {
	gate := func(p string) (int, error) {
		return (&forwardBuilder{eng: vllmsettings.Settings{Float32MatmulPrecision: p}}).fp32LinearGate()
	}
	at := map[string]int{}
	for _, p := range []string{"", "highest", "high", "medium"} {
		v, err := gate(p)
		if err != nil {
			t.Fatalf("%q: %v", p, err)
		}
		at[p] = v
	}
	if at[""] != at["highest"] || at["high"] != at["medium"] || at["high"] == at["highest"] {
		t.Errorf("kernels by precision: %v", at)
	}
	for _, p := range []string{"HIGH", "tf32", "1"} {
		if _, err := gate(p); err == nil {
			t.Errorf("%q: accepted, want a refusal", p)
		}
	}
}
