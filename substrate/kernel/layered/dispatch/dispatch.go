// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 4, §2.4, §2.6.3, §2.7.1). KernelChoice and its construction rule are kept from the
// provisional dispatch package at ec920abe8; the choice is now within the backend the plan names,
// and the query carries the row, the step's launch and the means to price a candidate (W2 review
// findings 7, 8 and 12).

// Package dispatch is Layer 4 of the layered step-pricing core: within-backend dispatch. The
// engine's lowering already chose the backend and algorithm (plan.KernelImpl, collectives,
// all2all); a rule here chooses only what the library picks below it (tile, split, stages,
// configuration). There are two kinds of rule, both behind Chooser:
//
//   - an open selector, ported from the library's source as code analysis (NCCL's tuner,
//     FlashInfer's planner, CUTLASS heuristics, Triton tuned configs and their nearest-key
//     lookups, ported exactly, never interpolated; DESIGN_R4 §2.6.3, §2.7.1): it reads the query
//     and, where the library reads them, the candidates' compiled facts (Env.Facts);
//   - a closed one (cuBLAS/cuBLASLt heuristics, autotuners): the argmin over a candidate set read
//     from source and binary of the price at θ (Argmin, DESIGN_R4 §2.4). A choice the engine logs
//     or caches (a tuned-config file) wins over the argmin; the rule reads it first.
//
// Only this package's subpackages and engines/<e>/kernels construct a KernelChoice (the
// architecture tests hold that). Dispatch reads no θ itself: an argmin prices through Env.
package dispatch

