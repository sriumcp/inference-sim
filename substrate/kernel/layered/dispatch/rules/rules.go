// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

// Package rules composes Layer 4's rules into one dispatch.Chooser: a rule per kernel row
// (library and variant, the row's identity below its version and build), with a rule per problem
// kind for rows whose kernels a kind decides alone (a streaming elementwise kernel). Shared
// libraries' rules live here (cuBLAS, NCCL, PyTorch); an engine's own kernels' rules live in
// engines/<e>/kernels and are composed in by the engine.
package rules

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
)

// Rule chooses within one row.
type Rule func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error)

// RowKey is the part of a row a rule is keyed by.
type RowKey struct{ Library, Variant string }

// Set is rules by row and by problem kind.
type Set struct {
	ByRow  map[RowKey]Rule
	ByKind map[dispatch.ProblemKind]Rule
}

// Chooser is several sets in order: the first set with a rule for the row (else for the kind)
// answers.
type Chooser []Set

var _ dispatch.RowChooser = Chooser(nil)

// Choose is the first rule's choice.
func (c Chooser) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	return c.ForRow(&q.Row).Choose(q, env)
}

// ForRow is the row's rule, or the kinds' rules where it has none (dispatch.RowChooser).
func (c Chooser) ForRow(row *facts.Row) dispatch.Chooser {
	k := RowKey{row.Library, row.Variant}
	for _, s := range c {
		if r, ok := s.ByRow[k]; ok {
			return r
		}
	}
	return byKind(c)
}

// Choose is the rule's choice.
func (r Rule) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	return r(q, env)
}

// byKind is a Chooser's rules for a row with none of its own.
type byKind Chooser

func (c byKind) Choose(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	for _, s := range c {
		if r, ok := s.ByKind[q.Desc.Kind]; ok {
			return r(q, env)
		}
	}
	return dispatch.KernelChoice{}, fmt.Errorf("no rule for kernel row %s (problem kind %d)", q.Row, q.Desc.Kind)
}
