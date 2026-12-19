// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 4, §2.4). KernelChoice and its construction rule are kept from the provisional dispatch
// package at ec920abe8; the choice is now within the backend the plan names.

// Package dispatch is Layer 4 of the layered step-pricing core: within-backend dispatch. The
// engine's lowering already chose the backend and algorithm (plan.KernelImpl, collectives,
// all2all); a rule here chooses only what the library picks below it (tile, split, stages,
// configuration), transcribed from the library's source and its tuned tables. An opaque or
// autotuned choice is the argmin of the price over a candidate set read from source and binary
// (DESIGN_R4 §2.4). Only this package's subpackages and engines/<e>/kernels construct a
// KernelChoice (the architecture tests hold that). Dispatch never prices: it reads no θ.
package dispatch

import (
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
)

// ProblemDesc is one problem a library is asked to run: its kind, shape and the variant bits a
// rule reads (causal, paged, transposed, ...). It is a comparable value (a memo key).
type ProblemDesc struct {
	Kind  ProblemKind
	Shape motif.Shape
	Flags uint32
}

// GraphMode is how the step's launches are issued, in neutral words: captured whole, captured
// piecewise, or eager. It changes split choices, so it is part of Ctx (DESIGN_R4 §3).
type GraphMode uint8

// The graph modes.
const (
	GraphNone GraphMode = iota
	GraphPiecewise
	GraphFull
)

// Ctx is what a choice depends on besides the problem: the architecture (compute capability),
// the graph mode and the library options the plan resolved, as bits a library assigns.
type Ctx struct {
	Arch    string
	Graph   GraphMode
	Options uint64
}

// KernelChoice is Layer 4's answer. Its content is unexported so that a choice is made only by
// NewKernelChoice, which only dispatch rules call. It is comparable (a memo key).
type KernelChoice struct{ inst facts.Instance }

// NewKernelChoice makes a choice. Only Layer 4 (this package's subpackages and an engine's
// kernels package) may call it.
func NewKernelChoice(inst facts.Instance) KernelChoice { return KernelChoice{inst: inst} }

// Instance is the chosen kernel instance and its launch parameters.
func (c KernelChoice) Instance() facts.Instance { return c.inst }

// FactsKey is the Layer 2 key of the choice for the plan's row on arch.
func (c KernelChoice) FactsKey(impl plan.KernelImpl, arch string) facts.Key {
	return facts.Key{CodeHash: impl.CodeHash, Arch: arch, Toolchain: impl.Toolkit, Kernel: c.inst.Kernel, Config: c.inst.Config}
}

// Chooser is Layer 4's interface: Choose(the plan's KernelImpl, ProblemDesc, Ctx) ->
// KernelChoice. A row it has no rule for is an error naming Layer 4 and the row.
type Chooser interface {
	Choose(impl plan.KernelImpl, p ProblemDesc, ctx Ctx) (KernelChoice, error)
}
