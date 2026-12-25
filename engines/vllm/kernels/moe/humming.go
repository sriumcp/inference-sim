// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports Humming's sm_90 configuration selection for the case vLLM 0.35.0 runs it in: an indexed MoE
// GEMM (fused_humming_moe.py:124-140@3b3ffc97: "indexed" without expert parallelism) of bf16
// activations and int4 weights with bf16 group-32 scales, no zero point, bias or input scale; and the
// block-FP8 layer (hmW4A8) as a grouped_contiguous GEMM too, vLLM's choice under expert parallelism. Source:
// humming-kernels 0.1.20 (requirements/cuda.txt:33@3b3ffc97; sdist sha256
// 40c1fc66609bef617dc09ff8b9e32bde08db1c58f85a0e97a604f8995b5f838b). Paths below are of that sdist:
// SP = humming/tune/sm90_policies.py, S90 = humming/tune/sm90.py, B = humming/tune/base.py,
// C = humming/tune/candidate.py, SM = humming/utils/smem.py. The wheel compiles no GEMM (NVRTC JIT at
// first use), so no compiled facts exist to read; the register budget is the launch bound.
//
// The one departure: Humming averages 16 seeded multinomial draws of the expert rows (B:426-442,
// RandomState(0)); this port uses the expectations those draws estimate (moe.Routing for uniform
// routing, the Dirichlet-multinomial for the cv-1 draw get_overlap_config adds), so a tie that the
// draws break one way may break the other here.

package moe

