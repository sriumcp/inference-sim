// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package csa

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// FlagScoreBuffer marks the releases that select every token's blocks from one score buffer (trtform.BlockSparseBuffer).
const FlagScoreBuffer = 1 << 8

// The kernels of MiniMax-M3's block-sparse attention on vLLM. Each has N index heads (one a key-value head).
const (
	KernelBlockScoreDecode  facts.KernelID = 122 // M requests, K the cached index keys they score
	KernelBlockTopK         facts.KernelID = 123 // M decode requests and K prefill tokens
	KernelBlockAttendDecode facts.KernelID = 124 // M requests, Groups query heads, K keys a request reads (float bits), Batch bytes read
	KernelBlockScore        facts.KernelID = 125 // K index scores of a prefill
	KernelBlockLists        facts.KernelID = 126 // M requests: the lists of the queries that read a block
	KernelBlockAttend       facts.KernelID = 127 // M tokens, Groups query heads, K keys the tokens read together
)

func blockSparse(name string, w func(f *trtform.BlockSparseForm, s *motif.Shape, w *motif.Work)) motifs.Func {
	return func(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
		if s.N <= 0 || s.M < 0 || s.K < 0 || env == nil || env.SMs <= 0 {
			return dst, fmt.Errorf("%s: rows %d, index heads %d, keys %d", name, s.M, s.N, s.K)
		}
		k, sms := motif.NewWork(), float64(env.SMs)
		k.Grid, k.Units, k.Occ, k.Graph = sms, sms, 1, motifs.Graph(&s)
		f := &trtform.BlockSparseTriton
		if s.Flags&FlagScoreBuffer != 0 {
			f = &trtform.BlockSparseBuffer
		}
		w(f, &s, &k)
		k.Clocks /= sms
		return append(dst, k), nil
	}
}

func init() {
	motifs.Register(KernelBlockScoreDecode, blockSparse("block scores", func(f *trtform.BlockSparseForm, s *motif.Shape, w *motif.Work) {
		w.HBM = float64(s.Batch) * f.DecodeIO
	}))
	motifs.Register(KernelBlockTopK, blockSparse("block top-k", func(f *trtform.BlockSparseForm, s *motif.Shape, w *motif.Work) {
		w.Clocks = float64(s.M*s.N)*f.DecodeTopK + float64(s.K)*(f.TopK+float64(s.N)*f.TopKHead)
	}))
	motifs.Register(KernelBlockAttendDecode, blockSparse("block-sparse decode", func(f *trtform.BlockSparseForm, s *motif.Shape, w *motif.Work) {
		w.Clocks = float64(s.M*s.Groups)*Float(s.K)*f.DecodeKey + float64(s.M)*f.DecodeRow
		w.HBM, w.Dep = float64(s.Batch), f.DecodeTrips
	}))
	motifs.Register(KernelBlockScore, blockSparse("prefill block scores", func(f *trtform.BlockSparseForm, s *motif.Shape, w *motif.Work) {
		w.Clocks = float64(s.K*s.N) * f.Score
	}))
	motifs.Register(KernelBlockLists, blockSparse("block lists", func(f *trtform.BlockSparseForm, s *motif.Shape, w *motif.Work) {
		w.Clocks, w.Dep = float64(s.M)*f.Lists, f.Trips
	}))
	motifs.Register(KernelBlockAttend, blockSparse("block-sparse prefill", func(f *trtform.BlockSparseForm, s *motif.Shape, w *motif.Work) {
		w.Clocks = float64(s.K*s.Groups)*f.Key + float64(s.M*s.Groups)*f.Query
	}))
}
