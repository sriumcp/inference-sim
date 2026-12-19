// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Ports step/recipes/vllm-0.35.0.py at 3b3ffc97 (round 3, 88021c79a): the bf16 gemm() of the
// attention projections and the MoE router (rows: the step's graphed tokens, Tg) and of lm_head
// (rows: the sampled requests, B; no drafts).

// Package linear is Layer 5 for the dense linear roles: plan.RoleLinear, plan.RoleRouter and
// plan.RoleLMHead, each one dispatch.ProblemGEMM in the cuBLAS shape convention (dispatch/cublas).
package linear

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// bf16 is the one weight format these roles price: 16 bits, no scale.
var bf16 = units.QuantFormat{PayloadBits: 16}

// Tokens is a linear or router entry's problem: M the step's padded tokens at its capture bucket
// (forward.Lowerer.Padded), N and K the entry's per-rank Shape.
func Tokens(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	return gemm(o, l, c, o.Padded(c), dst)
}

// Rows is lm_head's problem: M the step's requests (one sampled row each), N the vocabulary on
// this rank and K the hidden size, from the entry's Shape.
func Rows(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	return gemm(o, l, c, int64(c.Requests), dst)
}

func gemm(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, m int64, dst []op.Problem) ([]op.Problem, error) {
	if l.Shape.N <= 0 || l.Shape.K <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): %s entry (layer %d) has N %d, K %d", l.Role, l.Layer, l.Shape.N, l.Shape.K)
	}
	if l.Shape.Format != bf16 {
		return dst, fmt.Errorf("layer 5 (operators): %s entry (layer %d) stores %+v; the dense linear roles price bf16 weights", l.Role, l.Layer, l.Shape.Format)
	}
	s := motif.Shape{M: m, N: int64(l.Shape.N), K: int64(l.Shape.K), In: plan.DtypeBF16, Out: plan.DtypeBF16,
		Flags: forward.GraphFlag(l, c.Launch)}
	return append(dst, op.Problem{Row: o.Row(l), Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: s}}), nil
}

func init() {
	forward.RegisterRole(plan.RoleLinear, forward.Role{Counts: Tokens})
	forward.RegisterRole(plan.RoleRouter, forward.Role{Counts: Tokens})
	forward.RegisterRole(plan.RoleLMHead, forward.Role{Counts: Rows})
}
