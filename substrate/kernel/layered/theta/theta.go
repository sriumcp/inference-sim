// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 1). The term list and its meanings are round 3's waves form
// (substrate/registry/experiments/invariance/breadth/launch.py THETA, at commit 02457043e).

// Package theta is Layer 1's θ for the layered step-pricing core: the only fitted quantities of
// the layered model, read from registry coefficient entries in their own namespace,
// coefficients/layered/ (DESIGN_R4 R10), and resolved for one chip, fabric and host CPU by each
// entry's scope.
//
// The chip itself is the catalog's hardware.Chip, read as it is: Layer 1 has no hardware type
// of its own. Every second the layered core prices is a work-vector count times a θ term read
// here, and Duration (units.go, the one allowlisted units file) is the core's one conversion from
// seconds to a time.Duration (DESIGN_R4 §2.3), so the pricing-path packages above Layer 1 hold no time constant and convert nothing.
package theta

import (
	"fmt"
	"sort"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/vocab"
)

// Namespace is the registry directory of the layered core's θ, relative to the registry root.
const Namespace = "coefficients/layered"

// Term is one θ term. Its registry name is Name; the zero value names no term.
type Term uint8

// The terms, in launch.py's THETA order.
const (
	TermNone Term = iota
	EpsBF16
	EpsFP8
	EpsTF32
	EpsCC
	SFURate
	EtaHBM
	BWSM
	L2BW
	Lat
	CCTA
	TLaunch
	THost
	LinkBW
	LinkAlpha
	NVLSBW
	NetBW
	NetAlpha
	PCIeBW
	PCIeAlpha
	CommBWSM
	EpsMMA2
	TPyop
	TChain
	P
	// TFrame is one Python call frame of library code on the host, apart from an operation's
	// dispatch (t_pyop). Optional: the kernel-only θ of record has no entry (V0, frames at
	// t_pyop); the V1 variant of PREREG3 amendment 4 supplies it by a registry overlay.
	TFrame
	// TView is one tensor-metadata or view binding (shape, dtype, stride, slice) on the host. Optional, as
	// TFrame: without it bindings are priced as operations, at t_pyop.
	TView
	// TUnrecorded is what issuing one operation costs the host in a pass that replays no recorded graph, beyond its dispatch
	// (plan.HostCount.Unrecorded). Optional: without it such a pass costs its dispatches, bindings and frames alone.
	TUnrecorded
	// TTok is the host's tokenizer encode per prompt token (the Rust BPE encode that runs with the
	// interpreter lock released, on one render worker). Optional: without it the layered core's
	// admission reads today's host_admission_per_token coefficient (R10).
	TTok
	// TPyElem is one interpreter-held per-element pass over a prompt's token list (a boxed int
	// built, compared or unboxed by CPython). Optional, read only with TTok.
	TPyElem
	// TAdmit is the time from a request reaching the engine's API server to its engine core scheduling it, with the
	// client's own HTTP time, for a prompt of any length. Optional: without it the layered core reads
	// host_admission_per_request, which was fitted against the other core's prefill price and holds what that price
	// lacks.
	TAdmit
	// TIssue is the host's time to issue one kernel of a forward no CUDA graph captured, in an engine whose lowering
	// counts no eager host work of its own (LoweredLayer.EagerHost). Optional: without it the layered core reads
	// host_issue_eager_per_kernel.
	TIssue
	// TEagerMultimodal is the host's time before a multimodal model's forward that no CUDA graph captured issues its first
	// kernel, once a prefill step, whether or not a prompt carries an image. Optional, read only with TIssue.
	TEagerMultimodal
	// TSettle is the time a speculative step takes, beside its passes, to accept a verify's tokens and hand them to the
	// next pass, in an engine that does so outside its graphs (plan.DraftPolicy.SettlesOnDevice). Optional.
	TSettle
	// TFork is the time a layer waits to start a second device stream and to join it. Optional: without it a second stream
	// is free.
	TFork
	// TRemote is a round trip to another GPU's memory over NVLink, and TLocal one to the GPU's own, as a block that
	// keeps every thread waiting on one sees them. TBarrier is the ranks' meeting at a flag. Optional together: a θ
	// without them prices no all-reduce that waits on them.
	TRemote
	TLocal
	TBarrier
	// TFence is the wait of a system-scope fence between the stages of a pull all-reduce, a peer GPU. Optional: without
	// it the fence is free.
	TFence
	// TFetch is the least time between two depth steps of a dense product whose weights come from HBM, whatever their bytes.
	// Optional: without it a step waits for its bytes and its arithmetic alone.
	TFetch
	// TensorRate is the 16-bit tensor operations a second the GPU keeps up within its power limit (an 8-bit one counts
	// half, a 4-bit one a quarter): below the published peak, whose clock a long product cannot hold. Optional: without
	// it the clock never falls.
	TensorRate
	numTerms
)

