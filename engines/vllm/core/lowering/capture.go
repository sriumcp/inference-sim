// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lowering

import (
	"slices"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/substrate/contracts/enginefacts"
)

// firstModelRunner is whether build is a release that serves its model with vLLM's first model runner, where the pin
// serves it with the second: up to v0.27.0 DeepseekV4ForCausalLM is not among DEFAULT_V2_MODEL_RUNNER_ARCHITECTURES
// (vllm/config/vllm.py), and a mixture of experts gets the second runner only by that list.
func firstModelRunner(build string) bool {
	switch build {
	case engineconfig.BuildDeepSeekV4v020, engineconfig.BuildDeepSeekV4v021, engineconfig.BuildDeepSeekV4v022, engineconfig.BuildDeepSeekV4v023, engineconfig.BuildDeepSeekV4v025, engineconfig.BuildDeepSeekV4v026:
		return true
	}
	return false
}

// roundedCapture is the first model runner's captured sizes under speculation: each rounded up to a multiple of the
// tokens a verify brings a request, those above the maximum dropped (adjust_cudagraph_sizes_for_spec_decode,
// vllm/config/compilation.py at v0.20.0 to v0.27.0).
func roundedCapture(c enginefacts.CUDAGraphCapture, width int) enginefacts.CUDAGraphCapture {
	var sizes []int
	for _, n := range c.Sizes {
		if r := (n + width - 1) / width * width; r <= c.Max {
			sizes = append(sizes, r)
		}
	}
	if len(sizes) == 0 {
		if width > c.Max {
			return c
		}
		sizes = []int{width}
	}
	slices.Sort(sizes)
	c.Sizes = slices.Compact(sizes)
	c.Max = c.Sizes[len(c.Sizes)-1]
	return c
}
