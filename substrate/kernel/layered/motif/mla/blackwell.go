// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package mla

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The query tile of the generated latent decode: 16 heads to 16 heads a tile, 32 heads in two tiles of 16, up to 64 in
// one padded tile, 128 over a pair of CTAs of 64 (FlashInfer include/flashinfer/trtllm/fmha/fmhaKernels.cuh
// selectMlaGenerationKernel; 24 and 48 heads pad to the next tile).
const (
	swapHeads = 32
	keepHeads = 64
	keyFloor  = 256
	rowFloor  = 64
)

func queryTiles(heads int64) int64 {
	if heads == swapHeads {
		return 2
	}
	return motifs.Cdiv(heads, keepHeads)
}

// TRTDecode (KernelTRTDecode): FlashInfer's generated decode over the shared latent cache. Shape as Absorbed.
func TRTDecode(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hk := heads(&s)
	rope := Dim(&s)
	if hk != 1 || hq <= 0 || s.N <= 0 || rope <= 0 || s.Batch <= 0 || s.M <= 0 || s.K <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("mla trt decode: heads %d/%d, latent %d, rope %d, requests %d, queries %d, keys %d", hq, hk, s.N, rope, s.Batch, s.M, s.K)
	}
	f, sms := &trtform.LatentDecode, float64(env.SMs)
	rows := hq * s.M
	tiles, read := float64(queryTiles(rows)), f.ReadBF16
	if s.In.Bits() < 16 {
		read = f.ReadFP8
	}
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = sms, sms, 1, motifs.Graph(&s)
	w.HBM = float64(s.Batch*s.K*(s.N+rope)*elemBytes(&s)) * read * (1 + f.Again*(tiles-1))
	w.Clocks = float64(s.Batch) * (f.Tile*tiles + f.Head*float64(rows)) / sms
	w.Dep = f.Trips + f.KeyTrips*doublings(s.K, keyFloor)
	return append(dst, w), nil
}

// latentPrefill (KernelTRTPrefill, KernelFA4Prefill): the causal launch over the new tokens, or with FlagContext the
// rectangle over the cached prefix. Shape as Prefill and Context.
func latentPrefill(f *trtform.LatentPrefillForm) motifs.Func {
	return func(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
		hq, hk := heads(&s)
		if hq <= 0 || hk != hq || s.N <= 0 || Dim(&s) <= 0 || s.Batch <= 0 || s.M <= 0 || s.K <= 0 || env == nil || env.SMs <= 0 {
			return dst, fmt.Errorf("mla prefill: heads %d/%d, dims %d/%d, requests %d, queries %d, keys %d", hq, hk, s.N, Dim(&s), s.Batch, s.M, s.K)
		}
		m, sms := float64(s.M), float64(env.SMs)
		scores := m * float64(s.K)
		if s.Flags&FlagContext == 0 {
			scores = float64(s.M*s.M/2)*trtform.Attention.Causal + float64(s.M/2)*f.Edge
		}
		w := motif.NewWork()
		w.Grid, w.Units, w.Occ, w.Graph = sms, sms, 1, motifs.Graph(&s)
		w.Clocks = float64(s.Batch*hq) * (scores*(f.ScoreClocks+f.ExpClocks/motifs.ExpRate(env)) + f.Head) / sms
		w.HBM = float64(s.Batch * s.M * hq * (s.N + Dim(&s)) * 2 * bf16)
		w.Dep = f.Trips + f.QueryTrips*doublings(s.M, rowFloor)
		return append(dst, w), nil
	}
}

// doublings is the doublings of n above floor.
func doublings(n, floor int64) float64 { return max(math.Log2(float64(n)/float64(floor)), 0) }
