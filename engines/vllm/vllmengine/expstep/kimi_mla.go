// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md): the Kimi-K2.5 MLA
// attention ops of the step recipes (recipes/_arch_kimi.py layers_kimi_k25 dec and pre, with its geometry hook
// _mla_split at FLASH_ATTN_MLA's reorder threshold) and the launches they build, in closed form:
// recipes/vllm-0.35.0.py ew, bmm_bf16 (breadth/lower_sparse.py gemm), gemm kind "bf16" with _cat's cheapest-alt
// resolution (breadth/lower_gemm.py gemm over gemm_hw.py HardwareGemmV5.phi's generic cuBLAS candidates), and
// breadth/lower_mla.py tiny, elementwise, _tile_nblocks, fa_splits_static, fa_splits_dynamic, attn_tiles,
// fa3_mla_absorbed and fa3_mha_prefill. Python side: step/stepir_fam_kimi_mla.py. Not a supported surface.

package expstep

import (
	"encoding/json"
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

type kimiGemmJSON struct {
	N      int      `json:"N"`
	K      int      `json:"K"`
	Tiles  [][2]int `json:"tiles"`
	Splits []int    `json:"splits"`
	BK     int      `json:"bk"`
	EB     float64  `json:"eb"`
	Copies float64  `json:"copies"`
	L2     float64  `json:"l2"`
}

type kimiMLAJSON struct {
	Which   string        `json:"which"`
	Reorder int           `json:"reorder"`
	Hl      int           `json:"Hl"`
	Lat     int           `json:"lat"`
	Nope    int           `json:"nope"`
	Rope    int           `json:"rope"`
	Vd      int           `json:"vd"`
	Qk      int           `json:"qk"`
	Cap     *int          `json:"cap"`
	SMS     int           `json:"sms"`
	LsSMS   int           `json:"ls_sms"`
	EwOcc   int           `json:"ew_occ"`
	LAT     int           `json:"LAT"`
	KVLORA  int           `json:"KVLORA"`
	NOPE    int           `json:"NOPE"`
	ROPE    int           `json:"ROPE"`
	VHD     int           `json:"VHD"`
	ILP     float64       `json:"ilp"`
	Tile    int           `json:"tile"`
	MaxSpl  int           `json:"max_splits"`
	Gemm    *kimiGemmJSON `json:"gemm"`
}

func init() {
	families["kimi_mla"] = func(raw json.RawMessage, h TemplateHead, m *Model) (Op, error) {
		var a kimiMLAJSON
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, err
		}
		if a.Which != "decode" && a.Which != "prefill" {
			return nil, fmt.Errorf("which %q", a.Which)
		}
		if a.Hl <= 0 || a.Lat <= 0 || a.Nope <= 0 || a.Rope <= 0 || a.Vd <= 0 || a.SMS <= 0 || a.Reorder < m.q || a.EwOcc != 8 {
			return nil, fmt.Errorf("bad head geometry, reorder threshold or chip")
		}
		if a.Tile <= 0 {
			return nil, fmt.Errorf("tile %d", a.Tile)
		}
		o := &kimiMLAOp{prefill: a.Which == "prefill", rep: h.Rep, q: m.q, reorder: a.Reorder, hl: a.Hl, lat: a.Lat,
			nope: a.Nope, rope: a.Rope, vd: a.Vd, sms: a.SMS, tile: a.Tile, maxSplits: a.MaxSpl}
		// Bounds of the count-keyed parts: a path's token count is b * round(tokens / b) <= tokens + b / 2.
		nmax := m.mnbt + m.mns + 1
		if o.prefill {
			g := a.Gemm
			if a.MaxSpl <= 0 || a.Qk != a.Nope+a.Rope || a.NOPE <= 0 || a.ROPE <= 0 || a.VHD <= 0 || g == nil || g.N != a.Hl*(a.Nope+a.Vd) ||
				g.K != a.Lat || g.BK <= 0 || len(g.Tiles) == 0 || len(g.Splits) == 0 || g.EB <= 0 || g.L2 <= 0 || g.Copies <= 0 {
				return nil, fmt.Errorf("bad prefill constants")
			}
			o.qk, o.dqkP, o.dvP = a.Qk, a.NOPE+a.ROPE, a.VHD
			o.gm = kimiGemm{n: float64(g.N), k: float64(g.K), bk: float64(g.BK), eb: g.EB, copies: g.Copies, l2: g.L2}
			if len(g.Tiles)*len(g.Splits) > kimiMaxCands {
				return nil, fmt.Errorf("%d gemm candidates", len(g.Tiles)*len(g.Splits))
			}
			for _, t := range g.Tiles {
				for _, s := range g.Splits {
					if t[0] <= 0 || t[1] <= 0 || s <= 0 {
						return nil, fmt.Errorf("gemm candidate %v/%d", t, s)
					}
					o.gm.cands = append(o.gm.cands, [3]float64{float64(t[0]), float64(t[1]), float64(s)})
				}
			}
			o.tabulatePrefill(&m.e, nmax)
		} else {
			if a.Cap == nil || a.LAT <= 0 || a.KVLORA <= 0 || a.ILP < 1 || a.LsSMS <= 0 {
				return nil, fmt.Errorf("bad decode constants")
			}
			o.capT, o.dqkD, o.dvD, o.ilp, o.lsSMS = *a.Cap, a.LAT, a.KVLORA, a.ILP, a.LsSMS
			o.tabulateDecode(&m.e, nmax)
		}
		return o, nil
	}
}