// Scope is what a term is a property of, and so which scope keys its entry states (DESIGN_R4
// §2, Layer 1).
type Scope uint8

// The scopes. Every entry states hardware; a fabric term also states fabric, a host term
// host_cpu.
const (
	ScopeHardware Scope = iota + 1
	ScopeFabric
	ScopeHostCPU
)

func (s Scope) String() string {
	switch s {
	case ScopeHardware:
		return "hardware"
	case ScopeFabric:
		return "fabric"
	case ScopeHostCPU:
		return "host_cpu"
	}
	return fmt.Sprintf("scope(%d)", uint8(s))
}

// Cost is the kind of cost a term prices. An error traced to one kind of cost (sim/diagnose) is
// repaired where that kind is analyzed or measured.
type Cost uint8

// The kinds. A shape term prices no cost of its own (p, how far parallel times overlap).
const (
	CostShape Cost = iota + 1
	CostCompute
	CostMemory
	CostLaunch
	CostLink
	CostHost
)

// Costs are the kinds an error can be traced to, in order.
func Costs() []Cost { return []Cost{CostHost, CostMemory, CostCompute, CostLaunch, CostLink} }

func (c Cost) String() string {
	switch c {
	case CostShape:
		return "shape"
	case CostCompute:
		return "compute"
	case CostMemory:
		return "memory"
	case CostLaunch:
		return "launch"
	case CostLink:
		return "link"
	case CostHost:
		return "host"
	}
	return fmt.Sprintf("cost(%d)", uint8(c))
}

// spec is a term's registry name, the unit its entry states, its scope and the kind of cost it prices.
type spec struct {
	name  string
	unit  vocab.Unit
	scope Scope
	cost  Cost
	// optional is a term θ may lack: a price that would read it reads its fallback instead.
	optional bool
}

