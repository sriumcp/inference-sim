// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md): the
// MiniMax-M3 sparse attention ops of the step recipes (recipes/vllm-0.35.0.py layers_minimax_m3 msa_decode,
// msa_prefill) as breadth/lower_sparse.py lowers them for fw vllm, bf16 KV and bf16 GEMMs (_geom_msa,
// _triton_decode, _triton_context, _projections, gemm), in closed form. The recipe drops the projection
// launches by name, so the split-K reduce launches of the qkv_index_proj and o_proj GEMMs (lower_sparse
// gemm) stay in the op; they are priced here as the Python prices them. Template: step/stepir_fam_msa.py.
// Not a supported surface.

package expstep

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

type msaJSON struct {
	Which     string `json:"which"`
	Hq        int    `json:"Hq"`
	FW        string `json:"fw"`
	KVElem    int    `json:"kv_elem"`
	GemmFP8   int    `json:"gemm_fp8"`
	TopkRadix int    `json:"topk_radix"`
	Hidden    int    `json:"hidden"`
	HD        int    `json:"hd"`
	IdxD      int    `json:"idx_d"`
	Blk       int    `json:"blk"`
	TopK      int    `json:"topk"`
	GQA       int    `json:"gqa"`
	SMS       int    `json:"sms"`
}

func init() {
	families["msa"] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) {
		var a msaJSON
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		if a.Which != "decode" && a.Which != "prefill" {
			return nil, fmt.Errorf("which %q", a.Which)
		}
		// the closed form below is written for these lower_sparse constants (M3_*)
		if a.Hq <= 0 || a.Hidden != 6144 || a.HD != 128 || a.IdxD != 128 || a.Blk != 128 || a.TopK != 16 || a.GQA != 16 || a.SMS != 132 {
			return nil, fmt.Errorf("msa constants Hq %d hidden %d hd %d idx %d blk %d topk %d gqa %d sms %d", a.Hq, a.Hidden,
				a.HD, a.IdxD, a.Blk, a.TopK, a.GQA, a.SMS)
		}
		// lower_sparse's vllm rows: split top-k (no radix JIT), no sglang/TRT launches
		if a.FW != "vllm" || a.TopkRadix != 0 || (a.KVElem != 1 && a.KVElem != 2) || (a.GemmFP8 != 0 && a.GemmFP8 != 1) {
			return nil, fmt.Errorf("msa row fw %q kv_elem %d gemm_fp8 %d topk_radix %d: only fw vllm, split top-k is ported",
				a.FW, a.KVElem, a.GemmFP8, a.TopkRadix)
		}
		hq := float64(a.Hq)
		kvh := math.Max(1.0, math.Floor(hq/16))
		o := &msaOp{prefill: a.Which == "prefill", rep: h.Rep, hq: hq, kvh: kvh, nidx: kvh, ekv: float64(a.KVElem),
			gemmFP8: a.GemmFP8 == 1}
		o.nQKV = (hq+2*kvh)*128 + (o.nidx+1)*128
		o.kO = hq * 128
		o.bh = math.Max(16, pow2ceil(hq/kvh))
		o.tabulate(&m.e, m.mns, m.mnbt)
		return o, nil
	}
}

type msaOp struct {
	prefill       bool
	rep           float64
	hq, kvh, nidx float64
	nQKV, kO, bh  float64
	ekv           float64
	gemmFP8       bool
	// per-launch (G, H) of the launches that read one count, by graph flag and count: decode by the
	// decode requests (qkv reduce, top-k merge, attention merge, o_proj reduce), prefill by the tokens
	// (qkv and o_proj reduces). A split-K reduce the GEMM does not have is 0 (adding 0 is exact).
	dQKV, dMerge, dAMerge, dO [2]cntTabC
	cQKV, cO                  cntTabC
	// the last decode top-k partial and sparse-GQA prices with their keys (requests, KV blocks, graph): they
	// read the context only through its 128-token block count (sparse GQA through min(blocks, 16)), so
	// consecutive decode steps reuse them
	mPart, mGQA memoC
}

// memoC is one launch's last price and the integer key it was priced at.
type memoC struct {
	k    [3]int
	g, h float64
	ok   bool
}

func (m *memoC) get(e *coefs, k [3]int, build func() launch, a *sumC) {
	if !m.ok || m.k != k {
		l := build()
		m.g, m.h = e.one(&l)
		m.k, m.ok = k, true
	}
	a.G += m.g
	a.H += m.h
}

