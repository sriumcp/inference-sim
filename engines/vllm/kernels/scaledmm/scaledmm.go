// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports the sm90 CUTLASS scaled_mm dispatch for an fp8 activation with per-token scales and an fp8
// weight with per-channel scales (round 3: lowering/vllm_fp8_linear.py cutlass_fp8_configs, 88021c79a),
// read again at vLLM 3b3ffc97: csrc/quantization/w8a8/cutlass/c3x/scaled_mm_sm90_fp8_dispatch.cuh
// :318-349 (the M/N/K rule) and :103-237 (each configuration's tile, cluster and swap AB). The
// linear runs this kernel on sm90 because FlashInferFP8ScaledMMLinearKernel, listed first, needs
// compute capability 10.0 (vllm/model_executor/kernels/linear/__init__.py:491-500; scaled_mm/
// flashinfer.py:39-65@3b3ffc97).
//
// A block-scaled problem (gemm.FlagBlockScaled: CutlassFp8BlockScaledMMKernel, scaled_mm/cutlass.py:267-332
// @3b3ffc97, which calls ops.cutlass_scaled_mm with group scales; c3x/scaled_mm_helper.hpp:40-53 sends
// those to the blockwise function) runs the blockwise kernel instead, whose dispatch is
// csrc/quantization/w8a8/cutlass/c3x/scaled_mm_blockwise_sm90_fp8_dispatch.cuh:205-224@3b3ffc97
// (round 3: lowering/vllm_fp8_linear.py cutlass_fp8_block_configs, 88021c79a): swap AB when M % 4 != 0
// (:210), then tile 128 x 16 x 128, cluster 1 x 1 x 1, ping-pong (:220-224); else tile 128 x 128 x 128,
// cluster 1 x 2 x 1, cooperative (:211-217).

// Package scaledmm is Layer 4 for vLLM's vllm-csrc _C.cutlass_scaled_mm row.
package scaledmm

import (
	"fmt"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// Row is the kernel_impls row (engines/vllm/kernel_impls_layered.json).
var Row = rules.RowKey{Library: "vllm-csrc", Variant: "_C.cutlass_scaled_mm"}

// Config is one compiled configuration: tile, cluster and swap AB.
type Config struct {
	Name               string
	BM, BN, BK         int
	ClusterM, ClusterN int
	Swap               bool
}

// The sm90 fp8 configurations (scaled_mm_sm90_fp8_dispatch.cuh:103-237@3b3ffc97).
var (
	Default    = Config{"default", 128, 128, 128, 2, 1, false}
	M8192K6144 = Config{"M8192_K6144", 256, 128, 128, 2, 1, false}
	M128       = Config{"M128", 64, 128, 128, 2, 1, false}
	M64N1280   = Config{"M64_N1280", 64, 16, 256, 1, 4, true}
	M64N8192   = Config{"M64_N8192", 64, 64, 256, 1, 1, true}
	M16N1280   = Config{"M16_N1280", 64, 16, 256, 1, 2, true}
	M16N8192   = Config{"M16_N8192", 64, 16, 256, 1, 1, true}
)

// Select is the dispatch of :318-349 on m = rows, n = output features, k = depth (the padded weight,
// whose N and K are multiples of 16).
func Select(m, n, k int64) Config {
	switch {
	case m <= 16 && n <= 1280:
		return M16N1280
	case m <= 16:
		return M16N8192
	case m <= 64 && n <= 1280:
		return M64N1280
	case m <= 64:
		return M64N8192
	case m <= 128:
		return M128
	case m >= 8192 && k >= 6144:
		return M8192K6144
	}
	return Default
}

// The blockwise configurations (scaled_mm_blockwise_sm90_fp8_dispatch.cuh:211-224@3b3ffc97).
var (
	BlockwiseCooperative = Config{"blockwise_cooperative", 128, 128, 128, 1, 2, false}
	BlockwisePingpong    = Config{"blockwise_pingpong", 128, 16, 128, 1, 1, true}
)

// SelectBlockwise is the blockwise dispatch on m rows (:210, swap_ab = (a.size(0) % 4) != 0).
func SelectBlockwise(m int64) Config {
	if m%4 != 0 {
		return BlockwisePingpong
	}
	return BlockwiseCooperative
}

// FlashInferDefault is the configuration of FlashInfer's CUTLASS fp8 GEMM on compute capability 10 where its autotuner has
// not run: the first of its list (include/flashinfer/gemm/fp8_gemm_cutlass_template.h getConfigs, csrc/fp8_gemm_cutlass.cu
// fp8_bmm_impl, both at flashinfer v0.3.0). vLLM v0.10.2 calls it for a dense layer with one activation scale and one weight
// scale (utils/w8a8_utils.py Fp8LinearOp, flashinfer_scaled_fp8_mm) and has no start-up tuning.
var FlashInferDefault = Config{"flashinfer_fp8_64x64", 64, 64, 128, 1, 1, false}

// Set is the row's rule.
func Set() rules.Set { return rules.Set{ByRow: map[rules.RowKey]rules.Rule{Row: Rule}} }

// Rule chooses the configuration of an fp8 -> bf16 GEMM problem.
func Rule(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGEMM || s.In != plan.DtypeFP8 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm _C.cutlass_scaled_mm): only the fp8 per-token GEMM is lowered (kind %d, input %q)", q.Desc.Kind, s.In)
	}
	if s.Flags&gemm.FlagBlockScaled != 0 {
		// The scales are [M, ceil(K/128)] and [ceil(K/128), ceil(N/128)] (scaled_mm_helper.hpp:40-53@3b3ffc97):
		// any N and K run, the last block ragged.
		c := SelectBlockwise(max(s.M, 1))
		return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8Blockwise,
			Tile: [3]uint16{uint16(c.BM), uint16(c.BN), uint16(c.BK)}, Algo: gemm.ScaledMMAlgo(c.ClusterM, c.ClusterN, c.Swap)}), nil
	}
	pad := func(x int64) int64 { return (x + 15) / 16 * 16 }
	c := Select(max(s.M, 1), pad(s.N), pad(s.K))
	if strings.HasPrefix(q.Row.Arch, "sm_100") {
		c = FlashInferDefault
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8ScaledMM,
		Tile: [3]uint16{uint16(c.BM), uint16(c.BN), uint16(c.BK)}, Algo: gemm.ScaledMMAlgo(c.ClusterM, c.ClusterN, c.Swap)}), nil
}