// kimiMLAOp is one Kimi MLA op: mla_decode (absorbed MQA, requests with <= reorder new tokens) or mla_prefill (MHA,
// the others) of one layer kind.
type kimiMLAOp struct {
	prefill  bool
	rep      float64
	q        int
	reorder  int
	hl, lat  int
	nope     int
	rope, vd int
	sms      int
	tile     int // FA3 tile (BM = BN): absorbed decode, MHA prefill and its context pass
	// decode
	capT       int // splits cap 32 when the decode path's tokens <= capT, else 1
	dqkD, dvD  int // lower_mla LAT, KVLORA
	ilp        float64
	lsSMS      int
	decTok     [2][][2]float64 // [graph][tokens]: bmm_w_uk_t + q_pe_concat + bmm_w_uv
	decTiny    [2][2]float64   // [graph]: fa3_mla.prepare_varlen_aot
	splitsMemo [4]int          // (total m-blocks, n-blocks, cap) -> static splits, the last one asked
	// prefill
	qk        int
	maxSplits int // fa_splits_dynamic's bound for the MHA prefill
	dqkP, dvP int // lower_mla NOPE + ROPE, VHD
	gm        kimiGemm
	preTok    [][2]float64 // [P]: kv_b_proj + concat_k_nope_k_pe
	preTail   [][2]float64 // [P]: prefill_out_copy (no context)
	preMerge  [][2]float64 // [P]: merge_attn_states
	preTiny   [2]float64
	ctxCache  [4096]kimiCtxEntry // context-token parts, direct-mapped by token count
	buf       [2]launch
}

type kimiCtxEntry struct {
	n    int
	g, h float64
}

func (o *kimiMLAOp) clone() Op { c := *o; return &c }

// kimiGemm is the bf16 F.linear GEMM (N, K) over the generic cuBLAS candidates (tile, split; the persistent flag
// does not change a waves price, so its duplicates are skipped: they never win a strict-< scan).
type kimiGemm struct {
	n, k, bk, eb, copies, l2 float64
	cands                    [][3]float64
	// prune: skip a candidate whose lower bound exceeds the best exact price found (checked at load over every
	// candidate of the token table; off if any bound fails)
	prune bool
	lb    [kimiMaxCands]float64
	ls    [2]launch
}

const kimiMaxCands = 64

// hit is lower_gemm.gemm's L2 hit fraction at M (the same for every candidate).
func (gm *kimiGemm) hit(fM float64) float64 {
	N, K := gm.n, gm.k
	wset := gm.copies*K*N*gm.eb + 1*(fM*K*gm.eb+fM*N*2)
	return 1.0 / (1.0 + math.Pow(wset/gm.l2, 8))
}

