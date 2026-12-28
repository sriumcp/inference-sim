// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).
// Ports round 3's breadth/lower_moe.py _dgjit_best and _dgjit_gemm's dispatch (C_BS_FI, C_EXPM_FI, 88021c79a),
// re-cited at the FlashInfer release vLLM@3b3ffc97 pins (requirements/cuda.txt:13, flashinfer-python 0.7.6.post1,
// wheel sha256 f5b75b707a27f4efd876ea3557d82411110d376acca1d0239355553b7d6c3608). FIK is
// flashinfer/data/csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels/fp8_blockscale_gemm/
// fp8_blockscale_gemm_kernel.cuh, FIB .../fp8_blockscale_gemm.cu, FCM csrc/fused_moe/cutlass_backend/
// cutlass_fused_moe_kernels.cuh, in that wheel.

// Package fimoe is Layer 4 for FlashInfer's CUTLASS fused MoE (row flashinfer cutlass_fused_moe) with DeepSeek
// block-scale fp8 weights: an open selector. Within the row the problem kind names the kernel; the grouped GEMM's
// configuration is grouped_gemm_dispatch's (FIK:1470-1512): runMoe passes no expected_m, so the block-scale runner
// takes expected_m = shape_m, the call's token count (FCM:3226-3230, FIB:254); 32 or more takes the GroupedWithOffset
// kernel at get_best_gemm_config(expected_m, N, K, local experts), fewer the swap-AB kernel at
// get_best_gemm_config(N, expected_m, K, local experts, swap). The threshold is 32 on any device but a 78-SM H20
// (FIK:1480-1481). Engine-neutral: vLLM's FlashInferExperts and SGLang's flashinfer_cutlass runner call it. Weights with no
// block scales, and the CuTe DSL MoE's row, are unscaled.go's.
package fimoe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/fiblockscale"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// Row is the row's identity (an engine's kernel_impls_layered.json: library flashinfer, variant
// cutlass_fused_moe).
var Row = rules.RowKey{Library: "flashinfer", Variant: "cutlass_fused_moe"}

// h20SMs is the device FIK:1480-1481 gives a threshold of 64.
const h20SMs = 78

// Threshold is grouped_gemm_dispatch's m_per_expert_threshold on a device of sms SMs.
func Threshold(sms int64) int64 {
	if sms == h20SMs {
		return 64
	}
	return 32
}

// Set is the rows' rules.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{Row: rule, CuteDSLRow: cuteDSL}}
}

func rule(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if perTensorFP8(q.Desc.Kind, s) {
		return Unscaled(q, env)
	}
	switch q.Desc.Kind {
	case dispatch.ProblemScan:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIPrologue}), nil
	case dispatch.ProblemCopy:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIExpand}), nil
	case dispatch.ProblemElementwise:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIActivation}), nil
	case dispatch.ProblemReduction:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIFinalize}), nil
	case dispatch.ProblemGroupedGEMM:
		ep := mm.EPOf(s.Flags)
		if s.Groups <= 0 || s.Groups%ep != 0 || s.N <= 0 || s.K <= 0 {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %d experts over %d ranks, N %d, K %d", q.Row, s.Groups, ep, s.N, s.K)
		}
		sms := int64(q.Ctx.SMs)
		m := max(s.M, 1)
		local := s.Groups / ep
		swap := m < Threshold(sms)
		var c fiblockscale.Config
		var err error
		if swap {
			c, err = fiblockscale.BestGrouped(s.N, m, s.K, local, sms, true)
		} else {
			c, err = fiblockscale.BestGrouped(m, s.N, s.K, local, sms, false)
		}
		if err != nil {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %w", q.Row, err)
		}
		inst := facts.Instance{Kernel: mm.KernelFIGroupedGEMM, Tile: [3]uint16{uint16(c.BlockM), uint16(c.BlockN), fiblockscale.BlockK},
			Stages: uint8(c.Stages), Split: 1}
		if swap {
			inst.Algo = mm.AlgoSwapAB
		}
		return dispatch.NewKernelChoice(inst), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
}
