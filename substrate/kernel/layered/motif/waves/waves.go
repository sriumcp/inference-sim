// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// The waves form of breadth/launch.py (_launch, legacy tm = -1 pricing) at 88021c79a, as the round-3
// step-IR evaluator ported it (the vLLM engine's expstep waves.go), reading θ through a view.

// Package waves is the layered core's Pricer: Price(Work, θ), the one place a work vector meets θ.
// It is round 3's waves form: busiest-SM compute over quantised waves, the per-SM bandwidth cap, L2,
// a per-wave CTA cost, dependent-latency chains, NVLink, network and PCIe alpha-beta terms, launch
// dispatch, and host terms (eager launch, framework actions, graph replays).
package waves

import (
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// Pricer prices work vectors by the waves form. The zero value is ready.
type Pricer struct{}

var _ motif.Pricer = Pricer{}

func pow1(x, p float64) float64 {
	if x == 1 {
		return 1
	}
	return math.Pow(x, p)
}

// smax is launch.smax: m (ra^p + rb^p)^(1/p) with the ratios clamped away from 0.
func smax(a, b, p float64) float64 {
	m := math.Max(math.Max(a, b), smaxFloor)
	ra := math.Max(a/m, smaxRatioFloor)
	rb := math.Max(b/m, smaxRatioFloor)
	return m * math.Pow(pow1(ra, p)+pow1(rb, p), 1/p)
}

// Driver is one graph replay's (or driver launch's) host cost at θ: t_host - t_pyop, floored at a
// fraction of t_host (shared.t_drv).
func Driver(v *theta.View) float64 {
	th := v.At(theta.THost)
	return math.Max(th-v.At(theta.TPyop), driverFloor*th)
}

// hostOps is the host's framework actions of w at θ. The three classes are priced by one term,
// t_pyop (V0, the default: DESIGN_R4 §2.3, kernel rows cannot separate them), unless θ holds the
// optional HostCPU term t_frame (V1 of PREREG3 amendment 4, selected by a registry overlay):
// then Python frames are priced at t_frame. The optional t_view does the same for tensor-metadata
// and view bindings. A class without its own term is priced at t_pyop; without both the expression
// is today's, so V0's prices are unchanged to the bit.
func hostOps(w *motif.Work, v *theta.View) float64 {
	atPyop, own := w.HostOps, 0.0
	if w.HostViews != 0 && v.Has(theta.TView) {
		own += w.HostViews * v.At(theta.TView)
	} else {
		atPyop += w.HostViews
	}
	if w.HostFrames != 0 && v.Has(theta.TFrame) {
		own += w.HostFrames * v.At(theta.TFrame)
	} else {
		atPyop += w.HostFrames
	}
	if w.HostUnrecorded != 0 && v.Has(theta.TUnrecorded) {
		own += w.HostUnrecorded * v.At(theta.TUnrecorded)
	}
	if atPyop == 0 {
		return own
	}
	return atPyop*v.At(theta.TPyop) + own
}

// Price is w's device and host shares at θ. The zero Work prices to nothing; a Work with Grid 0
// is host work only (framework actions and graph replays).
func (Pricer) Price(w motif.Work, env *motif.Env, v *theta.View) motif.Priced {
	out, _ := price(&w, &w, env, v, 0, math.Inf(1))
	return out
}

// PriceUnder is Price, or false where before and the price total more than limit (motif.BoundPricer): the form's
// p-norms are no less than the largest path they join, so that path bounds the price from below
// before any power is taken (boundSlack covers the powers' rounding).
func (Pricer) PriceUnder(w *motif.Work, env *motif.Env, v *theta.View, before, limit float64) (motif.Priced, bool) {
	return price(w, w, env, v, before, limit)
}

// PriceRange bounds the price of every launch whose fields lie between lo's and hi's
// (motif.BoundPricer): each path at its least traffic and CTAs on the most bandwidth they reach, and
// the reverse. The form is non-decreasing in every field but the CTAs a bandwidth is capped by.
func (Pricer) PriceRange(lo, hi *motif.Work, env *motif.Env, v *theta.View, before, limit float64) (least, most float64, under bool) {
	a, under := price(lo, hi, env, v, before, limit)
	if !under {
		return 0, 0, false
	}
	b, _ := price(hi, lo, env, v, 0, math.Inf(1))
	return (a.Device + a.Host) * boundSlack, (b.Device + b.Host) / boundSlack, true
}

var _ motif.BoundPricer = Pricer{}

// price is the form over w. Its bandwidth caps read the CTAs of r, which is w but in PriceRange.
func price(w, r *motif.Work, env *motif.Env, v *theta.View, before, limit float64) (motif.Priced, bool) {
	out := motif.Priced{HostChannel: uint8(w.HostChannel), Resource: kernel.ResourceHost, Class: kernel.ClassUncoveredHost}
	if !w.Runs() {
		h := hostOps(w, v)
		if w.Replays > 0 {
			h += w.Replays * Driver(v)
		}
		out.Host = h
		return out, true
	}
	c := env.Chip
	S := float64(env.SMs)
	fp32 := theta.FromTera(c.FP32Peak)
	tc := w.TCBF16/(theta.FromTera(c.BF16Peak)*at(v, theta.EpsBF16, w.TCBF16)) +
		w.TCFP8/(theta.FromTera(c.FP8Peak)*at(v, theta.EpsFP8, w.TCFP8)) +
		w.TCTF32/(theta.FromTera(c.TF32Peak)*at(v, theta.EpsTF32, w.TCTF32))
	if w.MMAV2 != 0 {
		tc = tc * (1 + w.MMAV2*(1/v.At(theta.EpsMMA2)-1))
	}
	cc := 0.0
	if w.CC != 0 {
		cc = w.CC / (fp32 * v.At(theta.EpsCC))
	}
	sf := 0.0
	if w.SFU != 0 {
		sf = w.SFU / v.At(theta.SFURate)
	}
	units := math.Max(w.Units, 1)
	capbw := func(bw float64) float64 {
		if w.CommSMs > 0 {
			return math.Min(bw, w.CommSMs*v.At(theta.CommBWSM))
		}
		return bw
	}
	comm := 0.0
	if w.LinkSteps != 0 || w.LinkBytes != 0 {
		comm += w.LinkSteps*v.At(theta.LinkAlpha) + w.LinkBytes/capbw(v.At(theta.LinkBW))
	}
	if w.NVLSBytes != 0 {
		comm += w.NVLSBytes / capbw(v.At(theta.NVLSBW))
	}
	if w.NetSteps != 0 || w.NetBytes != 0 {
		comm += w.NetSteps*v.At(theta.NetAlpha) + w.NetBytes/v.At(theta.NetBW)
	}
	if w.PCIeSteps != 0 || w.PCIeBytes != 0 {
		comm += w.PCIeSteps*v.At(theta.PCIeAlpha) + w.PCIeBytes/v.At(theta.PCIeBW)
	}
	host := hostOps(w, v)
	if w.Graph != 1 {
		host += (1 - w.Graph) * v.At(theta.THost)
	}
	if w.Replays > 0 {
		host += w.Replays * Driver(v)
	}
	occ := math.Max(w.Occ, 1)
	waves := math.Ceil(units / (S * occ))
	active := math.Max(math.Min(math.Max(r.Units, 1), S), 1)
	occEff := math.Min(occ, math.Ceil(units/S))
	ilp := math.Max(w.ILP, 1)
	ch := 0.0
	if w.UChain != 0 {
		ch += w.UChain * v.At(theta.TChain)
	}
	if w.UGdep != 0 {
		ch += w.UGdep * v.At(theta.Lat)
	}
	perUnit := math.Max(math.Max(tc, cc+sf), (tc+cc+sf)/ilp)
	if w.Smem != 0 {
		perUnit = math.Max(perUnit, w.Smem/(float64(c.SharedMemoryBytesPerClockPerSM)*fp32/(S*fp32FlopsPerClockPerSM))/S)
	}
	if w.Clocks != 0 {
		perUnit = math.Max(perUnit, w.Clocks/(fp32/(S*fp32FlopsPerClockPerSM))/S)
	}
	thr := occEff * perUnit * S
	mch := 0.0
	if w.UMchain != 0 {
		mch = w.UMchain * v.At(theta.TChain)
	}
	bw := math.Min(theta.FromTera(c.MemoryBandwidthTBs)*v.At(theta.EtaHBM), active*v.At(theta.BWSM))
	if w.InFlight != 0 && w.HBM != 0 {
		// Little's law: the resident CTAs' bytes in flight over one dependent round trip.
		bw = math.Min(bw, math.Min(r.Grid, occ*S)*w.InFlight/v.At(theta.Lat))
	}
	tHBM := w.HBM / bw
	l2 := v.At(theta.L2BW)
	tL2 := w.L2 / math.Min(l2, active*l2/S*l2ActiveFactor)
	latPath := math.Max(perUnit*S, mch) + ch
	if w.MemSerial != 0 {
		// Each unit waits for its share of the launch's traffic, once per wave of units.
		latPath += w.MemSerial * math.Max(tHBM, tL2) / waves
	}
	comp := waves * math.Max(thr, latPath) * w.Skew
	if s := serial(w, v, c.SharedMemoryBytesPerClockPerSM, fp32/(S*fp32FlopsPerClockPerSM)); s != 0 {
		comp += waves * s
	}
	if w.SerialHBM != 0 {
		comp += w.SerialHBM / bw
	}
	dep := 0.0
	if w.Dep != 0 {
		dep = w.Dep * v.At(theta.Lat)
	}
	launch := v.At(theta.TLaunch)
	p := v.At(theta.P)
	if p > 0 && (math.Max(math.Max(comp, tHBM), tL2)+dep+waves*v.At(theta.CCTA)+comm+launch+host+before)*boundSlack > limit {
		return out, false
	}
	body := smax(smax(comp, tHBM, p), tL2, p)
	device := body + dep + waves*v.At(theta.CCTA) + comm + launch
	out.Device, out.Host = device, host
	// The SMs the launch holds: its resident CTAs (the grid over its occupancy, at most every SM)
	// for its device time beyond the launch floor, which the front end spends before any CTA runs.
	out.SM = (device - launch) * math.Min(1, w.Grid/(occ*S))
	switch {
	case comm > 0 && comm >= body:
		out.Resource, out.Class = kernel.ResourceNVLink, kernel.ClassCollectives
	case tHBM >= comp:
		out.Resource, out.Class = kernel.ResourceHBM, kernel.ClassElementwise
	default:
		out.Resource, out.Class = kernel.ResourceSM, kernel.ClassDenseGEMM
	}
	return out, true
}

// serial is w's lockstep serial path per wave (PREREG3 amendment M): barrier rounds at t_chain,
// dependent round trips at lat, and shared-memory bytes at the SM's published bytes per clock at the
// clock the form derives (the Smem path's rate). Zero when w states none, reading no θ term.
func serial(w *motif.Work, v *theta.View, smemPerClk int, clock float64) float64 {
	s := 0.0
	if w.SerialChain != 0 {
		s += w.SerialChain * v.At(theta.TChain)
	}
	if w.SerialTrips != 0 {
		s += w.SerialTrips * v.At(theta.Lat)
	}
	if w.SerialSmem != 0 {
		s += w.SerialSmem / (float64(smemPerClk) * clock)
	}
	return s
}

// at reads term t only when the work uses its pipe (n != 0), so Trust is over the terms read.
func at(v *theta.View, t theta.Term, n float64) float64 {
	if n == 0 {
		return 1
	}
	return v.At(t)
}
