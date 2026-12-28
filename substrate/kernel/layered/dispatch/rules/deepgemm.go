// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package rules

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/deepgemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// DeepGEMM is the rule of a DeepGEMM block-FP8 GEMM row, on any engine: the open selector's configuration of
// sm90_fp8_gemm_1d2d or, on compute capability 10, sm100_fp8_gemm_1d1d, or of the older Blackwell kernel where the row is a build that has it (deepgemm.WavesVersion).
func DeepGEMM(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs GEMMs, not problem kind %d", q.Row, q.Desc.Kind)
	}
	s := &q.Desc.Shape
	if q.Ctx.SMs <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: no SM count", q.Row)
	}
	choose := deepgemm.SM90
	switch {
	case q.Row.Version == deepgemm.WavesVersion:
		choose = deepgemm.SM100Waves
	case q.Ctx.Capability == blackwell:
		choose = deepgemm.SM100
	}
	c, err := choose(max(s.M, 1), s.N, s.K, int64(q.Ctx.SMs))
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %w", q.Row, err)
	}
	var algo uint8
	switch {
	case c.ClusterM > 1:
		algo = gemm.AlgoClusterM
	case c.ClusterN > 1:
		algo = gemm.AlgoClusterN
	}
	if c.Swap {
		algo |= gemm.AlgoTransposed
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8DeepGEMM,
		Tile: [3]uint16{uint16(c.BlockM), uint16(c.BlockN), deepgemm.BlockK}, Stages: uint8(c.Stages), Algo: algo}), nil
}

const blackwell = 10 // the compute capability of DeepGEMM's sm100 kernels
