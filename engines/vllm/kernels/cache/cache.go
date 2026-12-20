// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// vLLM's paged-cache write: reshape_and_cache_flash (csrc/cache_kernels.cu@3b3ffc97) has one
// kernel and no launch parameters to choose; its motif is the KV store.

// Package cache is vLLM's KV-cache write as a Layer 4 rule.
package cache

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// Set is the rule set of the reshape_and_cache_flash row (engines/vllm/kernel_impls_layered.json).
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		{Library: "vllm-csrc", Variant: "_C.reshape_and_cache_flash"}: rules.Fixed(motifs.KernelKVStore)}}
}
