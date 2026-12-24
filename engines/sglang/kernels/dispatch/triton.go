// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// SGLang's Triton fused MoE over block-FP8 weights (moe_runner_backend triton, and auto on compute capability 9:
// Fp8MoEMethod.create_moe_runner, layers/quantization/fp8.py:1631-1652@v0.5.12). CFG is
// layers/moe/moe_runner/triton_utils/fused_moe_triton_config.py at the same tag. The kernel is the one vLLM's fused_moe.py
// descends from; the two engines' defaults and tuned files differ.

package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// RowTritonMoE is SGLang's Triton MoE kernels.
var RowTritonMoE = rules.RowKey{Library: "sglang", Variant: "triton.moe[jit]"}

// fusedTile is one entry of a tuned config file: the tokens it was tuned at, BLOCK_SIZE_M, _N, _K, warps and stages.
type fusedTile struct {
	m, bm, bn, bk int64
	warps, stages uint8
}

// fusedDefault is get_default_config over block-FP8 weights (CFG :183-192).
var fusedDefault = fusedTile{bm: 64, bn: 128, bk: 128, warps: 4, stages: 3}

// tunedFused are the tuned files (experts, intermediate) of the lowered models' shapes, block_shape [128, 128]: 512 by 128 and
// 64 by 1024 for the H100 (configs/triton_3_5_1 and triton_3_1_0), 256 by 256 for the H200 (triton_3_1_0). The device is
// Layer 6's: an entry whose device has no file is flagged FlagUntuned.
var tunedFused = map[[2]int64][]fusedTile{
	{512, 128}: {{1, 16, 64, 128, 4, 4}, {2, 16, 64, 128, 4, 4}, {4, 16, 64, 128, 4, 4}, {8, 16, 64, 128, 4, 3}, {16, 16, 64, 128, 4, 3},
		{24, 16, 64, 128, 4, 3}, {32, 16, 64, 128, 4, 2}, {48, 16, 128, 128, 4, 2}, {64, 16, 128, 128, 4, 3}, {96, 16, 64, 128, 4, 2},
		{128, 16, 64, 128, 4, 2}, {256, 16, 64, 128, 4, 2}, {512, 16, 64, 128, 4, 2}, {1024, 32, 128, 128, 4, 2},
		{1536, 64, 64, 128, 4, 3}, {2048, 64, 64, 128, 4, 3}, {3072, 64, 64, 128, 4, 3}, {4096, 64, 64, 128, 4, 3}},
	{64, 1024}: {{1, 64, 32, 128, 4, 3}, {2, 64, 64, 128, 4, 4}, {4, 64, 128, 128, 4, 3}, {8, 64, 64, 128, 4, 3}, {16, 64, 64, 128, 4, 3},
		{24, 64, 128, 128, 4, 3}, {32, 64, 64, 128, 4, 3}, {48, 64, 128, 128, 4, 3}, {64, 64, 128, 128, 4, 3}, {96, 64, 128, 128, 4, 3},
		{128, 64, 128, 128, 4, 3}, {256, 64, 128, 128, 4, 3}, {512, 64, 128, 128, 4, 3}, {1024, 64, 128, 128, 4, 3},
		{1536, 128, 64, 128, 4, 4}, {2048, 64, 128, 128, 4, 3}, {3072, 64, 128, 128, 4, 3}, {4096, 64, 128, 128, 4, 3}},
	{256, 256}: {{1, 16, 64, 128, 4, 5}, {2, 16, 128, 128, 4, 3}, {4, 64, 64, 128, 4, 4}, {8, 64, 128, 128, 4, 3}, {16, 16, 256, 64, 4, 3},
		{24, 64, 128, 128, 4, 3}, {32, 64, 128, 128, 4, 3}, {48, 64, 128, 128, 4, 3}, {64, 64, 128, 128, 4, 3}, {96, 64, 128, 128, 4, 3},
		{128, 64, 128, 128, 4, 3}, {256, 64, 128, 128, 4, 3}, {512, 64, 128, 128, 4, 3}, {1024, 64, 128, 128, 4, 3},
		{1536, 64, 128, 128, 4, 3}, {2048, 64, 128, 128, 4, 3}, {3072, 128, 64, 128, 4, 4}, {4096, 64, 128, 128, 4, 3}},
}

// fusedConfig is try_get_optimal_moe_config (CFG :211-276): the tuned entry nearest the tokens, the smaller on a tie, else
// the default.
func fusedConfig(tokens, experts, intermediate int64, untuned bool) fusedTile {
	tiles, ok := tunedFused[[2]int64{experts, intermediate}]
	if !ok || untuned {
		return fusedDefault
	}
	best := tiles[0]
	for _, t := range tiles[1:] {
		if max(t.m-tokens, tokens-t.m) < max(best.m-tokens, tokens-best.m) {
			best = t
		}
	}
	return best
}

// tritonMoE is the row's rule. Under expert parallelism the config is the local experts' (E is w1.shape[0]).
func tritonMoE(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGroupedGEMM || s.In != plan.DtypeFP8 || mm.BlockOf(s.Flags) != 128 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang triton.moe): only block-FP8 experts in 128 by 128 blocks are lowered (kind %d, input %q)", q.Desc.Kind, s.In)
	}
	inter := s.K
	if s.Flags&mm.FlagDown == 0 {
		inter = s.N / 2
	}
	c := fusedConfig(max(s.M, 1), s.Groups/mm.EPOf(s.Flags), inter, s.Flags&mm.FlagUntuned != 0)
	return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelFusedMoE, Config: fusedConfigID(c), Tile: [3]uint16{uint16(c.bm), uint16(c.bn), uint16(c.bk)},
		Warps: c.warps, Stages: c.stages, Split: 1}), nil
}

// tritonRouting answers the Triton path's launches on the JIT row (the alignment at the config's BLOCK_SIZE_M over the local
// experts) and passes any other to next.
func tritonRouting(next rules.Rule) rules.Rule {
	return func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
		s := &q.Desc.Shape
		if q.Desc.Kind == dispatch.ProblemScan && s.Flags&mm.FlagTriton != 0 {
			c := fusedConfig(max(s.M, 1), s.Groups, s.N, s.Flags&mm.FlagUntuned != 0)
			return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelMoeAlign, Tile: [3]uint16{uint16(c.bm)}}), nil
		}
		return next(q, env)
	}
}
