// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Ports round 3's dp_comm (step/shared.py, 88021c79a): vLLM's naive data-parallel expert dispatch
// and combine, MoEPrepareAndFinalizeNaiveDPEPModular (fused_moe/prepare_finalize/naive_dp_ep.py:112-208)
// over AgRsAll2AllManager (distributed/device_communicators/all2all.py:85-137), the all2all manager a
// data-parallel expert-parallel run selects on sm90 by default (the InferenceX DeepSeek-V4 DP8-EP server
// logs: "Using AgRsAll2AllManager", "Using MoEPrepareAndFinalizeNaiveDPEPModular").

package coll

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"

	mcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
)

// The routing tensors' element bytes: topk_weights fp32, topk_ids int32.
const routeBytes = 4

// depEntry checks a dispatch or combine entry: Shape.N the hidden size, Collective.Group the expert
// group's ranks (at least 2: one rank dispatches nothing).
func depEntry(l *plan.LoweredLayer) (n int, err error) {
	n = group(l)
	if l.Shape.N <= 0 || n < 2 {
		return 0, fmt.Errorf("layer 5 (operators): %s entry (layer %d): hidden %d over %d ranks", l.Role, l.Layer, l.Shape.N, n)
	}
	return n, nil
}

// moeDispatch is prepare's dispatch (all2all.py:85-123): one EP-group all_gatherv of the bf16 hidden
// states [T, H], the fp32 top-k weights [T, k] and the int32 top-k ids [T, k] (Shape.M the top-k).
// Symmetric memory is off (VLLM_USE_NCCL_SYMM_MEM default 0), so pynccl issues three ncclAllGather calls
// in one group (pynccl.py:199-221), each its own collective; their overlap inside the group is not
// modelled (round 3: guessed). Each gathers the group's tokens (Batch.GroupTokens), the all-gather's
// output (motif/coll's Bytes convention). An entry that states a Format gathers activations quantized to it before the
// dispatch (naive_dp_ep.py _quantize_and_setup_dispatch): the packed payload, and the block scales as a collective of their own.
func moeDispatch(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n, err := depEntry(l)
	if err != nil {
		return dst, err
	}
	if l.Shape.M <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): moe_dispatch entry (layer %d) states top_k %d", l.Layer, l.Shape.M)
	}
	tg := uniformRows(o.GroupTokens(c, n), n)
	f := forward.GraphFlag(l, c.Launch) | mcoll.FlagAllGather
	crosses := l.Collective.CrossesNodes
	// Widths in bf16 elements (coll's problem prices 2 bytes each): k fp32 or int32 values are 2k.
	k := int64(l.Shape.M) * routeBytes / actBytes
	hidden := int64(l.Shape.N)
	if q := l.Shape.Format; q.PayloadBits > 0 {
		hidden = hidden * int64(q.PayloadBits) / (8 * actBytes)
		if q.BlockElements > 0 && q.ScaleBits > 0 {
			scales := int64(l.Shape.N) / int64(q.BlockElements) * int64(q.ScaleBits) / (8 * actBytes)
			dst = append(dst, problem(o.Row(l), tg, scales, n, f, crosses))
		}
	}
	return append(dst,
		problem(o.Row(l), tg, hidden, n, f, crosses),
		problem(o.Row(l), tg, k, n, f, crosses),
		problem(o.Row(l), tg, k, n, f, crosses)), nil
}

// moeCombine is finalize's combine (all2all.py:125-137): one EP-group ncclReduceScatter of the experts'
// bf16 output over the group's tokens [tg, H], the total send buffer (motif/coll's Bytes convention for
// a reduce-scatter; round 3 dp·T·H·2); each rank keeps its own rows.
func moeCombine(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n, err := depEntry(l)
	if err != nil {
		return dst, err
	}
	f := forward.GraphFlag(l, c.Launch) | mcoll.FlagReduceScatter
	return append(dst, problem(o.Row(l), uniformRows(o.GroupTokens(c, n), n), int64(l.Shape.N), n, f, l.Collective.CrossesNodes)), nil
}

// uniformRows is the group's rows as NCCL moves them: n equal per-rank parts, each the largest rank's.
// The data-parallel lockstep pads every rank to the group's largest token count (v1/worker/dp_utils.py
// _post_process_dp_padding), so the parts are equal whenever the ranks pad alike; a group total that n
// does not divide (ranks unlike) is rounded up to n equal parts (round 3 prices uniform sizes).
func uniformRows(tg int64, n int) int64 {
	return (tg + int64(n) - 1) / int64(n) * int64(n)
}

func init() {
	forward.RegisterRole(plan.RoleMoEDispatch, forward.Role{Counts: moeDispatch})
	forward.RegisterRole(plan.RoleMoECombine, forward.Role{Counts: moeCombine})
}
