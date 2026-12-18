// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md): the
// Qwen3.5 gated-delta-net core op of the step recipes (recipes/_arch_qwen_next.py gdn_core_ops low with
// _packed_decode, _sigmoid_gating_update, _state_copy, _fi_chunk, gdn_spec_decode) and the launches
// breadth/lower_linear.py builds for it (_g_conv_update_triton, _g_conv_triton, _g_fi_io, _g_fi_fused,
// _g_cp_chunk_len, _g_fi18), in closed form. A 2-D count op (key Bd, qd, Bp, sqp, Pp, graph): FULL mode
// keeps it in the tables (template ctx false). Template: step/stepir_fam_gdn.py. Not a supported surface.

package expstep

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

type gdnJSON struct {
	Hk          int `json:"Hk"`
	Hv          int `json:"Hv"`
	W           int `json:"W"`
	C           int `json:"C"`
	D           int `json:"D"`
	Blk         int `json:"blk"`
	PrefixCache int `json:"prefix_cache"`
	Spec        int `json:"spec"`
	SMS         int `json:"sms"`
}

func init() {
	families["gdn"] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) {
		var a gdnJSON
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		if a.D != 128 || a.Hk <= 0 || a.Hv <= 0 || a.W < 1 || a.C != (2*a.Hk+a.Hv)*a.D || a.Blk <= 0 || a.SMS != 132 ||
			a.PrefixCache < 0 || a.PrefixCache > 1 || a.Spec < 0 || a.Spec > 1 {
			return nil, fmt.Errorf("gdn constants Hk %d Hv %d W %d C %d D %d blk %d sms %d", a.Hk, a.Hv, a.W, a.C, a.D, a.Blk, a.SMS)
		}
		if h.Ctx {
			return nil, fmt.Errorf("gdn is a count op (ctx false)")
		}
		o := &gdnOp{rep: h.Rep, hk: a.Hk, hv: a.Hv, w: a.W, c: a.C, blk: a.Blk, prefix: a.PrefixCache == 1,
			spec: a.Spec == 1}
		o.tabulate(&m.e, m.mns, m.mnbt)
		return o, nil
	}
}

type gdnOp struct {
	rep          float64
	hk, hv, w, c int
	blk          int
	prefix, spec bool
	buf          [12]launch
	// per-launch (G, H) of the graph-0 launches that read one count: by prefill tokens Pp (post-conv prep,
	// g/beta cast), by decode tokens bd*qd (sigmoid-gating update, decode output copy), by prefill
	// requests bp (state gather / scatter copy)
	tPrep, tBeta, tSig, tCopy, tState cntTabC
}

// tabulate prices the count-only launches over their ranges (tokens 0..mnbt, requests 0..mns).
func (o *gdnOp) tabulate(e *coefs, mns, mnbt int) {
	o.tPrep, o.tBeta, o.tSig, o.tCopy = newCntTabC(mnbt), newCntTabC(mnbt), newCntTabC(mnbt), newCntTabC(mnbt)
	o.tState = newCntTabC(mns)
	for n := 0; n <= mnbt; n++ {
		o.tPrep.set(e, n, o.lPrep(n), true)
		o.tBeta.set(e, n, o.lBeta(n), true)
		o.tSig.set(e, n, o.lSig(n), true)
		o.tCopy.set(e, n, o.lCopy(n), true)
	}
	for n := 0; n <= mns; n++ {
		o.tState.set(e, n, o.stateCopy(n), true)
	}
}

func (o *gdnOp) lPrep(Pp int) launch {
	C, Hv := o.c, o.hv
	return ewr(float64(Pp*C), float64(Pp*(C*2+Hv*4)), float64(Pp*(C*2+Hv*8)), 8, 0.1, 0)
}

func (o *gdnOp) lBeta(Pp int) launch {
	Hv := o.hv
	return ewr(float64(Pp*Hv*2), float64(Pp*Hv*2*2), float64(Pp*Hv*2*4), 1, 0, 0)
}

// lSig is _sigmoid_gating_update(b) on graph 0 (mixed batches).
func (o *gdnOp) lSig(b int) launch {
	Hk, Hv := o.hk, o.hv
	k := newLaunch()
	k.grid = (128.0 / 32) * float64(b) * float64(Hv)
	k.units, k.occ = k.grid, 4
	k.cc = 32.0*128*8/4 + 2*128*4
	k.sfu = 6
	k.hbm = float64(b*Hv*128*128*4*2 + b*(2*Hk+Hv)*128*2 + b*Hv*128*2 + b*Hv*2*2)
	k.l2 = k.hbm + k.grid*2*128*2
	k.dep, k.graph = 3, 0
	return k
}

