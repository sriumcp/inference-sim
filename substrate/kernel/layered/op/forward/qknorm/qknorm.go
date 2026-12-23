// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Ports round 3's tensor-parallel q/k RMSNorm (step/shared.py qknorm_tp with tp1_fused False, as
// step/recipes/vllm-0.35.0.py layers_minimax_m2 calls it, 88021c79a), re-cited at vLLM 3b3ffc97:
// vllm/model_executor/layers/minimax_rms_norm/rms_norm_tp.py:25 (MINIMAX_QK_NORM_MAX_TOKEN_NUM
// 2048), :209-252 (_minimax_qk_norm_fusion: the Lamport kernel for tp > 1 and at most 2048 tokens,
// else the fallback), :153-207 (fallback: variance kernel, the fp32 variance all-reduce of
// _all_reduce_variance :30-41, apply kernel; one program per token).

// Package qknorm registers plan.RoleQKNorm: an RMSNorm over the full q and k width whose variance
// is summed across the tensor-parallel ranks.
//
// Entry convention (Layer 6 emits): Shape.N the per-rank q+k width ((Hq+Hk)·D on this rank);
// Collective.Group the tensor-parallel ranks (nil: one rank); KernelImpl the row of the fused
// Lamport kernel, or Triton's where the engine has no fused kernel, which then always falls back. The fallback's rows come from the plan's ForwardRows: Triton (vllm-csrc
// triton.elementwise[jit]) and the custom all-reduce (vllm-csrc _C.custom_all_reduce), whose
// Layer 4 rule picks vLLM's all-reduce backend for an fp32 message.
package qknorm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// The fallback's rows.
var (
	Triton    = [2]string{"vllm-csrc", "triton.elementwise[jit]"}
	AllReduce = [2]string{"vllm-csrc", "_C.custom_all_reduce"}
)

// MaxFusedTokens is the most tokens the Lamport kernel takes (rms_norm_tp.py:25).
const MaxFusedTokens = 2048

const (
	bf16       int64 = 2
	varPair    int64 = 8 // fp32 q and k variance per token
	varianceCC int64 = 2 // square and accumulate per element
	applyCC    int64 = 3 // scale, weight, convert per element
)

func counts(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	w := int64(l.Shape.N)
	if w <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): qk-norm entry (layer %d) states width %d", l.Layer, w)
	}
	n := 1
	if l.Collective != nil {
		n = l.Collective.Group
	}
	t := max(o.Padded(c), 1)
	g := forward.GraphFlag(l, c.Launch)
	coll := func() motif.Collective {
		return motif.Collective{Group: int32(n), Bytes: t * varPair, CrossesNodes: l.Collective != nil && l.Collective.CrossesNodes}
	}
	fused := l.KernelImpl.Library != Triton[0] || l.KernelImpl.Variant != Triton[1]
	if n > 1 && t <= MaxFusedTokens && fused {
		return append(dst, op.Problem{Row: o.Row(l), Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemCollective,
			Shape: motif.Shape{M: t, N: w, In: plan.DtypeFP32, Out: plan.DtypeBF16, Flags: g, Coll: coll()}}}), nil
	}
	tr, err := o.RowFor(Triton[0], Triton[1])
	if err != nil {
		return dst, err
	}
	rw := t * w * 2 * bf16 // read and write the q and k slices
	row := func(cc, bytes int64) op.Problem {
		return op.Problem{Row: tr, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemReduction,
			Shape: motif.Shape{M: t, N: w, Batch: cc, K: bytes, Flags: g}}}
	}
	dst = append(dst, row(varianceCC, rw/2+t*varPair))
	if n > 1 {
		ar, err := o.RowFor(AllReduce[0], AllReduce[1])
		if err != nil {
			return dst, err
		}
		dst = append(dst, op.Problem{Row: ar, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemCollective,
			Shape: motif.Shape{M: t, N: varPair / 4, In: plan.DtypeFP32, Out: plan.DtypeFP32, Flags: g, Coll: coll()}}})
	}
	return append(dst, row(applyCC, rw)), nil
}

func init() { forward.RegisterRole(plan.RoleQKNorm, forward.Role{Counts: counts}) }
