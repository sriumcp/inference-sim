// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered core over GLM-4.6.

package cmd

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// GIVEN the bf16 checkpoint on eight H200 and on eight B200 as SGLang's nightly benchmark serves it
// WHEN decode batches grow and contexts lengthen, and prefill chunks grow
// THEN every step obeys the laws a step obeys on Nemotron, and takes less time on the newer device.
func TestSGLangLayeredGlm46StepLaws(t *testing.T) {
	var k []kernel.Kernel
	for _, name := range []string{"glm-4.6-bf16-h200-tp8-sglang.yaml", "glm-4.6-bf16-b200-tp8-sglang.yaml"} {
		t.Run(name, func(t *testing.T) { nemotronStepLaws(t, name) })
		_, _, l := sglangLayeredOf(t, name)
		k = append(k, l)
	}
	for _, b := range []kernel.Batch{decodeBatch(1, 8192), decodeBatch(16, 8192), prefillBatch(8192)} {
		if h, n := k[0].StepTime(b).Overlap, k[1].StepTime(b).Overlap; n >= h {
			t.Errorf("%d requests: %v on the B200, %v on the H200", len(b.Reqs), n, h)
		}
	}
}
