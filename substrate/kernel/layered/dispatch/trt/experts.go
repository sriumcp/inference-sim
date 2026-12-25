// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

// Package trt is Layer 4 for FlashInfer's TRT-LLM generated kernels on compute capability 10, which both engines
// launch: the routed experts and the attention.
package trt

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// TRTAutotuned is the serving default: vLLM's kernel warm-up runs FlashInfer's autotuner (vllm/config/vllm.py:227,248,269
// enable_flashinfer_autotune at optimization levels 1 to 3, v1 warmup/kernel_warmup.py flashinfer_autotune), so a
// step runs the configuration that timed fastest, not FlashInfer's default. Off is the untuned default, which
// the public kernel rows measure.
// It holds for MXFP4 weights alone. With FP8 weights the opened B200 runs of MiniMax-M2.5 need a prefill at least as
// slow as the default configuration's rows (PREREG4 amendment Z), so no tuned configuration is assumed there.
var TRTAutotuned = true

// trtTiles is the token rows of the generated kernels' work tiles
// (csrc/trtllm_fused_moe_kernel_launcher.cu:2023 mSupportedTileNums, flashinfer v0.7.6.post1).
var trtTiles = [...]int64{8, 16, 32, 64, 128}

// TRTTile is selectDefaultTileN (csrc/trtllm_fused_moe_kernel_launcher.cu:1091-1165, flashinfer v0.7.6.post1),
// which runs when the autotuner has not run: the smallest tile that covers the mean rows per local expert (the
// largest if none does), then one tile below it where there is one.
func TRTTile(tokens, topK, localExperts int64) int64 {
	i := trtCover(tokens, topK, localExperts)
	return trtTiles[max(i-1, 0)]
}

// trtCandidates is computeSelectedTileN, the tiles the autotuner times: the covering tile, two above, two below.
func trtCandidates(tokens, topK, localExperts int64) []int64 {
	i := trtCover(tokens, topK, localExperts)
	return trtTiles[max(i-2, 0):min(i+3, len(trtTiles))]
}

// trtCover is the index of the smallest tile that covers the mean rows per local expert, else the largest.
func trtCover(tokens, topK, localExperts int64) int {
	i := 0
	for i < len(trtTiles)-1 && trtTiles[i]*localExperts < tokens*topK {
		i++
	}
	return i
}

// Experts is the experts row's rule.
func Experts(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGroupedGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
	}
	local := s.Groups / max(mm.EPOf(s.Flags), 1)
	if local <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: no experts", q.Row)
	}
	if TRTAutotuned && s.In == plan.DtypeMXFP4 && s.Flags&mm.FlagUntuned == 0 {
		m := max(s.M, 1)
		if s.Wide[0] > 0 { // the tokens the tuner timed the step's configuration at (op/forward/experts TunedBelow)
			m = s.Wide[0]
		}
		r := mm.Routing{T: m, E: s.Groups, L: local, K: s.Batch, A: s.Alike, Spread: s.Spread, Busy: s.Busy}
		n := mm.TRTTunedTile(r, s.In, s.Out, trtform.TunerOpsPerClock, trtCandidates(m, s.Batch, local))
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelTRTLLM, Algo: mm.TRTTuned,
			Tile: [3]uint16{128, uint16(n), 256}, Split: 1}), nil
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelTRTLLM,
		Tile: [3]uint16{128, uint16(TRTTile(max(s.M, 1), s.Batch, local)), 256}, Split: 1}), nil
}