import (
	"fmt"
	"math"
	"math/bits"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// ProblemKind is the computation a problem descriptor asks for.
type ProblemKind uint8

// The problem kinds Layer 5 lowers operators into.
const (
	ProblemNone ProblemKind = iota
	ProblemGEMM
	ProblemGroupedGEMM
	ProblemAttention
	ProblemElementwise
	ProblemReduction
	ProblemCollective
	ProblemScan
	ProblemCopy
	NumProblemKinds
)

// ProblemDesc is one problem a library is asked to run: its kind and its shape (with the variant
// bits, motif.Shape.Flags). It is a comparable value (a memo key).
type ProblemDesc struct {
	Kind  ProblemKind
	Shape motif.Shape
}

// Ctx is what a choice depends on besides the row and the problem, fixed for one step: how the
// step launches (the plan's graph policy applied to this step: plan.Launch, so a mixed step under
// a full-decode, piecewise-other policy gets the piecewise choices), the SMs it may use, and the
// library options the plan resolved, as bits a library assigns. The architecture is the row's
// (facts.Row.Arch).
type Ctx struct {
	Launch  plan.Launch
	SMs     int32
	Options uint64
	// Capability is the chip's compute capability, its major number (0: not stated).
	Capability int32
}

// Query is one dispatch question: the kernel_impls row the problem runs, the problem and the
// step's context. All of it is the key of the choice.
type Query struct {
	Row  facts.Row
	Desc ProblemDesc
	Ctx  Ctx
}

// Env is what a rule may consult besides the query: the compiled facts of a candidate (Layer 2),
// and its price at θ (Layer 3 through the core), for an argmin.
type Env interface {
	Facts(inst facts.Instance) (facts.KernelFacts, error)
	Price(inst facts.Instance) (motif.Priced, error)
}

// BoundEnv is an optional Env: PriceUnder is Price, or false where the price is known to be more than
// limit (device plus host) before it is fully priced, so an argmin prices in full only the candidates
// that may win or tie. Hint is an instance likely to win (the zero Instance: none), which an argmin
// prices first for a close limit; it changes no choice.
type BoundEnv interface {
	Hint() facts.Instance
	PriceUnder(inst facts.Instance, limit float64) (motif.Priced, bool, error)
	// Contenders are the candidates of a problem like the query's that can win at any M of r:
	// cands less those that range (a motif's works at every M between, as field bounds) and the prices
	// θ gives show dearer than another at every such M; floor spares it those that need no pricing. They keep cands' order and are remembered, so
	// cands is called once for each geometry and octave of M. False where prices cannot be bounded.
	Contenders(r Range, cands Candidates, floor Floor, bound RangeFunc) ([]facts.Instance, bool, error)
}

// Candidates appends to dst the candidates of a problem of shape s that can win at some M from s.M to hi.
type Candidates func(s *motif.Shape, hi int64, dst []facts.Instance) []facts.Instance

// Range is the values of M from Lo to Hi, the Index-th of the ranges that part them.
type Range struct {
	Index  int
	Lo, Hi int64
}

// rangeBits is the leading bits a range's values of M share: 4 ranges an octave.
const rangeBits = 3

// RangeOf is the range m is in: every m whose leading rangeBits bits, and length, are its own.
func RangeOf(m int64) Range {
	m = max(m, 1)
	low := max(bits.Len64(uint64(m))-rangeBits, 0)
	top := m >> low
	return Range{Index: low<<(rangeBits-1) + int(top), Lo: top << low, Hi: (top+1)<<low - 1}
}

// Octave is the range of the values of M as long in bits as r's, which holds r.
func (r Range) Octave() Range {
	n := bits.Len64(uint64(r.Lo))
	return Range{Index: n, Lo: 1 << (n - 1), Hi: 1<<n - 1}
}

// Floor is a time in seconds, cheap to compute, that a candidate surely takes at every M from s.M on; 0 is none known.
type Floor func(inst facts.Instance, s *motif.Shape, env *motif.Env) float64

// RangeFunc is a motif's launches at shape s for every M from s.M to hi: each launch's fields lie
// between those of the same launch of los and his, which it appends to the two slices given.
type RangeFunc func(inst facts.Instance, s motif.Shape, hi int64, env *motif.Env, loDst, hiDst []motif.Work) (los, his []motif.Work, err error)

// KernelChoice is Layer 4's answer. Its content is unexported so that a choice is made only by
// NewKernelChoice, which only dispatch rules call. It is comparable (a memo key).
type KernelChoice struct{ inst facts.Instance }

// NewKernelChoice makes a choice. Only Layer 4 (this package's subpackages and an engine's
// kernels package) may call it.
func NewKernelChoice(inst facts.Instance) KernelChoice { return KernelChoice{inst: inst} }

// Instance is the chosen kernel instance and its launch parameters.
func (c KernelChoice) Instance() facts.Instance { return c.inst }

// FactsKey is the Layer 2 key of the choice in row.
func (c KernelChoice) FactsKey(row facts.Row) facts.Key {
	return facts.KeyOf(row, c.inst)
}

// Chooser is Layer 4's interface. A row it has no rule for is an error naming Layer 4 and the
// row. A choice is a pure function of the query, the facts and θ (fixed for a deployment), so
// the core memoizes it by the query.
type Chooser interface {
	Choose(q *Query, env Env) (KernelChoice, error)
}

// RowChooser is an optional Chooser: ForRow is the chooser of row's problems alone, with every
// question the row answers settled (which rule is the row's), so a core asks it once a row and not
// once a problem. It chooses as the whole chooser does for that row.
type RowChooser interface {
	Chooser
	ForRow(row *facts.Row) Chooser
}

// ForRow is c's chooser for row: c itself where it states none.
func ForRow(c Chooser, row *facts.Row) Chooser {
	if r, ok := c.(RowChooser); ok {
		return r.ForRow(row)
	}
	return c
}

// Argmin is the closed-library rule of DESIGN_R4 §2.4: of the candidates, the one whose price at
// θ (device plus host) is least, what an autotuner picks by construction. Ties go to the earlier
// candidate, so the choice is deterministic in the candidate list's order (the order read from
// the binary or the source). A candidate that cannot be priced, or prices to NaN, is an error.
func Argmin(cands []facts.Instance, env Env) (KernelChoice, error) {
	if len(cands) == 0 {
		return KernelChoice{}, fmt.Errorf("layer 4 (dispatch): an argmin over no candidates")
	}
	best, bestAt := math.Inf(1), -1
	bounded, _ := env.(BoundEnv)
	first := 0
	if bounded != nil {
		first = max(slices.Index(cands, bounded.Hint()), 0)
	}
	for n := range cands {
		i := n // the hinted candidate, then the others in order
		if n == 0 {
			i = first
		} else if n <= first {
			i = n - 1
		}
		c := cands[i]
		var p motif.Priced
		var err error
		under := true
		if bounded != nil {
			p, under, err = bounded.PriceUnder(c, best)
		} else {
			p, err = env.Price(c)
		}
		if err != nil {
			return KernelChoice{}, fmt.Errorf("layer 4 (dispatch): candidate %d: %w", i, err)
		}
		if !under {
			continue
		}
		v := p.Device + p.Host
		if math.IsNaN(v) {
			return KernelChoice{}, fmt.Errorf("layer 4 (dispatch): candidate %d prices to NaN", i)
		}
		if v < best || v == best && i < bestAt {
			best, bestAt = v, i
		}
	}
	if bestAt < 0 {
		return KernelChoice{}, fmt.Errorf("layer 4 (dispatch): no candidate has a finite price")
	}
	return NewKernelChoice(cands[bestAt]), nil
}
