// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.3, Layer 3).

package moe

// This file is the fitted form of Marlin's grouped GEMM on compute capability 9: two dimensionless
// numbers, neither a time. SGLang's build partitions its work by the classic stripes and keeps
// eps_mma2's rate, which its rows agree with, so they apply to vLLM's build only.
//
// They were fitted on 492 H200 rows with at least one row to an expert (MXFP4 and int4, 1 to 8 GPUs):
// median error 4.8% to 0.9% where a tile has 8 rows, 7.9% to 2.9% above. H100's 492 rows, which took
// no part: 4.9% to 3.6% and 7.9% to 2.7% (experiments/invariance/e2e/PREREG4.md).
// They are variables, not constants, for the reason motif/waves/form.go gives; nothing assigns them.
var (
	// marlinHopperTensor is the kernel's tensor time as a share of what eps_mma2 gives, a constant
	// it shares with the kernels of other libraries.
	marlinHopperTensor = 0.784
	// marlinHopperOutput is how many times the result tiles move to DRAM while the slices that wrote
	// them do no tensor work.
	marlinHopperOutput = 2.0
)
