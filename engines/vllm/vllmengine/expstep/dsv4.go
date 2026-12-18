// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md, expstep/PORTING.md):
// the DeepSeek-V4 attention ops of the step recipes (step/recipes/_arch_deepseek_v4.py layers_deepseek_v4:
// attn_impl with compressor / n_emit / indexer_op, mla, step_meta, ehost) and the breadth/lower_sparse.py
// launches they build (mqa_logits_ragged, mqa_logits_paged, persistent_per_cta, topk_per_row,
// topk_cooperative, convert_index, fmla_sparse_decode, fmla_sparse_prefill, ew, _lens, _rup64,
// _attn_context_gather), in closed form. The fp8-block GEMMs of attn_impl come as theta-free launch rows per
// token count (step/stepir_fam_dsv4.py) and are priced at load. Launch order, streams and the host ops that
// ehost adds to an eager op's first launch follow the Python, so the per-stream sums are the same sums.
// Not a supported surface.

package expstep

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// lsJSON are the lower_sparse.py constants the DSV4 lowerings read.
type lsJSON struct {
	SMS        int     `json:"ls_sms"`
	SDCC       float64 `json:"fmla_sd_cc"`
	Deq        float64 `json:"fmla_deq"`
	SPCC       float64 `json:"fmla_sp_cc"`
	SPChain    float64 `json:"fmla_sp_chain"`
	NS         int     `json:"ns"`
	PagedChain float64 `json:"dg_paged_chain"`
	LSBPT      float64 `json:"ls_bpt"`
}

func (c *lsJSON) check() error {
	if c.SMS <= 0 || c.NS != 16 || c.SDCC <= 0 || c.Deq <= 0 || c.SPCC <= 0 || c.SPChain <= 0 || c.PagedChain <= 0 || c.LSBPT <= 0 {
		return fmt.Errorf("lower_sparse constants missing or not the ported ones (ns %d)", c.NS)
	}
	return nil
}

var gemmColNames = []string{"grid", "occ", "units", "u_tc_bf16", "u_tc_fp8", "u_tc_tf32", "u_cc", "u_sfu", "skew",
	"hbm_bytes", "l2_bytes", "dep", "link_bytes", "link_steps", "nvls_bytes", "net_bytes", "net_steps", "pcie_bytes",
	"pcie_steps", "comm_sms", "mma_v2", "ilp", "host_ops", "u_chain", "u_gdep", "u_mchain", "smem_bytes"}

type gemmJSON struct {
	Off  []int  `json:"off"`
	Rows string `json:"rows"`
}

func rowLaunch(r []float64) launch {
	l := newLaunch()
	l.grid, l.occ, l.units, l.tcBF16, l.tcFP8, l.tcTF32, l.cc, l.sfu, l.skew = r[0], r[1], r[2], r[3], r[4], r[5], r[6], r[7], r[8]
	l.hbm, l.l2, l.dep, l.linkBytes, l.linkSteps, l.nvlsBytes, l.netBytes, l.netSteps = r[9], r[10], r[11], r[12], r[13], r[14], r[15], r[16]
	l.pcieBytes, l.pcieSteps, l.commSMs, l.mmaV2, l.ilp, l.hostOps, l.uChain, l.uGdep = r[17], r[18], r[19], r[20], r[21], r[22], r[23], r[24]
	l.uMchain, l.smem = r[25], r[26]
	return l
}

// gemmTab is one GEMM's launches priced at load: per token count T its rows off[T]..off[T+1]; dh holds
// (t - h, h) per row for graph 0 then graph 1; first[v] the first row at graph 0 with host-op variant v added.
type gemmTab struct {
	off   []int
	dh    [2][]float64
	first [4][]float64
}

func loadGemm(g *gemmJSON, mnbt int, e *coefs, host [4]float64) (*gemmTab, error) {
	if g == nil || len(g.Off) != mnbt+2 || g.Off[0] != 0 || g.Off[1] != 0 {
		return nil, fmt.Errorf("gemm rows: %d offsets for max_num_batched_tokens %d", len(g.Off), mnbt)
	}
	rows, err := floats(g.Rows)
	if err != nil {
		return nil, err
	}
	nc := len(gemmColNames)
	n := g.Off[mnbt+1]
	if len(rows) != n*nc {
		return nil, fmt.Errorf("gemm rows: %d values for %d rows", len(rows), n)
	}
	t := &gemmTab{off: g.Off}
	for gi := 0; gi < 2; gi++ {
		t.dh[gi] = make([]float64, 2*n)
		for i := 0; i < n; i++ {
			l := rowLaunch(rows[i*nc : (i+1)*nc])
			l.graph = float64(gi)
			t.dh[gi][2*i], t.dh[gi][2*i+1] = e.one(&l)
		}
	}
	for v := 0; v < 4; v++ {
		t.first[v] = make([]float64, 2*(mnbt+1))
		for T := 1; T <= mnbt; T++ {
			if g.Off[T+1] <= g.Off[T] {
				return nil, fmt.Errorf("gemm rows: no launch at T %d", T)
			}
			i := g.Off[T]
			l := rowLaunch(rows[i*nc : (i+1)*nc])
			l.graph = 0
			l.hostOps = l.hostOps + host[v]
			t.first[v][2*T], t.first[v][2*T+1] = e.one(&l)
		}
	}
	return t, nil
}