// cntTabC holds one launch's (G, H) = (t - h, h) by count.
type cntTabC struct{ g, h []float64 }

func newCntTabC(n int) cntTabC { return cntTabC{make([]float64, n+1), make([]float64, n+1)} }

func (t *cntTabC) set(e *coefs, i int, l launch, ok bool) {
	if ok {
		t.g[i], t.h[i] = e.one(&l)
	}
}

// sumC sums launch prices in the lowering's launch order, as stepmodel's price_rows does.
type sumC struct{ G, H float64 }

func (a *sumC) add(e *coefs, l *launch) {
	g, h := e.one(l)
	a.G += g
	a.H += h
}

func (a *sumC) tab(t *cntTabC, i int) {
	a.G += t.g[i]
	a.H += t.h[i]
}

func (o *msaOp) clone() Op { c := *o; return &c }

// pow2floor and pow2ceil are lower_sparse _pow2floor / _pow2ceil (2 ** floor|ceil(log2(max(x, 1)))).
func pow2floor(x float64) float64 { return math.Pow(2, math.Floor(math.Log2(math.Max(x, 1)))) }
func pow2ceil(x float64) float64  { return math.Pow(2, math.Ceil(math.Log2(math.Max(x, 1)))) }

// splitK is lsSplitK for the op's GEMMs: an fp8-block GEMM never splits K (lower_sparse gemm).
func (o *msaOp) splitK(M, N, K, gr float64) (launch, bool) {
	if o.gemmFP8 {
		return launch{}, false
	}
	return lsSplitK(M, N, K, gr)
}

// lsSplitK is lower_sparse.gemm's split-K reduce launch of a bf16 [M,K]x[K,N] GEMM (batch 1), if the GEMM
// splits K; the GEMM itself is one of the launches the recipe drops.
func lsSplitK(M, N, K, gr float64) (launch, bool) {
	bm := 128.0
	if M <= 64 {
		bm = 64.0
	}
	tiles := 1.0 * math.Ceil(M/bm) * math.Ceil(N/128.0)
	split := math.Min(math.Max(math.Floor(132/tiles), 1), math.Max(math.Floor(K/512), 1))
	if split <= 1 {
		return launch{}, false
	}
	l := newLaunch()
	l.Grid = math.Ceil(1.0 * M * N / 4096)
	l.Units, l.Occ = l.Grid, 8
	l.HBM = 1.0 * M * N * (4*split + 2)
	l.L2 = l.HBM
	l.CC = 4096 * split
	l.Graph = gr
	return l, true
}

// tabulate prices the count-only launches over their ranges (decode requests 1..mns, prefill tokens 1..mnbt).
func (o *msaOp) tabulate(e *coefs, mns, mnbt int) {
	if !o.prefill {
		for gi := 0; gi < 2; gi++ {
			gr := float64(gi)
			o.dQKV[gi], o.dMerge[gi], o.dAMerge[gi], o.dO[gi] = newCntTabC(mns), newCntTabC(mns), newCntTabC(mns), newCntTabC(mns)
			for b := 1; b <= mns; b++ {
				bs := float64(b)
				l, ok := o.splitK(bs*1.0, o.nQKV, 6144, gr)
				o.dQKV[gi].set(e, b, l, ok)
				o.dMerge[gi].set(e, b, o.decMerge(bs, gr), true)
				o.dAMerge[gi].set(e, b, o.decAMerge(bs, gr), true)
				l, ok = o.splitK(bs*1.0, 6144, o.kO, gr)
				o.dO[gi].set(e, b, l, ok)
			}
		}
		return
	}
	n := mnbt + mns
	o.cQKV, o.cO = newCntTabC(n), newCntTabC(n)
	for t := 1; t <= n; t++ {
		l, ok := o.splitK(float64(t), o.nQKV, 6144, 0)
		o.cQKV.set(e, t, l, ok)
		l, ok = o.splitK(float64(t), 6144, o.kO, 0)
		o.cO.set(e, t, l, ok)
	}
}

