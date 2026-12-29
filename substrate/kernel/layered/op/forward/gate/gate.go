// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Ports round 3's fp32-weight gate (step/recipes/vllm-0.35.0.py _router_fp32w :541-556, 88021c79a),
// re-cited at vLLM 3b3ffc97: vllm/model_executor/layers/fused_moe/router/gate_linear.py:336-346
// (Tier 2, fp32_router_gemm_dispatch), :545-591 (the dispatch: fp32_router_gemm up to a token
// bound, else the bf16x3 router GEMM).

// Package gate registers plan.RoleGateFP32: a routed MoE layer's gate over fp32 weights, or (Shape.Format) the small gate over
// bf16 ones whose scores come out in fp32.
//
// Entry convention (Layer 6 emits): Shape.N the experts, Shape.K the hidden size, Shape.M the most
// tokens the entry's kernel (fp32_router_gemm, KernelImpl) takes; above it the bf16x3 kernel runs on
// the row of plan.ForwardRows named BF16x3. Layer 6 states the bound because it is the engine's
// (gate_linear.py:443-445,572-587: 24 on sm90).
package gate

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// BF16x3 is the row the bf16x3 router GEMM is attributed to: a CuTe DSL kernel of the vLLM tree
// (bf16x3_router_gemm_sm90.py), whose kernel symbols the cute_dsl.linear[jit] row's patterns match.
var BF16x3 = [2]string{"vllm-csrc", "cute_dsl.linear[jit]"}

// Linear is the row torch.nn.functional.linear runs on.
var Linear = [2]string{"cublas", "cublasLtMatmul[precompiled]"}

func counts(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	e, h, bound := int64(l.Shape.N), int64(l.Shape.K), int64(l.Shape.M)
	linear := l.Shape.Heads == shapeflag.AboveLinear || l.Shape.Heads == shapeflag.AboveLinearTF32
	if e <= 0 || h <= 0 || bound < 0 || bound == 0 && !linear {
		return dst, fmt.Errorf("layer 5 (operators): fp32 gate entry (layer %d): experts %d, hidden %d, token bound %d", l.Layer, e, h, bound)
	}
	m := max(o.Padded(c), 1)
	row, flags := o.Row(l), forward.GraphFlag(l, c.Launch)
	if m > bound {
		above := BF16x3
		if linear {
			above = Linear
		}
		if l.Shape.Heads == shapeflag.AboveLinearTF32 {
			flags |= gate.FlagTF32
		}
		var err error
		if row, err = o.RowFor(above[0], above[1]); err != nil {
			return dst, err
		}
	}
	switch l.Shape.Heads {
	case shapeflag.TinyGate:
		flags |= gate.FlagTiny
	case shapeflag.TinyGateTensor:
		flags |= gate.FlagTiny | gate.FlagTinyTensor
	}
	in := plan.DtypeFP32
	if l.Shape.Format.PayloadBits == 16 {
		in = plan.DtypeBF16
	}
	s := motif.Shape{M: m, N: e, K: h, In: in, Out: plan.DtypeFP32, Flags: flags}
	return append(dst, op.Problem{Row: row, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: s}}), nil
}

// topK is a gate whose choice runs in PyTorch (sglang layers/moe/topk.py fused_topk_torch_native@c4af57ff): the softmax over the
// fp32 scores, the bias added, torch.topk, and the chosen scores gathered.
func topK(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n, k := int64(l.Shape.N), int64(l.Shape.K)
	if n <= 0 || k <= 0 || k > n {
		return dst, fmt.Errorf("layer 5 (operators): top-k entry (layer %d): %d of %d scores", l.Layer, k, n)
	}
	const fp32, index = 4, 8
	t, row, g := max(o.Padded(c), 1), o.Row(l), forward.GraphFlag(l, c.Launch)
	choice := op.Problem{Row: row, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemReduction, Shape: motif.Shape{M: t, N: n, Batch: k, In: plan.DtypeFP32, Flags: g}}}
	if l.Shape.Heads == shapeflag.TopKAlone {
		return append(dst, choice), nil
	}
	stream := func(elems, rd, wr, ops, sfu int64) op.Problem {
		return op.Problem{Row: row, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: elems, N: rd, K: wr, Batch: ops, Groups: sfu, Flags: g}}}
	}
	return append(dst,
		stream(t*n, t*n*fp32, t*n*fp32, 4, 1), // the maximum, the exponential of the difference, the sum and the scaling
		stream(t*n, t*n*fp32, t*n*fp32, 1, 0),
		choice,
		stream(t*k, t*k*(index+fp32), t*k*fp32, 1, 0)), nil
}

func init() {
	forward.RegisterRole(plan.RoleGateFP32, forward.Role{Counts: counts})
	forward.RegisterRole(plan.RoleTopK, forward.Role{Counts: topK})
}