// acc is an op's launch sums: per stream the device share (t - h), over all launches the host share, each in
// launch order (fastpath.price_rows' np.add.at sums).
type acc struct {
	s [4]float64
	H float64
}

func (a *acc) add(st int, d, h float64) {
	a.s[st] += d
	a.H += h
}

// g is the op's G: stream 0 against the longest side stream (price_rows: max(g0, max over streams > 0, 0)).
func (a *acc) g() float64 {
	side := 0.0
	for i := 1; i < 4; i++ {
		side = math.Max(side, a.s[i])
	}
	return math.Max(a.s[0], side)
}

// memo holds one launch's last (t - h, h) and the inputs it was built from.
type memo struct {
	k    [4]uint64
	ok   bool
	d, h float64
}

func (m *memo) hit(k [4]uint64) bool { return m.ok && m.k == k }

func (m *memo) put(k [4]uint64, d, h float64) (float64, float64) {
	m.k, m.ok, m.d, m.h = k, true, d, h
	return d, h
}

func fb(x float64) uint64 { return math.Float64bits(x) }

func rup64(x float64) float64 { return math.Max(math.Ceil(x/64), 1) * 64 }

// lsEw is lower_sparse.ew (ops_per_elem 4, sfu 0).
func lsEw(nbytes, elemBytes float64) launch {
	nb := math.Max(nbytes, 1.0)
	elems := nb / elemBytes
	l := newLaunch()
	l.grid = math.Max(math.Ceil(elems/2048), 1)
	l.units, l.occ = l.grid, 8.0
	l.cc, l.sfu = 2048*4.0, 2048*0.0
	l.hbm, l.l2 = nb, nb
	return l
}

// topkPerRow is lower_sparse.topk_per_row (steps 1).
func topkPerRow(rowsIn, Lin float64, topk int) launch {
	rows := math.Max(rowsIn, 1)
	L := math.Max(Lin, 1)
	fk := float64(topk)
	short := L <= fk
	l := newLaunch()
	rd, lx := 2.0*1.0, L
	l.cc, l.dep = L*6*rd/2+float64(2048*11*4)*1.0, 1.0+2.0*1.0
	if short {
		rd, lx = 0.0, 0
		l.cc, l.dep = fk, 1.0
	}
	l.hbm = rows*lx*4 + rows*fk*4
	l.grid, l.units, l.occ = rows, rows, 4.0
	l.l2 = l.hbm + rows*L*4*math.Max(rd-1, 0)
	return l
}

// ---------------------------------------------------------------------------------------------- attn_impl

type dsv4AttnJSON struct {
	V25     int       `json:"v25"`
	C4      int       `json:"c4"`
	Py      int       `json:"py"`
	R       int       `json:"r"`
	Coff    int       `json:"coff"`
	D       int       `json:"D"`
	Hl      int       `json:"Hl"`
	Hp      int       `json:"Hp"`
	QL      int       `json:"ql"`
	IH      int       `json:"ih"`
	IDD     int       `json:"idd"`
	K       int       `json:"K"`
	BPT     float64   `json:"BPT"`
	SSave   float64   `json:"S_save"`
	SCmp    float64   `json:"S_cmp"`
	SISave  float64   `json:"S_isave"`
	SICmp   float64   `json:"S_icmp"`
	HostOps []int     `json:"host_ops"`
	MNBT    int       `json:"mnbt"`
	Cols    []string  `json:"gemm_cols"`
	WqB     *gemmJSON `json:"wq_b"`
	IdxWqB  *gemmJSON `json:"idx_wq_b"`
	lsJSON
}

// the T-only launches of attn_impl, tabulated per (graph, T) at load
const (
	tlInsert = iota // fused_qnorm_rope_kv_rope_quant_insert
	tlSave          // mla_compressor_save_partial_states
	tlISave         // indexer_compressor_save_partial_states
	tlIQ            // fused_indexer_q_rope_quant
	tlFill          // topk_indices_fill_-1
	tlPad           // F.pad_q_heads (V21)
	tlN
)