// build writes candidate c's launches at M into gm.ls (lower_gemm.gemm main + splitk_reduce); false if invalid.
func (gm *kimiGemm) build(c [3]float64, fM, hit float64) (int, bool) {
	N, K := gm.n, gm.k
	BM, BN, SP := c[0], c[1], c[2]
	if !(SP == 1 || math.Ceil(K/SP) >= 2*gm.bk) {
		return 0, false
	}
	nk := math.Ceil(math.Ceil(K/SP) / gm.bk)
	tiles := math.Ceil(fM/BM) * math.Ceil(N/BN)
	units := tiles * SP
	U := (fM*K+K*N)*gm.eb + fM*N*2
	U2 := U
	if SP > 1 {
		U2 = U + 2*SP*fM*N*4
	}
	mcB := 1.0
	if BM >= 128 && BN >= 128 {
		mcB = 2.0
	}
	l2 := units*(BM/1+BN/mcB)*gm.bk*nk*gm.eb + fM*N*2
	l := &gm.ls[0]
	*l = newLaunch()
	l.Grid, l.Occ, l.Units, l.ILP = units, 1, units, 1
	l.TCBF16 = 2 * BM * BN * gm.bk * nk
	l.HBM = U2 * (1 - hit)
	l.L2 = fmax(l2, U2)
	l.Graph = 0
	if SP <= 1 {
		return 1, true
	}
	g := math.Ceil(fM * N / 4096)
	s := &gm.ls[1]
	*s = newLaunch()
	s.Grid, s.Units, s.Occ = g, g, 8
	s.HBM = fM * N * (4*SP + 2)
	s.L2 = s.HBM
	s.CC = fM * N * SP / g
	s.Graph = 0
	return 2, true
}

// lbTime is a lower bound of e.time(l): the waves body with its smooth maxes replaced by max (smax(a, b) >= max(a,
// b)), plus the launch and eager host terms; the dependency, per-wave, comm and host-op terms are non-negative.
func lbTime(e *coefs, l *launch) float64 {
	S := e.SMs
	tc := l.TCBF16/(e.BF16*e.EpsBF16) + l.TCFP8/(e.FP8*e.EpsFP8) + l.TCTF32/(e.TF32*e.EpsTF32)
	tc = tc * (1 + l.MMAV2*(1/e.EpsMMA2-1))
	cc := l.CC / (e.FP32 * e.EpsCC)
	sf := l.SFU / e.SFURate
	units := fmax(l.Units, 1.0)
	occ := fmax(l.Occ, 1.0)
	waves := math.Ceil(units / (S * occ))
	active := fmax(fmin(units, S), 1.0)
	occEff := fmin(occ, math.Ceil(units/S))
	ilp := fmax(l.ILP, 1.0)
	perUnit := fmax(fmax(tc, cc+sf), (tc+cc+sf)/ilp)
	comp := waves * fmax(occEff*perUnit*S, perUnit*S) * l.Skew
	tHBM := l.HBM / fmin(e.HBM*e.EtaHBM, active*e.BWSM)
	tL2 := l.L2 / fmin(e.L2BW, active*e.L2BW/S*2)
	return fmax(fmax(comp, tHBM), tL2) + e.TLaunch + (1-l.Graph)*e.THost
}

func (gm *kimiGemm) exact(e *coefs, n int) (G, H float64) { return e.seq(gm.ls[:n]) }

// price is (G, H) of the cheapest candidate at M (pin _cat: least G + H, the first in candidate order), graph 0.
func (gm *kimiGemm) price(e *coefs, M int) (float64, float64) {
	fM := float64(max(M, 1))
	hit := gm.hit(fM)
	if !gm.prune {
		best, bg, bh := math.Inf(1), 0.0, 0.0
		for _, c := range gm.cands {
			if n, ok := gm.build(c, fM, hit); ok {
				if G, H := gm.exact(e, n); G+H < best {
					best, bg, bh = G+H, G, H
				}
			}
		}
		return bg, bh
	}
	arg, lmin := -1, math.Inf(1)
	for i, c := range gm.cands {
		n, ok := gm.build(c, fM, hit)
		if !ok {
			gm.lb[i] = math.Inf(1)
			continue
		}
		v := 0.0
		for j := 0; j < n; j++ {
			v += lbTime(e, &gm.ls[j])
		}
		gm.lb[i] = v
		if v < lmin {
			arg, lmin = i, v
		}
	}
	n, _ := gm.build(gm.cands[arg], fM, hit)
	ag, ah := gm.exact(e, n)
	bound := (ag + ah) * (1 + 1e-9)
	best, bg, bh := math.Inf(1), 0.0, 0.0
	for i, c := range gm.cands {
		if gm.lb[i] > bound {
			continue
		}
		G, H := ag, ah
		if i != arg {
			n, _ := gm.build(c, fM, hit)
			G, H = gm.exact(e, n)
		}
		if G+H < best {
			best, bg, bh = G+H, G, H
		}
	}
	return bg, bh
}

