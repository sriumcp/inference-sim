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

// KernelFP4Linear is an NVFP4 linear with its activation quantization on compute capability 10 (FlashInfer's CuTe DSL
// blockscaled GEMM; vLLM FlashInferCuteDslNvFp4LinearKernel, SGLang's ModelOpt FP4 linear).
const KernelFP4Linear facts.KernelID = 117

// AlgoCUTLASS is the Instance.Algo of FlashInfer's CUTLASS build of that linear (mm_fp4, mm_mxfp8 with backend "cutlass").
const AlgoCUTLASS uint8 = 1

// The bits of an NVFP4 element: 4 and its share of an 8-bit scale per 16 elements, as a ratio over a byte.
const (
	fp4Num = 9
	fp4Den = 16
	// An MXFP8 element: 8 bits and its share of an 8-bit scale per 32 elements.
	mx8Num = 33
	mx8Den = 32
)

// FP4Linear (KernelFP4Linear). Shape: M tokens, N, K, In nvfp4 (or fp8, for MXFP8), Out bf16; FlagGraph. Tiles run in whole waves over the SMs.
func FP4Linear(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k := max(s.M, 1), s.N, s.K
	f, num, den := &trtform.FP4Linear, int64(fp4Num), int64(fp4Den)
	if s.In == plan.DtypeFP8 {
		f, num, den = &trtform.MXFP8Linear, mx8Num, mx8Den
	}
	if inst.Algo == AlgoCUTLASS {
		f = &trtform.FP4LinearCutlass
		if s.In == plan.DtypeFP8 {
			f = &trtform.MXFP8LinearCutlass
		}
	}
	if s.In != plan.DtypeNVFP4 && s.In != plan.DtypeFP8 || n <= 0 || k <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): nvfp4 or mxfp8 linear N %d, K %d, input %q", n, k, s.In)
	}
	sms := int64(env.SMs)
	waves := motifs.Cdiv(motifs.Cdiv(m, f.Rows)*motifs.Cdiv(n, f.Cols), sms)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = float64(sms), float64(sms), 1, motifs.Graph(&s)
	w.Clocks = float64(waves) * (float64(motifs.Cdiv(k, f.Depth))*f.Step + f.Tile)
	w.HBM = float64((m+n)*k*num/den+m*n*outBytes) * f.IO
	w.Dep = f.Trips
	return append(dst, w), nil
}

func init() { motifs.Register(KernelFP4Linear, FP4Linear) }
