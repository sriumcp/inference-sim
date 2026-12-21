// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// SGLang's attention data-parallel gather and scatter around the MLP (layers/dp_attention.py,
// layers/layer_boundary/{prepare,exit,ops}.py@c4af57ff).

package coll

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// Aten is PyTorch's eager kernels' row (the engine's alias of it, forward.Lowerer.Aliases), which
// zero-fills the gather buffer and copies rows in and out of it.
var Aten = [2]string{"pytorch", "aten"}

// ccCopy is the CUDA-core work per element of a copy or fill.
const ccCopy = 1

// copyRows is one streaming launch over rows x width bf16 elements: read rd elements, write them.
func copyRows(row facts.RowID, elems, rd int64, flags uint32) op.Problem {
	return op.Problem{Row: row, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{
		M: elems, N: rd * actBytes, K: elems * actBytes, Batch: ccCopy, Flags: flags}}}
}

// sumLen is whether a step gathers in SGLang's SUM_LEN mode: the decode capture's mode while the
// summed buffer fits the custom all-reduce (DpPaddingMode.get_default_mode_in_cuda_graph and
// _decode_sum_len_fits_custom_all_reduce, dp_attention.py:208-249), an eager step's, and the logits'
// (logits_processor.py:478); an extend step replaying the prefill graph runs MAX_LEN
// (forward_batch_info.py:1810-1838), stated by its piecewise launch.
func sumLen(l *plan.LoweredLayer, c *op.Counts) bool {
	return l.Shape.M == 1 || c.Launch != plan.LaunchPiecewise
}

// dpEntry checks a gather or scatter entry.
func dpEntry(l *plan.LoweredLayer) (n int, err error) {
	n = group(l)
	if l.Shape.N <= 0 || n < 2 {
		return 0, fmt.Errorf("layer 5 (operators): %s entry (layer %d): hidden %d over %d ranks", l.Role, l.Layer, l.Shape.N, n)
	}
	return n, nil
}

// dpGather is plan.RoleDPGather: in SUM_LEN, a zero-filled buffer of the group's rows, this rank's
// rows copied in, and one tensor-parallel all-reduce of it (_dp_gather_via_all_reduce,
// dp_attention.py:662-709); in MAX_LEN, one all_gather_into_tensor of the group's rows, n equal
// parts (dp_attention.py:728, pynccl).
func dpGather(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n, err := dpEntry(l)
	if err != nil {
		return dst, err
	}
	h, gf := int64(l.Shape.N), forward.GraphFlag(l, c.Launch)
	g := o.GatheredRows(c, n, l.Shape.M == 1)
	rows := int64(g.Padded)
	if !sumLen(l, c) {
		return append(dst, problem(o.Row(l), uniformRows(rows, n), h, n, gf|mcoll.FlagAllGather, l.Collective.CrossesNodes)), nil
	}
	at, err := o.RowFor(Aten[0], Aten[1])
	if err != nil {
		return dst, err
	}
	own := int64(c.Requests)
	if l.Shape.M != 1 {
		own = o.Padded(c)
	}
	return append(dst, copyRows(at, rows*h, 0, gf), copyRows(at, own*h, own*h, gf),
		problem(o.Row(l), rows, h, n, gf, l.Collective.CrossesNodes)), nil
}

// dpScatter is plan.RoleDPScatter: in SUM_LEN, the tensor-parallel all-reduce of the group's rows
// and the copy of this rank's rows out of them (layer_boundary/ops.py:355-358; dp_scatter,
// dp_attention.py:1076); in MAX_LEN, one reduce_scatter_tensor of the group's rows, the total send
// buffer (layer_boundary/exit.py:76-95, dp_attention.py:1135-1136). The logits' scatter is the
// copy alone: the gathered logits are already whole on every rank (logits_processor.py:1607-1620).
func dpScatter(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n, err := dpEntry(l)
	if err != nil {
		return dst, err
	}
	h, gf := int64(l.Shape.N), forward.GraphFlag(l, c.Launch)
	g := o.GatheredRows(c, n, l.Shape.M == 1)
	rows := int64(g.Padded)
	if !sumLen(l, c) {
		return append(dst, problem(o.Row(l), uniformRows(rows, n), h, n, gf|mcoll.FlagReduceScatter, l.Collective.CrossesNodes)), nil
	}
	at, err := o.RowFor(Aten[0], Aten[1])
	if err != nil {
		return dst, err
	}
	own := int64(c.Requests)
	if l.Shape.M != 1 {
		own = o.Padded(c)
		dst = append(dst, problem(o.Row(l), rows, h, n, gf, l.Collective.CrossesNodes))
	}
	return append(dst, copyRows(at, own*h, own*h, gf)), nil
}

func init() {
	forward.RegisterRole(plan.RoleDPGather, forward.Role{Counts: dpGather})
	forward.RegisterRole(plan.RoleDPScatter, forward.Role{Counts: dpScatter})
}