func (o *msaOp) price(e *coefs, g *geo, _ []engine.Scheduled) (float64, float64) {
	var a sumC
	if o.prefill {
		if g.Bp == 0 {
			return 0, 0
		}
		bs, isl, step := float64(g.Bp), float64(g.sqp), float64(g.pfx)
		// bs * isl: at most max_num_batched_tokens + max_num_seqs / 2 (sqp is the rounded mean), the tables' range
		T := g.Bp * g.sqp
		// _triton_context less the dropped projections; graph 0 (the recipe's key)
		a.tab(&o.cQKV, T)
		l := o.ctxIndex(bs, isl, step)
		a.add(e, &l)
		l = o.ctxTopk(bs, isl, step)
		a.add(e, &l)
		l = o.ctxGQA(bs, isl, step)
		a.add(e, &l)
		a.tab(&o.cO, T)
		return o.rep * a.G, o.rep * a.H
	}
	if g.Bd == 0 {
		return 0, 0
	}
	gi := 0
	if g.agraph {
		gi = 1
	}
	gr, b := float64(gi), g.Bd
	bs, step := float64(b), float64(g.ctxd-1)
	// _triton_decode (generation: isl 1, L = step + 1) less the dropped projections
	a.tab(&o.dQKV[gi], b)
	l := o.decIndex(bs, step, gr)
	a.add(e, &l)
	nblk := ceilDiv(g.ctxd, 128) // ceil((step + 1) / 128)
	o.mPart.get(e, [3]int{b, nblk, gi}, func() launch { return o.decPartial(bs, step, gr) }, &a)
	a.tab(&o.dMerge[gi], b)
	o.mGQA.get(e, [3]int{b, min(nblk, 16), gi}, func() launch { return o.decGQA(bs, step, gr) }, &a)
	a.tab(&o.dAMerge[gi], b)
	a.tab(&o.dO[gi], b)
	return o.rep * a.G, o.rep * a.H
}

// decode launches (lower_sparse _triton_decode, vllm rows).

func (o *msaOp) decIndex(bs, step, gr float64) launch {
	L := step + 1.0
	nblk := math.Ceil(L / 128)
	nkc := pow2floor(math.Min(256, math.Floor(512.0/bs)))
	units := bs * nkc
	kvc := L / nkc
	l := newLaunch()
	l.Grid, l.Occ, l.Units = units, 4, units
	l.TCBF16 = 2 * 16 * 128 * kvc
	l.CC = kvc * o.nidx * 3
	l.HBM = bs*L*128*2 + bs*o.nidx*nblk*4
	l.L2, l.Graph = l.HBM, gr
	return l
}

func (o *msaOp) decNtc(bs float64) float64 {
	return pow2floor(math.Min(16, math.Floor(64/(bs*o.nidx))))
}

func (o *msaOp) decPartial(bs, step, gr float64) launch {
	L := step + 1.0
	nblk := math.Ceil(L / 128)
	ntc := o.decNtc(bs)
	units := bs * o.nidx * ntc
	l := newLaunch()
	l.Grid, l.Occ, l.Units = units, 4, units
	l.CC = nblk / ntc * 40
	l.HBM = bs * o.nidx * (nblk + ntc*32) * 4
	l.L2, l.Graph = l.HBM, gr
	return l
}

func (o *msaOp) decMerge(bs, gr float64) launch {
	ntc := o.decNtc(bs)
	l := newLaunch()
	l.Grid = bs * o.nidx
	l.Occ, l.Units = 4, l.Grid
	l.CC = ntc * 16 * 40
	l.HBM = bs * o.nidx * (ntc*32 + 16) * 4
	l.L2, l.Graph = l.HBM, gr
	return l
}

func (o *msaOp) decNtc2(bs float64) float64 {
	return pow2floor(math.Min(16, math.Floor(256/(bs*o.kvh))))
}

func (o *msaOp) decGQA(bs, step, gr float64) launch {
	hq := o.hq
	L := step + 1.0
	nblk := math.Ceil(L / 128)
	ntc2 := o.decNtc2(bs)
	ksel := math.Min(16*128, nblk*128)
	units := bs * ntc2 * o.kvh
	per := ksel / ntc2
	gath := units * per * 2 * 128 * o.ekv
	l := newLaunch()
	l.Grid, l.Occ, l.Units = units, 4, units
	l.TCBF16 = 2 * 16 * per * 2 * 128
	l.SFU = 16 * per
	l.CC = 16 * per * 4
	l.HBM = gath + bs*hq*128*2 + ntc2*bs*hq*(128+1)*4
	l.L2 = gath * 1.0
	l.Graph = gr
	return l
}