func (o *gdnOp) lCopy(b int) launch {
	n := float64(b * o.hv * 128)
	return ewr(n, n*2, n*2, 1, 0, 0)
}

// lConvMixed is the mixed batch's Triton causal_conv1d_fn launch.
func (o *gdnOp) lConvMixed(bd, qd, bp, sqp, Pp int) launch {
	C, W := o.c, o.w
	T := bd*qd + Pp
	grid := (bd*qd + bp*int(math.Ceil(float64(sqp)/8))) * int(math.Ceil(float64(C)/256))
	l := newLaunch()
	l.grid = float64(grid)
	l.units, l.occ = l.grid, 8
	l.cc = float64(8 * 256 * (2*W + 4))
	l.sfu = float64(8 * 256 * 2)
	l.hbm = float64(T*C*4 + (bd+bp)*C*(W-1)*4 + C*W*2)
	l.l2, l.dep, l.graph = l.hbm, 3, 0
	return l
}

// lConvPrefill is gdn_prefill_conv priced as _g_conv_triton plus the prep writes.
func (o *gdnOp) lConvPrefill(bp, sqp, Pp int) launch {
	C, Hv := o.c, o.hv
	fC, fW := float64(C), float64(o.w)
	B, L := float64(bp), float64(sqp)
	grid := B * math.Ceil(L/8) * math.Ceil(fC/256)
	T := B * L
	hbm := T*fC*2*2 + B*fC*(fW-1)*2 + fC*fW*2
	l := newLaunch()
	l.grid, l.units, l.occ = grid, grid, 8
	l.cc = 8 * 256 * (2*fW + 4)
	l.sfu = 8 * 256 * 2
	l.l2 = hbm + grid*(fW-1)*256*2*1.0
	l.uGdep = 2 + math.Min(L, 8)
	l.hbm = hbm + float64(Pp*(C*2+Hv*8))
	l.graph = 0
	return l
}

func (o *gdnOp) clone() Op { c := *o; return &c }

// lower_linear chunked delta-rule constants (64-token chunk, head dim 128), in its operation order.
const (
	gC       = 64.0
	gD       = 128.0
	gFD2     = 2 * gC * gD * gD
	gFC2     = 2 * gC * gC * gD
	gFCHUNK  = 3*gFD2 + 5*gFC2
	gSFUCHNK = gC*gC + gC
)

// gCCCHUNK is _G_CCCHUNK = 2 * (C**3/3 + D*D + 2*C*D + C*C), rounded as Python rounds it (a var: Go would
// fold the constant expression exactly).
var gCCCHUNK = func() float64 {
	c3 := gC * gC * gC
	x := c3 / 3
	x += gD * gD
	x += 2 * gC * gD
	x += gC * gC
	return 2 * x
}()

// third is 2 * 64**3 / 3 (Python int / int, correctly rounded).
var third = func() float64 { a := 524288.0; return a / 3 }()

// ewr is the recipe's ew() launch builder (threads 256, vec 8) with its SFU term.
func ewr(elems, rbytes, wbytes, cc, sfu, gr float64) launch {
	el := math.Max(elems, 1.0)
	grid := math.Max(1.0, math.Ceil(el/(256*8)))
	l := newLaunch()
	l.grid, l.units, l.occ = grid, grid, 8
	l.cc = cc * el / grid
	l.sfu = sfu * el / grid
	l.hbm = rbytes + wbytes
	l.l2 = l.hbm
	l.graph = gr
	return l
}

func (o *gdnOp) price(e *coefs, g *geo, _ []engine.Scheduled) (float64, float64) {
	if g.Bd == 0 && g.Bp == 0 {
		return 0, 0
	}
	gr := 0.0
	if g.agraph {
		gr = 1.0
	}
	bd, qd, bp, sqp, Pp := g.Bd, g.qd, g.Bp, g.sqp, g.Pp
	if bp == 0 {
		G, H := e.seq(o.launches(bd, qd, bp, sqp, Pp, gr))
		return o.rep * G, o.rep * H
	}
	// launches() in its order, the count-only launches from the tables
	var a sumC
	if bd == 0 {
		l := o.lConvPrefill(bp, sqp, Pp)
		a.add(e, &l)
	} else {
		l := o.lConvMixed(bd, qd, bp, sqp, Pp)
		a.add(e, &l)
		a.tab(&o.tPrep, Pp)
		a.tab(&o.tSig, bd*qd)
		a.tab(&o.tCopy, bd*qd)
	}
	a.tab(&o.tState, bp)
	a.tab(&o.tBeta, Pp)
	for _, l := range o.fiChunk(o.buf[:0], float64(bp), float64(sqp), Pp) {
		a.add(e, &l)
	}
	a.tab(&o.tState, bp)
	if o.prefix {
		if nck := bp * (sqp / o.blk); nck != 0 {
			l := o.stateCopy(nck)
			a.add(e, &l)
		}
	}
	return o.rep * a.G, o.rep * a.H
}

