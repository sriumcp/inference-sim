// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports round 3's FA4 sm90 launches
// (step/recipes/_arch_gemma4.py fa4_launches over breadth/lower_attention.py fa_core, non-persistent,
// d_mma = d, qk_mult, tc_fp8 and ilp, and fa3_combine; 88021c79a), as the vLLM engine's step-IR evaluator (expstep
// fa4.go) states them in closed form, for an fp8 KV cache. The kernel choice (tile, splits, packing,
// local mask, native fp8 query) is Layer 4's: it arrives in the facts.Instance.

package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// KernelFA4 is the FA4 (flash_attn.cute) sm90 forward: the main kernel and, with splits, the
// combine.
const KernelFA4 facts.KernelID = 110

// The FA4 instance's Algo bits: the call packs the query heads of a KV head into one tile row
// block (GQA packing), masks a local window, and runs the query natively in fp8 (else the query is
// bf16 and the fp8 cache is dequantized, both MMAs in fp8).
const (
	FA4Pack uint8 = 1 << iota
	FA4Local
	FA4Native
)

// FA4 work per tile iteration and launch (lower_attention.py fa_core, fa3_combine at 88021c79a):
// the dependent round trips of a d <= 256 call, and the combine's rows per CTA and threads.
const (
	fa4Dep        = 3
	fa4WGRows     = 64 // query rows per math warp-group (VFA config.py:526-528)
	fa4BigHeadDim = 256
	fa4CombOcc    = 4
	// The dequant path's PV: a warp-group owns at most 256 columns of V (fa4PVHalf), in chunks of
	// 64 (pv_cols, flash_fwd_sm90.py:2426,3188-3191); the probabilities' split costs a scale, two
	// conversions, a subtraction, the residual's scale and its conversion per element (:3391-3394).
	fa4PVHalf    = 256
	fa4PVCols    = 64
	fa4PSplitOps = 6
)

// FA4 is KernelFA4 for an attention problem: Shape {Batch requests, M query rows and K keys per
// request, N head dim, Groups Hq<<16|Hkv, In the cache type (fp8), Flags FlagGraph and the window}.
// A head dim above 256 runs two math warp-groups per 64 rows and one dependent round trip per wave
// per tile (3 per wave); the fp8 MMAs read one byte per K and V element, the query one (native) or
// two bytes. Round 3 priced the d 512 QK twice (qk_mult 2, "both warp-groups compute S"); at the
// pin the second pass is the query's residual term of the compensated dequant path, below.
func FA4(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	b, sq, sk, d := s.Batch, s.M, s.K, s.N
	hq, hkv := Heads(&s)
	if b <= 0 || sq <= 0 || sk <= 0 || d <= 0 || hkv <= 0 || hq%hkv != 0 {
		return dst, fmt.Errorf("fa4: rows %d, queries %d, keys %d, head dim %d, heads %d/%d", b, sq, sk, d, hq, hkv)
	}
	if s.In.Bits() != 8 {
		return dst, fmt.Errorf("fa4: a %d-bit cache (only the fp8 cache is ported)", s.In.Bits())
	}
	BM, BN, splits := int64(inst.Tile[0]), int64(inst.Tile[1]), max(int64(inst.Split), 1)
	if BM <= 0 || BN <= 0 {
		return dst, fmt.Errorf("fa4: tile %dx%d", BM, BN)
	}
	if env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("fa4: no SM count")
	}
	a := inst.Algo
	pack, local, native := a&FA4Pack != 0, a&FA4Local != 0, a&FA4Native != 0
	g := hq / hkv
	wl := int64(-1)
	if w := Window(&s); local && w-1 < sk-1 {
		wl = w - 1
	}
	causal := sq > 1 && wl < 0
	big := d > fa4BigHeadDim
	nwg := BM / fa4WGRows
	qkMult, pvMult := int64(1), int64(1)
	if big {
		nwg *= 2 // atom_layout_n 2: two warp-groups split S's columns (flash_fwd_sm90.py:183-191)
	}
	// The fp8-KV dequant path (a bf16 query on the fp8 cache) runs compensated fp8 MMAs: the query
	// split into an e4m3 high and residual term (both through QK), the probabilities likewise
	// (both through PV), each PV pass a synchronous commit group per 64-column chunk of a
	// warp-group's half of V, folded into O in fp32 (VFA flash_fwd_sm90.py:3123-3149 QK,
	// :3219-3232 PV, :3247-3259 fold, :3386-3394 the probabilities' split; :108-119,140-142).
	dequant := !native
	var chain, extraCC int64
	if dequant {
		qkMult, pvMult = 2, 2
		chain = 1 + 2*min(fa4PVHalf, d)/fa4PVCols
		extraCC = fa4PSplitOps*BM*BN + 2*BM*d
	}
	hu, pg := hq, int64(1)
	if pack {
		hu, pg = hkv, g
	}
	mb, isum, imax := tileIters(sq, sk, pg, BM, BN, pack, causal, wl)
	units := b * hu * mb * splits
	waves := Cdiv(units, int64(env.SMs))
	dep := int64(fa4Dep)
	if big {
		dep *= waves
	}
	tot := b * hu * isum
	itMean := float64(tot) / float64(max(units, 1))
	// skew is the longest unit's iterations over the mean unit's, at least one (all integers:
	// itMax*units against the total).
	skew := float64(max(Cdiv(imax, splits)*units, tot)) / float64(max(tot, 1))
	elemQ := int64(2)
	if native {
		elemQ = 1
	}
	qb := b * sq * hq * d * elemQ
	touch := sk
	if wl >= 0 {
		touch = min(sk, sq+wl+BN)
	}
	kvb := b * hkv * touch * 2 * d // one byte per K and V element
	ob := b * sq * hq * d * 2
	if splits > 1 {
		ob = splits * b * sq * hq * (4*d + 4)
	}
	hbm := float64(qb + kvb + ob)
	l2 := max(float64(qb*splits)+float64(tot)*float64(BN*2*d)+float64(ob), hbm)
	gr := Graph(&s)

	m := motif.NewWork()
	m.Grid, m.Occ, m.Units = float64(units), 1, float64(units)
	m.TCFP8 = float64(2*BM*BN*(qkMult*d+pvMult*d)) * itMean
	m.CC = float64(5*BM*BN+BM*d+extraCC) * itMean
	m.UChain = float64(chain) * itMean
	m.SFU = float64(BM*BN) * itMean
	m.Skew = skew
	m.HBM, m.L2, m.Dep = hbm, l2, float64(dep)
	m.ILP = float64(max(nwg, 1))
	m.Graph = gr
	dst = append(dst, m)
	if splits > 1 {
		dst = append(dst, fa4Combine(b*sq*hq, d, splits, gr))
	}
	return dst, nil
}

// fa4Combine is fa3_combine over nrow query-head rows of head dim d from splits partials: CTAs of
// kM rows by kK columns (kK 128, or 64 for d <= 64, with kM 16).
func fa4Combine(nrow, d, splits int64, gr float64) motif.Work {
	kK, kM := int64(128), int64(8)
	if d <= 64 {
		kK, kM = 64, 16
	}
	c := motif.NewWork()
	c.Grid = float64(max(Cdiv(nrow, kM)*Cdiv(d, kK), 1))
	c.Units, c.Occ = c.Grid, fa4CombOcc
	c.CC, c.SFU = float64(splits*kM*kK*3), float64(splits*kM)
	c.HBM = float64(splits*nrow*(4*d+4) + nrow*d*2)
	c.L2, c.Dep, c.Graph = c.HBM, 2, gr
	return c
}

func init() { Register(KernelFA4, FA4) }
