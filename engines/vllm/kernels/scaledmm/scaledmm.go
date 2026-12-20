// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports the sm90 CUTLASS scaled_mm dispatch for an fp8 activation with per-token scales and an fp8
// weight with per-channel scales (round 3: lowering/vllm_fp8_linear.py cutlass_fp8_configs, 88021c79a),
// read again at vLLM 3b3ffc97: csrc/quantization/w8a8/cutlass/c3x/scaled_mm_sm90_fp8_dispatch.cuh
// :318-349 (the M/N/K rule) and :103-237 (each configuration's tile, cluster and swap AB). The
// linear runs this kernel on sm90 because FlashInferFP8ScaledMMLinearKernel, listed first, needs
// compute capability 10.0 (vllm/model_executor/kernels/linear/__init__.py:491-500; scaled_mm/
// flashinfer.py:39-65@3b3ffc97).

// Package scaledmm is Layer 4 for vLLM's vllm-csrc _C.cutlass_scaled_mm row.
package scaledmm

import (
	"fmt"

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

// Set is the row's rule.
func Set() rules.Set { return rules.Set{ByRow: map[rules.RowKey]rules.Rule{Row: Rule}} }

// Rule chooses the configuration of an fp8 -> bf16 GEMM problem.
func Rule(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGEMM || s.In != plan.DtypeFP8 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm _C.cutlass_scaled_mm): only the fp8 per-token GEMM is lowered (kind %d, input %q)", q.Desc.Kind, s.In)
	}
	pad := func(x int64) int64 { return (x + 15) / 16 * 16 }
	c := Select(max(s.M, 1), pad(s.N), pad(s.K))
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8ScaledMM,
		Tile: [3]uint16{uint16(c.BM), uint16(c.BN), uint16(c.BK)}, Algo: gemm.ScaledMMAlgo(c.ClusterM, c.ClusterN, c.Swap)}), nil
}
