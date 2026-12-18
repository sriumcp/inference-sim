// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md): the
// Gemma 4 FA4 sm90 attention ops of the step recipes (recipes/_arch_gemma4.py _attn_ops dec / pre, with the
// call-wide choices of _fa4_call and the launches of fa4_launches) and the launches
// breadth/lower_attention.py builds for them (fa_core non-persistent with d_mma = d, qk_mult, tc_fp8 and
// ilp; fa3_combine), in closed form: the sliding layers (native fp8, d 256) and the full layers (fp8 KV
// dequant, d 512). Template: step/stepir_fam_fa4.py. Not a supported surface.

package expstep

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

type fa4JSON struct {
	Which  string `json:"which"`
	Hq     int    `json:"Hq"`
	Hkv    int    `json:"Hkv"`
	D      int    `json:"D"`
	W      int    `json:"W"`
	Native int    `json:"native"`
	SMS    int    `json:"sms"`
	LASMS  int    `json:"la_sms"`
}

func init() {
	families["fa4"] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) {
		var a fa4JSON
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		if a.Which != "decode" && a.Which != "prefill" {
			return nil, fmt.Errorf("which %q", a.Which)
		}
		if a.Hkv <= 0 || a.Hq%a.Hkv != 0 || a.D <= 0 || a.W < 0 || a.SMS <= 0 || a.LASMS <= 0 || (a.Native != 0 && a.Native != 1) {
			return nil, fmt.Errorf("bad head geometry or chip (Hq %d Hkv %d D %d W %d sms %d/%d)", a.Hq, a.Hkv, a.D, a.W, a.SMS, a.LASMS)
		}
		return &fa4Op{prefill: a.Which == "prefill", rep: h.Rep, hq: a.Hq, hkv: a.Hkv, d: a.D, w: a.W,
			native: a.Native == 1, sms: a.SMS, laSMS: a.LASMS}, nil
	}
}

type fa4Op struct {
	prefill    bool
	rep        float64
	hq, hkv, d int
	w          int
	native     bool
	sms, laSMS int
	buf        [2]launch
}

func (o *fa4Op) clone() Op { c := *o; return &c }

// fa4Call is _fa4_call: the varlen call's tile, pack, splits and local flag, shared by its decode and
// prefill groups.
type fa4Call struct {
	tm, tn int
	pack   bool
	s      int
	local  bool
}

func (o *fa4Op) call(g *geo) fa4Call {
	maxq, maxk := 1, 1
	if g.Bd > 0 {
		maxq, maxk = max(maxq, g.qd), max(maxk, g.ctxd)
	}
	if g.Bp > 0 {
		maxq, maxk = max(maxq, g.sqp), max(maxk, g.skpMax)
	}
	gq := o.hq / o.hkv
	var c fa4Call
	c.local = o.w > 0 && maxk > o.w
	switch {
	case o.native && maxq*gq <= 64:
		c.tm, c.tn = 64, 64
	case o.native:
		c.tm, c.tn = 128, 64
	case o.d > 256:
		c.tm, c.tn = 64, 64
	case c.local:
		c.tm, c.tn = 128, 64
	default:
		c.tm, c.tn = 128, 80
	}
	c.pack = gq > 1
	loaded := maxk
	if c.local {
		loaded = min(maxk, (o.w-1)+0+1+c.tm)
	}
	pg := 1
	if c.pack {
		pg = gq
	}
	mblk := ceilDiv(maxq*pg, c.tm)
	hm := gq
	if c.pack {
		hm = 1
	}
	total := g.B * o.hkv * hm * mblk
	nblk := ceilDiv(loaded, c.tn)
	if nblk <= 4 || total == 0 {
		c.s = 1
	} else {
		c.s = max(1, min(o.sms/total, 128, nblk))
	}
	if o.native && c.s > 1 {
		c.s = min(c.s, max(1, nblk), max(1, o.sms/max(1, total)))
	}
	return c
}

func (o *fa4Op) price(e *coefs, g *geo, _ []engine.Scheduled) (float64, float64) {
	if o.prefill {
		if g.Bp == 0 {
			return 0, 0
		}
		return o.at(e, g.Bp, g.sqp, g.skp, o.call(g), 0)
	}
	if g.Bd == 0 {
		return 0, 0
	}
	gr := 0.0
	if g.agraph {
		gr = 1.0
	}
	return o.at(e, g.Bd, g.qd, g.ctxd, o.call(g), gr)
}

