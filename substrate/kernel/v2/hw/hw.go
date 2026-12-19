// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 1).

// Package hw is Layer 1 of the layered step model: the hardware. It holds the chip's spec
// (transcribed, cited facts) and θ, the only fitted quantities of the model. Every second a price
// contains is a work-vector term multiplied by a θ coefficient read here (DESIGN_R4 §2.3); no
// package above this layer reads θ (the architecture tests of package v2 hold that).
package hw

import "fmt"

// Arch is a GPU architecture as its compute capability, major*10 + minor (90 for sm_90).
type Arch uint16

// DType is a tensor element type. Layer 1 owns it because the pipe rates of the spec are
// per element type.
type DType uint8

// The element types. DTypeNone is the zero value and names no type.
const (
	DTypeNone DType = iota
	DTypeBF16
	DTypeFP16
	DTypeFP8
	DTypeFP4
	DTypeINT8
	DTypeINT4
	DTypeTF32
	DTypeFP32
)

// Spec is the chip: transcribed facts with a source per field, never fitted.
type Spec struct {
	Arch Arch
	// SMs is the streaming-multiprocessor count.
	SMs float64
	// BF16, FP8, TF32 and FP32 are the dense peak rates of the tensor (BF16, FP8, TF32) and
	// CUDA-core (FP32) pipes, in operations per second.
	BF16, FP8, TF32, FP32 float64
	// HBM is the peak device-memory bandwidth in bytes per second.
	HBM float64
}

// Theta is θ, already exponentiated: efficiencies, bandwidths and the host and latency terms of
// the waves form (breadth/launch.py THETA, by the same names). TDrv is derived from θ
// (launch.py _t_drv: t_host - t_pyop floored at 5% of t_host) and is set by whoever loads θ.
type Theta struct {
	EpsBF16, EpsFP8, EpsTF32, EpsCC, SFURate, EtaHBM, BWSM, L2BW, Lat, CCTA, TLaunch, THost float64
	LinkBW, LinkAlpha, NVLSBW, NetBW, NetAlpha, PCIeBW, PCIeAlpha, CommBWSM, EpsMMA2, TPyop float64
	TChain, P, TDrv                                                                         float64
}

// Hardware is Layer 1: the spec and θ of one GPU.
type Hardware struct {
	Spec
	Theta
}

// Term names one time-valued θ coefficient, so a layer above Layer 1 can say which coefficient
// a count is multiplied by without reading θ (a host action of a step program, for example).
type Term uint8

// The time terms. TermNone is the zero value and names no term.
const (
	TermNone Term = iota
	TermTPyop
	TermTDrv
	TermTHost
	TermTLaunch
	TermTChain
	TermLat
	TermCCTA
	numTerms
)

// Seconds is the value of a time term.
func (t *Theta) Seconds(term Term) float64 {
	switch term {
	case TermTPyop:
		return t.TPyop
	case TermTDrv:
		return t.TDrv
	case TermTHost:
		return t.THost
	case TermTLaunch:
		return t.TLaunch
	case TermTChain:
		return t.TChain
	case TermLat:
		return t.Lat
	case TermCCTA:
		return t.CCTA
	}
	panic(fmt.Sprintf("hw: θ has no time term %d", term))
}

// Valid reports whether term names a time term.
func (term Term) Valid() bool { return term > TermNone && term < numTerms }

// thetaNames are θ's names in breadth/launch.py (NAMES), in the order FromNames reads them.
var thetaNames = [...]string{"eps_bf16", "eps_fp8", "eps_tf32", "eps_cc", "sfu_rate", "eta_hbm", "bw_sm", "l2bw", "lat", "c_cta",
	"t_launch", "t_host", "link_bw", "link_alpha", "nvls_bw", "net_bw", "net_alpha", "pcie_bw", "pcie_alpha",
	"comm_bw_sm", "eps_mma2", "t_pyop", "t_chain", "p"}

// FromNames builds Hardware from exp(θ) by launch.py name and the chip by name (sms, bf16, fp8,
// tf32, fp32, hbm). Every θ name must be present and every chip value positive; there are no
// defaults. TDrv is left zero: it is derived, and the caller that holds it sets it.
func FromNames(coef, chip map[string]float64) (Hardware, error) {
	for _, k := range thetaNames {
		if _, ok := coef[k]; !ok {
			return Hardware{}, fmt.Errorf("coef %s missing", k)
		}
	}
	for _, k := range []string{"sms", "bf16", "fp8", "tf32", "fp32", "hbm"} {
		if chip[k] <= 0 {
			return Hardware{}, fmt.Errorf("chip %s missing", k)
		}
	}
	c := coef
	return Hardware{
		Spec: Spec{SMs: chip["sms"], BF16: chip["bf16"], FP8: chip["fp8"], TF32: chip["tf32"], FP32: chip["fp32"], HBM: chip["hbm"]},
		Theta: Theta{EpsBF16: c["eps_bf16"], EpsFP8: c["eps_fp8"], EpsTF32: c["eps_tf32"], EpsCC: c["eps_cc"],
			SFURate: c["sfu_rate"], EtaHBM: c["eta_hbm"], BWSM: c["bw_sm"], L2BW: c["l2bw"], Lat: c["lat"],
			CCTA: c["c_cta"], TLaunch: c["t_launch"], THost: c["t_host"], LinkBW: c["link_bw"],
			LinkAlpha: c["link_alpha"], NVLSBW: c["nvls_bw"], NetBW: c["net_bw"], NetAlpha: c["net_alpha"],
			PCIeBW: c["pcie_bw"], PCIeAlpha: c["pcie_alpha"], CommBWSM: c["comm_bw_sm"], EpsMMA2: c["eps_mma2"],
			TPyop: c["t_pyop"], TChain: c["t_chain"], P: c["p"]},
	}, nil
}
