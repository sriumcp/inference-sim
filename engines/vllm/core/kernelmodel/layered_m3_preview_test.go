// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// GIVEN MiniMax-M3's preview images of June 2026 and vLLM v0.24.0
// WHEN decodes and prefills are priced on B200 and on H200
// THEN on B200 both images, whose MXFP8 linears run FlashInfer's CUTLASS GEMM, take longer than v0.24.0 on a decode, whose few
// tokens still pay that GEMM's whole depth, and the first, which also runs Marlin's experts and scores a prefill's blocks in Triton, longer than the second; on H200, where all
// three run the same kernels, the first image takes v0.24.0's time.
func TestMiniMaxM3PreviewImagesRunTheirOwnKernels(t *testing.T) {
	steps := []kernel.Batch{m3Step(1), m3Step(64), m3Step(0, 8192), m3Step(16, 2048)}
	price := func(chip string, tp int, build string) []time.Duration {
		k := openEP(t, fmt.Sprintf(m3BreakDoc, chip, tp, "FULL_AND_PIECEWISE", ", vllm_build: "+build)).Kernel()
		var out []time.Duration
		for _, b := range steps {
			out = append(out, k.StepTime(b).NoOverlap)
		}
		return out
	}
	for _, tp := range []int{2, 4, 8} {
		first, second, release := price("b200", tp, "minimax-m3-0611"), price("b200", tp, "minimax-m3-0618"), price("b200", tp, "minimax-m3-v0.24")
		for i := range steps {
			decode := i < 2
			if first[i] <= second[i] || (decode && second[i] <= release[i]) {
				t.Errorf("tp%d step %d: first image %v, second %v, v0.24.0 %v", tp, i, first[i], second[i], release[i])
			}
		}
	}
	first, release := price("h200", 4, "minimax-m3-0611"), price("h200", 4, "minimax-m3-v0.24")
	for i := range steps {
		if first[i] != release[i] {
			t.Errorf("h200 step %d: first image %v, v0.24.0 %v", i, first[i], release[i])
		}
	}
}
