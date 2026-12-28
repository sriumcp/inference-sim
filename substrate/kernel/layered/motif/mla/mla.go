// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports round 3's latent-attention (MLA) launches at 88021c79a: breadth/lower_mla.py tiny (:369-370),
// elementwise (:319-323), _tile_nblocks (:472-484), attn_tiles (:514-560), fa3_mla_absorbed (:563-582)
// and fa3_mha_prefill (:585-603); breadth/lower_sparse.py gemm (:208-238, the coarse batched bf16
// GEMM step/recipes/vllm-0.35.0.py bmm_bf16 prices torch.bmm with); breadth/lower_attention.py
// kv_store (:384-391) for the one latent row concat_and_cache_mla writes. Their Go closed form is
// the vLLM engine's step-IR evaluator (expstep kimi_mla.go). Kernel sources at vLLM 3b3ffc97: vllm-flash-attn
// 8bfb5666 hopper (FA3: PackGQA, the q_v latent operand, the persistent tile scheduler, the split
// combine), csrc/cache_kernels.cu concat_and_cache_mla, vllm/v1/attention/ops/merge_attn_states.py.
//
// Package mla is the latent-attention motif family (KernelIDs 90-99): counts only, no θ, no time.
// The tile and split of each attention launch are Layer 4's choice (facts.Instance).
package mla

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The family's kernels.
const (
	// KernelKVStore is concat_and_cache_mla: one CTA per token writing one latent row (no value row).
	KernelKVStore facts.KernelID = 90
	// KernelBMM is a batched bf16 GEMM (torch.bmm over heads) with its split-K reduction.
	KernelBMM facts.KernelID = 91
	// KernelAbsorbed is FA3 over the shared latent cache (FLASH_ATTN_MLA's decode path): the metadata
	// kernel, the PackGQA main kernel and the split combine.
	KernelAbsorbed facts.KernelID = 92
	// KernelPrefill is FA3's causal MHA prefill over the new tokens (the MLA prefill path): the
	// metadata kernel, the main kernel and the split combine.
	KernelPrefill facts.KernelID = 93
	// KernelContext is FA3 non-causal over a request's cached prefix (the chunked-context pass).
	KernelContext facts.KernelID = 94
	// KernelElementwise is an attention auxiliary streaming kernel (KV gather, merge of states).
	KernelElementwise facts.KernelID = 95
	// KernelTRTDecode, KernelTRTPrefill and KernelFA4Prefill are the compute capability 10 kernels of the same problems
	// (blackwell.go).
	KernelTRTDecode  facts.KernelID = 96
	KernelTRTPrefill facts.KernelID = 98
	KernelFA4Prefill facts.KernelID = 99
)

// Shape flags of the family (a motif's own flags start at bit 8; DimShift carries a head dim).
const (
	// FlagMLA marks a problem a latent-attention rule answers (Layer 4 reads it on the shared rows).
	FlagMLA uint32 = 1 << 12
	// FlagSplitCap: the decode path's tokens are within the capture ceiling, so the static split
	// bound is 32 (flashattn_mla.py:227-232@3b3ffc97); else 1.
	FlagSplitCap uint32 = 1 << 13
	// FlagAbsorbed marks the absorbed decode path's attention, FlagContext the chunked-context pass;
	// an attention problem with neither is the prefill over new tokens.
	FlagAbsorbed uint32 = 1 << 14
	FlagContext  uint32 = 1 << 15
	// DimShift is where an attention problem's second head dim sits in Flags (bits 16-27).
	DimShift = 16
	dimMask  = 0xfff
)

// Dim is the head dim a problem carries in its Flags.
func Dim(s *motif.Shape) int64 { return int64(s.Flags>>DimShift) & dimMask }

// Launch constants of round 3 (breadth/lower_mla.py): elementwise 256 threads x 8 elements, occupancy
// 8; the metadata kernel 1000 CUDA-core operations and 2 dependent trips; the combine 32 rows per CTA.
const (
	ewThreads     int64 = 256
	ewVec         int64 = 8
	ewOcc               = 8
	tinyCC              = 1000
	tinyDep             = 2
	combineRows   int64 = 32
	combineOcc          = 8
	reduceElems   int64 = 4096
	reduceOcc           = 8
	bmmSplitK     int64 = 512
	bmmTileWide   int64 = 128
	bmmTileNarrow int64 = 64
	wgRows        int64 = 64
	kvMaxThreads  int64 = 512
	smThreads     int64 = 2048
	maxCTAs       int64 = 32
	bf16          int64 = 2
	fp32          int64 = 4
)