type dsv4Attn struct {
	rep             float64
	v25, c4, py     bool
	r, coff, d      int
	ih, idd, k, sms int
	pch             float64
	sCmp, sICmp     float64
	host            [4]float64
	mnbt            int
	q, qi           *gemmTab
	tl              []float64 // ((k*2 + graph)*(mnbt+1) + T)*2
	mCmp, mICmp     memo
	mGather, mRag   memo
	mTopP, mPaged   memo
	mTopD           memo
}

func init() {
	families["dsv4_attn_impl"] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) {
		var a dsv4AttnJSON
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		if err := a.check(); err != nil {
			return nil, err
		}
		coff := 1
		if a.R == 4 {
			coff = 2
		}
		if a.MNBT != m.mnbt || len(a.HostOps) != 4 || a.R <= 0 || a.D <= 0 || a.Hl <= 0 || a.IH <= 0 || a.IDD <= 0 ||
			a.K <= 0 || (a.Hp != 64 && a.Hp != 128) || (a.C4 != 0) != (a.R == 4) || a.Coff != coff {
			return nil, fmt.Errorf("bad constants (mnbt %d vs %d, r %d, c4 %d, coff %d, Hp %d)", a.MNBT, m.mnbt, a.R, a.C4, a.Coff, a.Hp)
		}
		if len(a.Cols) != len(gemmColNames) {
			return nil, fmt.Errorf("gemm_cols %v", a.Cols)
		}
		for i, c := range a.Cols {
			if c != gemmColNames[i] {
				return nil, fmt.Errorf("gemm_cols %v", a.Cols)
			}
		}
		o := &dsv4Attn{rep: h.Rep, v25: a.V25 != 0, c4: a.C4 != 0, py: a.Py != 0, r: a.R, coff: a.Coff, d: a.D,
			ih: a.IH, idd: a.IDD, k: a.K, sms: a.SMS, pch: a.PagedChain, sCmp: a.SCmp, sICmp: a.SICmp, mnbt: a.MNBT}
		if o.v25 == o.py {
			return nil, fmt.Errorf("py %d with v25 %d (eager host ops are the V21 builder's)", a.Py, a.V25)
		}
		for i, n := range a.HostOps {
			o.host[i] = float64(n)
		}
		var err error
		if o.q, err = loadGemm(a.WqB, a.MNBT, &m.e, o.host); err != nil {
			return nil, fmt.Errorf("wq_b: %w", err)
		}
		if o.c4 {
			if o.qi, err = loadGemm(a.IdxWqB, a.MNBT, &m.e, o.host); err != nil {
				return nil, fmt.Errorf("idx_wq_b: %w", err)
			}
		}
		// T-only launches (recipes/_arch_deepseek_v4.py attn_impl, compressor, indexer_op; PIN.ew, launch.frame)
		n := a.MNBT + 1
		o.tl = make([]float64, tlN*2*n*2)
		hv := a.Hl
		if o.v25 {
			hv = a.Hp
		}
		for T := 1; T <= a.MNBT; T++ {
			var ls [tlN]launch
			qw := T * hv * a.D * 2
			ls[tlInsert] = ew(float64(T*a.Hl*a.D+T*a.D), float64(T*a.Hl*a.D*2+T*a.D*2), float64(qw)+float64(T)*a.BPT, 8)
			ls[tlSave] = ew(float64(T*a.D*2), float64(T)*a.SSave/2, float64(T)*a.SSave/2, 4)
			ls[tlISave] = ew(float64(T*a.IDD*2), float64(T)*a.SISave/2, float64(T)*a.SISave/2, 4)
			q := newLaunch()
			q.grid, q.occ, q.cc = float64(T*a.IH), 8, float64(a.IDD*6)
			q.units, q.hbm = q.grid, float64(T*a.IH*a.IDD*3+T*a.IH*8)
			q.l2 = q.hbm
			ls[tlIQ] = q
			ls[tlFill] = ew(float64(T*a.K), 0, float64(T*a.K*4), 0)
			ls[tlPad] = ew(float64(T*a.Hp*a.D), float64(T*a.Hl*a.D*2), float64(T*a.Hp*a.D*2), 0)
			for k := range ls {
				for gi := 0; gi < 2; gi++ {
					l := ls[k]
					l.graph = float64(gi)
					i := ((k*2+gi)*n + T) * 2
					o.tl[i], o.tl[i+1] = m.e.one(&l)
				}
			}
		}
		return o, nil
	}
}

func (o *dsv4Attn) clone() Op { c := *o; return &c }

func (o *dsv4Attn) t(k, gi, T int, a *acc, st int) {
	i := ((k*2+gi)*(o.mnbt+1) + T) * 2
	a.add(st, o.tl[i], o.tl[i+1])
}

