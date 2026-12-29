// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).
// FlashInfer's Hopper MoE products whose weights hold no block scales: the CUTLASS ones over bf16, MXFP4 or per-tensor FP8
// weights and the CuTe DSL ones over bf16. FCM is csrc/fused_moe/cutlass_backend/cutlass_fused_moe_kernels.cuh, CH
// csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels/cutlass_heuristic.cpp, CD flashinfer/fused_moe/cute_dsl, read at
// FlashInfer v0.7.4 (the release SGLang c4af57ff pins) and 0.7.6.post1 (vLLM 3b3ffc97's).

package fimoe

import (
	"fmt"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// tileK is the bf16 TMA warp-specialized K tile and tileKBytes the fp8 and mixed-input one, in elements (CH:203-224: 128
// bytes of activations; moe_gemm_template_dispatch_tma_ws_mixed_dtype.h:289-319); featureTile the feature tile every
// Hopper candidate holds at 128 (CH get_candidate_tiles, the 128×{16..256} family).
const (
	tileK       = 64
	tileKBytes  = 128
	featureTile = 128
)

// tokenTiles are the candidates' token tiles under swap-AB (the 128×{16,32,64,128,256} TMA tiles).
var tokenTiles = [...]int64{16, 32, 64, 128, 256}

// rowsPerExpert is the rows of an active expert of this rank under uniform routing, rounded up.
func rowsPerExpert(q *dispatch.Query) (int64, error) {
	s := &q.Desc.Shape
	ep := mm.EPOf(s.Flags)
	if s.Groups <= 0 || s.Groups%ep != 0 || s.N <= 0 || s.K <= 0 {
		return 0, fmt.Errorf("layer 4 (dispatch): %s: %d experts over %d ranks, N %d, K %d", q.Row, s.Groups, ep, s.N, s.K)
	}
	pairs := max(max(s.M, 1)*max(s.Batch, 1)/ep, 1)
	active := min(s.Groups/ep, pairs)
	return (pairs + active - 1) / active, nil
}

// Unscaled is the CUTLASS row's rule for weights with no block scales: the problem kind names the kernel. The grouped GEMM's
// tactic is the autotuner's (both engines run FlashInfer's autotune at warm-up), which no source fixes; the rule takes a
// proxy: with r rows per active expert (expected under uniform routing) up to 128, swap-AB with the smallest token tile at
// least r and a 128 feature tile; above, 128×128 unswapped. With MXFP4 weights every candidate swaps the operands
// (moe_gemm_template_dispatch.h:668-694 drops the others) and the rule takes their smallest K tile.
func Unscaled(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	switch q.Desc.Kind {
	case dispatch.ProblemScan:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIPrologue}), nil
	case dispatch.ProblemCopy:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIExpand}), nil
	case dispatch.ProblemElementwise:
		if s.Flags&mm.FlagNonGated != 0 {
			return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIActNonGated}), nil
		}
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIActivation}), nil
	case dispatch.ProblemReduction:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIFinalize}), nil
	case dispatch.ProblemGroupedGEMM:
		if s.In == plan.DtypeNVFP4 {
			return nvfp4(q)
		}
		if s.In.Bits() != 16 && s.In != plan.DtypeMXFP4 && s.In != plan.DtypeFP8 {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: no unscaled grouped product takes input %v", q.Row, s.In)
		}
		r, err := rowsPerExpert(q)
		if err != nil {
			return dispatch.KernelChoice{}, err
		}
		inst := facts.Instance{Kernel: mm.KernelFIGroupedBF16, Tile: [3]uint16{featureTile, featureTile, tileK}, Split: 1}
		if r <= featureTile {
			tok := tokenTiles[len(tokenTiles)-1]
			for _, t := range tokenTiles {
				if t >= r {
					tok = t
					break
				}
			}
			inst.Tile[1], inst.Algo = uint16(tok), mm.AlgoSwapAB
		}
		switch s.In {
		case plan.DtypeMXFP4:
			inst.Tile[2], inst.Algo = tileKBytes, mm.AlgoSwapAB
		case plan.DtypeFP8:
			inst.Tile[2] = tileKBytes
		}
		return dispatch.NewKernelChoice(inst), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: problem kind %d has no kernel on this row", q.Row, q.Desc.Kind)
}

// nvfp4 is Unscaled's rule for the block-scaled products over NVFP4 weights, which compute capability 10 alone has here
// (moe_tma_warp_specialized_traits.h isValidBlackwellMOESpecialisation): the tile the autotuner's timings come to.
func nvfp4(q *dispatch.Query) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if !strings.HasPrefix(q.Row.Arch, "sm_10") || mm.EPOf(s.Flags) > 1 || s.N <= 0 || s.K <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: nvfp4 experts are lowered on compute capability 10 over one rank's experts (N %d, K %d, %d ranks)", q.Row, s.N, s.K, mm.EPOf(s.Flags))
	}
	rows, cols, swap, err := mm.FIFP4Tile(s, int64(q.Ctx.SMs))
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %w", q.Row, err)
	}
	inst := facts.Instance{Kernel: mm.KernelFIGroupedNVFP4, Tile: [3]uint16{uint16(rows), uint16(cols), 256}, Split: 1}
	if swap {
		inst.Algo = mm.AlgoSwapAB
	}
	return dispatch.NewKernelChoice(inst), nil
}

// perTensorFP8 is whether s is a problem of the CUTLASS row over fp8 weights with one scale each: its rows stay fp8 (Out), or
// its product states no block.
func perTensorFP8(kind dispatch.ProblemKind, s *motif.Shape) bool {
	if kind == dispatch.ProblemGroupedGEMM {
		return s.In == plan.DtypeFP8 && mm.BlockOf(s.Flags) == 0
	}
	return s.Out == plan.DtypeFP8
}

// CuteDSLRow is cute_dsl_fused_moe_bf16's row.
var CuteDSLRow = rules.RowKey{Library: "flashinfer", Variant: "cute_dsl_fused_moe_bf16[cute-dsl]"}

// cuteDSL is that row's rule. Its tile sizes are the autotuner's as well (CD/sm90_tuner.py:305-409: token tiles 64 and 128,
// feature tiles 64 to 256); the proxy is Unscaled's: the smallest token tile that holds an active expert's rows, 128 where
// none does, and a 128 feature tile.
func cuteDSL(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	switch q.Desc.Kind {
	case dispatch.ProblemScan:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelCDSort}), nil
	case dispatch.ProblemReduction:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFIFinalize}), nil
	case dispatch.ProblemGroupedGEMM:
		r, err := rowsPerExpert(q)
		if err != nil {
			return dispatch.KernelChoice{}, err
		}
		tok := uint16(featureTile)
		if r <= featureTile/2 {
			tok = featureTile / 2
		}
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelCDGroupedBF16, Tile: [3]uint16{tok, featureTile, tileK}, Split: 1}), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: problem kind %d has no kernel on this row", q.Row, q.Desc.Kind)
}
