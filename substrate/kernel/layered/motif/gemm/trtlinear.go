// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package gemm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// KernelTRTLinear is a block-FP8 GEMM on FlashInfer's TRT-LLM generated kernels at compute capability 10
// (gemm_fp8_nt_groupwise, backend "trtllm"; csrc/trtllm_gemm_runner.cu at flashinfer v0.7.6.post1). Its instance states the
// work tile: Tile[0] output rows by Tile[1] tokens, one CTA and no multicast.
const KernelTRTLinear facts.KernelID = 118

// TRTLinear (KernelTRTLinear). Shape: M tokens, N, K, In fp8, Out bf16; FlagGraph. A tile's step is the longer of its
// tensor-core work at the experts' measured rate and of its operands' load: the tile is small and shares nothing, so
// every tile reads its own rows and its own weights through L2, which bounds a long prompt.
func TRTLinear(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k := max(s.M, 1), s.N, s.K
	tn, tm := int64(inst.Tile[0]), int64(inst.Tile[1])
	if s.In != plan.DtypeFP8 || s.Out != plan.DtypeBF16 || n <= 0 || k <= 0 || tn <= 0 || tm <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): TRT-LLM fp8 linear tile %v, shape %+v", inst.Tile, s)
	}
	f, rate := &trtform.L2Load, trtform.Experts[plan.DtypeFP8][plan.DtypeFP8]
	units := motifs.Cdiv(n, tn) * motifs.Cdiv(m, tm)
	perSM := min(f.SM, f.Chip/float64(min(units, int64(env.SMs))))
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = float64(units), float64(units), 1, motifs.Graph(&s)
	w.Clocks = max(float64(motifs.Cdiv(k, rate.Depth))*trtform.FP8LinearStep, float64((min(tn, n)+min(tm, m))*k)/perSM)
	w.HBM = float64((m+n)*k + m*n*outBytes)
	w.Dep = 1
	return append(dst, w), nil
}

func init() { motifs.Register(KernelTRTLinear, TRTLinear) }
