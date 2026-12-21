// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports round 3's XQA generation launch on an
// fp8 cache (breadth/lower_attention.py lower_trtllm, the xqa branch over fa_core: packed GQA tile of
// ctaNbQHeads rows by 64 tokens, non-persistent, fp8 MMAs, the dependent round trips of the in-kernel
// multi-block merge and the merge's re-read of the partials; 88021c79a), for the kernel FlashInfer
// 0.7.6.post1 ships: csrc/xqa/mha_sm90.cu (the TRT-LLM kernel, run for an fp8 cache on SM90 with a head
// dim <= 256, flashinfer/xqa.py:385-392@f0f9df2b). The sub-sequence count is Layer 4's (Split); the
// kernel itself drops to one sub-sequence below two tiles and never runs more than the tiles
// (mha_sm90.cu:707-722).

package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// KernelXQA is mha_sm90's decode kernel: one launch, the multi-block merge done by the last CTA of
// each (request, KV head) in the same launch.
const KernelXQA facts.KernelID = 114

// XQA constants of mha_sm90.cu at FlashInfer 0.7.6.post1: the KV tile (gemm0CtaTileNbTokens, :91-93),
// the query-head tile quantum under SWAP_AB (ctaNbQHeads = roundUp(headGrpSize, 8), :88-90; SWAP_AB is
// !SPEC_DEC, :48-50); below multiBlockMinNbTiles (2, :102-103) a request runs one sub-sequence.
const (
	xqaTile   = 64
	xqaQHeads = 8
	// xqaDepSplit is round 3's dependent round trips of a multi-block launch (the semaphore increment,
	// the last CTA's wait and its re-read, mha_sm90.cu:1421-1470); 1 otherwise.
	xqaDepSplit = 3
)

// XQA is KernelXQA for a decode attention problem: Shape {Batch requests, M 1 query row, K keys per
// request, N head dim, Groups Hq<<16|Hkv, In the cache type (fp8), Flags FlagGraph and the window}. The
// bf16 query is read once and converted to fp8 in the kernel (needInputCvt, :113-114); both MMAs run in
// fp8 (MathElem is the cache element, :62-64). A window bounds the keys a request reads.
func XQA(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	b, sq, sk, d := s.Batch, s.M, s.K, s.N
	hq, hkv := Heads(&s)
	if b <= 0 || sq != 1 || sk <= 0 || d <= 0 || hkv <= 0 || hq%hkv != 0 {
		return dst, fmt.Errorf("xqa: rows %d, queries %d, keys %d, head dim %d, heads %d/%d", b, sq, sk, d, hq, hkv)
	}
	if s.In.Bits() != 8 {
		return dst, fmt.Errorf("xqa: a %d-bit cache (only mha_sm90 on the fp8 cache is ported)", s.In.Bits())
	}
	if env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("xqa: no SM count")
	}
	g := hq / hkv
	BM, BN := Cdiv(g, xqaQHeads)*xqaQHeads, int64(xqaTile)
	touch := sk
	if w := Window(&s); w > 0 && w < sk {
		touch = w
	}
	tiles := Cdiv(touch, BN)
	// nbSubSeq = min(tiles, gridDim.y) when multi-block (two tiles or more), else 1: min covers both
	sub := max(min(int64(inst.Split), tiles), 1)
	units := b * hkv * sub
	iters := b * hkv * tiles
	itMean := float64(iters) / float64(units)
	// the longest sub-sequence's tiles over the mean, at least one (tiles are dealt round-robin)
	skew := float64(max(Cdiv(tiles, sub)*units, iters)) / float64(iters)
	qb := b * hq * d * 2
	kvb := b * hkv * touch * 2 * d
	ob := b * hq * d * 2
	dep := int64(1)
	if sub > 1 {
		// partials (fp32 O and the row's max and sum) written by every sub-sequence, re-read by the last
		ob = sub*b*hq*(4*d+4) + sub*b*hq*(4*d+8)
		dep = xqaDepSplit
	}
	hbm := qb + kvb + ob
	l2 := max(qb*sub+iters*BN*2*d+ob, hbm)
	m := motif.NewWork()
	m.Grid, m.Occ, m.Units = float64(units), 1, float64(units)
	m.TCFP8 = float64(2*BM*BN*2*d) * itMean
	m.CC = float64(5*BM*BN+BM*d) * itMean
	m.SFU = float64(BM*BN) * itMean
	m.Skew = skew
	m.HBM, m.L2, m.Dep = float64(hbm), float64(l2), float64(dep)
	m.Graph = Graph(&s)
	return append(dst, m), nil
}

func init() { Register(KernelXQA, XQA) }