var specs = [numTerms]spec{
	EpsBF16:     {name: "eps_bf16", unit: vocab.UnitDimensionless, scope: ScopeHardware, cost: CostCompute},
	EpsFP8:      {name: "eps_fp8", unit: vocab.UnitDimensionless, scope: ScopeHardware, cost: CostCompute},
	EpsTF32:     {name: "eps_tf32", unit: vocab.UnitDimensionless, scope: ScopeHardware, cost: CostCompute},
	EpsCC:       {name: "eps_cc", unit: vocab.UnitDimensionless, scope: ScopeHardware, cost: CostCompute},
	SFURate:     {name: "sfu_rate", unit: vocab.UnitOperationsPerMicrosecond, scope: ScopeHardware, cost: CostCompute},
	EtaHBM:      {name: "eta_hbm", unit: vocab.UnitDimensionless, scope: ScopeHardware, cost: CostMemory},
	BWSM:        {name: "bw_sm", unit: vocab.UnitBytesPerMicrosecond, scope: ScopeHardware, cost: CostMemory},
	L2BW:        {name: "l2bw", unit: vocab.UnitBytesPerMicrosecond, scope: ScopeHardware, cost: CostMemory},
	Lat:         {name: "lat", unit: vocab.UnitMicrosecondsPerDependency, scope: ScopeHardware, cost: CostLaunch},
	CCTA:        {name: "c_cta", unit: vocab.UnitMicrosecondsPerWave, scope: ScopeHardware, cost: CostLaunch},
	TLaunch:     {name: "t_launch", unit: vocab.UnitMicrosecondsPerLaunch, scope: ScopeHardware, cost: CostLaunch},
	THost:       {name: "t_host", unit: vocab.UnitMicrosecondsPerLaunch, scope: ScopeHostCPU, cost: CostHost},
	LinkBW:      {name: "link_bw", unit: vocab.UnitBytesPerMicrosecond, scope: ScopeHardware, cost: CostLink},
	LinkAlpha:   {name: "link_alpha", unit: vocab.UnitMicrosecondsPerHop, scope: ScopeHardware, cost: CostLink},
	NVLSBW:      {name: "nvls_bw", unit: vocab.UnitBytesPerMicrosecond, scope: ScopeHardware, cost: CostLink},
	NetBW:       {name: "net_bw", unit: vocab.UnitBytesPerMicrosecond, scope: ScopeFabric, cost: CostLink},
	NetAlpha:    {name: "net_alpha", unit: vocab.UnitMicrosecondsPerHop, scope: ScopeFabric, cost: CostLink},
	PCIeBW:      {name: "pcie_bw", unit: vocab.UnitBytesPerMicrosecond, scope: ScopeHardware, cost: CostLink},
	PCIeAlpha:   {name: "pcie_alpha", unit: vocab.UnitMicrosecondsPerHop, scope: ScopeHardware, cost: CostLink},
	CommBWSM:    {name: "comm_bw_sm", unit: vocab.UnitBytesPerMicrosecond, scope: ScopeHardware, cost: CostLink},
	EpsMMA2:     {name: "eps_mma2", unit: vocab.UnitDimensionless, scope: ScopeHardware, cost: CostCompute},
	TPyop:       {name: "t_pyop", unit: vocab.UnitMicrosecondsPerHostOp, scope: ScopeHostCPU, cost: CostHost},
	TChain:      {name: "t_chain", unit: vocab.UnitMicrosecondsPerDependency, scope: ScopeHardware, cost: CostLaunch},
	P:           {name: "p", unit: vocab.UnitDimensionless, scope: ScopeHardware, cost: CostShape},
	TFrame:      {name: "t_frame", unit: vocab.UnitMicrosecondsPerHostOp, scope: ScopeHostCPU, cost: CostHost, optional: true},
	TView:       {name: "t_view", unit: vocab.UnitMicrosecondsPerHostOp, scope: ScopeHostCPU, cost: CostHost, optional: true},
	TUnrecorded: {name: "t_unrecorded", unit: vocab.UnitMicrosecondsPerHostOp, scope: ScopeHostCPU, cost: CostHost, optional: true},
	TTok:        {name: "t_tok", unit: vocab.UnitMicrosecondsPerToken, scope: ScopeHostCPU, cost: CostHost, optional: true},
	TPyElem:     {name: "t_pyelem", unit: vocab.UnitMicrosecondsPerHostOp, scope: ScopeHostCPU, cost: CostHost, optional: true},
	TAdmit:      {name: "t_admit", unit: vocab.UnitMicrosecondsPerRequest, scope: ScopeHostCPU, cost: CostHost, optional: true},

	TIssue:           {name: "t_issue", unit: vocab.UnitMicrosecondsPerLaunch, scope: ScopeHostCPU, cost: CostHost, optional: true},
	TEagerMultimodal: {name: "t_eager_multimodal", unit: vocab.UnitMicrosecondsPerRequest, scope: ScopeHostCPU, cost: CostHost, optional: true},
	TSettle:          {name: "t_settle", unit: vocab.UnitMicrosecondsPerStep, scope: ScopeHostCPU, cost: CostHost, optional: true},
	TFork:            {name: "t_fork", unit: vocab.UnitMicrosecondsPerDependency, scope: ScopeHardware, cost: CostLaunch, optional: true},
	TRemote:          {name: "t_remote", unit: vocab.UnitMicrosecondsPerHop, scope: ScopeHardware, cost: CostLink, optional: true},
	TLocal:           {name: "t_local", unit: vocab.UnitMicrosecondsPerDependency, scope: ScopeHardware, cost: CostMemory, optional: true},
	TBarrier:         {name: "t_barrier", unit: vocab.UnitMicrosecondsPerHop, scope: ScopeHardware, cost: CostLink, optional: true},
	TFence:           {name: "t_fence", unit: vocab.UnitMicrosecondsPerHop, scope: ScopeHardware, cost: CostLink, optional: true},
	TFetch:           {name: "t_fetch", unit: vocab.UnitMicrosecondsPerDependency, scope: ScopeHardware, cost: CostMemory, optional: true},
	TensorRate:       {name: "tensor_rate", unit: vocab.UnitOperationsPerMicrosecond, scope: ScopeHardware, cost: CostCompute, optional: true},
}