func (o *msaOp) decAMerge(bs, gr float64) launch {
	hq := o.hq
	ntc2 := o.decNtc2(bs)
	l := newLaunch()
	l.Grid = bs * hq
	l.Occ, l.Units = 8, l.Grid
	l.CC = ntc2 * 128 * 4
	l.HBM = ntc2*bs*hq*(128+1)*4 + bs*hq*128*2
	l.L2, l.Graph = l.HBM, gr
	return l
}

// context launches (lower_sparse _triton_context, vllm rows, L = step + isl), graph 0.

func (o *msaOp) ctxIndex(bs, isl, step float64) launch {
	nidx := o.nidx
	L := step + isl
	T := bs * isl
	nblk := math.Ceil(L / 128)
	nqb := math.Ceil(isl / 64)
	islp := nqb * 64
	kvMean := step + (islp+64)/2
	kvMax := step + islp
	units := nqb * bs * nidx
	pairs := 64 * kvMean
	trips := kvMean / 128.0
	l := newLaunch()
	l.Grid, l.Occ, l.Units = units, 2.0, units
	l.TCBF16 = 2 * pairs * 128
	l.CC = pairs * 4
	l.UGdep = 2 * trips
	l.Skew = kvMax / kvMean
	l.HBM = bs*L*128*2 + T*nidx*128*2 + nidx*T*nblk*4
	l.L2 = units*kvMean*128*2 + nidx*T*nblk*4
	l.Graph = 0
	return l
}

func (o *msaOp) ctxTopk(bs, isl, step float64) launch {
	nidx := o.nidx
	L := step + isl
	T := bs * isl
	nblk := math.Ceil(L / 128)
	units := isl * bs * nidx
	vb := math.Ceil((step + isl/2 + 128) / 128)
	tk := math.Ceil(vb / 64)
	l := newLaunch()
	l.Grid, l.Occ, l.Units = units, 8.0, units
	l.CC = tk * 64 * 27 * 6
	l.UChain = tk * 27
	l.Skew = math.Ceil(nblk/64) / tk
	l.HBM = nidx * T * (nblk/2 + step/128/2 + 16) * 4
	l.L2, l.Graph = l.HBM, 0
	return l
}

func (o *msaOp) ctxGQA(bs, isl, step float64) launch {
	hq, kvh, bh := o.hq, o.kvh, o.bh
	L := step + isl
	T := bs * isl
	kselMean := math.Min(16*128, math.Ceil((step+isl/2)/128)*128)
	kselMax := math.Min(16*128, math.Ceil(L/128)*128)
	units := isl * kvh * bs
	gath := units * kselMean * 2 * 128 * o.ekv
	hbm := math.Min(gath, bs*kvh*L*2*128*o.ekv) + T*hq*128*2*2
	l := newLaunch()
	l.Grid, l.Occ, l.Units = units, 2.0, units
	l.TCBF16 = 2 * bh * kselMean * 2 * 128
	l.SFU = bh * kselMean
	l.CC = bh*kselMean*4 + 0
	if o.ekv == 1 {
		l.CC = bh*kselMean*4 + kselMean*2*128
	}
	l.UGdep = 3 * kselMean / 128
	l.Skew = kselMax / kselMean
	l.HBM, l.L2, l.Graph = hbm, gath+hbm, 0
	return l
}

// ref is the op's launch list at the step's geometry, every launch built (the tables' reference).
func (o *msaOp) ref(g *geo) []launch {
	var ls []launch
	add := func(l launch, ok bool) {
		if ok {
			ls = append(ls, l)
		}
	}
	if o.prefill {
		bs, isl, step := float64(g.Bp), float64(g.sqp), float64(g.pfx)
		T := bs * isl
		add(o.splitK(T, o.nQKV, 6144, 0))
		ls = append(ls, o.ctxIndex(bs, isl, step), o.ctxTopk(bs, isl, step), o.ctxGQA(bs, isl, step))
		add(o.splitK(T, 6144, o.kO, 0))
		return ls
	}
	gr := 0.0
	if g.agraph {
		gr = 1
	}
	bs, step := float64(g.Bd), float64(g.ctxd-1)
	add(o.splitK(bs*1.0, o.nQKV, 6144, gr))
	ls = append(ls, o.decIndex(bs, step, gr), o.decPartial(bs, step, gr), o.decMerge(bs, gr), o.decGQA(bs, step, gr),
		o.decAMerge(bs, gr))
	add(o.splitK(bs*1.0, 6144, o.kO, gr))
	return ls
}