// gemm adds one GEMM's rows at T to stream st; hv >= 0 puts the eager host-op variant on its first row.
func (o *dsv4Attn) gemm(t *gemmTab, gi, T, hv int, a *acc, st int) {
	lo, hi := t.off[T], t.off[T+1]
	d := t.dh[gi]
	for i := lo; i < hi; i++ {
		if i == lo && hv >= 0 {
			a.add(st, t.first[hv][2*T], t.first[hv][2*T+1])
			continue
		}
		a.add(st, d[2*i], d[2*i+1])
	}
}

// nEmit is attn_impl's n_emit (records the compressor emits this step; decode qd = 1).
func nEmit(g *geo, ratio int) float64 {
	d := float64(g.Bd) / float64(ratio)
	if g.Bp == 0 {
		return d
	}
	return d + float64(g.Bp*((g.pfx+g.sqp)/ratio-g.pfx/ratio))
}

// compress is compressor()'s second launch (<which>_compress_norm_rope_store).
func (o *dsv4Attn) compress(e *coefs, mm *memo, T int, ne, cmpB float64, hd int, gr float64) (float64, float64) {
	k := [4]uint64{fb(ne), uint64(T), fb(gr)}
	if mm.hit(k) {
		return mm.d, mm.h
	}
	fT := float64(max(T, 1))
	l := newLaunch()
	l.grid, l.units, l.occ = fT, fT, 8
	l.cc = ne / fT * float64(o.coff) * float64(o.r) * float64(hd) * 8
	l.sfu = ne / fT * float64(hd)
	l.hbm = math.Max(ne, 0.0)*cmpB + float64(T*16)
	l.l2, l.dep, l.graph = l.hbm, 1, gr
	d, h := e.one(&l)
	return mm.put(k, d, h)
}

// indexer adds indexer_op's context launches (after the T-only fill) to stream st.
func (o *dsv4Attn) indexer(e *coefs, g *geo, gr float64, a *acc, st int) {
	gk := fb(gr)
	if g.Bp > 0 {
		vis := math.Max((float64(g.skp)-float64(g.sqp)/2.0)/4.0, 1.0)
		kvu := float64(g.Bp*g.skp) / 4.0
		if k := [4]uint64{fb(kvu), gk}; !o.mGather.hit(k) {
			l := ew(kvu*132, kvu*132, kvu*132, 1)
			l.graph = gr
			d, h := e.one(&l)
			o.mGather.put(k, d, h)
		}
		a.add(st, o.mGather.d, o.mGather.h)
		Pp := int(g.Pp)
		if k := [4]uint64{fb(vis), uint64(Pp), fb(kvu), gk}; !o.mRag.hit(k) {
			nh, hd := o.ih, o.idd
			pairs := float64(Pp) * vis
			Mq := math.Max(float64(Pp), 1)
			bq := 128.0 / float64(nh)
			units := math.Max(math.Ceil(Mq/bq), 1)
			rq := pairs / Mq
			l := newLaunch()
			l.tcFP8 = float64(2*nh*hd) * rq * bq
			l.cc = float64(2*nh) * rq * bq * 2
			kvReads := units * rq * float64(hd+4)
			uk := math.Min(kvReads, kvu*float64(hd+4))
			l.hbm = Mq*float64(nh)*float64(hd+1+4) + pairs*4 + uk
			l.grid, l.units, l.occ = math.Min(units, float64(o.sms)), units, 1.0
			l.l2 = math.Max(kvReads+l.hbm-uk, l.hbm)
			l.graph = gr
			d, h := e.one(&l)
			o.mRag.put(k, d, h)
		}
		a.add(st, o.mRag.d, o.mRag.h)
		if k := [4]uint64{fb(vis), uint64(Pp), gk}; !o.mTopP.hit(k) {
			l := topkPerRow(float64(Pp), vis, o.k)
			l.graph = gr
			d, h := e.one(&l)
			o.mTopP.put(k, d, h)
		}
		a.add(st, o.mTopP.d, o.mTopP.h)
	}
	if g.Bd > 0 {
		L4 := max(int(math.Floor(float64(g.ctxd)/4)), 1)
		if k := [4]uint64{uint64(g.Bd), uint64(L4), gk}; !o.mPaged.hit(k) {
			b, ctx := float64(g.Bd), float64(L4)
			nh, hd := float64(o.ih), float64(o.idd)
			kvu := float64(g.Bd * L4)
			nt := b * math.Max(math.Ceil(ctx/256), 1)
			ntask := math.Max(nt, 1.0)
			S := float64(o.sms)
			units := math.Min(ntask, S)
			per := ntask / units
			skew := 1.0
			if ntask > S {
				skew = math.Ceil(ntask/S) / per
			}
			tc := 2 * nh * hd * 256
			cc := 256*nh*3 + float64(4*128*12)
			kvTask := 256 * (hd + 4)
			l2 := nt*kvTask + b*nh*(hd+4) + nt*256*4
			hbm := math.Min(nt*kvTask, kvu*(hd+4)) + nt*256*4 + b*nh*(hd+4)
			l := newLaunch()
			l.grid, l.occ, l.units = units, 1.0, units
			l.tcFP8, l.cc, l.ilp, l.uChain, l.skew = tc*per, cc*per, 4.0, o.pch*per, skew
			l.hbm, l.l2, l.graph = hbm, math.Max(l2, hbm), gr
			d, h := e.one(&l)
			o.mPaged.put(k, d, h)
		}
		a.add(st, o.mPaged.d, o.mPaged.h)
		if k := [4]uint64{uint64(g.Bd), uint64(L4), gk}; !o.mTopD.hit(k) {
			var l launch
			if o.v25 && g.Bd <= 32 {
				cs := 4.0
				if g.Bd <= 8 {
					cs = 8
				}
				rows, L := math.Max(float64(g.Bd), 1), math.Max(float64(L4), 1)
				l = newLaunch()
				l.grid, l.occ = rows*cs, 1.0
				l.units = l.grid
				l.cc = L/cs*6 + float64(4096*4)
				l.hbm = rows*L*4 + rows*float64(o.k)*4
				l.l2, l.dep = l.hbm, 4.0
			} else {
				l = topkPerRow(float64(g.Bd), float64(L4), o.k)
			}
			l.graph = gr
			d, h := e.one(&l)
			o.mTopD.put(k, d, h)
		}
		a.add(st, o.mTopD.d, o.mTopD.h)
	}
}

