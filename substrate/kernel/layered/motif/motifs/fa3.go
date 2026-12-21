// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports round 3's FA3 launches
// (breadth/lower_attention.py fa3_main_and_tail, fa_core, fa3_combine and tiny; step/recipes/
// vllm-0.35.0.py fa3_rows_launches; 88021c79a), as the vLLM engine's step-IR evaluator (expstep fa3.go) states
// them in closed form, for the bf16 cache. The kernel choice (tile, split, pack, causal or local
// mask, TMA, overlap, AOT scheduling) is Layer 4's: it arrives in the facts.Instance.

package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// FA3 shape and instance encoding, shared with the Layer 4 rule that chooses the instance.
// Shape: Batch requests, M query rows per request, K keys per request, N head dim (keys and
// values), Groups Hq<<16 | Hkv, In the cache element type; Flags FlagGraph, FlagSplitCap (the
// step's tokens are within the static split cap) and the sliding window in bits 16-31 (0: none).
// Instance: Tile[0] BM, Tile[1] BN, Split the splits, Algo the FA3Algo bits.
const (
	FlagSplitCap uint32 = 1 << 8
	WindowShift         = 16

	FA3Causal uint8 = 1 << iota
	FA3Local
	FA3NonTMA
	FA3Pack
	FA3Overlap
	FA3AOT
)

// Heads unpacks Shape.Groups of an attention problem.
func Heads(s *motif.Shape) (hq, hkv int64) { return s.Groups >> 16, s.Groups & 0xffff }

// Window is the attention problem's sliding window (0: none).
func Window(s *motif.Shape) int64 { return int64(s.Flags >> WindowShift) }

// WindowLeft is FA3's left window for keys sk: W-1, or -1 when the window covers every key
// (step/recipes/vllm-0.35.0.py:434-446).
func WindowLeft(w, sk int64) int64 {
	if w <= 0 || w-1 >= sk-1 {
		return -1
	}
	return w - 1
}

// RoundHD is FA3's head-dim instantiation (hopper/flash_api.cpp round_up_headdim).
func RoundHD(d int64) int64 {
	for _, r := range [...]int64{64, 96, 128, 192} {
		if d <= r {
			return r
		}
	}
	return 256
}