// checkBound reports whether lbTime bounds every valid candidate's exact price at M.
func (gm *kimiGemm) checkBound(e *coefs, M int) bool {
	fM := float64(max(M, 1))
	hit := gm.hit(fM)
	for _, c := range gm.cands {
		n, ok := gm.build(c, fM, hit)
		if !ok {
			continue
		}
		v := 0.0
		for j := 0; j < n; j++ {
			v += lbTime(e, &gm.ls[j])
		}
		if G, H := gm.exact(e, n); v > (G+H)*(1-1e-12) {
			return false
		}
	}
	return true
}

// lsGemm is breadth/lower_sparse.py gemm (bf16, batch Bh) as launches into ls; returns how many.
func lsGemm(ls []launch, M, N, K, Bh float64, sms float64, graph float64) int {
	bm := 128.0
	if M <= 64 {
		bm = 64.0
	}
	bn := 128.0
	tiles := Bh * math.Ceil(M/bm) * math.Ceil(N/bn)
	split := fmin(fmax(math.Floor(sms/tiles), 1), fmax(math.Floor(K/512), 1))
	units := tiles * split
	fl := 2 * bm * bn * K / split
	eb := 2.0
	hbm := Bh * (M*K*eb + N*K*eb + M*N*2)
	l2 := units*(bm+bn)*(K/split)*eb + Bh*M*N*2
	l := &ls[0]
	*l = newLaunch()
	l.Grid, l.Occ, l.Units = units, 1, units
	l.TCBF16, l.HBM, l.L2, l.Graph = fl, hbm, fmax(l2, hbm), graph
	if split <= 1 {
		return 1
	}
	s := &ls[1]
	*s = newLaunch()
	s.Grid = math.Ceil(Bh * M * N / 4096)
	s.Units, s.Occ = s.Grid, 8
	s.HBM = Bh * M * N * (4*split + 2)
	s.L2, s.CC, s.Graph = s.HBM, 4096*split, graph
	return 2
}

// mlaEw is lower_mla.elementwise (256 threads x 8, occ 8; u_cc and u_sfu per CTA of 2048 elements).
func mlaEw(n, bytes, ops, sfu, graph float64) launch {
	l := newLaunch()
	l.Grid = fmax(math.Ceil(n/2048), 1)
	l.Units, l.Occ = l.Grid, 8
	l.CC, l.SFU, l.HBM, l.L2, l.Graph = 2048*ops, 2048*sfu, bytes, bytes, graph
	return l
}

func (o *kimiMLAOp) tabulateDecode(e *coefs, nmax int) {
	Hl, lat, nope, vd := float64(o.hl), float64(o.lat), float64(o.nope), float64(o.vd)
	sms := float64(o.lsSMS)
	var ls [7]launch
	for gr := 0; gr < 2; gr++ {
		fg := float64(gr)
		o.decTok[gr] = make([][2]float64, nmax+1)
		for tok := 1; tok <= nmax; tok++ {
			ft := float64(tok)
			n := lsGemm(ls[:], ft, lat, nope, Hl, sms, fg)
			el := float64(tok * o.hl * o.rope)
			ls[n] = ew(el, el*2, el*2, 1)
			ls[n].Graph = fg
			n++
			n += lsGemm(ls[n:], ft, vd, lat, Hl, sms, fg)
			o.decTok[gr][tok][0], o.decTok[gr][tok][1] = e.seq(ls[:n])
		}
		t := mlaTiny(fg)
		o.decTiny[gr][0], o.decTiny[gr][1] = e.one(&t)
	}
}