func (o *dsv4Attn) price(e *coefs, g *geo, _ []engine.Scheduled) (float64, float64) {
	T := g.Tg
	if T < 1 || T > o.mnbt {
		panic(fmt.Errorf("expstep: dsv4 attn_impl: padded tokens %d outside 1..%d", T, o.mnbt))
	}
	gi := b2i(g.agraph)
	gr := float64(gi)
	hv := -1
	if o.py && gi == 0 {
		hv = 2*b2i(g.Bp > 0) + b2i(g.Bd > 0)
	}
	var a acc
	// main: wq_b + fused insert (stream 0)
	o.gemm(o.q, gi, T, hv, &a, 0)
	o.t(tlInsert, gi, T, &a, 0)
	neM := nEmit(g, o.r)
	switch {
	case !o.c4:
		o.t(tlSave, gi, T, &a, 1)
		d, h := o.compress(e, &o.mCmp, T, neM, o.sCmp, o.d, gr)
		a.add(1, d, h)
	case o.v25:
		neI := nEmit(g, 4)
		o.gemm(o.qi, gi, T, -1, &a, 1)
		o.t(tlIQ, gi, T, &a, 1)
		o.t(tlFill, gi, T, &a, 1)
		o.indexer(e, g, gr, &a, 1)
		o.t(tlSave, gi, T, &a, 2)
		d, h := o.compress(e, &o.mCmp, T, neM, o.sCmp, o.d, gr)
		a.add(2, d, h)
		o.t(tlISave, gi, T, &a, 3)
		d, h = o.compress(e, &o.mICmp, T, neI, o.sICmp, o.idd, gr)
		a.add(3, d, h)
	default:
		neI := nEmit(g, 4)
		o.t(tlSave, gi, T, &a, 0)
		d, h := o.compress(e, &o.mCmp, T, neM, o.sCmp, o.d, gr)
		a.add(0, d, h)
		o.gemm(o.qi, gi, T, -1, &a, 1)
		o.t(tlISave, gi, T, &a, 1)
		d, h = o.compress(e, &o.mICmp, T, neI, o.sICmp, o.idd, gr)
		a.add(1, d, h)
		o.t(tlIQ, gi, T, &a, 1)
		o.t(tlFill, gi, T, &a, 1)
		o.indexer(e, g, gr, &a, 1)
	}
	if !o.v25 {
		o.t(tlPad, gi, T, &a, 0)
	}
	return o.rep * a.g(), o.rep * a.H
}

// ---------------------------------------------------------------------------------------------- sparse_mla

type dsv4MLAJSON struct {
	V25      int     `json:"v25"`
	C4       int     `json:"c4"`
	Py       int     `json:"py"`
	R        int     `json:"r"`
	W        int     `json:"W"`
	K        int     `json:"K"`
	D        int     `json:"D"`
	Hp       int     `json:"Hp"`
	BPT      float64 `json:"BPT"`
	HostBase int     `json:"host_base"`
	HostDec  int     `json:"host_dec"`
	HostPre1 int     `json:"host_pre1"`
	HostCh   int     `json:"host_chunk"`
	lsJSON
}