// at is rep * (G, H) of fa4_launches(b, sq, sk, call) with graph flag gr.
func (o *fa4Op) at(e *coefs, b, sq, sk int, c fa4Call, gr float64) (float64, float64) {
	gq := o.hq / o.hkv
	wl := -1
	if c.local && o.w-1 < sk-1 {
		wl = o.w - 1
	}
	causal := sq > 1 && wl < 0
	big := o.d > 256
	nwg := c.tm / 64
	if big {
		nwg *= 2
	}
	hu, pg := o.hq, 1
	if c.pack {
		hu, pg = o.hkv, gq
	}
	unitsI := b * hu * ceilDiv(sq*pg, c.tm) * c.s
	waves := math.Ceil(float64(unitsI) / float64(o.sms))
	dep, qkMult := 3.0, 1.0
	if big {
		dep, qkMult = 3.0*waves, 2.0
	}
	elemQ := 2
	if o.native {
		elemQ = 1
	}

	// fa_core (persistent False, occ 1, d_mma = dv_mma = d, tc_fp8, out_elem 2)
	d, dv := o.d, o.d
	BM, BN := c.tm, c.tn
	mb, isum, imax := tileIters(sq, sk, pg, BM, BN, c.pack, causal, wl)
	heads := float64(o.hq)
	if c.pack {
		heads = float64(o.hkv)
	}
	fb := float64(b)
	tiles := fb * heads * float64(mb)
	units := tiles * float64(c.s)
	itersTotal := fb * heads * float64(isum)
	itMean := itersTotal / math.Max(units, 1)
	itMax := math.Ceil(float64(imax) / float64(c.s))
	skew := math.Max(1.0, itMax/math.Max(itMean, 1e-9))
	fBM, fBN := float64(BM), float64(BN)
	perTC := 2.0 * fBM * fBN * (qkMult*float64(d) + float64(dv))
	perSFU := float64(BM * BN)
	perCC := 5.0*fBM*fBN + float64(BM*dv) + 0.0
	tc := perTC * itMean
	qb := int64(b) * int64(sq) * int64(o.hq) * int64(d) * int64(elemQ)
	kvTouch := sk
	if wl >= 0 {
		kvTouch = min(sk, min(sk, sq+wl+BN))
	}
	kvb := int64(b) * int64(o.hkv) * int64(kvTouch) * int64(d+dv) * 1
	var ob float64
	if c.s > 1 {
		ob = float64(int64(c.s) * int64(b) * int64(sq) * int64(o.hq) * int64(dv*4+4))
	} else {
		ob = float64(int64(b)*int64(sq)*int64(o.hq)*int64(dv)) * 2.0
	}
	hbm := float64(qb+kvb) + ob
	l2 := float64(qb*int64(max(1, c.s))) + itersTotal*fBN*float64(d+dv)*1*1 + ob
	l2 = math.Max(l2, hbm)

	n := 0
	m := &o.buf[n]
	*m = newLaunch()
	m.grid, m.occ, m.units = units, 1.0, units
	m.tcFP8 = tc
	m.cc, m.sfu, m.skew = perCC*itMean, perSFU*itMean, skew
	m.hbm, m.l2, m.dep = hbm, l2, dep
	m.ilp = float64(max(nwg, 1))
	m.uChain, m.uGdep, m.graph = 0.0*itMean, 0.0*itMean, gr
	n++
	if c.s > 1 { // fa3_combine
		kK := 128
		if dv <= 64 {
			kK = 64
		}
		kM := 16
		if kK == 128 {
			kM = 8
		}
		nrow := int64(b*sq) * int64(o.hq)
		cb := &o.buf[n]
		*cb = newLaunch()
		cb.grid = float64(max(((nrow+int64(kM)-1)/int64(kM))*int64(ceilDiv(dv, kK)), 1))
		cb.units, cb.occ = cb.grid, 4.0
		cb.cc = float64(c.s*kM*kK) * 3.0
		cb.sfu = float64(c.s * kM)
		rd := int64(c.s) * nrow * int64(dv*4+4)
		wr := nrow * int64(dv) * 2
		cb.hbm = float64(rd + wr)
		cb.l2 = cb.hbm
		cb.dep, cb.graph = 2.0, gr
		n++
	}
	G, H := e.seq(o.buf[:n])
	return o.rep * G, o.rep * H
}
