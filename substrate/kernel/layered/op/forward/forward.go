// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).

// Package forward is Layer 5 for an engine's Plan.Forward: each entry's Role (plan.ForwardRoles)
// maps to the problems its kernels run, by shape arithmetic over the step's counts and contexts.
// Each role family's package (op/forward/<family>) registers its roles (RegisterRole) and states the round-3 lowering it ports (step/recipes/vllm-0.35.0.py at 3b3ffc97).
package forward

import (
	"fmt"
	"sort"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

// Role is one plan role's lowering: its token-count problems and, for a role that reads the step's
// contexts, its context problems and context class.
type Role struct {
	Counts  func(o *Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error)
	Context func(o *Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error)
	Class   func(l *plan.LoweredLayer) int
}

var roles = map[string]Role{}

// RegisterRole adds role name's lowering; a family package calls it in init. A second
// registration panics.
func RegisterRole(name string, r Role) {
	if _, dup := roles[name]; dup {
		panic("forward: role " + name + " registered twice")
	}
	roles[name] = r
}

// Lowerer is Layer 5 over one plan's Forward.
type Lowerer struct {
	Plan  *plan.PoolPlan
	rows  []facts.Row
	rowOf map[plan.KernelImpl]facts.RowID
	byLV  map[[2]string]facts.RowID
}

var _ op.Lowerer = (*Lowerer)(nil)

// New is the lowerer of p's Forward, refusing an entry whose role has no lowering or whose row is
// incomplete (Layer 5, Layer 2).
func New(p *plan.PoolPlan) (*Lowerer, error) {
	o := &Lowerer{Plan: p, rowOf: map[plan.KernelImpl]facts.RowID{}, byLV: map[[2]string]facts.RowID{}}
	add := func(k plan.KernelImpl) error {
		if _, ok := o.rowOf[k]; ok {
			return nil
		}
		r := facts.Row{Library: k.Library, Version: k.Version, Variant: k.Variant, Arch: k.Arch, CodeHash: k.CodeHash, Toolchain: k.Toolkit}
		if err := r.Validate(); err != nil {
			return err
		}
		id := facts.RowID(len(o.rows))
		o.rows = append(o.rows, r)
		o.rowOf[k] = id
		if _, ok := o.byLV[[2]string{k.Library, k.Variant}]; !ok {
			o.byLV[[2]string{k.Library, k.Variant}] = id
		}
		return nil
	}
	for i := range p.Forward {
		l := &p.Forward[i]
		if _, ok := roles[l.Role]; !ok {
			return nil, fmt.Errorf("layer 5 (operators): plan forward entry %d (layer %d) has role %q, which no operator lowers", i, l.Layer, l.Role)
		}
		if err := add(l.KernelImpl); err != nil {
			return nil, err
		}
	}
	for _, k := range p.ForwardRows {
		if err := add(k); err != nil {
			return nil, err
		}
	}
	return o, nil
}

// Rows are the rows the forward names, in first-use order.
func (o *Lowerer) Rows() []facts.Row { return o.rows }

// Handles is no plan feature beyond a plain forward: drafts, micro-batching, launch changes,
// trimmed tails, data-parallel groups and drawn expert loads are refused by the core.
func (o *Lowerer) Handles() op.Feature { return 0 }

// DecodeBounds: the operators read decoders' totals only (count and context sum), no bound.
func (o *Lowerer) DecodeBounds() ([]kernel.DecodeBound, bool) { return nil, true }

// Passes: one target pass, no micro-batches.
func (o *Lowerer) Passes(*op.Counts) (int, int) { return 0, 0 }

// Row is the row of entry l.
func (o *Lowerer) Row(l *plan.LoweredLayer) facts.RowID { return o.rowOf[l.KernelImpl] }

// RowFor is the row of library and variant among the forward's rows.
func (o *Lowerer) RowFor(library, variant string) (facts.RowID, error) {
	id, ok := o.byLV[[2]string{library, variant}]
	if !ok {
		return 0, fmt.Errorf("layer 5 (operators): the plan's forward names no row %s %s", library, variant)
	}
	return id, nil
}

// Counts is l's token-count problems.
func (o *Lowerer) Counts(l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	r := roles[l.Role]
	if r.Counts == nil {
		return dst, nil
	}
	return r.Counts(o, l, c, dst)
}

// ContextClass is l's class: by role and the geometry the role's class function reads.
func (o *Lowerer) ContextClass(l *plan.LoweredLayer) int {
	r := roles[l.Role]
	if r.Context == nil {
		return -1
	}
	return r.Class(l)
}

// Context is l's context problems.
func (o *Lowerer) Context(l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	r := roles[l.Role]
	if r.Context == nil {
		return dst, nil
	}
	return r.Context(o, l, s, dst)
}

// Padded is the token count the step's graphed launches run at: the padded tokens rounded up to
// the plan's capture bucket for a graphed or piecewise step (DESIGN_R4 §3), else the padded
// tokens.
func (o *Lowerer) Padded(c *op.Counts) int64 {
	t := int64(c.Padded)
	if c.Launch == plan.LaunchEager {
		return t
	}
	b := o.Plan.Graphs.Buckets
	if i := sort.Search(len(b), func(i int) bool { return int64(b[i]) >= t }); i < len(b) {
		return int64(b[i])
	}
	return t
}

// GraphFlag is motifs.FlagGraph for a launch of l in a step launching as c: an entry marked
// Eager never runs in a graph; the others run in one unless the step is eager.
func GraphFlag(l *plan.LoweredLayer, launch plan.Launch) uint32 {
	if l.Eager || launch == plan.LaunchEager {
		return 0
	}
	return motifs.FlagGraph
}