import (
	"fmt"
	"math"
	"sync"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// Device limits Humming's sm_90 profile states: max_smem_size 227 KiB (S90:29, also the literal of
// SP:121,128), 2048 threads and 64 Ki registers per SM (C:22-24).
const (
	hmSmem       = 227 * 1024
	hmThreadsSM  = 2048
	hmRegsSM     = 64 * 1024
	hmMaxThreads = 256 // Sm90CandidatePolicy.max_indexed_threads_for_{two,three}_ctas (SP:859-861)
)

// hmLayer is the part of Humming's LayerConfig (humming/config/config.py) the sm_90 policies read for
// the two layers vLLM 0.35.0 runs on Humming: bf16 activations over 4-bit weights with a group-32
// scale of bsBytes bytes (int4 with bf16 scales, compressed-tensors WNA16; e2m1 with e8m0 scales,
// MXFP4 W4A16), or a8: block-FP8 activations (e4m3, one fp32 scale per 128 elements of a row) over
// MXFP4 weights. The a8 layer is the one DeepSeek-V4 runs on sm_90 (oracle/mxfp4.py:644-667@3b3ffc97:
// the checkpoint's MXFP8 MoE activations run as kFp8Dynamic128Sym); for it LayerConfig derives
// use_fused_e8m0_scale (fp8 activations, e2m1 weights, e8m0 group scales: config.py:381-389) and
// use_packed_k_layout (sm_90, 8-bit activations, even-bit weights, input groups of at least 128 and
// N a multiple of 64 under the fused scale: config.py:415-428).
type hmLayer struct {
	a8      bool
	bsBytes int64
	// grouped is a grouped_contiguous GEMM's (GemmType.GROUPED_CONTIGUOUS): the rows of an expert lie together, so the
	// tile gathers none by index, and the CTA keeps the experts' offsets in shared memory.
	grouped bool
}

// hmInt4 and hmMXFP4 are the two bf16-activation layers; hmW4A8 the block-FP8 one.
var (
	hmInt4  = hmLayer{bsBytes: 2}
	hmMXFP4 = hmLayer{bsBytes: 1}
	hmW4A8  = hmLayer{a8: true, bsBytes: 1}
	// hmW4A8Grouped is hmW4A8 with each expert's rows together.
	hmW4A8Grouped = hmLayer{a8: true, bsBytes: 1, grouped: true}
)

// hmInputGroup is the a8 layer's input_scale_group_size (kFp8Dynamic128Sym: GroupShape(1, 128)).
const hmInputGroup = 128

// hmConfig is a Humming tuning config (the keys the sm_90 policies set).
type hmConfig struct {
	mma              bool // mma_type "mma" (mma.sync), else "wgmma"
	bm, bn, bk       int64
	wm, wn, wk       int64
	stages, ctas     int64
	ctasSet          bool // the config states num_ctas_per_sm (fit_sm90_tile writes it only then, SP:71-72)
	streamK, ws, tma bool
	reuseNone        bool // smem_reuse_mode "none", else "all_stages" (SP:102)
	splitIW          bool // wgmma_split_issue_wait (the a8 configs state it)
	raster           bool // raster_group_m above 1: the CTA keeps the experts' first tiles too
}

// hmProblem is one GEMM's layer: N, K, the experts, the (sampled) routed rows, the SMs.
type hmProblem struct {
	lay                  hmLayer
	n, k, e, shapeM, sms int64
	tiles                []float64 // expected Σ_e ⌈c_e/b⌉, uniform routing, by b/8 (0: not asked)
	above                []float64 // dirichletAbove, once asked
}

// blocksM is estimate_num_blocks_m (B:458-471): ⌈E[Σ_e ⌈c_e/b⌉]⌉.
func (p *hmProblem) blocksM(b int64) int64 { return int64(math.Ceil(p.mTiles(b))) }

// mTiles is E[Σ_e ⌈c_e/b⌉] under uniform routing of shapeM rows over e experts.
func (p *hmProblem) mTiles(b int64) float64 {
	for int64(len(p.tiles)) <= b/8 {
		p.tiles = append(p.tiles, 0)
	}
	if b%8 != 0 {
		return mm.Routing{T: p.shapeM, E: p.e, K: 1}.Tiles(b)
	}
	v := &p.tiles[b/8]
	if *v == 0 {
		*v = mm.Routing{T: p.shapeM, E: p.e, K: 1}.Tiles(b)
	}
	return *v
}

// shapeMSample is get_shape_m_sample (B:473-483) on sm_90 with experts.
func shapeMSample(m int64) int64 {
	m = min(m, (65536-1)/128*128)
	if m <= 8 {
		p := int64(1)
		for p < max(m, 1) {
			p <<= 1
		}
		return p
	}
	step := int64(8)
	for _, b := range [][2]int64{{1024, 16}, {2048, 32}, {4096, 64}, {16384, 128}} {
		if m > b[0] {
			step = b[1]
		}
	}
	return (m + step - 1) / step * step
}

func ru(x, a int64) int64 { return (x + a - 1) / a * a }

func structSize(fields [][2]int64, align int64) int64 {
	o := int64(0)
	for _, f := range fields {
		if f[0] <= 0 {
			continue
		}
		o = ru(o, f[1]) + f[0]
	}
	if o == 0 {
		return 0
	}
	return ru(o, align)
}

// smem is estimate_smem_size_layer (SM:31-110, 118-255) for layer l: per stage the A tile (bf16, or
// fp8 with its fp32 group-128 input scales, num_groups·block_m/4 int4 words), the 4-bit B tile and
// its group-32 scales; the warp-K reduction or block output (fp32 accumulators); the indexed
// row-index buffers; the TMA and warp-specialised barriers.
//
// A grouped GEMM has room for the scales of four more rows, and in place of the row indices its output's tensor map, the
// experts' tokens, tile count and offsets, and with a raster their first tiles (SM:147-148, 226-235).
func (c *hmConfig) smem(l hmLayer, experts int64) int64 {
	scaled := c.bm
	if l.grouped {
		scaled += 4
	}
	fields := [][2]int64{{c.bm * c.bk * 2, 1024}, {c.bn * c.bk / 2, 128}}
	if l.a8 {
		fields[0][0] = c.bm * c.bk
		fields = append(fields, [2]int64{(c.bk + hmInputGroup - 1) / hmInputGroup * scaled / 4 * 16, 128})
	}
	fields = append(fields, [2]int64{(c.bk + 31) / 32 * c.bn * l.bsBytes, 128})
	stage := structSize(fields, 1024)
	wr := int64(0)
	if nwk := c.bk / c.wk; nwk >= 2 {
		buf := nwk - 1
		if nwk > 4 {
			buf = nwk / 2
		}
		wr = c.bm / c.wm * 16 * c.bn * 32 / 128 * buf
	}
	red := max(wr, c.bm*c.bn/8) * 16
	skipped := int64(0)
	if c.reuseNone {
		skipped = c.stages
	}
	off := ru(max(stage*c.stages, stage*skipped+red), 1024)
	rib := int64(2)
	if c.ws {
		rib = 4
	}
	if l.grouped {
		off = ru(off, 64) + 128 + 4*experts + 4 + 4*(experts+1)
		if c.raster {
			off += 4 * (experts + 1)
		}
	} else {
		off = ru(off, 4) + c.bm*4*rib
	}
	if c.ws || c.tma {
		off = ru(off, 128) + (c.stages+2)*8
	}
	if c.ws {
		off = ru(off, 8) + (c.stages+1)*8
	}
	return ru(off, 1024)
}

func pow2(x int64) bool { return x > 0 && x&(x-1) == 0 }

// hmAnalysis is analyze_candidate's result (C:558-589) for this layer.
type hmAnalysis struct {
	legal    bool
	threads  int64
	smem     int64
	tiles    int64 // num_output_tiles: N/bn · estimate_num_blocks_m(bm)
	ctaLimit int64 // thread_smem_cta_limit
	waves    int64
}

// analyze is analyze_candidate: the geometry, execution and resource checks of C:307-556 that can
// fail for this layer (divisibility, warp nesting, power-of-two warp grids, the warp N and K bounds,
// wgmma's four warps in N and swizzle, the group alignment of block_k, the register budget, wgmma's
// three stages, shared memory and residency).
func (p *hmProblem) analyze(c *hmConfig) hmAnalysis {
	ok := p.n%c.bn == 0 && p.k%c.bk == 0 && c.bm%c.wm == 0 && c.bn%c.wn == 0 && c.bk%c.wk == 0
	var r [3]int64
	if ok {
		r = [3]int64{c.bm / c.wm, c.bn / c.wn, c.bk / c.wk}
		ok = pow2(r[0]) && pow2(r[1]) && pow2(r[2])
	}
	ok = ok && c.wn <= 64 && c.wn >= 32 && c.wk >= 32
	if !c.mma {
		sw := int64(64)
		if 16*c.bk >= 1024 {
			sw = 128
		}
		ok = ok && r[1]%4 == 0 && c.wk <= sw*8/16 && c.stages >= 3
	}
	ok = ok && (32%c.bk == 0 || c.bk%32 == 0)
	a := hmAnalysis{threads: r[0] * r[1] * r[2] * 32}
	if c.ws {
		a.threads += 128
	}
	if a.threads > 0 {
		budget := hmRegsSM / (a.threads * max(c.ctas, 1)) / 8 * 8
		ok = ok && budget >= 56
		if !c.mma {
			ok = ok && c.wm/2+32 <= budget
		} else {
			mb := min(255, budget)
			ok = ok && c.wm*c.wn+8*(c.wm+c.wn) < 32*(mb-8) // ws0·ws1/32 + (ws0+ws1)/4 < mb − 8, times 32
		}
	}
	a.smem = c.smem(p.lay, p.e)
	ok = ok && a.smem <= hmSmem && a.threads > 0
	if a.threads > 0 && a.smem > 0 {
		a.ctaLimit = min(hmThreadsSM/a.threads, hmSmem/a.smem)
	}
	if p.n%c.bn == 0 {
		a.tiles = p.n / c.bn * p.blocksM(c.bm)
	}
	a.waves = (a.tiles + p.sms*max(c.ctas, 1) - 1) / (p.sms * max(c.ctas, 1))
	a.legal = ok && a.ctaLimit >= max(c.ctas, 1)
	return a
}

// fit is fit_sm90_tile (SP:25-158): the warp M bound by MMA kind, warp N and math threads; the most
// CTAs per SM and stages (down to 3) that fit 227 KiB; else a halved block_k (over 256 math threads)
// or a smaller warp M. A bf16-activation layer has no group accumulator (SP:44-47). The a8 layer has
// one (its group input scale) with packed input scales and no unpacked RS weights (SP:38-53):
// warp M bounds of 160 / 96 (80 with a split issue-wait) / 48 by warp N, 128 above one CTA per SM,
// 32 over 256 math threads, two CTAs per SM at most over 256 math threads (SP:63-64), and its stages
// capped at the K iterations where K ≤ 512 (SP:99-108).
func (p *hmProblem) fit(in hmConfig) (hmConfig, error) {
	c := in
	req := max(c.ctas, 1)
	a8 := p.lay.a8
	if a8 && c.wm <= 16 && c.ws && c.bk > c.wk {
		c.bk = c.wk // has_small_group_reduction (SP:38-40)
	}
	for {
		mt := c.bm * c.bn * c.bk / (c.wm * c.wn * c.wk) * 32
		var mwm int64
		if !c.mma {
			if a8 && mt >= 256 {
				req = min(req, 2)
			}
			if !a8 && c.wn >= 64 && c.wm > 32 && mt >= 256 {
				req = 1
			}
			if c.ctasSet {
				c.ctas = req
			}
			switch {
			case c.wn <= 16:
				mwm = 192
			case c.wn <= 32:
				mwm = 128
			default:
				mwm = 64
			}
			if !a8 && c.ws && c.wn <= 32 {
				mwm = 192
			}
			if a8 {
				mgwm := int64(96)
				if c.splitIW {
					mgwm = 80
				}
				switch {
				case c.wn <= 16:
					mwm = 160
				case c.wn <= 32:
					mwm = mgwm
				default:
					mwm = 48
				}
				if req > 1 {
					mwm = min(mwm, 128)
				}
			}
			if mt > 256 {
				if a8 {
					mwm = min(mwm, 32)
				} else {
					mwm = min(mwm, 64)
				}
			}
			if req >= 3 {
				if a8 && c.ws {
					mwm = min(mwm, 32)
				} else {
					mwm = min(mwm, 64)
				}
			}
			if a8 && c.wk > 128 {
				mwm = min(mwm, 96)
			}
		} else {
			mwm = 32
			if c.wn <= 32 {
				mwm = 64
			}
			if a8 {
				mwm = 32
			}
		}
		if c.wm > mwm {
			sm := mwm / 8 * 8 // alignment 8: a bf16 activation is not an integer type (SP:96)
			c.bm, c.wm = c.bm/c.wm*sm, sm
			continue
		}
		for n := req; n >= 1; n-- {
			st := c.stages
			if a8 && !c.mma && p.k <= 512 {
				st = min(st, max(3, p.k/c.bk)) // has_packed_group_input (SP:99-108)
			}
			var s int64
			for {
				t := c
				t.stages = st
				s = t.smem(p.lay, p.e)
				if s*n <= hmSmem || st <= 3 {
					break
				}
				st--
			}
			if s*n > hmSmem {
				continue
			}
			if n != req {
				c.ctas, c.ctasSet = n, true
			}
			c.stages = st
			return c, nil
		}
		if mt > 256 && c.bk > c.wk {
			c.bk /= 2
			continue
		}
		sm := min(c.wm-1, mwm) / 8 * 8
		if sm < 8 {
			return c, fmt.Errorf("humming: no sm_90 tile fits shared memory: %+v", in)
		}
		c.bm, c.wm = c.bm/c.wm*sm, sm
	}
}

// seed is build_sm90_seed_config (SP:920-1046) for an indexed bf16 MoE layer, with block_m by
// select_sm90_block_m (SP:898-918: argmin over b = 8..64 of the m-tiles times b + 32).
func (p *hmProblem) seed() hmConfig {
	bm, best := int64(8), math.Inf(1)
	for b := int64(8); b <= 64; b += 8 {
		if v := p.mTiles(b) * float64(b+32); v < best {
			bm, best = b, v
		}
	}
	wn, wk := int64(32), int64(64) // warp_shape_k = 1024 / 16
	var bn, bk int64
	minM := int64(16)
	if p.k > 4096 {
		minM = 64
	}
	switch {
	case bm <= 64 && p.shapeM >= minM:
		wn = 64
		if p.k <= 512 && p.n >= 2048 && bm < 48 {
			bn, bk = 512, 64
		} else {
			bn, bk = 256, 128
		}
	case p.n <= 4096 && bm <= 64:
		bn, bk = 128, wk*2
		if bm <= 32 {
			bk *= 2
		}
		if bk > 256 {
			bk, wk = bk/2, wk/2
		}
		for p.k%bk != 0 {
			bk /= 2
		}
	default:
		bn, bk = 256, wk
		if bm <= 32 {
			bk *= 2 // int4 weights: b_dtype bits ≤ 6
		}
	}
	for p.n%bn != 0 {
		bn /= 2
	}
	wn = min(wn, bn/4)
	wk = min(wk, bk)
	for p.k%bk != 0 {
		bk /= 2
		wk = min(wk, bk)
	}
	c := hmConfig{bm: bm, bn: bn, bk: bk, wm: bm, wn: wn, wk: wk, streamK: true, stages: 4, ctas: 1}
	if bn == 64 && bm <= 32 {
		c.ctas, c.ctasSet = 2, true
	}
	return c
}

// seedA8 is build_sm90_seed_config (SP:920-1046) for the indexed packed-K a8 layer, the config left when
// every specialised policy declines, as they do for a K that is no multiple of 128 (S90:195-243): a
// packed-K warp takes 128 of K whatever K divides by, and the stages drop until one CTA's smem fits.
func (p *hmProblem) seedA8() hmConfig {
	bm, best := int64(8), math.Inf(1)
	for b := int64(8); b <= 128; b += 8 {
		if v := p.mTiles(b) * float64(b+32); v < best {
			bm, best = b, v
		}
	}
	bn, bk := int64(256), int64(128)
	if p.n <= 4096 && bm <= 64 {
		bn, bk = 128, 256
	} else if bm <= 32 {
		bk = 256 // int4 weights: b_dtype bits ≤ 6
	}
	for p.n%bn != 0 {
		bn /= 2
	}
	wn := min(32, bn/4)
	for p.k%bk != 0 {
		bk /= 2
	}
	bk = max(bk, 128)
	for bn/wn*(bk/128) > 8 {
		bk /= 2
	}
	c := hmConfig{bm: bm, bn: bn, bk: bk, wm: bm, wn: wn, wk: 128, streamK: true, stages: 4, ctas: 1}
	for c.stages > 3 && c.smem(p.lay, p.e) > hmSmem {
		c.stages--
	}
	return c
}

// fitStages is fit_pipeline_stages (C:592-603).
func (p *hmProblem) fitStages(c hmConfig) hmConfig {
	for c.stages > 3 {
		s := c.smem(p.lay, p.e)
		if s <= hmSmem && s*max(c.ctas, 1) <= hmSmem {
			break
		}
		c.stages--
	}
	return c
}

// analyzeMoE is _analyze_moe_candidate (SP:1542-1566) with _moe_ctas_per_sm (SP:1513-1539).
func (p *hmProblem) analyzeMoE(c hmConfig) (hmConfig, hmAnalysis, error) {
	a := p.analyze(&c)
	if !a.legal {
		return c, a, nil
	}
	lim := int64(1)
	if a.threads <= hmMaxThreads && a.smem*2 <= hmSmem {
		lim = 2
	}
	if c.bm == 8 && a.threads <= hmMaxThreads && a.smem*3 <= hmSmem {
		lim = 3
	}
	lim = min(lim, a.ctaLimit)
	c.ctas, c.ctasSet = max(1, min(lim, (a.tiles+p.sms-1)/p.sms)), true
	c, err := p.fit(c)
	if err != nil {
		return c, a, err
	}
	return c, p.analyze(&c), nil
}

// selectA16 is select_moe_a16 (SP:1625-1755): the seed, a short-K mma.sync option, a halved-K and a
// split-N-widened-K option, each analysed with its CTAs per SM; the highest-priority eligible option,
// or the mma option where it has fewer waves and no extra row padding; stream-K kept only where the
// output tiles are fewer than the SMs.
func (p *hmProblem) selectA16() (hmConfig, error) {
	type opt struct {
		name   string
		c      hmConfig
		prio   int
		parent string
	}
	base := p.fitStages(p.seed())
	opts := []opt{{"base", base, 0, ""}}
	if p.k <= 1024 && p.k%64 == 0 && p.n%128 == 0 {
		opts = append(opts, opt{"mma", hmConfig{mma: true, bm: 16, bn: 128, bk: 64, wm: 16, wn: 32, wk: 32, stages: 4, ctas: 1, ctasSet: true}, 3, ""})
	}
	if hk := base.bk / 2; base.bk >= base.wk*2 && (32%hk == 0 || hk%32 == 0) {
		h := base
		h.ctas, h.ctasSet = 1, false
		h.bk, h.wk = hk, min(base.wk, hk)
		opts = append(opts, opt{"half", h, 1, "base"})
	}
	for _, src := range []string{"base", "half"} {
		for _, o := range opts {
			if o.name != src || o.c.bn < 256 || o.c.bk != 64 {
				continue
			}
			s := o.c
			s.ctas, s.ctasSet = 1, false
			s.bn, s.bk = s.bn/2, s.bk*2
			opts = append(opts, opt{"split_" + src, s, 2, src})
			break
		}
	}
	type res struct {
		c hmConfig
		a hmAnalysis
	}
	an := map[string]res{}
	for _, o := range opts {
		c, a, err := p.analyzeMoE(o.c)
		if err != nil {
			return hmConfig{}, err
		}
		an[o.name] = res{c, a}
	}
	if !an["base"].a.legal {
		return hmConfig{}, fmt.Errorf("humming: the base MoE A16 schedule is not legal: %+v", an["base"].c)
	}
	elig := map[string]bool{"base": true}
	if h, ok := an["half"]; ok && an["base"].c.ctas == 1 && h.a.legal && h.c.ctas > an["base"].c.ctas {
		elig["half"] = true
	}
	for _, o := range opts {
		if o.parent == "" || o.name == "half" {
			continue
		}
		a, pa := an[o.name], an[o.parent]
		if elig[o.parent] && a.a.legal && a.c.ctas > pa.c.ctas && a.a.waves <= pa.a.waves {
			elig[o.name] = true
		}
	}
	sel, prio := "base", -1
	for _, o := range opts {
		if elig[o.name] && o.prio > prio {
			sel, prio = o.name, o.prio
		}
	}
	if m, ok := an["mma"]; ok {
		s := an[sel]
		mr := p.blocksM(m.c.bm) * m.c.bm
		sr := p.blocksM(s.c.bm) * s.c.bm
		if m.a.legal && m.a.waves < s.a.waves && mr <= sr {
			sel = "mma"
		}
	}
	c := an[sel].c
	c.streamK = c.streamK && an[sel].a.tiles < p.sms
	return c, nil
}

// overlap is get_overlap_config (SP:476-656) for a bf16-activation indexed layer on sm_90 (not H20):
// none for K ≤ 512, or where the uniform draw's full 16-row tiles are fewer than the SMs; else the
// warp-specialised TMA wgmma tile of block_n 128 or 256 and block_m 16..96 that fit_sm90_tile leaves
// unchanged and that minimises the mean relative wave cost over three routings (uniform twice, and
// expert probabilities of cv 1), widened to block_n 512 where N allows and the wide grid fills the SMs.
func (p *hmProblem) overlap() (*hmConfig, error) {
	if p.k <= 512 || p.n%128 != 0 || p.k%64 != 0 {
		return nil, nil
	}
	if p.fullTiles16()*float64(p.n/128) < float64(p.sms) {
		return nil, nil
	}
	weightCost := int64(32)
	if p.k > 4096 {
		weightCost = 64
	}
	var cfgs []hmConfig
	var costs [][3]float64
	for _, bn := range []int64{128, 256} {
		if p.n%bn != 0 {
			continue
		}
		wn := max(32, bn/8)
		for bm := int64(16); bm <= 96; bm += 8 {
			c := hmConfig{bm: bm, bn: bn, bk: 64, wm: bm, wn: wn, wk: 64, stages: 4, ctas: 1, ctasSet: true,
				ws: true, tma: true, reuseNone: true}
			f, err := p.fit(c)
			if err != nil || f != c {
				continue
			}
			if c.smem(p.lay, p.e) > hmSmem {
				continue
			}
			c.streamK = true
			// tile_cost = (block_m + weight_cost)·block_n/128/wide_efficiency, wide_efficiency 1.1 at
			// block_n 256: every cost times 11·128 (the score compares costs relative to the least).
			eff := int64(11)
			if bn == 256 {
				eff = 10
			}
			tc := float64((bm + weightCost) * bn * eff)
			nt := float64(p.n / bn)
			uni := math.Ceil(p.mTiles(bm) * nt / float64(p.sms))
			skew := math.Ceil(p.dirichletTiles(bm) * nt / float64(p.sms))
			cfgs = append(cfgs, c)
			costs = append(costs, [3]float64{uni * tc, uni * tc, skew * tc})
		}
	}
	if len(cfgs) == 0 {
		return nil, nil
	}
	var mins [3]float64
	for j := range mins {
		mins[j] = math.Inf(1)
		for _, w := range costs {
			mins[j] = min(mins[j], w[j])
		}
	}
	best, bestScore := 0, math.Inf(1)
	for i, w := range costs {
		sc := w[0]/mins[0] + w[1]/mins[1] + w[2]/mins[2] // three times the mean: the same argmin
		if sc < bestScore {
			best, bestScore = i, sc
		}
	}
	c := cfgs[best]
	if c.bn < 512 && p.n%512 == 0 {
		w := c
		w.bn, w.wn = 512, 32
		f, err := p.fit(w)
		if err == nil && f == w && p.mTiles(c.bm)*float64(p.n/512) >= float64(p.sms) {
			c = w
		}
	}
	return &c, nil
}

// fullTiles16 is E[Σ_e ⌊c_e/16⌋] under uniform routing (SP:531-532): each count Binomial(T, 1/E).
func (p *hmProblem) fullTiles16() float64 {
	above, s := p.evenAbove(), 0.0
	for c := 16 - 1; c < len(above); c += 16 { // ⌊c/16⌋ is the multiples of 16, from 16, up to c
		s += above[c]
	}
	return float64(p.e) * s
}

// evenAbove is P(c_e > c), c from 0, for a count Binomial(T, 1/E), to where it changes no sum: the
// chances run by their ratios outwards from the likeliest count, so none starts from one too small for
// a float.
func (p *hmProblem) evenAbove() []float64 {
	t := p.shapeM
	if p.e <= 1 {
		above := make([]float64, t) // every row is the one expert's
		for i := range above {
			above[i] = 1
		}
		return above
	}
	pr := 1 / float64(p.e)
	odds := pr / (1 - pr)
	mode := min(int64(float64(t+1)*pr), t)
	at := func(c int64) float64 { return float64(t-c) / float64(c+1) * odds } // P(c+1)/P(c)
	chance := make([]float64, mode+1, 2*mode+64)
	chance[mode] = 1
	for c := mode; c > 0; c-- {
		chance[c-1] = chance[c] / at(c-1)
	}
	for c := mode; c < t && 1+float64(t-c)*chance[c] != 1; c++ {
		chance = append(chance, chance[c]*at(c))
	}
	// chance[c] becomes the sum of those above c, from the smallest up.
	sum := 0.0
	for c := len(chance) - 1; c >= 0; c-- {
		chance[c], sum = sum, sum+chance[c]
	}
	for c := range chance {
		chance[c] /= sum
	}
	return chance
}

// dirichletTiles is E[Σ_e ⌈c_e/b⌉] where expert probabilities are Dirichlet(1,…,1) (gamma shape
// 1/cv² with cv 1, B:428-438): each count is beta-binomial(T, 1, E−1). ⌈c/b⌉ is the multiples of b
// (0 among them) below c, so the sum is E·Σ_j P(c > j·b).
func (p *hmProblem) dirichletTiles(b int64) float64 {
	if p.above == nil {
		p.above = p.dirichletAbove()
	}
	s := 0.0
	for c := int64(0); c < int64(len(p.above)); c += b {
		s += p.above[c]
	}
	return float64(p.e) * s
}

// dirichletAbove is P(c_e > c) for c from 0 until it changes no sum of dirichletTiles: P(c_e > 0) is
// T/(T+E−1), and each next row's factor (T−c)/(T−c+E−1).
func (p *hmProblem) dirichletAbove() []float64 {
	t, e1 := float64(p.shapeM), float64(p.e-1)
	above := make([]float64, 0, min(p.shapeM, 48*(p.shapeM/p.e+1))) // each T/E rows divide what is left by e
	pc := 1.0
	for c := int64(0); c < p.shapeM; c++ {
		pc *= (t - float64(c)) / (t - float64(c) + e1)
		above = append(above, pc)
		if above[0]+float64(p.shapeM-c)*pc == above[0] {
			break
		}
	}
	return above
}

// smallM is select_sm90_small_m_schedule (SP:159-247) for an indexed layer, applied where
// _select_config allows it (S90:260-288: a bf16-activation int4 layer with K ≥ 4096, K and N
// multiples of 128).
func (p *hmProblem) smallM(c hmConfig) hmConfig {
	mmaM := (c.bm + 15) / 16 * 16
	if c.bm <= 8 {
		mmaM = 8
	}
	var prop hmConfig
	switch {
	case mmaM == 8:
		prop = hmConfig{mma: true, bm: 8, bn: 128, bk: 64, wm: 8, wn: 64, wk: 32, stages: 4, ctas: 4, ctasSet: true, streamK: true}
	case mmaM <= 32:
		if c.bk > 128 {
			return c
		}
		out := p.blocksM(mmaM) * (p.n / 128)
		baseT := p.blocksM(c.bm) * (p.n / c.bn)
		short := out*4 <= p.sms*5
		extK := c.bk <= 64 && out*4 <= p.sms*9
		noPad := mmaM == c.bm && out <= p.sms*2
		if c.bm > 16 || !short && !extK && !noPad {
			// The producer/TMA removal (SP:213-216) applies to warp-specialised configs with
			// base tiles ≤ SMs; it keeps the tile.
			if c.bm < 32 && c.bk >= 128 && baseT <= p.sms && (c.tma || c.ws) {
				c.tma, c.ws = false, false
			}
			return c
		}
		n := int64(1)
		if mmaM == 16 && out*2 >= p.sms {
			n = 2
		}
		prop = hmConfig{mma: true, bm: mmaM, bn: 128, bk: 128, wm: mmaM, wn: 64, wk: 32, stages: 4, ctas: n, ctasSet: true, streamK: true}
	default:
		return c
	}
	if !p.analyze(&prop).legal {
		return c
	}
	return prop
}

// compact is get_compact_moe_config (SP:422-474) for an indexed layer: a single-warpgroup
// warp-specialised wgmma tile of block_m ≤ 32 and block_k 64 drops the producer and TMA for two
// resident CTAs where fit_sm90_tile keeps the tile.
func (p *hmProblem) compact(c hmConfig) hmConfig {
	if !c.ws || c.mma || c.bk != 64 || c.wm != c.bm || c.wn != c.bn/4 || c.wk != c.bk || c.bm > 32 {
		return c
	}
	cand := c
	cand.ctas, cand.ctasSet = max(2, c.ctas), true
	cand.ws, cand.tma, cand.reuseNone = false, false, false
	f, err := p.fit(cand)
	if err != nil || f.bm != c.bm || f.bn != c.bn || f.bk != c.bk || f.wm != c.wm || f.wn != c.wn || f.wk != c.wk || f.ctas != cand.ctas {
		return c
	}
	return f
}

// finalize is get_sm90_specialized_config's finalize_config (SP:259-270): a non-dense stream-K
// config whose output tiles are at least 16 resident grids drops stream-K.
func (p *hmProblem) finalize(c hmConfig) hmConfig {
	if c.streamK && p.mTiles(c.bm)*float64((p.n+c.bn-1)/c.bn) >= float64(16*p.sms*max(c.ctas, 1)) {
		c.streamK = false
	}
	return c
}

// overlapA8 is get_overlap_config (SP:476-656) for the a8 layer, an indexed packed-K MoE on sm_90
// (not H20; can_overlap_packed): none for K ≤ 512 unless 256 ≤ K < 512 (has_short_k_moe, the
// TP-sharded down projection), nor where the uniform draw's full 16-row tiles over 128-wide columns
// are fewer than the SMs (unless short-K); else the warp-specialised TMA wgmma tile of block_k 128,
// block_n 128 (block_m to 160, warp N 16) or 256 (to 96 short-K, else 48; warp N 32), two CTAs per
// SM at block_m ≤ 32 (indexed overlap), that fit_sm90_tile leaves unchanged and two CTAs' smem
// allows, minimising the mean relative cost (block_m + weight_cost)·block_n/128/wide_efficiency per
// resident wave over the three routings; stream-K unless short-K. A grouped GEMM has no short K and one CTA per SM at every
// block_m, and rasters its tiles from block_m 48 at block_n 256 (SP:637-641).
func (p *hmProblem) overlapA8() (*hmConfig, error) {
	shortK := 256 <= p.k && p.k < 512 && !p.lay.grouped
	if p.k <= 512 && !shortK || p.n%128 != 0 || p.k%128 != 0 {
		return nil, nil
	}
	stages := int64(4)
	if p.k <= 512 {
		stages = min(4, max(3, p.k/128))
	}
	if !shortK && p.fullTiles16()*float64(p.n/128) < float64(p.sms) {
		return nil, nil
	}
	weightCost := int64(32)
	if p.k > 4096 {
		weightCost = 64
	}
	var cfgs []hmConfig
	var costs [][3]float64
	for _, bn := range []int64{128, 256} {
		if p.n%bn != 0 {
			continue
		}
		wn := max(16, bn/8)
		maxM := int64(160)
		if bn == 256 {
			maxM = 48
			if shortK {
				maxM = 96
			}
		}
		for bm := int64(16); bm <= maxM; bm += 8 {
			ctas := int64(1)
			if bm <= 32 && !p.lay.grouped {
				ctas = 2
			}
			c := hmConfig{bm: bm, bn: bn, bk: 128, wm: bm, wn: wn, wk: 128, stages: stages, ctas: ctas, ctasSet: true,
				ws: true, tma: true, reuseNone: true, splitIW: true}
			f, err := p.fit(c)
			if err != nil || f != c {
				continue
			}
			if c.smem(p.lay, p.e)*ctas > hmSmem {
				continue
			}
			c.streamK = !shortK
			// tile_cost = (block_m + weight_cost)·block_n/128/wide_efficiency, wide_efficiency 1.1 at
			// block_n 256 (1.15 short-K): every cost times 20·128 (the score compares costs relative
			// to the least).
			eff := int64(20)
			if bn == 256 {
				eff = 22
				if shortK {
					eff = 23
				}
			}
			tc := float64((bm+weightCost)*bn*20) / float64(eff)
			nt := float64(p.n / bn)
			g := float64(p.sms * ctas)
			uni := math.Ceil(p.mTiles(bm)*nt/g) * float64(ctas)
			skew := math.Ceil(p.dirichletTiles(bm)*nt/g) * float64(ctas)
			cfgs = append(cfgs, c)
			costs = append(costs, [3]float64{uni * tc, uni * tc, skew * tc})
		}
	}
	if len(cfgs) == 0 {
		return nil, nil
	}
	var mins [3]float64
	for j := range mins {
		mins[j] = math.Inf(1)
		for _, w := range costs {
			mins[j] = min(mins[j], w[j])
		}
	}
	best, bestScore := 0, math.Inf(1)
	for i, w := range costs {
		if sc := w[0]/mins[0] + w[1]/mins[1] + w[2]/mins[2]; sc < bestScore {
			best, bestScore = i, sc
		}
	}
	c := cfgs[best]
	c.raster = p.lay.grouped && c.bm >= 48 && c.bn == 256
	return &c, nil
}

// packedWNA8 is get_packed_wna8_config (SP:1348-1510) for the a8 layer (indexed, fused e8m0 scales,
// not H20): over block_m 8..160, block_n 256 at block_m ≤ 32 where N allows (warp N 32) else 128
// (warp N 16), block_k 128; warp-specialised with two CTAs per SM up to block_m 64 (indexed
// overlap), else two plain CTAs; stream-K; the config fit_sm90_tile keeps whose smem fits, with the
// least estimate_work, ⌈tiles / (SMs·CTAs)⌉·CTAs·(block_m + 32)·block_n/128 over the uniform draw;
// above block_m 128 a narrower config of at most 1.1 times its work that does better under the
// skewed (cv 1) routing is preferred. A grouped GEMM is warp-specialised with one CTA per SM above block_m 32, and at most
// 32 runs two plain CTAs of three stages (SP:1422-1432).
func (p *hmProblem) packedWNA8() *hmConfig {
	if p.n%128 != 0 || p.k%128 != 0 {
		return nil
	}
	work := func(c *hmConfig, tiles float64) int64 {
		w := int64(math.Ceil(tiles * float64(p.n/c.bn) / float64(p.sms*c.ctas)))
		return w * c.ctas * (c.bm + 32) * c.bn // estimate_work times 128
	}
	var best *hmConfig
	bestScore := int64(math.MaxInt64)
	type scored struct {
		c hmConfig
		w int64
	}
	var large []scored
	for bm := int64(8); bm <= 160; bm += 8 {
		small := bm <= 32
		bn, wn := int64(128), int64(16)
		if small && p.n%256 == 0 {
			bn, wn = 256, 32
		}
		ws, ctas := bm <= 64, int64(2)
		if p.lay.grouped {
			ws = !small
			if ws {
				ctas = 1
			}
		}
		stages := int64(4)
		if small && !ws {
			stages = 3
		}
		c := hmConfig{bm: bm, bn: bn, bk: 128, wm: bm, wn: wn, wk: 128, stages: stages, ctas: ctas, ctasSet: true,
			ws: ws, tma: ws, reuseNone: ws, streamK: true, splitIW: true}
		f, err := p.fit(c)
		if err != nil || f != c || c.smem(p.lay, p.e)*c.ctas > hmSmem {
			continue
		}
		sc := work(&c, p.mTiles(bm))
		if bm >= 128 {
			large = append(large, scored{c, sc})
		}
		if sc < bestScore {
			bestScore = sc
			cc := c
			best = &cc
		}
	}
	if best != nil && best.bm > 128 {
		skew := work(best, p.dirichletTiles(best.bm))
		var pick *scored
		for i := range large {
			l := &large[i]
			if l.c.bm < best.bm && 10*l.w <= 11*bestScore && work(&l.c, p.dirichletTiles(l.c.bm)) < skew && (pick == nil || l.w < pick.w) {
				pick = l
			}
		}
		if pick != nil {
			c := pick.c
			best = &c
		}
	}
	return best
}

// HummingSelect is HummingKernel's get_config (S90:290-319) for one indexed GEMM of the int4
// bf16-activation layer (HummingSelectLayer).
func HummingSelect(shapeM, n, k, e, sms int64) (facts.Instance, error) {
	return HummingSelectLayer(hmInt4, shapeM, n, k, e, sms)
}

// HummingSelectLayer is HummingKernel's get_config (S90:290-319) for one GEMM of layer l over
// shape_m routed rows (an indexed GEMM's M·top_k, a grouped one's stated valid rows: humming/csrc/launcher/launcher.cpp:142-144), N, K, E experts on sms
// SMs. A bf16-activation layer: the specialised overlap config or select_moe_a16 (S90:175-258), the
// small-M schedule (S90:260-288). The a8 layer: get_sm90_specialized_config (SP:248-346), whose
// compact-scaled, short-K, block-scaled and scaled-A8 configs all decline a packed-K indexed layer
// (SP:362-363, 678, 736-739, 1167-1176), so the overlap config, else the packed WNA8 config, else the seed; its
// fused e8m0 scale makes it no WNA16 layer, so neither select_moe_a16 nor the small-M schedule
// applies (S90:174, 279-283). Then fit_sm90_tile and the compact config (a WNA16 layer's only,
// SP:430-432).
func HummingSelectLayer(l hmLayer, shapeM, n, k, e, sms int64) (facts.Instance, error) {
	shapeM = shapeMSample(shapeM) // all the selection reads of the rows, so all the memo is keyed by
	key := hmKey{l, [5]int64{shapeM, n, k, e, sms}}
	hmMu.Lock()
	if v, ok := hmMemo[key]; ok {
		hmMu.Unlock()
		return v, nil
	}
	hmMu.Unlock()
	p := &hmProblem{lay: l, n: n, k: k, e: e, shapeM: shapeM, sms: sms}
	var c hmConfig
	if l.a8 {
		if n%64 != 0 {
			return facts.Instance{}, fmt.Errorf("humming: the block-FP8 layer is ported for the packed-K layout (N a multiple of 64), not N %d", n)
		}
		ov, err := p.overlapA8()
		if err != nil {
			return facts.Instance{}, err
		}
		if ov == nil {
			ov = p.packedWNA8()
		}
		switch {
		case ov != nil:
			c = p.finalize(*ov)
		case l.grouped:
			return facts.Instance{}, fmt.Errorf("humming: no packed-K sm_90 schedule for the grouped block-FP8 layer N %d K %d", n, k)
		default:
			c = p.seedA8()
		}
	} else {
		ov, err := p.overlap()
		if err != nil {
			return facts.Instance{}, err
		}
		if ov != nil {
			c = p.finalize(*ov)
		} else if c, err = p.selectA16(); err != nil {
			return facts.Instance{}, err
		}
		if k >= 4096 && k%128 == 0 && n%128 == 0 {
			c = p.smallM(c)
		}
	}
	c, err := p.fit(c)
	if err != nil {
		return facts.Instance{}, err
	}
	if !l.a8 {
		c = p.compact(c)
	}
	in := hmInstance(l, c)
	hmMu.Lock()
	hmMemo[key] = in
	hmMu.Unlock()
	return in, nil
}

type hmKey struct {
	l hmLayer
	s [5]int64
}

var (
	hmMu   sync.Mutex
	hmMemo = map[hmKey]facts.Instance{}
)

func hmInstance(l hmLayer, c hmConfig) facts.Instance {
	threads := c.bm * c.bn * c.bk / (c.wm * c.wn * c.wk) * 32
	if c.ws {
		threads += 128
	}
	in := facts.Instance{Kernel: mm.KernelHumming, Tile: [3]uint16{uint16(c.bm), uint16(c.bn), uint16(c.bk)},
		Stages: uint8(c.stages), Warps: uint8(threads / 32), Algo: uint8(max(c.ctas, 1))}
	if c.mma {
		in.Config |= mm.HummingMMASync
	}
	if c.ws {
		in.Config |= mm.HummingWarpSpec
	}
	if l.grouped {
		in.Config |= mm.HummingGrouped
	}
	if c.streamK {
		in.Split |= mm.HummingStreamK
	}
	return in
}

// humming is the Humming row's rule: an experts' GEMM runs Humming's selected config; the routing
// row's kernels are not on this row.
func humming(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGroupedGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
	}
	if q.Row.Arch != "sm_90a" {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: Humming's selection is ported for sm_90 only, not %s", q.Row, q.Row.Arch)
	}
	var l hmLayer
	switch {
	case s.In == plan.DtypeINT4 && s.Flags&mm.FlagScaleG32 != 0 && s.Flags&mm.FlagActFP8 == 0:
		l = hmInt4
	case s.In == plan.DtypeMXFP4 && s.Flags&mm.FlagActFP8 == 0:
		l = hmMXFP4
	case s.In == plan.DtypeMXFP4:
		l = hmW4A8
	default:
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: Humming is lowered for bf16 activations over int4 group-32 or MXFP4 weights "+
			"and block-FP8 activations over MXFP4 weights, not %q (flags %#x)", q.Row, s.In, s.Flags)
	}
	rows, experts := max(s.M, 1)*s.Batch, s.Groups     // valid_shape_m = M · top_k for the indexed GEMM
	if ep := mm.EPOf(s.Flags); l == hmW4A8 && ep > 1 { // an int4 weight's scale flag has the bits of the width
		// estimate_local_valid_shape_m (fused_humming_moe.py:431-436@3b3ffc97): the group's rows by the rank's share of the experts.
		l, rows, experts = hmW4A8Grouped, (rows+ep-1)/ep, experts/ep
	}
	in, err := HummingSelectLayer(l, rows, s.N, s.K, experts, int64(q.Ctx.SMs))
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %w", q.Row, err)
	}
	return dispatch.NewKernelChoice(in), nil
}
