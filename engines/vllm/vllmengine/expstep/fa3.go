// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md): the
// FA3 attention op of the step recipes (recipes/vllm-0.35.0.py _fa3_attention_ops and
// fa3_rows_launches, recipes/_vdiff.py fa3_launches) and the launches breadth/lower_attention.py
// builds for it (fa3_main_and_tail, fa_core with softmax_isa and the pipeline fields, fa3_combine,
// tiny), in closed form. Tile, overlap and fp8 spill choices are IR constants. Not a supported surface.

package expstep

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine"

	"encoding/json"
	"fmt"
	"math"
	"strings"
)

type fa3JSON struct {
	Which string             `json:"which"`
	Hq    int                `json:"Hq"`
	Hkv   int                `json:"Hkv"`
	D     int                `json:"D"`
	Dr    int                `json:"Dr"`
	Elem  int                `json:"elem"`
	W     int                `json:"W"`
	AOT   int                `json:"aot"`
	Page  int                `json:"page"`
	Cap   int                `json:"cap"`
	SMS   int                `json:"sms"`
	L2    float64            `json:"l2"`
	Tiles map[string][3]int  `json:"tiles"`
	Spill map[string]float64 `json:"spill"`
}

func init() {
	families["fa3"] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) {
		var a fa3JSON
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		o := &fa3Op{name: h.Name, prefill: a.Which == "prefill", rep: h.Rep, hq: a.Hq, hkv: a.Hkv, d: a.D, dr: a.Dr,
			elem: a.Elem, w: a.W, aot: a.AOT != 0, page: a.Page, capT: a.Cap, sms: a.SMS, l2: int64(a.L2)}
		if a.Which != "prefill" && a.Which != "decode" {
			return nil, fmt.Errorf("which %q", a.Which)
		}
		if a.Dr != roundHD(a.D) || a.Hkv <= 0 || a.Hq%a.Hkv != 0 || a.SMS <= 0 || a.Page <= 0 {
			return nil, fmt.Errorf("bad head geometry or chip")
		}
		for k, v := range a.Tiles {
			if len(k) != 4 || strings.Trim(k, "01") != "" {
				return nil, fmt.Errorf("tile key %q", k)
			}
			i := int(k[0]-'0')<<3 | int(k[1]-'0')<<2 | int(k[2]-'0')<<1 | int(k[3]-'0')
			o.tiles[i] = v
		}
		for i := 0; i < 16; i++ {
			if o.tiles[i][0] <= 0 || o.tiles[i][1] <= 0 {
				return nil, fmt.Errorf("tile %d missing", i)
			}
			if a.Elem == 1 {
				k := fmt.Sprintf("%d,%d,%d", o.tiles[i][0], o.tiles[i][1], (i>>1)&1)
				v, ok := a.Spill[k]
				if !ok {
					return nil, fmt.Errorf("no spill for tile %s", k)
				}
				o.spill[i] = v
			}
		}
		o.tabulate(&m.e)
		return o, nil
	}
}

func (o *fa3Op) clone() Op { c := *o; return &c }

func (o *fa3Op) price(e *coefs, g *geo, reqs []engine.Scheduled) (float64, float64) {
	if o.prefill {
		if g.Bp == 0 {
			return 0, 0
		}
		return o.at(e, g.Bp, g.sqp, g.skp, g.T, g.agraph)
	}
	if g.Bd == 0 {
		return 0, 0
	}
	return o.at(e, g.Bd, g.qd, g.ctxd, g.T, g.agraph)
}

// fa3Op is one FA3 op (attn_decode or attn_prefill of one layer kind).
type fa3Op struct {
	name    string
	prefill bool
	rep     float64
	hq, hkv int
	d, dr   int
	elem, w int
	aot     bool
	page    int
	capT    int // static split cap 32 when the step's tokens <= capT, else the FA3 heuristic
	sms     int
	l2      int64
	// tiles[causal<<3|local<<2|nontma<<1|oneWG] = BM, BN, IntraWGOverlap
	tiles [16][3]int
	// spill[causal<<3|local<<2|nontma<<1|oneWG]: two-level fp8 spill bytes per KV block
	spill [16]float64
	// tiny[k][graph]: (G, H) of the semaphore zero-fill (k 0) and prepare_varlen_num_blocks (k 1)
	tiny [2][2][2]float64
	buf  [2]launch
}

func (o *fa3Op) tabulate(e *coefs) {
	for gr := 0; gr < 2; gr++ {
		for k, dep := range [2]float64{1.0, 3.0} {
			l := tinyLaunch(dep, float64(gr))
			o.tiny[k][gr][0], o.tiny[k][gr][1] = e.one(&l)
		}
	}
}

func ceilDiv(a, b int) int { return -floorDiv(-a, b) }

func floorDiv(a, b int) int {
	q := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		q--
	}
	return q
}

