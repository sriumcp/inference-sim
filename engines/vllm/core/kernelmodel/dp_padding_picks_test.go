// Original to blis-vllm.

package kernelmodel

import (
	"strings"
	"testing"
)

// m3DP is MiniMax-M3 on eight data-parallel ranks whose graphs hold 2,048 tokens.
func m3DP(t *testing.T, chip, model, build string) *Model {
	t.Helper()
	doc := m3BuildDoc(chip, build, ", max_cudagraph_capture_size: 2048", true)
	doc = strings.Replace(strings.Replace(doc, "tp: 8", "tp: 1", 1), "dp: 1", "dp: 8", 1)
	return openEP(t, strings.Replace(doc, "minimax-m3-mxfp8", model, 1))
}

// GIVEN MiniMax-M3 on eight data-parallel ranks in the builds that send padding rows to the experts
// WHEN one rank prefills beside seven that decode a token each, so that these are padded to its width, and when all eight prefill
// THEN the padded step takes longer although it holds fewer real tokens, since every padding row picks the same experts and one
// rank runs them; it takes the FP8 image longest, whose experts give those rows to the first rank's experts, less the NVFP4 one,
// whose router lets the bias choose; and no longer the image whose experts multiply a buffer of one size whatever the routing.
func TestPaddingRowsCrowdOneRanksExperts(t *testing.T) {
	step := func(m *Model, others []ReqShape) float64 {
		ranks := [][]ReqShape{prefills(1, 1024)}
		for len(ranks) < 8 {
			ranks = append(ranks, others)
		}
		most := int64(0)
		for _, d := range m.StepTimesAcrossDPOfStep(ranks, false) {
			most = max(most, d)
		}
		return float64(most)
	}
	for _, chip := range []string{"b200", "b300"} {
		excess := func(model, build string) float64 {
			m := m3DP(t, chip, model, build)
			return step(m, prefills(1, 1))/step(m, prefills(1, 1024)) - 1
		}
		first, biased := excess("minimax-m3-mxfp8", "minimax-m3-0618"), excess("minimax-m3-nvfp4", "minimax-m3-0618")
		whole := excess("minimax-m3-mxfp8", "minimax-m3-0611")
		if first <= biased || biased <= 0 {
			t.Errorf("%s: padding adds %.3f to an FP8 step and %.3f to an NVFP4 one", chip, first, biased)
		}
		if first < 0.2 {
			t.Errorf("%s: padding adds only %.3f to an FP8 step", chip, first)
		}
		if whole > 1e-3 {
			t.Errorf("%s: padding adds %.3f where the experts run their whole buffer", chip, whole)
		}
	}
}