func (o *gdnOp) stateCopy(n int) launch {
	x := float64(n * o.hv * 128 * 128)
	return ewr(x, x*4, x*4, 1, 0, 0)
}

// launches is low(key) at key (bd, qd, bp, sqp, Pp, gr), then _cat(parts, graph).
func (o *gdnOp) launches(bd, qd, bp, sqp, Pp int, gr float64) []launch {
	ls := o.buf[:0]
	C, W, Hk, Hv := o.c, o.w, o.hk, o.hv
	fC, fW := float64(C), float64(W)
	if bp == 0 {
		if o.spec && qd > 1 {
			// gdn_spec_decode
			fb := float64(bd)
			l := o.convUpdate(fb, float64(C*qd), fW)
			l.graph = gr
			ls = append(ls, l)
			k := newLaunch()
			k.grid = float64(bd * Hv)
			k.units, k.occ = k.grid, 2
			k.cc = float64(qd*128*128*8) / 1
			k.sfu = float64(qd * 8)
			k.uChain = float64(qd)
			k.hbm = float64(bd*Hv*128*128*4*2 + bd*qd*((2*Hk+Hv)*128*2+Hv*128*2+Hv*4) + bd*Hv*128*128*4*(qd-1))
			k.l2 = k.hbm
			k.dep = float64(2 + qd)
			k.graph = gr
			return append(ls, k)
		}
		l := o.convUpdate(float64(bd), fC, fW)
		l.graph = gr
		ls = append(ls, l)
		// _packed_decode
		b := bd
		k := newLaunch()
		k.grid = (128.0 / 4) * float64(b) * float64(Hv)
		k.units, k.occ = k.grid, 16
		k.cc = float64(4*128*8 + 2*128*4)
		k.sfu = 6
		k.hbm = float64(b*Hv*128*128*4*2 + b*(2*Hk+Hv)*128*2 + b*Hv*128*2 + b*Hv*2*2)
		k.l2 = k.hbm + k.grid*2*128*2
		k.dep, k.graph = 3, gr
		return append(ls, k)
	}
	if bd == 0 {
		ls = append(ls, o.lConvPrefill(bp, sqp, Pp))
	} else {
		ls = append(ls, o.lConvMixed(bd, qd, bp, sqp, Pp), o.lPrep(Pp), o.lSig(bd*qd), o.lCopy(bd*qd))
	}
	ls = append(ls, o.stateCopy(bp), o.lBeta(Pp))
	ls = o.fiChunk(ls, float64(bp), float64(sqp), Pp)
	ls = append(ls, o.stateCopy(bp))
	if o.prefix {
		if nck := bp * (sqp / o.blk); nck != 0 {
			ls = append(ls, o.stateCopy(nck))
		}
	}
	return ls
}

// convUpdate is _g_conv_update_triton(B, C, W).
func (o *gdnOp) convUpdate(B, C, W float64) launch {
	l := newLaunch()
	l.grid = B * math.Ceil(C/256)
	l.units, l.occ = l.grid, 8
	l.cc = 256 * (2*W + 4)
	l.sfu = 256 * 2
	l.hbm = B*C*2*2 + B*C*(W-1)*2*2 + C*W*2
	l.l2 = l.hbm
	l.uGdep = 4
	return l
}

// fiIO is _g_fi_io (fp32 state).
func fiIO(B, L, Hk, Hv float64) (hbm, l2 float64) {
	T := B * L
	hbm = T*(2*Hk+2*Hv)*gD*2 + T*Hv*4*2 + B*Hv*gD*gD*4*2
	l2 = hbm + T*2*Hk*gD*2*math.Max(Hv/Hk-1, 0)
	return hbm, l2
}

