// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package mla

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/exceptions"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

const rowFloor = 64

// The launcher's choice of a latent decode's kernel (FlashInfer include/flashinfer/trtllm/fmha/fmhaKernels.cuh
// selectMlaGenerationKernel).
const (
	swapHeads    = 32   // at most this many query heads always swap the operands: queries of 16 stream against 256 keys
	pairHeads    = 128  // this many run as a pair of blocks of 64
	halfTile     = 24   // this many pad to one tile of 32
	swapKeys     = 1024 // more heads swap only while a block has at most this many keys
	swapTile     = 16
	smallestTile = 8
	keepTile     = 64
	splitStep    = 256 // the keys a further block is worth to that choice
	pairValues   = 256 // the value numbers each of a pair writes
)

const (
	tile8 = iota
	tile16
	tile32
	tile64
	tilePair
)

// TRTDecode (KernelTRTDecode): FlashInfer's generated decode over the shared latent cache. Shape as Absorbed. The values
// are the first numbers of the keys, and a step reads both. Its tiles do not overlap: a tile's reads, products and softmax
// follow one another once before the longest of them sets the pace. Wide[0], where stated, says that the keys are chosen rows
// of the cache and how many different ones the requests may read together.
func TRTDecode(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hk := heads(&s)
	rope := Dim(&s)
	if hk != 1 || hq <= 0 || s.N <= 0 || rope < 0 || s.Batch <= 0 || s.M <= 0 || s.K <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("mla trt decode: heads %d/%d, latent %d, rope %d, requests %d, queries %d, keys %d", hq, hk, s.N, rope, s.Batch, s.M, s.K)
	}
	sms, rows := int64(env.SMs), hq*s.M
	asked := s.Batch * motifs.Cdiv(rows, swapTile)
	longest := motifs.Longest(&s)
	per := motifs.Cdiv(longest, min(motifs.Cdiv(longest, splitStep), max(1, sms/asked)))
	swap := rows <= swapHeads || per <= swapKeys && asked <= sms
	kind := tile64
	switch {
	case swap && rows <= smallestTile:
		kind = tile8
	case swap && rows == halfTile:
		kind = tile32
	case swap:
		kind = tile16
	case rows == pairHeads:
		kind = tilePair
	}
	t := &trtform.LatentTiles[kind]
	units := s.Batch * motifs.Cdiv(rows, t.Rows)
	split := motifs.SplitKeys(longest, t.KeyStep, units, sms)
	blocks := units * split
	values := s.N // a block's value numbers: the launcher cuts them in two or four while SMs are free
	switch {
	case kind == tilePair:
		values = min(values, pairValues)
	case blocks*4 <= sms:
		values /= 4
	case blocks*2 <= sms:
		values /= 2
	}
	if kind != tilePair {
		blocks *= motifs.Cdiv(s.N, values)
	}
	keys := motifs.Busiest(s.K, longest, motifs.Cdiv(blocks, sms), min(units, sms))
	steps := float64(t.KeyStep / trtform.KeyTile * motifs.Cdiv(motifs.Cdiv(keys, t.KeyStep), split))
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = float64(sms), float64(sms), 1, motifs.Graph(&s)
	tiles := float64(motifs.Cdiv(blocks, sms))
	step := s.N + rope + values
	load, product := float64(trtform.KeyTile*step*elemBytes(&s)), motifs.ProductClocks(trtform.KeyTile*t.Rows*step)
	pace, cached := max(product, t.Score), s.Batch*s.K
	if s.Wide[0] > 0 { // chosen rows: each comes in boxes of its own, and rows that several requests choose are fetched once
		cached = min(cached, s.Wide[0])
		boxes := motifs.Cdiv((s.N+rope)*elemBytes(&s), trtform.RowBox) + motifs.Cdiv(values*elemBytes(&s), trtform.RowBox)
		gather := float64(trtform.KeyTile*boxes*trtform.RowBox) / trtform.ScatterBytes
		pace, product, load = max(pace, gather), product+gather, 0
	}
	w.Clocks, w.Load = tiles*(steps-1)*pace, tiles*(steps-1)*load
	w.Tail, w.TailLoad, w.TailTrips = tiles*(product+t.Score+t.Final), tiles*load, tiles*t.Trips
	w.UGdep = trtform.FrontTrips
	w.HBM = float64(cached*(s.N+rope)*elemBytes(&s) + s.Batch*rows*(2*s.N+rope)*bf16)
	motifs.Join(&w, split)
	dst = append(dst, w)
	if split > 1 && t.Rows == keepTile {
		sum := motif.NewWork() // these kernels leave the partial results to a launch of its own
		sum.Units, sum.Graph = sum.Grid, w.Graph
		dst = append(dst, sum)
	}
	return dst, nil
}

// TRTPrefill (KernelTRTPrefill) is the generated prefill whose keys are the values' width plus the rope's. Shape as
// Prefill and Context; query heads that share a key head read its keys and values once.
func TRTPrefill(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hk := heads(&s)
	if hq <= 0 || hk <= 0 || hq%hk != 0 || s.N <= 0 || Dim(&s) <= 0 || s.Batch <= 0 || s.M <= 0 || s.K <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("mla prefill: heads %d/%d, dims %d/%d, requests %d, queries %d, keys %d", hq, hk, s.N, Dim(&s), s.Batch, s.M, s.K)
	}
	p := motifs.PrefillLaunch{Units: s.Batch * hq, Queries: s.M, Causal: s.Flags&FlagContext == 0}
	if !p.Causal {
		p.Cached = s.K
	}
	pair := s.N + Dim(&s)
	p.Scores = motifs.ProductClocks(trtform.KeyTile * trtform.KeyTile * s.N)
	p.Sums = motifs.ProductClocks(trtform.KeyTile * trtform.KeyTile * Dim(&s))
	p.TileBytes = float64(trtform.KeyTile*s.N*bf16) + float64(trtform.KeyTile*pair*bf16)*motifs.Ratio(hk, hq)
	w := p.Work(Dim(&s), env)
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// latentPrefill (KernelFA4Prefill): the causal launch over the new tokens, or with FlagContext the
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
			scores = float64(s.M*s.M/2)*f.Causal + float64(s.M/2)*f.Edge
		}
		w := motif.NewWork()
		w.Outside = &exceptions.LatentFA4
		w.Grid, w.Units, w.Occ, w.Graph = sms, sms, 1, motifs.Graph(&s)
		w.Clocks = float64(s.Batch*hq) * (scores*(f.ScoreClocks+f.ExpClocks/motifs.ExpRate(env)) + f.Head) / sms
		w.HBM = float64(s.Batch * s.M * hq * (s.N + Dim(&s)) * 2 * bf16)
		w.Dep = f.Trips + f.QueryTrips*doublings(s.M, rowFloor)
		return append(dst, w), nil
	}
}

// doublings is the doublings of n above floor.
func doublings(n, floor int64) float64 { return max(math.Log2(float64(n)/float64(floor)), 0) }