// KVStore (KernelKVStore). Shape: M tokens, Groups latent heads (1), N the latent row width
// (kv_lora_rank + rope dim), K element bytes; Batch host actions riding on the launch; FlagGraph.
func KVStore(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.Groups <= 0 || s.N <= 0 || s.K <= 0 {
		return dst, fmt.Errorf("mla kv store: heads %d, width %d, element bytes %d", s.Groups, s.N, s.K)
	}
	tok := max(s.M, 1)
	elems := s.Groups * s.N
	thr := min(elems, kvMaxThreads)
	w := motif.NewWork()
	w.Grid, w.Units = float64(tok), float64(tok)
	w.Occ = float64(min(maxCTAs, smThreads/max(thr, 32)))
	w.CC = float64(2 * elems)
	w.HBM = float64(tok * (elems*(2+s.K) + 8))
	w.L2 = w.HBM
	w.Dep = 2
	w.Graph = motifs.Graph(&s)
	w.HostOps = float64(s.Batch)
	return append(dst, w), nil
}

// BMM (KernelBMM): round 3's coarse batched GEMM. Shape: M rows, N, K, Batch the batch (heads);
// FlagGraph. Tile 64 x 128 at M <= 64, else 128 x 128; split-K to fill the SMs when the tiles are
// fewer and K is long (K / 512 splits at most), with its reduction.
func BMM(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.N <= 0 || s.K <= 0 || s.Batch <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("mla bmm: shape %+v", s)
	}
	m, n, k, bh := max(s.M, 1), s.N, s.K, s.Batch
	bm := bmmTileWide
	if m <= bmmTileNarrow {
		bm = bmmTileNarrow
	}
	tiles := bh * motifs.Cdiv(m, bm) * motifs.Cdiv(n, bmmTileWide)
	split := min(max(int64(env.SMs)/tiles, 1), max(k/bmmSplitK, 1))
	units := float64(tiles * split)
	kSplit := float64(k) / float64(split)
	hbm := float64(bh * (m*k*bf16 + n*k*bf16 + m*n*bf16))
	l2 := float64(tiles*split*(bm+bmmTileWide)*bf16)*kSplit + float64(bh*m*n*bf16)
	g := motifs.Graph(&s)
	w := motif.NewWork()
	w.Grid, w.Units = units, units
	w.TCBF16 = float64(2*bm*bmmTileWide) * kSplit
	w.HBM, w.L2, w.Graph = hbm, math.Max(l2, hbm), g
	dst = append(dst, w)
	if split <= 1 {
		return dst, nil
	}
	r := motif.NewWork()
	r.Grid = float64(motifs.Cdiv(bh*m*n, reduceElems))
	r.Units, r.Occ = r.Grid, reduceOcc
	r.HBM = float64(bh * m * n * (fp32*split + bf16))
	r.L2, r.CC, r.Graph = r.HBM, float64(reduceElems*split), g
	return append(dst, r), nil
}

// Elementwise (KernelElementwise): lower_mla.elementwise. Shape: M elements, N bytes moved, Batch
// CUDA-core and Groups SFU operations per element; FlagGraph.
func Elementwise(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	per := ewThreads * ewVec
	w := motif.NewWork()
	w.Grid = float64(max(motifs.Cdiv(max(s.M, 0), per), 1))
	w.Units, w.Occ = w.Grid, ewOcc
	w.CC, w.SFU = float64(per*s.Batch), float64(per*s.Groups)
	w.HBM, w.L2, w.Graph = float64(s.N), float64(s.N), motifs.Graph(&s)
	if motif.SerialPath && s.N > 0 {
		w.Dep = 1 // each store waits on its load
	}
	return append(dst, w), nil
}

// tiny is the one-CTA metadata kernel (lower_mla.tiny).
func tiny(graph float64) motif.Work {
	w := motif.NewWork()
	w.Units, w.CC, w.Dep, w.Graph = 1, tinyCC, tinyDep, graph
	return w
}