// fiFused is _g_fi_fused.
func fiFused(B, L, Hk, Hv float64) launch {
	nch := math.Ceil(L / gC)
	hbm, l2 := fiIO(B, L, Hk, Hv)
	l := newLaunch()
	l.grid = B * Hv
	l.units, l.occ = l.grid, 1
	l.tcBF16 = nch * gFCHUNK
	l.cc = nch * gCCCHUNK
	l.sfu = nch * gSFUCHNK
	l.hbm, l.l2 = hbm, l2
	l.dep, l.uChain, l.ilp = 2, 5*nch, 2.0
	l.graph = 0
	return l
}

// fiChunk is _fi_chunk(bp, sqp, Pp): FlashInfer chunk_gated_delta_rule, the CP pipeline (_g_fi18) at
// Pp >= 8192, graph 0.
func (o *gdnOp) fiChunk(ls []launch, B, L float64, Pp int) []launch {
	Hk, Hv := float64(o.hk), float64(o.hv)
	if Pp < 8192 || !(B*Hv*2 < 132) {
		return append(ls, fiFused(B, L, Hk, Hv))
	}
	T := B * L
	ccp := cpChunkLen(int(L), int(Hv), int(T), int(B))
	ncp := math.Ceil(L / ccp)
	nblk := math.Ceil(L / 64)
	bpc := ccp / 64
	st := Hv * gD * gD * 4
	l := newLaunch()
	l.grid = Hv * nblk * B
	l.units, l.occ = l.grid, 4
	l.tcBF16 = gFC2 + third
	l.cc = third / 4
	l.sfu = 64 * 64
	l.hbm = T*Hk*gD*2 + T*Hv*4 + T*Hv*64*4
	l.l2 = T*Hv*gD*2 + T*Hv*4 + T*Hv*64*4
	ls = append(ls, l)
	fBlk := 2*gFC2 + 2*(2*gD*gD*64) + 2*(2*gD*gD*gD)
	l = newLaunch()
	l.grid = Hv * ncp * B
	l.units, l.occ = l.grid, 1
	l.tcBF16 = bpc * fBlk
	l.sfu = bpc * 64
	l.hbm = T*(Hk+Hv)*gD*2 + T*Hv*64*4 + T*Hv*4 + B*ncp*st*2
	l.l2 = l.hbm
	ls = append(ls, l)
	rows := 2.0
	if Hv <= 8 {
		rows = 32.0
	} else if Hv <= 16 {
		rows = 16.0
	}
	simt := Hv <= 16
	fFix := ncp * 2 * (gD * gD * gD) / rows
	l = newLaunch()
	l.grid = B * Hv * rows
	l.units = l.grid
	if simt {
		l.occ, l.cc = 8, fFix
	} else {
		l.occ, l.tcTF32 = 2, fFix
	}
	l.hbm = B*ncp*st*3 + B*st*2
	l.l2 = l.hbm
	l.dep = ncp
	ls = append(ls, l)
	hbm, l2 := fiIO(B, L, Hk, Hv)
	l = newLaunch()
	l.grid = Hv * ncp * B
	l.units, l.occ = l.grid, 1
	l.tcBF16 = bpc * (gFCHUNK - gFC2)
	l.cc = bpc * (gCCCHUNK - third)
	l.sfu = bpc * gSFUCHNK
	l.hbm = hbm + T*Hv*64*4 + B*ncp*st
	l.l2 = l2 + T*Hv*64*4 + B*ncp*st
	l.dep = 2
	ls = append(ls, l)
	for i := len(ls) - 4; i < len(ls); i++ {
		ls[i].graph = 0
	}
	return ls
}

// cpChunkLen is _g_cp_chunk_len (FI18 choose_cp_chunk_len_host, SM90).
func cpChunkLen(ml, h, t, b int) float64 {
	approx := ceilDiv(t, 512) * h
	if approx*2 < 132 {
		sq := ml * 64
		c := int(math.Sqrt(float64(sq))) // math.isqrt, corrected below
		for c*c > sq {
			c--
		}
		for (c+1)*(c+1) <= sq {
			c++
		}
		if c*c < sq {
			c++
		}
		return float64(max(64, ceilDiv(c, 64)*64))
	}
	target := max(1, 132/h)
	remLen, remSeqs := max(0, t-ml), max(0, b-1)
	bound := func(cl int) int {
		m := min(remSeqs, remLen)
		return ceilDiv(ml, cl) + m + (remLen-m)/cl
	}
	lo, hi := 1, max(1, ceilDiv(ml, 512))
	for lo < hi {
		mid := (lo + hi) / 2
		if bound(mid*512) <= target {
			hi = mid
		} else {
			lo = mid + 1
		}
	}
	return float64(lo * 512)
}
