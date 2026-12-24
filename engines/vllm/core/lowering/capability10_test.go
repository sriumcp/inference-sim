// Original to blis-vllm.

package lowering

import (
	"slices"
	"testing"
)

// GIVEN the architectures of H100, B200 and B300 WHEN compute capability 10 is tested THEN both Blackwell parts, and no
// Hopper part, take the kernels vLLM selects by is_device_capability_family(100).
func TestComputeCapability10CoversBothBlackwellParts(t *testing.T) {
	for arch, want := range map[string]bool{"sm_90a": false, "sm_100a": true, "sm_103a": true, "sm_89": false} {
		if got := computeCapability10(arch); got != want {
			t.Errorf("%s: %v, want %v", arch, got, want)
		}
	}
}

// GIVEN vLLM v0.17.0's Triton experts under expert parallelism on Blackwell WHEN their activation is lowered as two launches
// THEN the forward names the row of the first one, _C.act_and_mul, which the operators price on its own.
func TestUntunedTritonExpertsNameTheActivationRow(t *testing.T) {
	f := &forwardBuilder{arch: "sm_100a", ep: 2}
	mode, err := f.tritonActQuant(rowTritonMoE)
	if err != nil || mode != tritonUntuned {
		t.Fatalf("mode %d, %v; want %d", mode, err, tritonUntuned)
	}
	if !slices.Contains(f.base, rowActAndMul) {
		t.Errorf("rows %v lack %v", f.base, rowActAndMul)
	}
}