// heads unpacks Shape.Groups: query heads << 16 | KV heads.
func heads(s *motif.Shape) (hq, hk int64) { return s.Groups >> 16, s.Groups & 0xffff }

// Absorbed (KernelAbsorbed): FA3 with q = q_pe (rope dim), q_v = the absorbed q_nope (the latent
// width) over one shared latent KV head, PackGQA, causal. Shape: Batch requests, M query rows per
// request, K keys, N the latent width (dv), Groups Hq<<16 | 1, In the cache type, the rope dim in
// Flags (Dim); FlagGraph. Instance: Tile (BM, BN), Split. Wide[0], where stated, is how many different rows of the cache the
// requests may read together (as TRTDecode's), each fetched from GPU memory once. The critical path is FA3's first consumer
// warpgroup: (dqk + dv) / (dqk + dv/2) of the tensor work in parallel, one P hand-off per KV block.
func Absorbed(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hk := heads(&s)
	dv, rope := s.N, Dim(&s)
	if hk != 1 || hq <= 0 || dv <= 0 || rope <= 0 {
		return dst, fmt.Errorf("mla absorbed: heads %d/%d, latent %d, rope %d", hq, hk, dv, rope)
	}
	dqk := dv + rope
	ilp := float64(2*(dqk+dv)) / float64(2*dqk+dv)
	g := motifs.Graph(&s)
	dst = append(dst, tiny(g))
	return tiles(dst, inst, env, tileArgs{b: s.Batch, hk: 1, g: hq, lq: s.M, lk: s.K, dqk: dqk, dv: dv,
		packed: true, causal: true, kvRow: dqk * elemBytes(&s), distinct: s.Wide[0], graph: g, ilp: ilp, chain: 1, dynamic: true})
}

// Prefill (KernelPrefill): FA3's varlen causal MHA prefill over the new tokens. Shape: Batch
// requests, M = K the new tokens per request, N the q/k head dim, Groups H<<16 | H, the v head dim
// in Flags (Dim); FlagGraph. Instance: Tile (BM, BN), Split. FA3 runs BM/64 consumer warpgroups.
func Prefill(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hk := heads(&s)
	dv := Dim(&s)
	if hq <= 0 || hk != hq || s.N <= 0 || dv <= 0 {
		return dst, fmt.Errorf("mla prefill: heads %d/%d, dims %d/%d", hq, hk, s.N, dv)
	}
	g := motifs.Graph(&s)
	dst = append(dst, tiny(g))
	return tiles(dst, inst, env, tileArgs{b: s.Batch, hk: hk, g: 1, lq: s.M, lk: s.K, dqk: s.N, dv: dv,
		causal: true, kvRow: (s.N + dv) * bf16, graph: g, ilp: float64(int64(inst.Tile[0]) / wgRows), dynamic: true})
}

// Context (KernelContext): FA3 non-causal over each request's cached prefix (one context chunk),
// returning the LSE for the merge. Shape as Prefill with K the prefix length.
func Context(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hk := heads(&s)
	dv := Dim(&s)
	if hq <= 0 || hk != hq || s.N <= 0 || dv <= 0 {
		return dst, fmt.Errorf("mla context: heads %d/%d, dims %d/%d", hq, hk, s.N, dv)
	}
	return tiles(dst, inst, env, tileArgs{b: s.Batch, hk: hk, g: 1, lq: s.M, lk: s.K, dqk: s.N, dv: dv,
		kvRow: (s.N + dv) * bf16, graph: motifs.Graph(&s), ilp: float64(int64(inst.Tile[0]) / wgRows)})
}

func elemBytes(s *motif.Shape) int64 { return max(int64(s.In.Bits()/8), 1) }

type tileArgs struct {
	b, hk, g, lq, lk, dqk, dv int64
	packed, causal, dynamic   bool
	kvRow, distinct           int64 // a cached row's bytes, and the different rows read (0: every request its own)
	graph, ilp, chain         float64
}

