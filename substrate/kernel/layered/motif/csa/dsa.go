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
	// KernelTileLangSparse is SGLang's TileLang latent attention over chosen cache rows
	// (kernels/ops/attention/dsa/tilelang_kernel.py sparse_attention_fwd_kernel_v1@c4af57ff), a bf16 cache without rotary part.
	KernelTileLangSparse facts.KernelID = 165
	KernelTRTSparse      facts.KernelID = 119 // FlashInfer's generated latent attention over chosen cache rows, a row a token
	KernelFastTopK       facts.KernelID = 120 // sgl_kernel fast_topk_transform_fused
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

// The geometry of sparse_attention_fwd_kernel_v1, and what its loop does to a score.
const (
	tlBlock      = 64 // block_I: the cache rows of one step of the loop
	tlHeads      = 64 // the most heads of one CTA
	tlLeastHeads = 16 // padded_H
	tlIndexBytes = 4  // an int32 index
	tlStages     = 2  // num_stages of T.Pipelined
	tlScoreOps   = 8  // the mask, the running maximum, the scaled difference and the sum
	tlTensorOps  = 2  // a multiply and an add
	tlProducts   = 2  // the scores, and the values under them
	tlBarriers   = 2  // the loaded block, and the scores handed to the second product
)

// TileLangSparse (KernelTileLangSparse). Shape: M query tokens, N query heads, K the latent width, Groups the columns of the
// index list, padded to whole blocks, Batch the distinct cache rows the tokens read (float bits). A CTA holds one token's heads,
// or 64 of them, and walks the whole list whatever part of it is masked. Heads are padded to a power of two, at least 16. TileLang multiplies with
// the warp-group instruction only where a warp's side is a multiple of 64 (AllowWgmma, src/cuda/op/gemm.cc at v0.1.12).
func TileLangSparse(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, h, lat, cols, distinct := s.M, s.N, s.K, s.Groups, Float(s.Batch)
	if t <= 0 || h <= 0 || lat <= 0 || cols <= 0 || cols%tlBlock != 0 || !(distinct > 0) || h > tlHeads && h%tlHeads != 0 {
		return dst, fmt.Errorf("tilelang sparse attention: tokens %d, heads %d, latent %d, columns %d, rows %g", t, h, lat, cols, distinct)
	}
	split, heads := max(h/tlHeads, 1), int64(tlLeastHeads)
	for heads < min(h, tlHeads) {
		heads *= 2
	}
	steps, units := cols/tlBlock, t*split
	scores, row := heads*tlBlock, lat*bf16Bytes
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ = float64(units), float64(units), 1
	w.TCBF16 = float64(steps * scores * lat * tlTensorOps * tlProducts)
	if heads < tlHeads {
		w.MMAV2 = 1
	}
	w.CC = float64(steps * (scores*tlScoreOps + heads*lat)) // and the accumulated output rescaled to the new maximum
	w.SFU = float64(steps * scores)
	w.UChain, w.UGdep = float64(steps*tlBarriers), float64(steps) // the cache rows' addresses are loaded first
	gathered := float64(units * cols * row)
	rest := float64(2*t*h*row + units*cols*tlIndexBytes)
	w.HBM = min(gathered, distinct*float64(row)) + rest
	w.L2 = gathered + rest
	w.Graph = motifs.Graph(&s)
	motifs.Pipelined(&w, tlStages, tlBlock*row)
	return append(dst, w), nil
}

const bf16Bytes = 2

func init() {
	motifs.Register(KernelTRTSparse, TRTSparse)
	motifs.Register(KernelFastTopK, FastTopK)
	motifs.Register(KernelTileLangSparse, TileLangSparse)
}
