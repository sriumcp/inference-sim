// Original to blis-sglang.

package lower

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// GIVEN the catalog graphs of GLM-4.6 and LongCat-Flash-Lite FP8
// WHEN SGLang's model facts are read from them
// THEN GLM-4.6 is Glm4MoeForCausalLM, glm4_moe, grouped-query (MHA), symmetric KV, bf16 with its fp32
// router (no method); LongCat is read as LongcatFlashForCausalLM (SGLang's config translation), type
// longcat_flash, MLA with asymmetric KV (head_dim 256, v_head_dim 128), block-fp8 [128, 128], not DSA.
// An fp32 node that is not the router is still an unread method, and refused.
func TestGlm46AndLongcatModelFactsAreSGLangs(t *testing.T) {
	f, err := ModelFactsOf(catalogGraph(t, "glm-4.6"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Architecture != "Glm4MoeForCausalLM" || f.ModelType != "glm4_moe" || f.AttentionArch != "MHA" || f.HasAsymmetricKV ||
		f.QuantMethod != nil || f.IsDeepseekDSA {
		t.Errorf("GLM-4.6 facts %+v", f)
	}
	f, err = ModelFactsOf(catalogGraph(t, "longcat-flash-lite-fp8"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Architecture != "LongcatFlashForCausalLM" || f.ModelType != "longcat_flash" || f.AttentionArch != "MLA" || !f.HasAsymmetricKV ||
		f.QuantMethod == nil || *f.QuantMethod != "fp8" || len(f.QuantWeightBlockSize) != 2 || f.QuantWeightBlockSize[0] != 128 || f.IsDeepseekDSA {
		t.Errorf("LongCat facts %+v", f)
	}
	g := catalogGraph(t, "glm-4.6")
	for i := range g.LayerKinds {
		for j := range g.LayerKinds[i].Nodes {
			if n := &g.LayerKinds[i].Nodes[j]; n.Role == "qkv_proj" {
				n.WeightDType = model.DTypeFP32
			}
		}
	}
	if _, err := ModelFactsOf(g); err == nil || !strings.Contains(err.Error(), "fp32") {
		t.Errorf("an fp32 qkv_proj on a bf16 graph: %v, want refused", err)
	}
}
