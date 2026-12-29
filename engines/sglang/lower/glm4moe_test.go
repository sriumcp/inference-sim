// Original to blis-sglang.

package lower

import (
	"reflect"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

// GIVEN GLM-4.6 in bf16 on eight H200 and on eight B200 as SGLang's nightly benchmark serves it
// WHEN its forward is lowered
// THEN every layer attends once on the device's own backend, with 12 query heads and one key head a rank; the 89 routed
// layers each run one gate over fp32 weights in TF32, one experts entry (Triton's on Hopper after SGLang's top-k, TRT-LLM's
// on Blackwell with the choice inside) and the shared expert beside them in a captured decode, whose output is added after
// both; the three dense layers run their MLP alone; and the ranks' sums are normed twice a layer and once at the end.
func TestGlm46ForwardOnHopperAndBlackwell(t *testing.T) {
	for _, c := range []struct {
		chip               string
		attention, experts forwardRow
		routing            plan.MoERouting
	}{{"h200", rowFA3GQA, rowTritonMoE, plan.RoutingSeparate}, {"b200", rowTRTAttention, rowTRTExperts, plan.RoutingFused}} {
		p, err := layeredForward(t, "glm-4.6", c.chip, 8, "trust_remote_code: true\n")
		if err != nil {
			t.Fatal(err)
		}
		if p.MoE.Routing != c.routing {
			t.Errorf("%s: routing %q, want %q", c.chip, p.MoE.Routing, c.routing)
		}
		n := map[string]int{}
		apart := false
		for _, l := range p.Forward {
			switch l.Role {
			case plan.RoleAttention:
				if l.KernelImpl.Variant == c.attention.variant && l.Shape.Heads == 12 && l.Shape.KVHeads == 1 {
					n["attention"]++
				}
			case plan.RoleExperts:
				if l.KernelImpl.Variant == c.experts.variant && l.Shape.Format == bf16Format && l.Shape.N == 192 {
					n["experts"]++
				}
			case plan.RoleGateFP32:
				if l.Shape.Heads == shapeflag.AboveLinearTF32 && l.Shape.N == 160 && l.Join {
					n["gate"]++
				}
			case plan.RoleGatedMLP:
				apart = l.Shape.M > 0
				n[map[bool]string{true: "shared", false: "dense"}[apart]]++
			case plan.RoleAllReduceNorm:
				n["norm"]++
			}
			if apart && l.Role != plan.RoleGatedMLP {
				if !l.Join || l.Role != plan.RoleTokenStream {
					t.Errorf("%s layer %d: %s follows the shared expert without waiting for both streams", c.chip, l.Layer, l.Role)
				}
				apart = false
			}
		}
		if want := map[string]int{"attention": 92, "experts": 89, "gate": 89, "shared": 89, "dense": 3, "norm": 2*92 + 1}; !reflect.DeepEqual(n, want) {
			t.Errorf("%s: %v, want %v", c.chip, n, want)
		}
	}
}

// GIVEN settings whose code was not read for this model WHEN its forward is lowered THEN each is refused by name.
func TestGlm46ForwardRefusesWhatWasNotRead(t *testing.T) {
	for _, c := range []struct{ chip, block, want string }{
		{"b200", "kv_cache_dtype: fp8_e4m3\n", "bf16 cache"},
		{"b200", "moe_runner_backend: flashinfer_cutlass\n", "moe_runner_backend=flashinfer_cutlass"},
		{"b200", "moe_runner_backend: triton\n", "moe_runner_backend triton"},
		{"h200", "attention_backend: triton\n", "attention backend"},
		{"h200", "speculative_algorithm: EAGLE\nspeculative_num_steps: 3\nspeculative_eagle_topk: 1\nspeculative_num_draft_tokens: 4\n", "speculative_algorithm=EAGLE"},
	} {
		if _, err := layeredForward(t, "glm-4.6", c.chip, 8, c.block); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s with %q: err %v, want a refusal naming %q", c.chip, c.block, err, c.want)
		}
	}
}