func roundHD(d int) int {
	switch {
	case d <= 64:
		return 64
	case d <= 96:
		return 96
	case d <= 128:
		return 128
	case d <= 192:
		return 192
	}
	return 256
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// splitsHeuristic is lower_attention.splits_heuristic (hopper/heuristics.h:31-60).
func splitsHeuristic(totalMB, nBlocks, mBlocks int, sizeKV int64, causalOrLocal bool, sms int, l2 int64) int {
	const maxSplits = 128
	S := float64(sms)
	if float64(totalMB) >= 0.8*S {
		if sizeKV > l2 && mBlocks >= sms*2 && !causalOrLocal {
			return min(int((sizeKV+l2-1)/l2), maxSplits)
		}
		return 1
	}
	if nBlocks <= 4 {
		return 1
	}
	ms := min(maxSplits, sms, nBlocks)
	best := 0.0
	for s := 1; s <= ms; s++ {
		w := float64(totalMB*s) / S
		best = math.Max(best, w/math.Ceil(w))
	}
	for s := 1; s <= ms; s++ {
		w := float64(totalMB*s) / S
		if w/math.Ceil(w) >= 0.85*best {
			return s
		}
	}
	return 1
}

// tileIters is lower_attention.tile_iters: m-blocks, the sum and the max over m-blocks of the KV
// blocks each visits (causal bottom-right aligned, local window [q+sk-sq-wl, q+sk-sq]).
func tileIters(sq, sk, g, BM, BN int, pack, causal bool, wl int) (mb, sum, mx int) {
	R := sq
	if pack {
		R = sq * g
	}
	mb = ceilDiv(R, BM)
	nfull := ceilDiv(sk, BN)
	for i := 0; i < mb; i++ {
		loR := i * BM
		hiR := min((i+1)*BM, R) - 1
		qlo, qhi := loR, hiR
		if pack {
			qlo, qhi = loR/g, hiR/g
		}
		nmax := nfull
		if causal || wl >= 0 {
			nmax = min(nfull, floorDiv(qhi+sk-sq, BN)+1)
		}
		nmin := 0
		if wl >= 0 {
			nmin = max(0, floorDiv(qlo+sk-sq-wl, BN))
		}
		it := max(nmax-nmin, 0)
		sum += it
		mx = max(mx, it)
	}
	return mb, sum, mx
}

// at returns rep * (G, H) of the op at (b, sq, sk) in a step of T tokens; graph is the op's
// CUDA-graph flag (FULL mode).
func (o *fa3Op) at(e *coefs, b, sq, sk, T int, graph bool) (float64, float64) {
	dr, g := o.dr, o.hq/o.hkv
	causal, wl := true, -1
	if o.w > 0 {
		wl = o.w - 1
		if wl >= sk-1 {
			wl = -1
		}
	}
	if sq == 1 && wl < 0 && (dr <= 64 || dr > 128) {
		causal = false
	}
	local := wl >= 0
	if local {
		causal = false
	}
	oneWG := (dr == 64 || dr == 128) && sq*g <= 64 && !local
	base := b2i(causal)<<3 | b2i(local)<<2 | b2i(oneWG)
	BN0, BM0 := o.tiles[base][1], o.tiles[base][0]
	nontma := o.page%BN0 != 0 || sq*g <= BM0 || local
	ti := base | b2i(nontma)<<1
	BM, BN, ovl := o.tiles[ti][0], o.tiles[ti][1], o.tiles[ti][2] != 0
	static := 0
	if T <= o.capT {
		static = 32
	}
	kl := sk
	if local {
		kl = max(0, min(sk, wl+1+BM))
	}
	nb := ceilDiv(kl, BN)
	mbq := ceilDiv(sq*g, BM)
	if static == 0 {
		static = splitsHeuristic(o.hkv*mbq, nb, mbq, int64(sk)*2*int64(o.d)*int64(o.elem), causal || local, o.sms, o.l2)
	}
	pack := nontma || static > 1 || g > 1
	splits := 1
	if static > 1 && b <= 992 {
		gp := 1
		if pack {
			gp = g
		}
		mbp := ceilDiv(sq*gp, BM)
		nh := o.hq
		if pack {
			nh = o.hkv
		}
		nbk := ceilDiv(sk, BN)
		bps := int(math.Ceil(float64(b*mbp*nbk) * 1.1 * float64(nh) / float64(o.sms)))
		splits = max(min(ceilDiv(nbk, bps), static), 1)
	}

	// fa3_main_and_tail (two_level) -> fa_core
	gr := 0.0
	if graph {
		gr = 1.0
	}
	d, dv := o.d, o.d
	dm := float64(roundHD(d))
	fBM, fBN := float64(BM), float64(BN)
	tl := o.elem == 1
	extra := 0.0
	if tl {
		extra = 2.0 * fBM * float64(dv)
	}
	nwgF := math.Max(math.Floor(fBM/64), 1)
	ilp := 1.0
	if nwgF >= 2 {
		ilp = nwgF
	} else if ovl {
		ilp = 2.0
	}
	nwg := max(BM/64, 1)
	sb := nwg >= 2 && roundHD(d) >= 128 && ovl
	chain := 0.0
	if tl {
		wgChain := float64(roundHD(d)+BN) / 32.0
		if sb {
			chain = wgChain * float64(nwg)
		} else {
			chain = wgChain * 1.0
		}
		if nwg == 1 {
			ilp = 1.0
		}
	}
	spill := 0.0
	if tl {
		spill = o.spill[ti]
	}
	gt := 1
	if pack {
		gt = g
	}
	mb, isum, imax := tileIters(sq, sk, gt, BM, BN, pack, causal, wl)
	heads := float64(o.hq)
	if pack {
		heads = float64(o.hkv)
	}
	fb := float64(b)
	tiles := fb * heads * float64(mb)
	units := tiles * float64(splits)
	itersTotal := fb * heads * float64(isum)
	itMean := itersTotal / math.Max(units, 1)
	itMax := math.Ceil(float64(imax) / float64(splits))
	slots := float64(o.sms) * 1.0
	waves := math.Ceil(units / slots)
	skew := math.Max(1.0, (itMax/math.Max(itMean, 1e-9))/waves)
	perTC := 2.0 * fBM * fBN * (1.0*dm + dm)
	maskBlocks := 1.0
	if causal || wl >= 0 {
		maskBlocks += math.Ceil(fBM / fBN)
	} else {
		maskBlocks += 0.0
	}
	if wl >= 0 {
		maskBlocks += math.Ceil(fBM/fBN) + 1
	} else {
		maskBlocks += 0.0
	}
	mfrac := maskBlocks * fb * heads * float64(mb) / math.Max(fb*heads*float64(isum), 1.0)
	mfrac = math.Min(math.Max(mfrac, 0.0), 1.0)
	perCC := (2.0+4.0+2.0+96.0/fBN+6.0*mfrac)*fBM*fBN + 2.0*fBM*dm + 4.0*fBM + extra
	perSFU := 1.5*fBM*fBN + fBM
	tc := perTC * itMean
	qb := int64(b) * int64(sq) * int64(o.hq) * int64(d) * int64(o.elem)
	kvTouch := sk
	if wl >= 0 {
		kvTouch = min(sk, min(sk, sq+wl+BN))
	}
	kvb := int64(b) * int64(o.hkv) * int64(kvTouch) * int64(d+dv) * int64(o.elem)
	var ob float64
	if splits > 1 {
		ob = float64(int64(splits) * int64(b) * int64(sq) * int64(o.hq) * int64(dv*4+4))
	} else {
		ob = float64(int64(b)*int64(sq)*int64(o.hq)*int64(dv)) * 2.0
	}
	hbm := float64(qb+kvb) + ob
	l2 := float64(qb*int64(max(1, splits))) + itersTotal*fBN*float64(d+dv)*float64(o.elem)*1 + ob
	l2 = math.Max(l2, hbm)
	grid := math.Min(units, slots)
	l2 = l2 + spill*itMean*units
	dep := 1.0
	if nontma {
		dep = 2.0
	}
	dep = math.Max(dep-1.0, 0)

	n := 0
	m := &o.buf[n]
	*m = newLaunch()
	m.Grid, m.Occ, m.Units = grid, 1.0, units
	if o.elem == 1 {
		m.TCFP8 = tc
	} else {
		m.TCBF16 = tc
	}
	m.CC, m.SFU, m.Skew = perCC*itMean, perSFU*itMean, skew
	m.HBM, m.L2, m.Dep, m.ILP = hbm, l2, dep, ilp
	m.UMchain, m.UGdep, m.Graph = chain*itMean, 0, gr // fa_core mchain_per_iter: dependent wgmma steps overlap the pipe time
	n++
	if splits > 1 { // fa3_combine
		kK := 128
		if dv <= 64 {
			kK = 64
		}
		kM := 16
		if kK == 128 {
			kM = 8
		}
		nrow := int64(b*sq) * int64(o.hq)
		c := &o.buf[n]
		*c = newLaunch()
		c.Grid = float64(max(((nrow+int64(kM)-1)/int64(kM))*int64(ceilDiv(dv, kK)), 1))
		c.Units = c.Grid
		c.Occ = 4.0
		c.CC = float64(splits*kM*kK) * 3.0
		c.SFU = float64(splits * kM)
		rd := int64(splits) * nrow * int64(dv*4+4)
		wr := nrow * int64(dv) * 2
		c.HBM = float64(rd + wr)
		c.L2 = c.HBM
		c.Dep, c.Graph = 2.0, gr
		n++
	}
	G, H := e.seq(o.buf[:n])
	ig := b2i(graph)
	if splits <= 1 && o.aot { // semaphore zero-fill
		G += o.tiny[0][ig][0]
		H += o.tiny[0][ig][1]
	}
	if !o.aot {
		G += o.tiny[1][ig][0]
		H += o.tiny[1][ig][1]
	}
	return o.rep * G, o.rep * H
}

func tinyLaunch(dep, graph float64) launch {
	l := newLaunch()
	l.Grid, l.Units, l.Occ, l.CC, l.HBM, l.L2, l.Dep, l.Graph = 1, 1, 1, 64, 64, 64, dep, graph
	return l
}
