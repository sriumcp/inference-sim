// Original to blis-vllm.

package lowering

import "testing"

// GIVEN the architectures of H100, B200 and B300 WHEN compute capability 10 is tested THEN both Blackwell parts, and no
// Hopper part, take the kernels vLLM selects by is_device_capability_family(100).
func TestComputeCapability10CoversBothBlackwellParts(t *testing.T) {
	for arch, want := range map[string]bool{"sm_90a": false, "sm_100a": true, "sm_103a": true, "sm_89": false} {
		if got := computeCapability10(arch); got != want {
			t.Errorf("%s: %v, want %v", arch, got, want)
		}
	}
}