type dsv4MLA struct {
	rep          float64
	v25, c4, py  bool
	r, w, k, d   int
	hp           float64
	bpt, lsBPT   float64
	sms          float64
	sdCC, deq    float64
	spCC, spCh   float64
	hBase, hDec  float64
	hPre1, hCh   float64
	i16          [16]float64
	mConv, mDec  memo
	mComb, mPre  memo
	pre          [4][2]float64 // the prefill chunk's four launches (t - h, h)
	v21          [2][2]float64 // V21 per-chunk floordiv and torch.full launches
	mV21         memo
}

func init() {
	families["dsv4_sparse_mla"] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) {
		var a dsv4MLAJSON
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		if err := a.check(); err != nil {
			return nil, err
		}
		if a.R <= 1 || a.W <= 0 || a.K <= 0 || a.D <= 64 || (a.Hp != 64 && a.Hp != 128) || (a.C4 != 0) != (a.R == 4) ||
			(a.V25 != 0) == (a.Py != 0) || a.BPT <= 0 {
			return nil, fmt.Errorf("bad constants (r %d, W %d, K %d, D %d, Hp %d, c4 %d)", a.R, a.W, a.K, a.D, a.Hp, a.C4)
		}
		o := &dsv4MLA{rep: h.Rep, v25: a.V25 != 0, c4: a.C4 != 0, py: a.Py != 0, r: a.R, w: a.W, k: a.K, d: a.D,
			hp: float64(a.Hp), bpt: a.BPT, lsBPT: a.LSBPT, sms: float64(a.SMS), sdCC: a.SDCC, deq: a.Deq, spCC: a.SPCC, spCh: a.SPChain,
			hBase: float64(a.HostBase), hDec: float64(a.HostDec), hPre1: float64(a.HostPre1), hCh: float64(a.HostCh)}
		for i := range o.i16 {
			o.i16[i] = (float64(i) + 0.5) / 16
		}
		return o, nil
	}
}

func (o *dsv4MLA) clone() Op { c := *o; return &c }

// sum16 is numpy's pairwise sum of 16 values (8 accumulators, then a tree).
func sum16(a *[16]float64) float64 {
	var r [8]float64
	for j := 0; j < 8; j++ {
		r[j] = a[j] + a[j+8]
	}
	return ((r[0] + r[1]) + (r[2] + r[3])) + ((r[4] + r[5]) + (r[6] + r[7]))
}

// lens is lower_sparse._lens' swa and extra means (NS = 16 midpoints over [P+1, P+isl]).
func (o *dsv4MLA) lens(P, isl float64) (swa, extra float64) {
	var s, x [16]float64
	r, W, K := float64(o.r), float64(o.w), float64(o.k)
	for i := range o.i16 {
		p := P + 1 + o.i16[i]*isl
		if isl == 1 {
			p = P + 1
		}
		s[i] = math.Min(W, p)
		c := math.Floor(p / r)
		if o.r == 4 {
			c = math.Min(K, c)
		}
		x[i] = c
	}
	return sum16(&s) / 16, sum16(&x) / 16
}

