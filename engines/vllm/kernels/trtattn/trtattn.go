// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

// Package trtattn is Layer 4 for FlashInfer's TRT-LLM generated attention, which vLLM's FLASHINFER backend runs on
// compute capability 10: always for attention sinks, for a prefill on an unquantized cache, and for a decode on one of
// at most 256 tokens (vllm/utils/flashinfer.py:372-451 use_trtllm_attention, v0.22.0).
package trtattn

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The row of FlashInfer's attention wrappers; the generated kernels (fmhaSm100*) are among its members
// (engines/vllm/kernels/coverage.json).
const (
	Library = "flashinfer"
	Variant = "BatchPrefillWithPagedKVCacheWrapper[fa2]"
)

// Set is the row's rule.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{{Library: Library, Variant: Variant}: Rule}}
}

// Rule is the generated kernel for any attention problem. The native decode FlashInfer runs above 256 decode tokens
// is priced by it too, a stand-in.
func Rule(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemAttention {
		return dispatch.KernelChoice{}, fmt.Errorf("trtattn: problem kind %d", q.Desc.Kind)
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelTRTAttention}), nil
}
