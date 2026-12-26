// Original to blis-vllm.

package kernelmodel

import "testing"

// GIVEN DeepSeek-V4-Pro on MegaMoE over eight data-parallel ranks, on vLLM v0.22 to v0.26 and on the pin
// WHEN one rank prefills beside seven that decode a token each, and when every rank decodes the same batch
// THEN the older releases, whose lighter ranks send their padding rows through the experts, take longer on the uneven step, as
// long as if those ranks' rows were real tokens; and both take the same time on the even one, which has no padding.
func TestDSV4PaddingReachesTheExpertsUpToV026(t *testing.T) {
	const dp8 = "tp: 1, pp: 1, dp: 8, enable_expert_parallel: true"
	slowest := func(m *Model, ranks [][]ReqShape) int64 {
		var most int64
		for _, d := range m.StepTimesAcrossDPOfStep(ranks, false) {
			most = max(most, d)
		}
		return most
	}
	ranks := func(first, other []ReqShape) [][]ReqShape {
		out := [][]ReqShape{first}
		for len(out) < 8 {
			out = append(out, other)
		}
		return out
	}
	for _, hw := range []string{"b200", "b300"} {
		old := openDSV4(t, draftDoc("deepseek-v4-pro", hw, dp8, ", moe_backend: deep_gemm_mega_moe, vllm_build: deepseek-v4-v0.26"))
		pin := openDSV4(t, draftDoc("deepseek-v4-pro", hw, dp8, ", moe_backend: deep_gemm_mega_moe"))
		one, full := prefills(1, 1), prefills(1, 512)
		uneven, even := ranks(full, one), ranks(one, one)
		if o, p := slowest(old, uneven), slowest(pin, uneven); o <= p {
			t.Errorf("%s: an uneven step takes %d ticks up to v0.26, %d at the pin", hw, o, p)
		}
		if o, p := slowest(old, uneven), slowest(old, ranks(full, full)); o != p {
			t.Errorf("%s: up to v0.26 an uneven step takes %d ticks, one of full ranks %d", hw, o, p)
		}
		if o, p := slowest(old, even), slowest(pin, even); o != p {
			t.Errorf("%s: an even step takes %d ticks up to v0.26, %d at the pin", hw, o, p)
		}
	}
}