func (o *dsv4MLA) price(e *coefs, g *geo, _ []engine.Scheduled) (float64, float64) {
	gi := b2i(g.agraph)
	gr := float64(gi)
	nch := 0
	if g.Bp > 0 {
		nch = (g.Bp + 3) / 4 // PREFILL_CHUNK_SIZE 4
	}
	// eager V21: ehost puts the op's framework ops (n_mla) on its first launch
	host := 0.0
	if o.py && gi == 0 {
		host = o.hBase
		if g.Bd > 0 {
			host += o.hDec
		}
		if nch > 0 {
			host += o.hPre1 + o.hCh*float64(nch-1)
		}
	}
	hConv, hDec, hPre := 0.0, 0.0, 0.0
	switch {
	case g.Bd > 0 && o.c4:
		hConv = host
	case g.Bd > 0:
		hDec = host
	default:
		hPre = host
	}
	var G, H float64
	if g.Bd > 0 {
		Lc := float64(g.ctxd)
		swa := math.Min(float64(o.w), Lc)
		var ext float64
		if o.c4 {
			ext = math.Min(float64(o.k), math.Floor(Lc/4))
		} else {
			ext = math.Floor(Lc / float64(o.r))
		}
		b := float64(g.Bd)
		if o.c4 { // compute_global_topk_indices_and_lens (lower_sparse.convert_index)
			if k := [4]uint64{uint64(g.Bd), fb(hConv), fb(gr)}; !o.mConv.hit(k) {
				l := newLaunch()
				l.grid, l.occ = b*math.Ceil(float64(o.k)/128), 8.0
				l.units = l.grid
				l.cc = 128 * 8
				l.hbm = b*float64(o.k)*4*3 + b*8
				l.l2, l.dep, l.graph, l.hostOps = l.hbm, 1.0, gr, hConv
				d, h := e.one(&l)
				o.mConv.put(k, d, h)
			}
			G += o.mConv.d
			H += o.mConv.h
		}
		ktot := rup64(swa)
		if ext > 0 {
			ktot += rup64(ext)
		}
		kvu := b * (swa + math.Floor(Lc/float64(o.r)))
		// fmla_sparse_decode (s_q 1, h_q = Hp) and its combine
		Hp := 64.0
		if o.hp > 64 {
			Hp = 128.0
		}
		hp64 := Hp / 64
		nblk := math.Max(math.Ceil(ktot/64), 1)
		units := b * 1.0 * hp64 * nblk
		parts := math.Max(math.Floor(o.sms/1.0/hp64), 1)
		if k := [4]uint64{uint64(g.Bd), fb(nblk), fb(kvu), fb(hDec)*2 + uint64(gi)}; !o.mDec.hit(k) {
			grid := hp64 * 1.0 * parts
			fl := float64(2 * 64 * 64 * (o.d + 512))
			gath := units * 64 * o.bpt
			uk := kvu * o.bpt
			hbm := math.Min(gath, uk) + b*1.0*Hp*float64(o.d*2+512*2)
			deq := o.deq * (64 / hp64) * float64(o.d-64)
			l := newLaunch()
			l.grid, l.occ, l.units, l.tcBF16 = math.Min(grid, units), 1.0, units, fl
			l.cc, l.sfu = 64*64*o.sdCC+deq, 64*64
			l.ilp, l.uChain = float64(o.d+512)/float64(o.d+256), 1.0
			l.hbm, l.l2, l.graph, l.hostOps = hbm, math.Max(gath, hbm), gr, hDec
			d, h := e.one(&l)
			o.mDec.put(k, d, h)
		}
		G += o.mDec.d
		H += o.mDec.h
		if k := [4]uint64{uint64(g.Bd), fb(nblk), fb(gr)}; !o.mComb.hit(k) {
			split := 0.0
			if math.Min(parts, nblk*b*1.0) > b*1.0 {
				split = 1.0
			}
			spr := math.Max(math.Min(parts, nblk*b*1.0)/math.Max(b*1.0, 1), 1.0)
			l := newLaunch()
			l.grid, l.occ = b*1.0*math.Ceil(o.hp/8), 8.0
			l.units = l.grid
			l.hbm = b*1.0*Hp*512*4*math.Min(parts, nblk)*split + b*1.0*Hp*512*2
			l.cc, l.sfu = 8*512*2*spr, 8*spr
			if spr > 1 {
				l.uGdep = spr + 1
			}
			l.l2, l.dep, l.graph = l.hbm, 1.0, gr
			d, h := e.one(&l)
			o.mComb.put(k, d, h)
		}
		G += o.mComb.d
		H += o.mComb.h
	}
	if nch > 0 {
		fnch := float64(nch)
		k := [4]uint64{uint64(g.pfx), uint64(g.sqp), uint64(g.Bp)<<32 | uint64(g.Pp), fb(hPre)*2 + uint64(gi)}
		if !o.mPre.hit(k) {
			P, isl := float64(g.pfx), float64(g.sqp)
			swa, extra := o.lens(P, isl)
			r := float64(o.r)
			T, bs := float64(g.Pp), float64(g.Bp)
			Lp := P + isl
			compTok := bs * math.Floor(Lp/r)
			swaTok := bs * math.Min(Lp, isl+128)
			kk := rup64(swa + extra)
			vk := swa + extra
			var ls [4]launch
			ls[0] = lsEw(compTok*(o.lsBPT+1024)/fnch, 2.0)
			ls[1] = lsEw(swaTok*(o.lsBPT+1024)/fnch, 2.0)
			ls[2] = lsEw(T*kk*4*2/fnch, 4.0)
			// fmla_sparse_prefill (dqk 512, valid_k = swa + extra)
			Tc := T / fnch
			Hq := math.Max(math.Ceil(o.hp/64), 1) * 64
			gath := Tc * (Hq / 64) * vk * 512.0 * 2
			ut := Tc * vk
			hbm := math.Min(gath, ut*512.0*2) + Tc*Hq*(512.0*2+512*2+8)
			f := newLaunch()
			f.grid = Tc * Hq / 64
			f.units, f.occ, f.tcBF16 = f.grid, 1.0, 2*64*kk*(512.0+512)
			f.sfu, f.cc, f.uChain, f.ilp = 64*kk, 64*kk*o.spCC, o.spCh*kk/64, 1.0
			f.hbm, f.l2 = hbm, math.Max(gath, hbm)+hbm
			ls[3] = f
			for i := range ls {
				ls[i].graph = gr
				o.pre[i][0], o.pre[i][1] = e.one(&ls[i])
			}
			l := ls[0]
			l.hostOps = hPre
			d, h := e.one(&l)
			o.mPre.put(k, d, h)
		}
		// per chunk of 4 requests: every chunk's compressed gather, then SWA gathers, combines, prefills
		for i := 0; i < 4; i++ {
			for c := 0; c < nch; c++ {
				if i == 0 && c == 0 {
					G += o.mPre.d
					H += o.mPre.h
					continue
				}
				G += o.pre[i][0]
				H += o.pre[i][1]
			}
		}
		if !o.v25 { // V21: seq_lens // ratio and combine_topk_swa_indices' torch.full, per chunk
			tk := float64(g.Pp) / fnch
			if k := [4]uint64{fb(tk), fb(gr)}; !o.mV21.hit(k) {
				f := ew(4, 16, 16, 1)
				f.graph = gr
				o.v21[0][0], o.v21[0][1] = e.one(&f)
				kw := float64(o.k + o.w)
				c := ew(tk*kw, 0, tk*kw*4, 0)
				c.graph = gr
				o.v21[1][0], o.v21[1][1] = e.one(&c)
				o.mV21.put(k, 0, 0)
			}
			for c := 0; c < nch; c++ {
				G += o.v21[0][0]
				H += o.v21[0][1]
				G += o.v21[1][0]
				H += o.v21[1][1]
			}
		}
	}
	return o.rep * G, o.rep * H
}

