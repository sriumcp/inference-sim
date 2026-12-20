// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Ports round 3's compiled (Inductor) fused kernels of a per-token fp8 dense layer and the logits'
// soft cap, from step/recipes/_arch_gemma4.py layers_gemma4 (norm_add_quant_in, qkv_norm_rope,
// norm_add_quant_mid, gelu_mul_quant, o_proj's act_quant) and _head_ops_gemma4 (logit_softcap) at
// 88021c79a. The vLLM sources they read are cited there at 3b3ffc97 (vllm/model_executor/models/
// gemma4.py:310-341,454-688,840-905; vllm/model_executor/layers/logits_processor.py:239-244). The
// operations per element are round 3's (its grouping of Inductor's fusions is guessed there).

// Package fused registers the forward roles whose problems are compiled fused kernels: norm_quant,
// qkv_norm_rope, act_mul_quant, act_quant and logit_softcap.
package fused

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const (
	bf16  int64 = 2
	fp8   int64 = 1
	fp32  int64 = 4
	scale int64 = 4 // one fp32 per-token scale

	normQuantCC   int64 = 12 // add, scale, square, accumulate, normalize, weight, quantize per element
	qkvNormCC     int64 = 10
	actMulQuantCC int64 = 14
	divCC         int64 = 1
	tanhCC        int64 = 4
	mulCC         int64 = 1
)

func ew(row facts.RowID, elems, rd, wr, cc, sfu int64, flags uint32) op.Problem {
	var p op.Problem
	p.Row = row
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: elems, N: rd, K: wr, Batch: cc, Groups: sfu, Flags: flags}}
	return p
}

// normQuant: the previous layer's residual add (and scaling) with this layer's RMSNorm and the
// next linear's per-token fp8 quantization: read the fp32 residual stream, write the fp8 activation,
// the bf16 residual and the per-token scale. Shape.N is the hidden size; rows are the graphed tokens.
func normQuant(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	h := int64(l.Shape.N)
	if h <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): norm_quant entry (layer %d) has hidden %d", l.Layer, h)
	}
	t := o.Padded(c)
	return append(dst, ew(o.Row(l), t*h, t*h*fp32, t*h*(fp8+bf16)+t*scale, normQuantCC, 0, forward.GraphFlag(l, c.Launch))), nil
}

// qkvNormRope: the q norm and rotary (and, with Dtype fp8, the query's fp8 quantization) as one
// kernel, the k and v norms and k rotary as another; each reads its rows and a cos/sin pair of
// Shape.K rotary dims per token. Shape: Heads, KVHeads, HeadDim on this rank.
func qkvNormRope(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	hq, hk, d, rot := int64(l.Shape.Heads), int64(l.Shape.KVHeads), int64(l.Shape.HeadDim), int64(l.Shape.K)
	if hq <= 0 || hk <= 0 || d <= 0 || rot <= 0 || rot > d {
		return dst, fmt.Errorf("layer 5 (operators): qkv_norm_rope entry (layer %d) heads %d/%d, dim %d, rotary %d", l.Layer, hq, hk, d, rot)
	}
	t := o.Padded(c)
	g := forward.GraphFlag(l, c.Launch)
	qn, kvn := t*hq*d, t*2*hk*d
	qOut := bf16
	if l.Shape.Dtype == plan.DtypeFP8 {
		qOut = fp8
	}
	cs := t * rot * fp32
	return append(dst, ew(o.Row(l), qn, qn*bf16+cs, qn*qOut, qkvNormCC, 0, g),
		ew(o.Row(l), kvn, kvn*bf16+cs, kvn*bf16, qkvNormCC, 0, g)), nil
}

// actMulQuant: gate activation times up over the gate_up output, quantized per token to fp8.
// Shape.N is the intermediate width.
func actMulQuant(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n := int64(l.Shape.N)
	if n <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): act_mul_quant entry (layer %d) has width %d", l.Layer, n)
	}
	t := o.Padded(c)
	return append(dst, ew(o.Row(l), t*n, t*2*n*bf16, t*n*fp8+t*scale, actMulQuantCC, 1, forward.GraphFlag(l, c.Launch))), nil
}

// actQuant: a standalone per-token fp8 quantization of a bf16 activation of Shape.K per row (a
// linear whose input leaves a graph split op): a reduction problem {M rows, K, bf16 -> fp8}.
func actQuant(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	k := int64(l.Shape.K)
	if k <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): act_quant entry (layer %d) has width %d", l.Layer, k)
	}
	var p op.Problem
	p.Row = o.Row(l)
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemReduction, Shape: motif.Shape{M: o.Padded(c), K: k,
		In: plan.DtypeBF16, Out: plan.DtypeFP8, Flags: forward.GraphFlag(l, c.Launch)}}
	return append(dst, p), nil
}

// logitSoftcap: logits / cap, tanh, * cap in place, eager, over the sampled rows (one per request,
// no drafts) of Shape.N logits.
func logitSoftcap(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	v := int64(l.Shape.N)
	if v <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): logit_softcap entry (layer %d) has vocabulary %d", l.Layer, v)
	}
	bv := int64(c.Requests) * v
	g := forward.GraphFlag(l, c.Launch)
	row := o.Row(l)
	return append(dst, ew(row, bv, bv*bf16, bv*bf16, divCC, 0, g), ew(row, bv, bv*bf16, bv*bf16, tanhCC, 1, g),
		ew(row, bv, bv*bf16, bv*bf16, mulCC, 0, g)), nil
}

func init() {
	forward.RegisterRole(plan.RoleNormQuant, forward.Role{Counts: normQuant})
	forward.RegisterRole(plan.RoleQKVNormRope, forward.Role{Counts: qkvNormRope})
	forward.RegisterRole(plan.RoleActMulQuant, forward.Role{Counts: actMulQuant})
	forward.RegisterRole(plan.RoleActQuant, forward.Role{Counts: actQuant})
	forward.RegisterRole(plan.RoleLogitSoftcap, forward.Role{Counts: logitSoftcap})
}
