// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/step/IR.md): the
// breadth pass's per-launch "waves" evaluator (breadth/launch.py _launch, legacy tm = -1 pricing),
// ported for the step IR's closed-form ops. Not a supported surface.

package expstep

import "math"

// coefs are the theta coefficients, already exponentiated (the IR stores exp(theta) as Python
// computed it, so no exp is re-evaluated here), and the chip.
type coefs struct {
	epsBF16, epsFP8, epsTF32, epsCC, sfuRate, etaHBM, bwSM, l2bw, lat, cCTA, tLaunch, tHost float64
	linkBW, linkAlpha, nvlsBW, netBW, netAlpha, pcieBW, pcieAlpha, commBWSM, epsMMA2, tPyop float64
	tChain, p                                                                               float64
	sms, bf16, fp8, tf32, fp32, hbm                                                         float64
}

// launch holds the numeric launch-schema fields (breadth/SCHEMA.md) the waves form reads.
// Defaults are launch.COLS's: occ, skew, ilp 1; units = grid and l2 = hbm when unset (the
// builders below always set them).
type launch struct {
	grid, occ, units                float64
	tcBF16, tcFP8, tcTF32, cc, sfu  float64
	skew, hbm, l2, dep, graph       float64
	linkBytes, linkSteps, nvlsBytes float64
	netBytes, netSteps, pcieBytes   float64
	pcieSteps, commSMs, mmaV2, ilp  float64
	hostOps, uChain, uGdep          float64
	uMchain, smem                   float64
}

// smemBperClk is launch.SMEM_B_PER_CLK: Hopper shared memory, 32 banks x 4 B per clock per SM.
const smemBperClk = 128.0

func newLaunch() launch {
	return launch{grid: 1, occ: 1, skew: 1, ilp: 1, graph: 1}
}

// fmax and fmin are math.Max and math.Min for the finite, non-negative values a price is made of
// (no NaN or signed-zero cases to order).
func fmax(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func fmin(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

// pow1 is x^p, exactly 1 at x = 1 (as torch.pow is).
func pow1(x, p float64) float64 {
	if x == 1 {
		return 1
	}
	return math.Pow(x, p)
}

// smax is launch.smax: m (ra^p + rb^p)^(1/p) with the ratios clamped away from 0.
func smax(a, b, p float64) float64 {
	m := fmax(fmax(a, b), 1e-30)
	ra := fmax(a/m, 1e-12)
	rb := fmax(b/m, 1e-12)
	return m * math.Pow(pow1(ra, p)+pow1(rb, p), 1.0/p)
}

// time is launch_time(form="waves") of one launch: body + dep, wave and comm terms + dispatch
// and host. The operation order follows breadth/launch.py so results agree to the ulp.
func (e *coefs) time(l *launch) float64 {
	S := e.sms
	tc := l.tcBF16/(e.bf16*e.epsBF16) + l.tcFP8/(e.fp8*e.epsFP8) + l.tcTF32/(e.tf32*e.epsTF32)
	tc = tc * (1 + l.mmaV2*(1/e.epsMMA2-1))
	cc := l.cc / (e.fp32 * e.epsCC)
	sf := l.sfu / e.sfuRate
	units := fmax(l.units, 1.0)
	hbm := l.hbm
	capbw := func(bw float64) float64 {
		if l.commSMs > 0 {
			return fmin(bw, l.commSMs*e.commBWSM)
		}
		return bw
	}
	comm := l.linkSteps*e.linkAlpha + l.linkBytes/capbw(e.linkBW) + l.nvlsBytes/capbw(e.nvlsBW) +
		l.netSteps*e.netAlpha + l.netBytes/e.netBW + l.pcieSteps*e.pcieAlpha + l.pcieBytes/e.pcieBW
	over := (1-l.graph)*e.tHost + e.tLaunch + l.hostOps*e.tPyop
	occ := fmax(l.occ, 1.0)
	slots := S * occ
	waves := math.Ceil(units / slots)
	active := fmax(fmin(units, S), 1.0)
	occEff := fmin(occ, math.Ceil(units/S))
	ilp := fmax(l.ilp, 1.0)
	ch := l.uChain*e.tChain + l.uGdep*e.lat
	perUnit := fmax(fmax(tc, cc+sf), (tc+cc+sf)/ilp)
	smem := l.smem / (smemBperClk * e.fp32 / (S * 256.0)) / S
	perUnit = fmax(perUnit, smem)
	thr := occEff * perUnit * S
	mch := l.uMchain * e.tChain
	latPath := fmax(perUnit*S, mch) + ch
	comp := waves * fmax(thr, latPath) * l.skew
	bw := fmin(e.hbm*e.etaHBM, active*e.bwSM)
	tHBM := hbm / bw
	tL2 := l.l2 / fmin(e.l2bw, active*e.l2bw/S*2)
	body := smax(smax(comp, tHBM, e.p), tL2, e.p)
	pre := body + l.dep*e.lat + waves*e.cCTA + comm
	return pre + over
}

// one is a launch's device and host shares: (t - h, h).
func (e *coefs) one(l *launch) (float64, float64) {
	t := e.time(l)
	h := (1-l.graph)*e.tHost + l.hostOps*e.tPyop
	return t - h, h
}

// seq prices launches that run in series on one stream as one alternative (stepmodel
// price_launches with a single alt and stream 0): G = sum(t - h), H = sum(h), h the host share.
func (e *coefs) seq(ls []launch) (G, H float64) {
	for i := range ls {
		t := e.time(&ls[i])
		h := (1-ls[i].graph)*e.tHost + ls[i].hostOps*e.tPyop
		G += t - h
		H += h
	}
	return G, H
}