// Name is the term's registry entry name.
func (t Term) Name() string {
	if !t.Valid() {
		return fmt.Sprintf("term(%d)", uint8(t))
	}
	return specs[t].name
}

// Unit is the unit the term's entry states.
func (t Term) Unit() vocab.Unit { return specs[t].unit }

// Scope is what the term is a property of.
func (t Term) Scope() Scope { return specs[t].scope }

// Cost is the kind of cost the term prices.
func (t Term) Cost() Cost { return specs[t].cost }

// Slower is the factor that makes the term's cost higher by the factor f: f itself for a time, its
// inverse for a rate or an efficiency.
func (t Term) Slower(f float64) float64 {
	switch specs[t].unit {
	case vocab.UnitBytesPerMicrosecond, vocab.UnitOperationsPerMicrosecond, vocab.UnitDimensionless:
		return 1 / f
	}
	return f
}

// Optional reports whether θ may lack t (t_frame, t_view, t_tok, t_pyelem, t_admit, t_issue, t_eager_multimodal, t_settle, launch_share): Resolve leaves it unresolved, not an error.
func (t Term) Optional() bool { return specs[t].optional }

// Valid reports whether t names a term.
func (t Term) Valid() bool { return t > TermNone && t < numTerms }

// Terms is every term, in order.
func Terms() []Term {
	out := make([]Term, 0, numTerms-1)
	for t := TermNone + 1; t < numTerms; t++ {
		out = append(out, t)
	}
	return out
}

// ByName is the term an entry name names.
func ByName(name string) (Term, bool) {
	for t := TermNone + 1; t < numTerms; t++ {
		if specs[t].name == name {
			return t, true
		}
	}
	return TermNone, false
}

// Target is what θ is resolved for: the chip (by its catalog name and host CPU) and the
// inter-node fabric, nil where the deployment spans one node.
type Target struct {
	Chip   *hardware.Chip
	Fabric *hardware.Fabric
}

func (t Target) String() string {
	f := "no fabric"
	if t.Fabric != nil {
		f = "fabric " + t.Fabric.Name
	}
	return fmt.Sprintf("%s (host_cpu %q, %s)", t.Chip.Name, t.Chip.HostCPU, f)
}

// Mask is a set of terms, one bit a term: the terms a price read.
type Mask uint64

// Has reports whether m holds t.
func (m Mask) Has(t Term) bool { return t.Valid() && m&(1<<t) != 0 }

// Theta is θ resolved for one target, in SI units. It is immutable once resolved, so one value is
// shared by every pricer of a deployment. It is read only through a View, which records the terms
// a price reads (DESIGN_R4 §4: the Trust of a price is over the entries it used).
type Theta struct {
	v       [numTerms]float64
	has     Mask
	origins []kernel.CoefficientOrigin
	trust   [numTerms]kernel.Trust
}

// Has reports whether the target's scope supplied t (a fabric term is absent on one node).
func (th *Theta) Has(t Term) bool { return th.has.Has(t) }

// Origins are the entries θ was resolved from, in term order, for the kernel's Provenance. The
// slice is the caller's.
func (th *Theta) Origins() []kernel.CoefficientOrigin {
	return append([]kernel.CoefficientOrigin(nil), th.origins...)
}

// TrustOf is the least trusted entry among the terms m holds (design VAL-3): the Trust of a
// price that read exactly those terms. The zero value when m holds no ranked term.
func (th *Theta) TrustOf(m Mask) kernel.Trust {
	var worst kernel.Trust
	for t := TermNone + 1; t < numTerms; t++ {
		if m.Has(t) && th.trust[t].Rank > worst.Rank {
			worst = th.trust[t]
		}
	}
	return worst
}

// View is one price's read of θ: At answers a term and records it. The zero value reads nothing;
// a pricer gets one from Read.
type View struct {
	th   *Theta
	used Mask
}

// Read is a view of th that has read nothing yet.
func (th *Theta) Read() View { return View{th: th} }

// At is term t in SI units, recorded as used. A term the target's scope did not supply is a
// defect of the caller (a priced launch crossed a fabric the deployment does not have), so it
// panics.
func (v *View) At(t Term) float64 {
	if !v.th.Has(t) {
		panic(fmt.Sprintf("layer 1 (θ): %s was not resolved for this deployment", t.Name()))
	}
	v.used |= 1 << t
	return v.th.v[t]
}

