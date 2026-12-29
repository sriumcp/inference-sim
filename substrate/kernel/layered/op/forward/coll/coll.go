// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Ports step/recipes/vllm-0.35.0.py _ar_norm_inductor, head_ops' embedding all-reduce and
// logits_all_gather at 3b3ffc97 (round 3, 88021c79a).

// Package coll is Layer 5 for the collective roles of a Forward: a hidden-state all-reduce with the
// following add+RMSNorm (plan.RoleAllReduceNorm), the logits all-gather (plan.RoleLogitsGather),
// and the embedding's all-reduce (AppendAllReduce, for the embedding role's package). Each
// problem is one collective problem in motif/coll's Shape convention; Layer 4 picks the kernel.
//
// Entry convention (Layer 6 emits):
//
//	RoleAllReduceNorm  one entry per all-reduce+norm (two per decoder layer); Shape.N the hidden
//	                   size; Collective.Group the tensor-parallel ranks (nil: one rank, the norm
//	                   alone); KernelImpl the row the all-reduce runs (FlashInfer's fusion row);
//	                   Shape.K the width of a short convolution the same kernel runs on the sum
//	                   (0: none).
//	RoleLogitsGather   Shape.N the full vocabulary; Collective.Group the ranks (nil or 1: no
//	                   problem); KernelImpl NCCL's ncclDevKernel all_gather row.
//	RoleAllGather      Shape.N the gathered width in bf16 elements; Collective.Group the ranks;
//	                   KernelImpl NCCL's all_gather row.
//	RoleReduceScatter  as RoleAllGather, the summed width; KernelImpl the reduce-scatter's row.
//
// Activations are bf16 (2 bytes per element), as round 3 lowers them.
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

const actBytes = 2 // bf16 activations

func group(l *plan.LoweredLayer) int {
	if l.Collective == nil {
		return 1
	}
	return l.Collective.Group
}

// problem is one collective problem: rows x width bf16 elements per rank over n ranks.
func problem(row facts.RowID, rows, width int64, n int, flags uint32, crosses bool) op.Problem {
	return op.Problem{Row: row, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemCollective, Shape: motif.Shape{
		M: rows, N: width, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: flags,
		Coll: motif.Collective{Group: int32(n), Bytes: rows * width * actBytes, CrossesNodes: crosses}}}}
}

// AppendAllReduce appends the all-reduce of tokens x hidden bf16 activations over n ranks
// (tensor_model_parallel_all_reduce) on row with the given motifs.FlagGraph bit: nothing for one
// rank. The embedding role calls it with its padded tokens (vocab_parallel_embedding.py:491).
func AppendAllReduce(dst []op.Problem, row facts.RowID, tokens, hidden int64, n int, graph uint32) []op.Problem {
	if n <= 1 {
		return dst
	}
	return append(dst, problem(row, tokens, hidden, n, graph, false))
}

// allReduceNorm is one entry's problem: the all-reduce of the padded tokens' hidden states and
// the add+RMSNorm after it (a group of one: the norm alone).
func allReduceNorm(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	if l.Shape.N <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): all-reduce+norm entry (layer %d) states hidden size %d", l.Layer, l.Shape.N)
	}
	crosses := l.Collective != nil && l.Collective.CrossesNodes
	f := forward.GraphFlag(l, c.Launch) | mcoll.FlagNorm
	p := problem(o.Row(l), o.Padded(c), int64(l.Shape.N), group(l), f, crosses)
	if l.Shape.M > 0 { // shapeflag.HandsOverRows
		p.Desc.Shape.Batch, p.Desc.Shape.Groups = int64(l.Shape.M), int64(max(l.Shape.KVHeads, 1))
	}
	p.Desc.Shape.K = int64(l.Shape.K)
	return append(dst, p), nil
}

// logitsGather is the all-gather of the sampled rows' logits over the full vocabulary
// (logits_processor.py:126-137): one row per request (no drafts).
func logitsGather(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n := group(l)
	if n <= 1 || c.Requests == 0 { // a drafter's pass over a prompt's middle samples nothing
		return dst, nil
	}
	if l.Shape.N <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): logits gather entry states vocabulary %d", l.Shape.N)
	}
	f := forward.GraphFlag(l, c.Launch) | mcoll.FlagAllGather
	return append(dst, problem(o.Row(l), int64(c.Requests), int64(l.Shape.N), n, f, l.Collective.CrossesNodes)), nil
}

// allGather is the all-gather of every token's row of Shape.N bf16-wide elements across the entry's group: the step's padded
// tokens, whatever it samples (a group of one: no problem).
func allGather(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n := group(l)
	if l.Shape.N <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): all-gather entry (layer %d) states width %d", l.Layer, l.Shape.N)
	}
	if n <= 1 {
		return dst, nil
	}
	f := forward.GraphFlag(l, c.Launch) | mcoll.FlagAllGather
	return append(dst, problem(o.Row(l), o.Padded(c), int64(l.Shape.N), n, f, l.Collective.CrossesNodes)), nil
}

// reduceScatter is the sum over the entry's group of every token's row of Shape.N bf16-wide elements, of which each rank keeps
// the rows of its share of the padded tokens, rounded up to equal shares (a group of one: no problem).
func reduceScatter(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	n := group(l)
	if l.Shape.N <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): reduce-scatter entry (layer %d) states width %d", l.Layer, l.Shape.N)
	}
	if n <= 1 {
		return dst, nil
	}
	f := forward.GraphFlag(l, c.Launch) | mcoll.FlagReduceScatter
	return append(dst, problem(o.Row(l), uniformRows(o.Padded(c), n), int64(l.Shape.N), n, f, l.Collective.CrossesNodes)), nil
}

func init() {
	forward.RegisterRole(plan.RoleReduceScatter, forward.Role{Counts: reduceScatter})
	forward.RegisterRole(plan.RoleAllGather, forward.Role{Counts: allGather})
	forward.RegisterRole(plan.RoleAllReduceNorm, forward.Role{Counts: allReduceNorm})
	forward.RegisterRole(plan.RoleLogitsGather, forward.Role{Counts: logitsGather})
}
