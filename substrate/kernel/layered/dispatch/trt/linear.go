// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package trt

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// The TRT-LLM linear's work tile (csrc/trtllm_gemm_runner.cu select_kernel_fp8 at flashinfer v0.7.6.post1): 128 output rows by
// 8, 16 or 32 tokens, chosen by the ratio of N to K and by N (the kernels' names, t128x<tokens>x128).
const (
	trtTileN               = 128
	trtHighNK, trtLowNK    = 32, 2
	trtLargeN              = 20000
	trtHigh, trtMid, trtLo = 8, 16, 32
)

// Linear is FlashInfer's rule for an fp8 GEMM on its TRT-LLM kernels.
func Linear(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGEMM || s.In != plan.DtypeFP8 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (trtllm gemm): only the fp8 linear is lowered (kind %d, input %q)", q.Desc.Kind, s.In)
	}
	tokens := uint16(trtMid)
	switch {
	case s.N >= trtHighNK*s.K:
		tokens = trtHigh
	case s.N <= trtLowNK*s.K, s.N >= trtLargeN:
		tokens = trtLo
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gemm.KernelTRTLinear, Tile: [3]uint16{trtTileN, tokens}}), nil
}
