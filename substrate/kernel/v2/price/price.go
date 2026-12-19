// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.1, Price).
// Moved from the experimental step-IR evaluator's waves.go at commit 88021c79a, which ports
// breadth/launch.py launch_time(form="waves") and smax; the operation order follows launch.py so
// results agree to the ulp. Unchanged in arithmetic: the move is pinned by the evaluator's
// fixtures (testdata/launch_fixture.json and the frozen step references).

// Package price is Price(Work, θ) -> seconds: the one place a work vector meets θ. It sits
// between Layer 1 (θ) and Layer 3 (the work vector) and, with the composer, is the only code that
// makes seconds; the architecture tests exempt it from the no-time-constant rule (P1) for that
// reason, and forbid every layer above Layer 1 from importing it.
package price

import (
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/v2/hw"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/motif"
)

// smemBperClk is launch.SMEM_B_PER_CLK: Hopper shared memory, 32 banks x 4 B per clock per SM.
const smemBperClk = 128.0

// Max and Min are math.Max and math.Min for the finite, non-negative values a price is made of
// (no NaN or signed-zero cases to order).
func Max(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// Min is the smaller of a and b (see Max).
func Min(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

// Pow1 is x^p, exactly 1 at x = 1 (as torch.pow is).
func Pow1(x, p float64) float64 {
	if x == 1 {
		return 1
	}
	return math.Pow(x, p)
}

// Smax is launch.smax: m (ra^p + rb^p)^(1/p) with the ratios clamped away from 0.
func Smax(a, b, p float64) float64 {
	m := Max(Max(a, b), 1e-30)
	ra := Max(a/m, 1e-12)
	rb := Max(b/m, 1e-12)
	return m * math.Pow(Pow1(ra, p)+Pow1(rb, p), 1.0/p)
}

// Seconds is launch_time(form="waves") of one launch: body + dep, wave and comm terms +
// dispatch and host.
func Seconds(e *hw.Hardware, l *motif.Work) float64 {
	S := e.SMs
	tc := l.TCBF16/(e.BF16*e.EpsBF16) + l.TCFP8/(e.FP8*e.EpsFP8) + l.TCTF32/(e.TF32*e.EpsTF32)
	tc = tc * (1 + l.MMAV2*(1/e.EpsMMA2-1))
	cc := l.CC / (e.FP32 * e.EpsCC)
	sf := l.SFU / e.SFURate
	units := Max(l.Units, 1.0)
	hbm := l.HBM
	capbw := func(bw float64) float64 {
		if l.CommSMs > 0 {
			return Min(bw, l.CommSMs*e.CommBWSM)
		}
		return bw
	}
	comm := l.LinkSteps*e.LinkAlpha + l.LinkBytes/capbw(e.LinkBW) + l.NVLSBytes/capbw(e.NVLSBW) +
		l.NetSteps*e.NetAlpha + l.NetBytes/e.NetBW + l.PCIeSteps*e.PCIeAlpha + l.PCIeBytes/e.PCIeBW
	over := (1-l.Graph)*e.THost + e.TLaunch + l.HostOps*e.TPyop
	occ := Max(l.Occ, 1.0)
	slots := S * occ
	waves := math.Ceil(units / slots)
	active := Max(Min(units, S), 1.0)
	occEff := Min(occ, math.Ceil(units/S))
	ilp := Max(l.ILP, 1.0)
	ch := l.UChain*e.TChain + l.UGdep*e.Lat
	perUnit := Max(Max(tc, cc+sf), (tc+cc+sf)/ilp)
	smem := l.Smem / (smemBperClk * e.FP32 / (S * 256.0)) / S
	perUnit = Max(perUnit, smem)
	thr := occEff * perUnit * S
	mch := l.UMchain * e.TChain
	latPath := Max(perUnit*S, mch) + ch
	comp := waves * Max(thr, latPath) * l.Skew
	bw := Min(e.HBM*e.EtaHBM, active*e.BWSM)
	tHBM := hbm / bw
	tL2 := l.L2 / Min(e.L2BW, active*e.L2BW/S*2)
	body := Smax(Smax(comp, tHBM, e.P), tL2, e.P)
	pre := body + l.Dep*e.Lat + waves*e.CCTA + comm
	return pre + over
}

// Host is a launch's host share: (1 - graph) t_host + host_ops t_pyop.
func Host(e *hw.Hardware, l *motif.Work) float64 {
	return (1-l.Graph)*e.THost + l.HostOps*e.TPyop
}

// Shares is a launch's device and host shares, (t - h, h) (step/compose.py price).
func Shares(e *hw.Hardware, l *motif.Work) (device, host float64) {
	t := Seconds(e, l)
	h := Host(e, l)
	return t - h, h
}
