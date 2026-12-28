package latencykernel

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/load"
)

// GIVEN GLM-5 stored in NVFP4 and in FP8, over 4 and 8 ranks
// WHEN a rank's weights are counted
// THEN the scales of the 4-bit blocks are nearly a ninth of the NVFP4 weights, as most of them are 4-bit, halve with the ranks, stay
// inside Weights and out of Total's sum, and the FP8 checkpoint has none
func TestBlockScalesAreANinthOfFourBitWeights(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	at := func(model, parallel string) (weights, scales int64) {
		f := mustKernel(t, planCase(t, d, model, "b200", 1, parallel, nil)).FixedBytes()
		if f.Total()-f.Weights != f.ActivationPeak+f.CUDAGraph+f.EPLBRedundant+f.CommBuffers+f.NonTorchInBudget+f.EngineBuffers {
			t.Fatalf("%s: the total adds a part of the weights again", model)
		}
		return f.Weights, f.BlockScales
	}
	w4, s4 := at("glm-5-nvfp4", "tp: 4, pp: 1, dp: 1")
	if r := float64(s4) / float64(w4); r < 0.095 || r > 1./9 {
		t.Errorf("scales are %.4f of the weights, want just under a ninth", r)
	}
	if _, s8 := at("glm-5-nvfp4", "tp: 8, pp: 1, dp: 1"); s8 < s4*45/100 || s8 > s4*55/100 {
		t.Errorf("scales %d over 8 ranks, %d over 4", s8, s4)
	}
	if _, s := at("glm-5", "tp: 8, pp: 1, dp: 1"); s != 0 {
		t.Errorf("an FP8 checkpoint has %d bytes of NVFP4 scales", s)
	}
}
