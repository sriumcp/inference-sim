// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The kernels DeepSeek sparse attention over an uncompressed cache adds on SGLang.
const (
	KernelTRTSparse facts.KernelID = 119 // FlashInfer's generated latent attention over chosen cache rows, a row a token
	KernelFastTopK  facts.KernelID = 120 // sgl_kernel fast_topk_transform_fused
)

// TRTSparse (KernelTRTSparse). Shape: M query tokens, N query heads, Batch the mean cache rows a token reads (float bits).
func TRTSparse(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	keys := Float(s.Batch)
	if s.M <= 0 || s.N <= 0 || keys <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("sparse latent attention: tokens %d, heads %d, rows %g", s.M, s.N, keys)
	}
	f, sms := &trtform.Sparse, float64(env.SMs)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = sms, sms, 1, motifs.Graph(&s)
	w.Clocks = float64(s.M) * keys * (f.Key + f.HeadKey*float64(s.N)) / sms
	w.Dep = 1
	return append(dst, w), nil
}

// FastTopK (KernelFastTopK). Shape: M rows longer than k, N k, Batch their mean length (float bits). One CTA a row.
func FastTopK(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	l := Float(s.Batch)
	if s.M <= 0 || s.N <= 0 || l <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("top-k: rows %d, k %d, length %g", s.M, s.N, l)
	}
	f, rows := &trtform.TopK, float64(s.M)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = rows, rows, 1, motifs.Graph(&s)
	w.Clocks = f.Row + f.Score*l
	w.HBM = float64((s.M*int64(math.Ceil(l)) + s.M*s.N) * fp32Bytes)
	w.Dep = 1
	return append(dst, w), nil
}

const fp32Bytes = 4

func init() {
	motifs.Register(KernelTRTSparse, TRTSparse)
	motifs.Register(KernelFastTopK, FastTopK)
}
