// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports the launch configuration of vLLM 0.35.0's block-FP8 dense linear on sm_90
// (FlashInferFp8DeepGEMMDynamicBlockScaledKernel; round 3: step/recipes/vllm-0.35.0.py gemm(...,
// "fp8_block"), breadth/lower_gemm.py gemm, lowering/vllm_fp8_linear.py sections (c) and (d),
// lowering/deepgemm_fp8_block.py, at 88021c79a), cited at the pins vLLM@3b3ffc97 builds with.

// Package fp8linear is Layer 4 for vLLM's block-FP8 linear rows:
//
//   - flashinfer fp8_blockscale_gemm_sm90[jit]: below 32 rows (scaled_mm/flashinfer.py:309@3b3ffc97),
//     FlashInfer's internal scale_1x128 quantization (an elementwise problem) and its swap-AB GEMM;
//   - deep_gemm fp8_gemm_nt[jit]: from 32 rows, DeepGEMM's sm90_fp8_gemm_1d2d (open selector,
//     dispatch/deepgemm);
//   - vllm-csrc _C.per_token_group_fp8_quant: the activation quantization before DeepGEMM
//     (per_token_group_quant_fp8, scaled_mm/flashinfer.py:287-292@3b3ffc97), an elementwise problem.
//
// Rules returns them as one rules.Set the engine composes into its chooser. The libraries read the
// device's SM count (DeepGEMM's runtime, FlashInfer's kNumDeviceSMs); the rule reads the step's
// (dispatch.Ctx.SMs), which is the chip's unless the batch states an SM budget.
package fp8linear

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/deepgemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/fiblockscale"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// The rows' identities (engines/vllm/kernel_impls_layered.json).
var (
	RowFlashInfer = rules.RowKey{Library: "flashinfer", Variant: "fp8_blockscale_gemm_sm90[jit]"}
	RowDeepGEMM   = rules.RowKey{Library: "deep_gemm", Variant: "fp8_gemm_nt[jit]"}
	RowGroupQuant = rules.RowKey{Library: "vllm-csrc", Variant: "_C.per_token_group_fp8_quant"}
)

// Rules is the rule of each row.
func Rules() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		RowFlashInfer: flashinfer,
		RowDeepGEMM:   deepGEMM,
		RowGroupQuant: groupQuant,
	}}
}

func sms(q *dispatch.Query) (int64, error) {
	if q.Ctx.SMs <= 0 {
		return 0, fmt.Errorf("layer 4 (dispatch): %s: no SM count", q.Row)
	}
	return int64(q.Ctx.SMs), nil
}

// flashinfer: an elementwise problem is scale_1x128_kernel; a GEMM below SwapThreshold rows is the
// swap-AB kernel at get_best_gemm_config(N, M, K, swap). From 32 rows FlashInfer would run its
// normal-layout kernel, which vLLM never sends it (it calls DeepGEMM there), so it is refused.
func flashinfer(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	switch q.Desc.Kind {
	case dispatch.ProblemElementwise:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8Quant1x128}), nil
	case dispatch.ProblemGEMM:
		m := max(s.M, 1)
		if m >= fiblockscale.SwapThreshold {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %d rows take FlashInfer's normal kernel, which no lowering prices", q.Row, m)
		}
		n, err := sms(q)
		if err != nil {
			return dispatch.KernelChoice{}, err
		}
		c, err := fiblockscale.Best(s.N, m, s.K, n, true)
		if err != nil {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %w", q.Row, err)
		}
		return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8SwapAB,
			Tile: [3]uint16{uint16(c.BlockM), uint16(c.BlockN), fiblockscale.BlockK}, Stages: uint8(c.Stages), Algo: uint8(c.Multicast)}), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
}

func deepGEMM(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs GEMMs, not problem kind %d", q.Row, q.Desc.Kind)
	}
	s := &q.Desc.Shape
	n, err := sms(q)
	if err != nil {
		return dispatch.KernelChoice{}, err
	}
	c, err := deepgemm.SM90(max(s.M, 1), s.N, s.K, n)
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
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8DeepGEMM,
		Tile: [3]uint16{uint16(c.BlockM), uint16(c.BlockN), deepgemm.BlockK}, Stages: uint8(c.Stages), Algo: algo}), nil
}

func groupQuant(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemElementwise {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs elementwise problems, not kind %d", q.Row, q.Desc.Kind)
	}
	if q.Desc.Shape.In == "" {
		// The experts' quantization (op/forward/experts triton.go) states the problem in the
		// streaming convention, as round 3 lowered it (breadth/lower_moe.py _quant_group): the same
		// kernel priced two ways, a duplicate structure to unify on this motif (W4 RESUME).
		return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelStream}), nil
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelFP8GroupQuant}), nil
}