// ---------------------------------------------------------------------------------------------- step_meta

type dsv4MetaJSON struct {
	W   int `json:"W"`
	SMS int `json:"sms"`
}

// dsv4Meta is step_attn_metadata: every launch is eager (graph 0) and reads one count, so each is a table.
type dsv4Meta struct {
	rep                     float64
	mns, mnbt               int
	swaD, sched, plan, swaP []float64 // (t - h) by Td, Bd, Bd, Pp
	preM, c128              []float64 // by Bp, Td + Pp
	h                       float64   // every launch's host share (graph 0, no host ops)
}

func init() {
	families["dsv4_step_meta"] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) {
		var a dsv4MetaJSON
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		if a.W <= 0 || a.SMS <= 0 {
			return nil, fmt.Errorf("bad constants (W %d, sms %d)", a.W, a.SMS)
		}
		o := &dsv4Meta{rep: h.Rep, mns: m.mns, mnbt: m.mnbt}
		e := &m.e
		dOf := func(l launch) float64 {
			l.graph = 0
			d, hh := e.one(&l)
			o.h = hh
			return d
		}
		frame := func(cc, hbm, dep float64) launch {
			l := newLaunch()
			l.grid, l.units, l.occ, l.cc, l.hbm, l.l2, l.dep = 1, 1, 1, cc, hbm, hbm, dep
			return l
		}
		W, S := a.W, a.SMS
		o.swaD, o.swaP, o.c128 = make([]float64, m.mnbt+1), make([]float64, m.mnbt+1), make([]float64, m.mnbt+1)
		o.sched, o.plan, o.preM = make([]float64, m.mns+1), make([]float64, m.mns+1), make([]float64, m.mns+1)
		for t := 1; t <= m.mnbt; t++ {
			o.swaD[t] = dOf(ew(float64(t*W), float64(t*16), float64(t*W*4), 2))
			o.swaP[t] = o.swaD[t]
			o.c128[t] = dOf(ew(float64(t*64), float64(t*16), float64(t*64*4), 2))
		}
		for b := 1; b <= m.mns; b++ {
			o.sched[b] = dOf(frame(float64(b*20+1000), float64(b*8+S*8), 3))
			o.plan[b] = dOf(frame(float64(b*20+1000), float64(b*16+S*32), 3))
			o.preM[b] = dOf(frame(float64(b*50+500), float64(b*64), 2))
		}
		return o, nil
	}
}

func (o *dsv4Meta) clone() Op { c := *o; return &c }

func (o *dsv4Meta) price(_ *coefs, g *geo, _ []engine.Scheduled) (float64, float64) {
	Td, Tp := g.Td, int(g.Pp)
	var G, H float64
	if Td > 0 {
		G += o.swaD[Td]
		G += o.sched[g.Bd]
		G += o.plan[g.Bd]
		G += o.plan[g.Bd]
		H += o.h
		H += o.h
		H += o.h
		H += o.h
	}
	if Tp > 0 {
		G += o.swaP[Tp]
		G += o.preM[g.Bp]
		H += o.h
		H += o.h
	}
	G += o.c128[Td+Tp]
	H += o.h
	return o.rep * G, o.rep * H
}