func mlaTiny(graph float64) launch {
	l := newLaunch()
	l.Grid, l.Units, l.Occ, l.CC, l.Dep, l.Graph = 1, 1, 1, 1e3, 2.0, graph
	return l
}

func (o *kimiMLAOp) tabulatePrefill(e *coefs, nmax int) {
	Hl, nope, rope, vd := o.hl, o.nope, o.rope, o.vd
	o.preTok = make([][2]float64, nmax+1)
	o.preTail = make([][2]float64, nmax+1)
	o.preMerge = make([][2]float64, nmax+1)
	o.gm.prune = false
	ok := true
	for P := 1; P <= nmax; P++ {
		ok = ok && o.gm.checkBound(e, P)
		gg, gh := o.gm.price(e, P)
		c := ew(float64(P*Hl*o.qk), float64(P*Hl*(nope+rope)*2), float64(P*Hl*o.qk*2), 1)
		cg, ch := e.one(&c)
		o.preTok[P] = [2]float64{gg + cg, gh + ch}
		t := ew(float64(P*Hl*vd), float64(P*Hl*vd*2), float64(P*Hl*vd*2), 1)
		o.preTail[P][0], o.preTail[P][1] = e.one(&t)
		mg := mlaEw(float64(P*Hl*vd), float64(P*Hl*(vd*2*2+8)+P*Hl*vd*2), 6.0, 1.0, 0)
		o.preMerge[P][0], o.preMerge[P][1] = e.one(&mg)
	}
	o.gm.prune = ok
	t := mlaTiny(0)
	o.preTiny[0], o.preTiny[1] = e.one(&t)
	for i := range o.ctxCache {
		o.ctxCache[i].n = -1
	}
}

// ctxParts is (G, H) of the context-token launches at Ct = b * pfx tokens: kv_b_proj on the context,
// concat_k_nope_k_pe_ctx and gather_and_maybe_dequant_cache.
func (o *kimiMLAOp) ctxParts(e *coefs, Ct int) (float64, float64) {
	en := &o.ctxCache[Ct&(len(o.ctxCache)-1)]
	if en.n == Ct {
		return en.g, en.h
	}
	Hl := o.hl
	gg, gh := o.gm.price(e, Ct)
	o.buf[0] = ew(float64(Ct*Hl*o.qk), float64(Ct*Hl*(o.nope+o.rope)*2), float64(Ct*Hl*o.qk*2), 1)
	o.buf[1] = mlaEw(float64(Ct*(o.lat+o.rope)), float64(Ct*(o.lat+o.rope)*2*2), 1, 0, 0)
	G, H := e.seq(o.buf[:2])
	en.n, en.g, en.h = Ct, gg+G, gh+H
	return en.g, en.h
}

// tileNBlocks is lower_mla._tile_nblocks: m-tiles per (batch, kv head), total and max n-blocks over them.
func tileNBlocks(Lq, Lk, G, BM, BN int, packed, causal bool) (mt, sum, mx int) {
	rows := Lq
	if packed {
		rows = Lq * G
	}
	mt = ceilDiv(rows, BM)
	if !causal || Lq == 1 {
		nb := ceilDiv(Lk, BN)
		return mt, mt * nb, nb
	}
	for i := 0; i < mt; i++ {
		last := min((i+1)*BM-1, rows-1)
		lastq := last
		if packed {
			lastq = floorDiv(last, G)
		}
		keys := min(Lk, Lk-Lq+lastq+1)
		nb := ceilDiv(keys, BN)
		sum += nb
		if i == 0 || nb > mx {
			mx = nb
		}
	}
	return mt, sum, mx
}

// mlaSplitsStatic is lower_mla.fa_splits_static (num_splits_heuristic with the KV head inside L2).
func mlaSplitsStatic(total, nb, maxSplits, sms int) int {
	S := float64(sms)
	if float64(total) >= 0.8*S || nb <= 4 {
		return 1
	}
	ms := min(maxSplits, sms, nb)
	best := math.Inf(-1)
	for s := 1; s <= ms; s++ {
		w := float64(total*s) / S
		best = math.Max(best, w/math.Ceil(w))
	}
	for s := 1; s <= ms; s++ {
		w := float64(total*s) / S
		if w/math.Ceil(w) >= 0.85*best {
			return s
		}
	}
	return 1
}