// Has reports whether the deployment has t, without reading it.
func (v *View) Has(t Term) bool { return v.th.Has(t) }

// Used is the terms the view has read.
func (v *View) Used() Mask { return v.used }

// Resolve resolves θ for target from sets, the sets of the layered namespace
// (dataset.Registry.Layered, through load.Data.LayeredSets: the data in use, overlays included).
// An entry applies where its scope admits the target (coefficient.Scope.Admits: hardware, fabric
// and host CPU, case-insensitively), and where several apply the registry's precedence chooses
// one (coefficient.Select, VAL-4). An entry that names no term, states the wrong unit, a scope key
// other than hardware, fabric and host_cpu (θ is a property of hardware only, DESIGN_R4 §2.3), or
// misses the key its term's scope needs, is an error naming Layer 1; so is a hardware or host
// term with no entry, or entries the precedence does not order. A fabric term is left unresolved
// when the target has no fabric.
func Resolve(sets []*coefficient.Set, target Target) (*Theta, error) {
	if target.Chip == nil || target.Chip.Name == "" {
		return nil, fmt.Errorf("layer 1 (θ): no chip to resolve θ for")
	}
	point := coefficient.Point{Hardware: target.Chip.Name, HostCPU: target.Chip.HostCPU}
	if target.Fabric != nil {
		point.Fabric = target.Fabric.Name
	}
	var match [numTerms][]coefficient.Candidate
	var problems []string
	for _, s := range sets {
		for _, e := range s.Coefficients {
			t, ok := ByName(e.Name)
			if !ok {
				problems = append(problems, fmt.Sprintf("%s: entry %q names no θ term of the layered core", s.Name, e.Name))
				continue
			}
			if e.Units != t.Unit() {
				problems = append(problems, fmt.Sprintf("%s: %s states units %q; the term is in %q", s.Name, e.Name, e.Units, t.Unit()))
				continue
			}
			if msg := scopeProblem(t, e.Scope); msg != "" {
				problems = append(problems, fmt.Sprintf("%s: %s: %s", s.Name, e.Name, msg))
				continue
			}
			if e.Scope.Admits(point) {
				match[t] = append(match[t], coefficient.Candidate{Set: s.Name, Entry: e})
			}
		}
	}
	th := &Theta{}
	for _, t := range Terms() {
		if len(match[t]) == 0 {
			if t.Optional() || (t.Scope() == ScopeFabric && target.Fabric == nil) {
				continue
			}
			problems = append(problems, fmt.Sprintf("no entry for %s on %s", t.Name(), target))
			continue
		}
		c, _, err := coefficient.Select(match[t])
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s on %s: %v", t.Name(), target, err))
			continue
		}
		th.v[t] = c.Entry.Value * toSI(c.Entry.Units)
		th.has |= 1 << t
		th.origins = append(th.origins, kernel.CoefficientOrigin{Name: c.Entry.Name, Set: c.Set,
			Method: string(c.Entry.Method), Scope: c.Entry.Scope.Describe()})
		if r, ranked := c.Entry.Method.Rank(); ranked {
			th.trust[t] = kernel.Trust{Rank: r, Method: string(c.Entry.Method), Entry: c.Entry.Name}
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return nil, fmt.Errorf("layer 1 (θ): %s", strings.Join(problems, "; "))
	}
	return th, nil
}

// scopeProblem is why e's scope cannot be a θ entry of term t, "" when it can.
func scopeProblem(t Term, s coefficient.Scope) string {
	if len(s.Model) > 0 || len(s.TP) > 0 || len(s.EP) > 0 || len(s.NodesSpanned) > 0 || len(s.Tokenizer) > 0 {
		return "θ is scoped by hardware, fabric and host CPU only; the entry states " + s.Describe()
	}
	if len(s.Hardware) == 0 {
		return "states no hardware"
	}
	switch t.Scope() {
	case ScopeFabric:
		if len(s.Fabric) == 0 {
			return "a fabric term states no fabric"
		}
	case ScopeHostCPU:
		if len(s.HostCPU) == 0 {
			return "a host term states no host_cpu"
		}
	}
	return ""
}
