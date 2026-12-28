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
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// TRTAutotuned is the serving default: vLLM's kernel warm-up runs FlashInfer's autotuner (vllm/config/vllm.py:227,248,269
// enable_flashinfer_autotune at optimization levels 1 to 3, v1 warmup/kernel_warmup.py flashinfer_autotune), so a
// step runs the configuration that timed fastest, not FlashInfer's default. Off is the untuned default, which
// the public kernel rows measure.
// An entry whose lowering states no tuner (op/forward/experts TunedBelow, TunedAbove) runs a tuned configuration with 4-bit
// weights alone.
var TRTAutotuned = true

// TRTTile is selectDefaultTileN (csrc/trtllm_fused_moe_kernel_launcher.cu:1091-1165, flashinfer v0.7.6.post1),
// which runs when the autotuner has not run: the smallest tile that covers the mean rows per local expert (the
// largest if none does), then one tile below it where there is one. Largest is the token rows of the format's largest tile.
func TRTTile(tokens, topK, localExperts, largest int64) int64 {
	return trtRows(max(trtCover(tokens, topK, localExperts, largest)-1, 0))
}

// trtCandidates is computeSelectedTileN, the range of tiles the autotuner times: the covering tile, two above, two below.
// It leaves out the tiles whose kernels are not counted, above trtform.ExpertRows.
func trtCandidates(tokens, topK, localExperts, largest int64) (lo, hi int) {
	i, n := trtCover(tokens, topK, localExperts, largest), len(trtform.ExpertRows)
	for n > 1 && trtRows(n-1) > largest {
		n--
	}
	hi = min(i+3, n)
	return min(max(i-2, 0), hi-1), hi
}

// trtCover is the index of the smallest tile that covers the mean rows per local expert, else the largest. Each tile of the
// launcher's lists is twice the one before it.
func trtCover(tokens, topK, localExperts, largest int64) int {
	i := 0
	for trtRows(i) < largest && trtRows(i)*localExperts < tokens*topK {
		i++
	}
	return i
}

// trtRows is the token rows of the i-th tile.
func trtRows(i int) int64 { return trtform.ExpertRows[0] << i }

// Experts is the experts row's rule. The quantizer the engine launches ahead of the call is a streaming kernel.
func Experts(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := q.Desc.Shape
	if q.Desc.Kind == dispatch.ProblemElementwise {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelStream}), nil
	}
	if q.Desc.Kind != dispatch.ProblemGroupedGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
	}
	local := s.Groups / max(mm.EPOf(s.Flags), 1)
	if local <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: no experts", q.Row)
	}
	largest, err := mm.TRTLargest(&s)
	if err != nil {
		return dispatch.KernelChoice{}, err
	}
	n := TRTTile(max(s.M, 1), s.Batch, local, largest)
	if TRTAutotuned && (s.Wide[0] > 0 || s.In == plan.DtypeMXFP4 || s.In == plan.DtypeNVFP4) && s.Flags&mm.FlagUntuned == 0 {
		if s.Wide[0] > 0 { // the tokens the tuner timed the step's configuration at, evenly routed
			s.M, s.Fresh, s.Busy, s.Alike, s.AlikePicks, s.Spread, s.SpreadGrowth = s.Wide[0], 0, 0, 0, 0, 0, 0
		}
		if s.AlikePicks > 0 {
			s.Alike, s.AlikePicks = 0, 0 // the tuner times independent rows (make_random_topk_ids, flashinfer/fused_moe/core.py)
		}
		lo, hi := trtCandidates(max(s.M, 1), s.Batch, local, largest)
		i, err := mm.TRTTile(&s, int(q.Ctx.SMs), lo, hi)
		if err != nil {
			return dispatch.KernelChoice{}, err
		}
		n = trtform.ExpertRows[i]
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelTRTLLM, Tile: [3]uint16{128, uint16(n), 256}, Split: 1}), nil
}
