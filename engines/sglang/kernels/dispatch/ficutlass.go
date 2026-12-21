// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// SGLang's JIT build of FlashInfer's CUTLASS fused MoE over unquantized bf16 weights on sm90, at FlashInfer
// v0.7.4 (the release SGLang c4af57ff pins); FCM is csrc/fused_moe/cutlass_backend/cutlass_fused_moe_kernels.cuh,
// CH csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels/cutlass_heuristic.cpp.

package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// RowFICutlass is SGLang's FlashInfer CUTLASS fused MoE (moe_runner/flashinfer_cutlass.py).
var RowFICutlass = rules.RowKey{Library: "flashinfer", Variant: "cutlass_fused_moe[jit]"}

// fiTileK is the bf16 TMA warp-specialized K tile (CH:220-224: 128 bytes); fiFeatureTile the feature tile every
// Hopper bf16 MoE candidate holds at 128 (CH get_candidate_tiles, the 128×{16..256} family).
const (
	fiTileK       = 64
	fiFeatureTile = 128
)

// fiTokenTiles are the candidates' token tiles under swap-AB (the 128×{16,32,64,128,256} TMA tiles).
var fiTokenTiles = [...]int64{16, 32, 64, 128, 256}

// ficutlass is the row's rule: the problem kind names the kernel. The grouped GEMM's tactic is the autotuner's
// (SGLang runs FlashInfer's autotune at warm-up), which no source fixes; the rule takes the proxy the BASIS states:
// with r rows per active expert (expected under uniform routing) up to 128, swap-AB with the smallest token tile at
// least r and a 128 feature tile; above, 128×128 unswapped.
func ficutlass(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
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
		ep := mm.EPOf(s.Flags)
		if s.Groups <= 0 || s.Groups%ep != 0 || s.N <= 0 || s.K <= 0 || s.In.Bits() != 16 {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang %s): %d experts over %d ranks, N %d, K %d, input %v",
				q.Row, s.Groups, ep, s.N, s.K, s.In)
		}
		local := s.Groups / ep
		pairs := max(s.M, 1) * max(s.Batch, 1) / ep
		active := min(local, pairs)
		r := (pairs + active - 1) / active
		inst := facts.Instance{Kernel: mm.KernelFIGroupedBF16, Tile: [3]uint16{fiFeatureTile, fiFeatureTile, fiTileK}, Split: 1}
		if r <= fiFeatureTile {
			tok := fiTokenTiles[len(fiTokenTiles)-1]
			for _, t := range fiTokenTiles {
				if t >= r {
					tok = t
					break
				}
			}
			inst.Tile[1], inst.Algo = uint16(tok), mm.AlgoSwapAB
		}
		return dispatch.NewKernelChoice(inst), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang %s): problem kind %d has no kernel on this row", q.Row, q.Desc.Kind)
}
