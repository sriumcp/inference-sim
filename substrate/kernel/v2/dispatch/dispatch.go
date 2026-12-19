// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

// Package dispatch is Layer 4 of the layered step model: which kernel a library runs for a
// problem. Dispatch(lib, ProblemDesc, DispatchCtx) -> KernelChoice is transcribed from the
// library's own source (rules) and its tuned tables (extracted with provenance). A shared
// library's rules live under this package, one subpackage per library version
// (dispatch/<lib>@<ver>); an engine's own kernels live under engines/<e>/kernels. Only those two
// places construct a KernelChoice (the architecture tests of package v2 hold that). Dispatch
// never prices: it reads no θ and no work vector.
package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/v2/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/hw"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/motif"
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
)

// ProblemDesc is one problem a library is asked to run: its kind, its shape and the variant
// bits a rule reads (causal, paged, transposed, ...). It is a comparable value (a memo key).
type ProblemDesc struct {
	Kind  ProblemKind
	Shape motif.Shape
	Flags uint32
}

// Options are the library options Layer 6 resolves from engine settings and passes down (for
// example "DeepGEMM enabled"), as bits a library assigns. Dispatch never reads engine settings
// itself (DESIGN_R4 A1).
type Options uint64

// DispatchCtx is what a choice depends on besides the problem: the architecture and the options.
type DispatchCtx struct {
	Arch    hw.Arch
	Options Options
}

// Algo is a library's algorithm or protocol selector (for example a collective's ring or tree).
type Algo uint8

// ChoiceSpec is the content of a kernel choice.
type ChoiceSpec struct {
	Lib    facts.Lib
	Kernel facts.KernelID
	Config facts.ConfigID
	// Tile is the CTA tile (M, N, K); Stages the pipeline depth; Warps per CTA; Split the
	// split-K or split-KV factor (1: none).
	Tile   [3]uint16
	Stages uint8
	Warps  uint8
	Split  uint16
	Algo   Algo
}

// KernelChoice is Layer 4's answer: the kernel template, its configuration and launch
// parameters. Its content is unexported so that a choice is made only by NewKernelChoice, which
// only dispatch rules call. It is comparable (a memo key).
type KernelChoice struct{ s ChoiceSpec }

// NewKernelChoice makes a choice. Only Layer 4 (this package's subpackages and an engine's
// kernels package) may call it.
func NewKernelChoice(s ChoiceSpec) KernelChoice { return KernelChoice{s: s} }

// Spec is the choice's content.
func (c KernelChoice) Spec() ChoiceSpec { return c.s }

// FactsKey is the Layer 2 key of the chosen kernel on arch.
func (c KernelChoice) FactsKey(arch hw.Arch) facts.Key {
	return facts.Key{Lib: c.s.Lib, Kernel: c.s.Kernel, Config: c.s.Config, Arch: arch}
}

// Library is one library at one version: its dispatch rules.
type Library interface {
	Lib() facts.Lib
	Dispatch(p ProblemDesc, ctx DispatchCtx) (KernelChoice, error)
}

// Libraries is the set of libraries a deployment pins, by Lib.
type Libraries map[facts.Lib]Library

// Dispatch is Dispatch(lib, ProblemDesc, DispatchCtx) -> KernelChoice. A library the set lacks
// is an error naming it (DESIGN_R4 A16).
func (ls Libraries) Dispatch(lib facts.Lib, p ProblemDesc, ctx DispatchCtx) (KernelChoice, error) {
	l, ok := ls[lib]
	if !ok {
		return KernelChoice{}, fmt.Errorf("layer 4 (dispatch): library %d is not pinned", lib)
	}
	c, err := l.Dispatch(p, ctx)
	if err != nil {
		return KernelChoice{}, fmt.Errorf("layer 4 (dispatch): library %d: %w", lib, err)
	}
	return c, nil
}
