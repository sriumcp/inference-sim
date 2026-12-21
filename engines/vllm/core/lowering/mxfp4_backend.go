// Original to blis-vllm. The MXFP4 MoE backend selection of the pin (oracle/mxfp4.py, humming/priority.py@3b3ffc97).

package lowering

import (
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// The MXFP4 MoE backend vLLM selects at 3b3ffc97, in map_mxfp4_backend's words
// (vllm/model_executor/layers/fused_moe/oracle/mxfp4.py:408-459).
const (
	mxfp4Triton  = "triton"
	mxfp4Marlin  = "marlin"
	mxfp4Humming = "humming"
)

// mxfp4Mapped are the moe_backend values map_mxfp4_backend accepts (oracle/mxfp4.py:420-455) that
// this lowering names; any other stated value is left unresolved here (another kernel, or a
// path another rule of the lowering owns, such as the mega-MoE kernels).
var mxfp4Mapped = map[string]bool{mxfp4Triton: true, mxfp4Marlin: true, mxfp4Humming: true, "triton_unfused": true,
	"deep_gemm": true, "flashinfer_cutlass": true, "flashinfer_cutlass_afp8": true}

// selectMXFP4Backend is the law of the pin's MXFP4 backend choice for a compute capability major, as
// the experts' method resolves it (a pure function, so the table test reads it against the cited lines).
//
//   - A stated moe_backend that map_mxfp4_backend names is that backend (select_mxfp4_moe_backend
//     :803-834; select_deepseek_v4_mxfp4_moe_backend :913-940).
//   - "auto" (or unstated) takes the first supported entry of the priority list. On compute capability 9
//     (priority.py:9,23: Humming outranks Marlin only at 90; prioritize_humming moves it ahead of Marlin):
//     gpt-oss (_get_priority_backends_for_gpt_oss :460-498) reaches TRITON, the OAI kernels, before Marlin
//     and Humming (the OAI gate admits SM90); DeepSeek-V4 (_get_priority_backends :501-526) has
//     TRT-LLM MXFP8 and DeepGEMM MXFP4 (SM100/SM120 only), then Humming (fused_humming_moe.py:561-567
//     admits capability 7.5 and up), then Marlin.
//   - Any other capability is not resolved here: "" (the Blackwell paths are trtllmMXFP4Experts').
func selectMXFP4Backend(deepseekV4 bool, major int, stated string) string {
	b := strings.ReplaceAll(strings.ToLower(stated), "-", "_")
	if b != "" && b != "auto" {
		if mxfp4Mapped[b] {
			return b
		}
		return ""
	}
	if major != 9 {
		return ""
	}
	if deepseekV4 {
		return mxfp4Humming
	}
	return mxfp4Triton
}

// mxfp4Experts names the MXFP4 backend a gpt-oss or DeepSeek-V4 model's routed experts run on at
// compute capability 9, the plan's Experts kernel in the backend's word; "" where it does not apply.
func mxfp4Experts(g *model.Graph, c *lowerContext, stated string) string {
	major, _ := capability(c.chip)
	v4 := deepseekV4Family(g)
	if major != 9 || !v4 && g.Global.Architecture != "GptOssForCausalLM" || stackRoutedExperts(g) == 0 {
		return ""
	}
	found := false
	for _, lk := range stackKinds(g.LayerKinds, g.Stack) {
		for _, n := range lk.Nodes {
			if n.Op != model.OpGroupedGEMM || n.TopK <= 0 || n.IsSharedExpert() {
				continue
			}
			d := n.WeightDType
			if d == "" {
				d = g.Global.WeightDType
			}
			if d != model.DTypeMXFP4 {
				return ""
			}
			found = true
		}
	}
	if !found {
		return ""
	}
	return selectMXFP4Backend(v4, major, stated)
}

// mxfp4Library is the backend the plan states for the routed experts, "" when it states none.
func mxfp4Library(k plan.KernelImpl) string {
	if k.Variant != "" {
		return ""
	}
	return k.Library
}