// splitsDynamic is lower_mla.fa_splits_dynamic with the static bound's batch-1 rule (total = Hk * mt).
func (o *kimiMLAOp) splitsDynamic(B, Hk, mt, nb, maxSplits int) int {
	total := Hk * mt
	var st int
	if m := &o.splitsMemo; m[0] == total && m[1] == nb && m[2] == maxSplits && m[3] > 0 {
		st = m[3]
	} else {
		st = mlaSplitsStatic(total, nb, maxSplits, o.sms)
		*m = [4]int{total, nb, maxSplits, st}
	}
	if st <= 1 || B > 992 {
		return 1
	}
	totalBlocks := B * mt * nb
	bps := int(math.Ceil(float64(totalBlocks) * 1.1 * float64(Hk) / float64(o.sms)))
	return max(min(ceilDiv(nb, max(bps, 1)), st), 1)
}

// attnTiles is lower_mla.attn_tiles for one row, persistent, occ 1 (+ the split-KV combine); returns the
// launch count written to ls.
func attnTiles(ls []launch, sms int, B, Hk, G, Lq, Lk, dqk, dv, BM, BN int, packed, causal bool, kvRowBytes, qBytes int,
	splits int, graph, ilp, chainPerBlock float64, dynamic bool) int {
	mtI, nbtI, nbmI := tileNBlocks(Lq, Lk, G, BM, BN, packed, causal)
	mt, nbt, nbm := float64(mtI), float64(nbtI), float64(nbmI)
	fB, fHk, fG := float64(B), float64(Hk), float64(G)
	hm := fHk
	if !packed {
		hm = fHk * fG
	}
	S := float64(sms)
	occ := 1.0
	tiles := fB * hm * mt
	s := float64(splits)
	units := tiles * s
	nbMean := (fB * hm * nbt) / units
	nbMax := math.Ceil(nbm / s)
	skew := fmax(nbMax/fmax(nbMean, 1e-9), 1.0)
	if dynamic {
		wv := math.Ceil(units / (S * occ))
		skew = fmax(fmax(nbMax, units*nbMean/(S*occ))/fmax(wv*nbMean, 1e-9), 1.0)
	}
	fBM, fBN := float64(BM), float64(BN)
	flops := 2.0 * fBM * fBN * float64(dqk+dv) * nbMean
	Hq := fHk * fG
	fLq := float64(Lq)
	qb := fB * Hq * fLq * float64(dqk) * float64(qBytes)
	kvb := fB * fHk * float64(Lk) * float64(kvRowBytes)
	ob := fB * Hq * fLq * float64(dv) * 2
	part := 0.0
	if s > 1 {
		part = fB * Hq * fLq * float64(dv+1) * 4 * s
	}
	l2 := qb + fB*hm*nbt*fBN*float64(kvRowBytes)*1 + ob + part
	l := &ls[0]
	*l = newLaunch()
	l.Grid, l.Occ, l.Units = fmin(units, S*occ), occ, units
	l.TCBF16 = flops
	l.CC, l.SFU, l.Skew = 4.0*fBM*fBN*nbMean, 1.0*fBM*fBN*nbMean, skew
	l.HBM = qb + fmin(kvb, l2) + ob + part
	l.L2 = fmax(l2, qb+kvb+ob+part)
	l.Graph, l.ILP, l.UChain = graph, ilp, chainPerBlock*nbMean
	if s <= 1 {
		return 1
	}
	ntok := fB * Hq * fLq
	c := &ls[1]
	*c = newLaunch()
	c.Grid = fmax(math.Ceil(ntok/32), 1)
	c.Units, c.Occ = c.Grid, 8
	c.CC, c.SFU, c.Dep = 32*float64(dv)*s*3.0, 32*s, 1.0
	c.HBM = ntok*float64(dv+1)*4*s + ntok*float64(dv)*2
	c.L2, c.Graph = c.HBM, graph
	return 2
}

