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
// here, and Duration is the core's one conversion from seconds to a time.Duration (DESIGN_R4
// §2.3), so the pricing-path packages above Layer 1 hold no time constant and convert nothing.
package theta

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"
	"time"

	validate "github.com/inference-sim/inference-sim/substrate/contracts/check"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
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

// spec is a term's registry name, the unit its entry states and its scope.
type spec struct {
	name  string
	unit  vocab.Unit
	scope Scope
}

var specs = [numTerms]spec{
	EpsBF16:   {"eps_bf16", vocab.UnitDimensionless, ScopeHardware},
	EpsFP8:    {"eps_fp8", vocab.UnitDimensionless, ScopeHardware},
	EpsTF32:   {"eps_tf32", vocab.UnitDimensionless, ScopeHardware},
	EpsCC:     {"eps_cc", vocab.UnitDimensionless, ScopeHardware},
	SFURate:   {"sfu_rate", vocab.UnitOperationsPerMicrosecond, ScopeHardware},
	EtaHBM:    {"eta_hbm", vocab.UnitDimensionless, ScopeHardware},
	BWSM:      {"bw_sm", vocab.UnitBytesPerMicrosecond, ScopeHardware},
	L2BW:      {"l2bw", vocab.UnitBytesPerMicrosecond, ScopeHardware},
	Lat:       {"lat", vocab.UnitMicrosecondsPerDependency, ScopeHardware},
	CCTA:      {"c_cta", vocab.UnitMicrosecondsPerWave, ScopeHardware},
	TLaunch:   {"t_launch", vocab.UnitMicrosecondsPerLaunch, ScopeHardware},
	THost:     {"t_host", vocab.UnitMicrosecondsPerLaunch, ScopeHostCPU},
	LinkBW:    {"link_bw", vocab.UnitBytesPerMicrosecond, ScopeHardware},
	LinkAlpha: {"link_alpha", vocab.UnitMicrosecondsPerHop, ScopeHardware},
	NVLSBW:    {"nvls_bw", vocab.UnitBytesPerMicrosecond, ScopeHardware},
	NetBW:     {"net_bw", vocab.UnitBytesPerMicrosecond, ScopeFabric},
	NetAlpha:  {"net_alpha", vocab.UnitMicrosecondsPerHop, ScopeFabric},
	PCIeBW:    {"pcie_bw", vocab.UnitBytesPerMicrosecond, ScopeHardware},
	PCIeAlpha: {"pcie_alpha", vocab.UnitMicrosecondsPerHop, ScopeHardware},
	CommBWSM:  {"comm_bw_sm", vocab.UnitBytesPerMicrosecond, ScopeHardware},
	EpsMMA2:   {"eps_mma2", vocab.UnitDimensionless, ScopeHardware},
	TPyop:     {"t_pyop", vocab.UnitMicrosecondsPerHostOp, ScopeHostCPU},
	TChain:    {"t_chain", vocab.UnitMicrosecondsPerDependency, ScopeHardware},
	P:         {"p", vocab.UnitDimensionless, ScopeHardware},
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

// toSI is the factor from an entry's unit to the SI unit the layered core computes in: seconds
// for a time, per second for a rate, 1 for a ratio.
func toSI(u vocab.Unit) float64 {
	switch u {
	case vocab.UnitDimensionless:
		return 1
	case vocab.UnitBytesPerMicrosecond, vocab.UnitOperationsPerMicrosecond:
		return 1e6
	case vocab.UnitMicrosecondsPerDependency, vocab.UnitMicrosecondsPerWave, vocab.UnitMicrosecondsPerLaunch,
		vocab.UnitMicrosecondsPerHop, vocab.UnitMicrosecondsPerHostOp:
		return 1e-6
	}
	panic(fmt.Sprintf("theta: no SI factor for unit %q", u))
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

// Theta is θ resolved for one target, in SI units. It is immutable once loaded, so one value is
// shared by every pricer of a deployment.
type Theta struct {
	v       [numTerms]float64
	has     [numTerms]bool
	origins []kernel.CoefficientOrigin
	trust   kernel.Trust
}

// Has reports whether the target's scope supplied t (a fabric term is absent on one node).
func (th *Theta) Has(t Term) bool { return t.Valid() && th.has[t] }

// At is term t in SI units. A term the target's scope did not supply is a defect of the caller
// (a priced launch crossed a fabric the deployment does not have), so it panics.
func (th *Theta) At(t Term) float64 {
	if !th.Has(t) {
		panic(fmt.Sprintf("layer 1 (θ): %s was not resolved for this deployment", t.Name()))
	}
	return th.v[t]
}

// Origins are the entries θ was resolved from, in term order, for the kernel's Provenance.
func (th *Theta) Origins() []kernel.CoefficientOrigin {
	return append([]kernel.CoefficientOrigin(nil), th.origins...)
}

// Trust is the least trusted method among the resolved entries (design VAL-3), the trust a
// price that reads every term carries.
func (th *Theta) Trust() kernel.Trust { return th.trust }

// Duration is a price in seconds as a time.Duration, rounded to the nanosecond: the layered
// core's one conversion out of seconds.
func Duration(seconds float64) time.Duration { return units.Seconds(seconds).Duration() }

// Resolve resolves θ for target from sets, the sets of the layered namespace. Each term takes
// the one entry whose scope names the target: hardware always, fabric for a fabric term and
// host_cpu for a host term, and no other scope key (θ is a property of hardware only, DESIGN_R4
// §2.3). A hardware or host term with no entry, a term with two, an entry that names no term,
// states the wrong unit or another scope key, is an error naming Layer 1. A fabric term
// is left unresolved when the target has no fabric.
func Resolve(sets []*coefficient.Set, target Target) (*Theta, error) {
	if target.Chip == nil || target.Chip.Name == "" {
		return nil, fmt.Errorf("layer 1 (θ): no chip to resolve θ for")
	}
	type found struct {
		set string
		e   coefficient.Entry
	}
	var match [numTerms][]found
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
			if applies(e.Scope, target) {
				match[t] = append(match[t], found{s.Name, e})
			}
		}
	}
	th := &Theta{}
	worst := 0
	for _, t := range Terms() {
		switch m := match[t]; {
		case len(m) > 1:
			names := make([]string, len(m))
			for i, f := range m {
				names[i] = f.set + ":" + f.e.Scope.Describe()
			}
			problems = append(problems, fmt.Sprintf("%s has %d entries for %s: %s", t.Name(), len(m), target, strings.Join(names, ", ")))
		case len(m) == 0:
			if t.Scope() == ScopeFabric && target.Fabric == nil {
				continue
			}
			problems = append(problems, fmt.Sprintf("no entry for %s on %s", t.Name(), target))
		default:
			f := m[0]
			th.v[t] = f.e.Value * toSI(f.e.Units)
			th.has[t] = true
			th.origins = append(th.origins, kernel.CoefficientOrigin{Name: f.e.Name, Set: f.set,
				Method: string(f.e.Method), Scope: f.e.Scope.Describe()})
			if r, ranked := f.e.Method.Rank(); ranked && r > worst {
				worst = r
				th.trust = kernel.Trust{Rank: r, Method: string(f.e.Method), Entry: f.e.Name}
			}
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

// applies reports whether every scope key s states names target.
func applies(s coefficient.Scope, target Target) bool {
	if !contains(s.Hardware, target.Chip.Name) {
		return false
	}
	if len(s.HostCPU) > 0 && !contains(s.HostCPU, target.Chip.HostCPU) {
		return false
	}
	if len(s.Fabric) > 0 && (target.Fabric == nil || !contains(s.Fabric, target.Fabric.Name)) {
		return false
	}
	return true
}

func contains(vs []string, v string) bool {
	for _, x := range vs {
		if x == v {
			return true
		}
	}
	return false
}

// Load reads every coefficient set of the layered namespace of registry (a registry root, such
// as substrate.Registry() or os.DirFS of a checkout), strictly decoded and validated, in name
// order. A registry with no such namespace has no layered θ: Load returns no sets, and Resolve
// then names every missing term.
func Load(registry fs.FS) ([]*coefficient.Set, error) {
	paths, err := fs.Glob(registry, Namespace+"/*.yaml")
	if err != nil {
		return nil, err
	}
	sort.Strings(paths)
	var sets []*coefficient.Set
	for _, p := range paths {
		raw, err := fs.ReadFile(registry, p)
		if err != nil {
			return nil, err
		}
		var s coefficient.Set
		if err := validate.DecodeStrict(p, raw, &s); err != nil {
			return nil, fmt.Errorf("layer 1 (θ): %w", err)
		}
		if stem := strings.TrimSuffix(path.Base(p), ".yaml"); s.Name != stem {
			return nil, fmt.Errorf("layer 1 (θ): %s names itself %q", p, s.Name)
		}
		if pr := s.Validate(); !pr.OK() {
			return nil, fmt.Errorf("layer 1 (θ): %s: %s", p, pr.Error())
		}
		sets = append(sets, &s)
	}
	return sets, nil
}