// FA3 is the FA3 forward (KernelFA3): the main kernel, the split combine when splits > 1, and the
// one-CTA bookkeeping kernel (the semaphore zero-fill under AOT scheduling without splits;
// prepare_varlen_num_blocks without AOT scheduling, hopper/flash_api.cpp:685-710).
func FA3(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	b, sq, sk, d := s.Batch, s.M, s.K, s.N
	hq, hkv := Heads(&s)
	elem := int64(s.In.Bits() / 8)
	if b <= 0 || sq <= 0 || sk <= 0 || d <= 0 || hkv <= 0 || hq%hkv != 0 {
		return dst, fmt.Errorf("fa3: rows %d, queries %d, keys %d, head dim %d, heads %d/%d", b, sq, sk, d, hq, hkv)
	}
	if elem != 2 {
		return dst, fmt.Errorf("fa3: a %d-byte cache (the fp8 two-level accumulation and its spills are not ported)", elem)
	}
	BM, BN, splits := int64(inst.Tile[0]), int64(inst.Tile[1]), max(int64(inst.Split), 1)
	if BM <= 0 || BN <= 0 {
		return dst, fmt.Errorf("fa3: tile %dx%d", BM, BN)
	}
	a := inst.Algo
	causal, pack, nontma, aot := a&FA3Causal != 0, a&FA3Pack != 0, a&FA3NonTMA != 0, a&FA3AOT != 0
	wl := WindowLeft(Window(&s), sk)
	if (wl >= 0) != (a&FA3Local != 0) {
		return dst, fmt.Errorf("fa3: the instance's local mask disagrees with window %d at %d keys", Window(&s), sk)
	}
	g := hq / hkv
	dm := RoundHD(d)
	gr := Graph(&s)

	ilp := 1.0
	if nwg := max(BM/64, 1); nwg >= 2 {
		ilp = float64(nwg)
	} else if a&FA3Overlap != 0 {
		ilp = float64(nwg + 1)
	}
	gt, heads := int64(1), hq
	if pack {
		gt, heads = g, hkv
	}
	mb, isum, imax := tileIters(sq, sk, gt, BM, BN, pack, causal, wl)
	units := b * heads * mb * splits
	iters := b * heads * isum
	itMean := float64(iters) / float64(max(units, 1))
	itMax := Cdiv(imax, splits)
	slots := int64(env.SMs)
	waves := Cdiv(units, slots)
	skew := 1.0
	if itMean > 0 {
		skew = max(skew, float64(itMax)/itMean/float64(waves))
	}
	mask := int64(1)
	if causal || wl >= 0 {
		mask += Cdiv(BM, BN)
	}
	if wl >= 0 {
		mask += Cdiv(BM, BN) + 1
	}
	mfrac := min(max(float64(mask*b*heads*mb)/float64(max(iters, 1)), 0), 1)
	perCC := float64(8*BM*BN+96*BM+2*BM*dm+4*BM) + float64(6*BM*BN)*mfrac
	perSFU := float64((3*BM*BN + 2*BM) / 2)
	qb := b * sq * hq * d * elem
	touch := sk
	if wl >= 0 {
		touch = min(sk, sq+wl+BN)
	}
	kvb := b * hkv * touch * 2 * d * elem
	ob := b * sq * hq * d * 2
	if splits > 1 {
		ob = splits * b * sq * hq * (4*d + 4)
	}
	hbm := qb + kvb + ob
	l2 := max(qb*splits+iters*BN*2*d*elem+ob, hbm)
	m := motif.NewWork()
	m.Grid, m.Occ, m.Units = float64(min(units, slots)), 1, float64(units)
	m.TCBF16 = float64(4*BM*BN*dm) * itMean
	m.CC, m.SFU, m.Skew = perCC*itMean, perSFU*itMean, skew
	m.HBM, m.L2, m.ILP, m.Graph = float64(hbm), float64(l2), ilp, gr
	if nontma {
		m.Dep = 1
	}
	dst = append(dst, m)
	if splits > 1 {
		kK, kM := int64(128), int64(8)
		if d <= 64 {
			kK, kM = 64, 16
		}
		nrow := b * sq * hq
		c := motif.NewWork()
		c.Grid = float64(max(Cdiv(nrow, kM)*Cdiv(d, kK), 1))
		c.Units, c.Occ = c.Grid, 4
		c.CC, c.SFU = float64(splits*kM*kK*3), float64(splits*kM)
		c.HBM = float64(splits*nrow*(4*d+4) + nrow*d*2)
		c.L2, c.Dep, c.Graph = c.HBM, 2, gr
		dst = append(dst, c)
	}
	switch {
	case !aot:
		dst = append(dst, tiny(3, gr))
	case splits <= 1:
		dst = append(dst, tiny(1, gr))
	}
	return dst, nil
}

// tiny is a one-CTA bookkeeping kernel (lower_attention.py tiny) with dep dependent round trips.
func tiny(dep int64, graph float64) motif.Work {
	w := motif.NewWork()
	w.Units, w.CC, w.HBM, w.L2, w.Dep, w.Graph = 1, 64, 64, 64, float64(dep), graph
	return w
}

// tileIters is lower_attention.tile_iters: the m-blocks and the sum and maximum over them of the
// KV blocks each visits (causal bottom-right aligned; local window [q+sk-sq-wl, q+sk-sq]).
func tileIters(sq, sk, g, BM, BN int64, pack, causal bool, wl int64) (mb, sum, mx int64) {
	r := sq
	if pack {
		r = sq * g
	}
	mb = Cdiv(r, BM)
	nfull := Cdiv(sk, BN)
	for i := int64(0); i < mb; i++ {
		qlo, qhi := i*BM, min((i+1)*BM, r)-1
		if pack {
			qlo, qhi = qlo/g, qhi/g
		}
		nmax := nfull
		if causal || wl >= 0 {
			nmax = min(nfull, floorDiv(qhi+sk-sq, BN)+1)
		}
		var nmin int64
		if wl >= 0 {
			nmin = max(0, floorDiv(qlo+sk-sq-wl, BN))
		}
		it := max(nmax-nmin, 0)
		sum += it
		mx = max(mx, it)
	}
	return mb, sum, mx
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

func init() { Register(KernelFA3, FA3) }