// split is _arch_kimi._mla_split's decode-path (count, token sum, round(mean(ctx + new))) and the prefill path's
// (count, round(mean(new)), round(mean(ctx))). A step with no pin prefill row is all decode path (q <= reorder).
func (o *kimiMLAOp) split(g *geo, reqs []engine.Scheduled) (Bd, Td, ctxd, Bp, sqp, pfx int) {
	if g.Bp == 0 {
		return g.B, g.T, g.ctxd, 0, 0, 0
	}
	Sd, Pp, Cp := 0, 0, 0
	for i := range reqs {
		n, c := reqs[i].Tokens, reqs[i].Computed
		if n <= o.reorder {
			Bd++
			Td += n
			Sd += c + n
		} else {
			Bp++
			Pp += n
			Cp += c
		}
	}
	if Bd > 0 {
		ctxd = roundEven(Sd, Bd)
	}
	if Bp > 0 {
		sqp, pfx = roundEven(Pp, Bp), roundEven(Cp, Bp)
	}
	return
}

func (o *kimiMLAOp) price(e *coefs, g *geo, reqs []engine.Scheduled) (float64, float64) {
	Bd, Td, ctxd, Bp, sqp, pfx := o.split(g, reqs)
	if o.prefill {
		if Bp == 0 {
			return 0, 0
		}
		return o.pre(e, Bp, sqp, pfx)
	}
	if Bd == 0 {
		return 0, 0
	}
	q := max(1, roundEven(Td, Bd))
	return o.dec(e, Bd, q, ctxd, Td, g.agraph)
}

func (o *kimiMLAOp) dec(e *coefs, b, q, sk, td int, graph bool) (float64, float64) {
	ig := b2i(graph)
	tok := b * q
	var tg, th float64
	if tok < len(o.decTok[ig]) {
		tg, th = o.decTok[ig][tok][0], o.decTok[ig][tok][1]
	} else {
		panic(fmt.Errorf("expstep: kimi_mla: decode path of %d tokens is outside the IR", tok))
	}
	capS := 1
	if td <= o.capT {
		capS = 32
	}
	BM, BN := o.tile, o.tile
	mt, _, _ := tileNBlocks(q, sk, o.hl, BM, BN, true, true)
	sp := o.splitsDynamic(b, 1, mt, ceilDiv(sk, BN), capS)
	n := attnTiles(o.buf[:], o.sms, b, 1, o.hl, q, sk, o.dqkD, o.dvD, BM, BN, true, true, o.dqkD*2, 2, sp,
		float64(ig), o.ilp, 1.0, true)
	G, H := e.seq(o.buf[:n])
	G = tg + o.decTiny[ig][0] + G
	H = th + o.decTiny[ig][1] + H
	return o.rep * G, o.rep * H
}

func (o *kimiMLAOp) pre(e *coefs, b, sq, pfx int) (float64, float64) {
	P := b * sq
	if P >= len(o.preTok) {
		panic(fmt.Errorf("expstep: kimi_mla: prefill path of %d tokens is outside the IR", P))
	}
	G, H := o.preTok[P][0]+o.preTiny[0], o.preTok[P][1]+o.preTiny[1]
	if pfx > 0 {
		cg, ch := o.ctxParts(e, b*pfx)
		G += cg
		H += ch
	}
	BM, BN := o.tile, o.tile
	mt, _, _ := tileNBlocks(sq, sq, 1, BM, BN, false, true)
	sp := o.splitsDynamic(b, o.hl, mt, ceilDiv(sq, BN), o.maxSplits)
	n := attnTiles(o.buf[:], o.sms, b, o.hl, 1, sq, sq, o.dqkP, o.dvP, BM, BN, false, true, (o.dqkP+o.dvP)*2, 2, sp,
		0, float64(BM)/64, 0, true)
	ag, ah := e.seq(o.buf[:n])
	G += ag
	H += ah
	if pfx > 0 {
		n = attnTiles(o.buf[:], o.sms, b, o.hl, 1, sq, pfx, o.qk, o.vd, BM, BN, false, false, (o.qk+o.vd)*2, 2, 1,
			0, 2.0, 0, false)
		cg, ch := e.seq(o.buf[:n])
		G += cg + o.preMerge[P][0]
		H += ch + o.preMerge[P][1]
	} else {
		G += o.preTail[P][0]
		H += o.preTail[P][1]
	}
	return o.rep * G, o.rep * H
}