// tiles is lower_mla.attn_tiles for one row, persistent at occupancy 1, plus the split combine.
func tiles(dst []motif.Work, inst facts.Instance, env *motif.Env, a tileArgs) ([]motif.Work, error) {
	bm, bn, sp := int64(inst.Tile[0]), int64(inst.Tile[1]), max(int64(inst.Split), 1)
	if bm <= 0 || bn <= 0 || a.b <= 0 || a.lq <= 0 || a.lk <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("mla attention: tile %dx%d, rows %d, queries %d, keys %d", bm, bn, a.b, a.lq, a.lk)
	}
	mt, nbt, nbm := TileBlocks(a.lq, a.lk, a.g, bm, bn, a.packed, a.causal)
	hq := a.hk * a.g
	hm := a.hk
	if !a.packed {
		hm = hq
	}
	S := float64(env.SMs)
	const occ = 1
	s := float64(sp)
	units := float64(a.b * hm * mt * sp)
	nbMean := float64(a.b*hm*nbt) / units
	nbMax := math.Ceil(float64(nbm) / s)
	skew := math.Max(nbMax/nbMean, 1)
	if a.dynamic {
		wv := math.Ceil(units / (S * occ))
		skew = math.Max(math.Max(nbMax, units*nbMean/(S*occ))/(wv*nbMean), 1)
	}
	ntok := a.b * hq * a.lq
	qb := float64(ntok * a.dqk * bf16)
	kvb := float64(a.b * a.hk * a.lk * a.kvRow)
	if a.distinct > 0 {
		kvb = math.Min(kvb, float64(a.distinct*a.kvRow))
	}
	ob := float64(ntok * a.dv * bf16)
	part := 0.0
	if sp > 1 {
		part = float64(ntok * (a.dv + 1) * fp32 * sp)
	}
	l2 := qb + float64(a.b*hm*nbt*bn*a.kvRow) + ob + part
	w := motif.NewWork()
	w.Grid, w.Occ, w.Units = math.Min(units, S*occ), occ, units
	w.TCBF16 = float64(2*bm*bn*(a.dqk+a.dv)) * nbMean
	w.CC, w.SFU, w.Skew = float64(4*bm*bn)*nbMean, float64(bm*bn)*nbMean, skew
	w.HBM = qb + math.Min(kvb, l2) + ob + part
	w.L2 = math.Max(l2, qb+kvb+ob+part)
	w.Graph, w.ILP, w.UChain = a.graph, a.ilp, a.chain*nbMean
	dst = append(dst, w)
	if sp <= 1 {
		return dst, nil
	}
	c := motif.NewWork()
	c.Grid = float64(max(motifs.Cdiv(ntok, combineRows), 1))
	c.Units, c.Occ = c.Grid, combineOcc
	c.CC, c.SFU, c.Dep = float64(combineRows*a.dv*sp*3), float64(combineRows*sp), 1
	c.HBM = float64(ntok*(a.dv+1)*fp32*sp + ntok*a.dv*bf16)
	c.L2, c.Graph = c.HBM, a.graph
	return append(dst, c), nil
}

// TileBlocks is lower_mla._tile_nblocks: the m-tiles per (request, head) and the total and largest
// KV-block counts over them (causal bottom-right aligned; packed rows interleave the q heads).
func TileBlocks(lq, lk, g, bm, bn int64, packed, causal bool) (mt, sum, mx int64) {
	rows := lq
	if packed {
		rows = lq * g
	}
	mt = motifs.Cdiv(rows, bm)
	if !causal || lq == 1 {
		nb := motifs.Cdiv(lk, bn)
		return mt, mt * nb, nb
	}
	for i := int64(0); i < mt; i++ {
		last := min((i+1)*bm-1, rows-1)
		lastq := last
		if packed {
			lastq = last / g
		}
		keys := min(lk, lk-lq+lastq+1)
		nb := motifs.Cdiv(keys, bn)
		sum += nb
		mx = max(mx, nb)
	}
	return mt, sum, mx
}

func init() {
	motifs.Register(KernelKVStore, KVStore)
	motifs.Register(KernelBMM, BMM)
	motifs.Register(KernelAbsorbed, Absorbed)
	motifs.Register(KernelPrefill, Prefill)
	motifs.Register(KernelContext, Context)
	motifs.Register(KernelElementwise, Elementwise)
	motifs.Register(KernelTRTDecode, TRTDecode)
	motifs.Register(KernelTRTPrefill, TRTPrefill)
	motifs.Register(KernelFA4Prefill, latentPrefill(&trtform.LatentPrefillFA4))
}
