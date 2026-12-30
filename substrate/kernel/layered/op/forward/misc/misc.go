// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 5). The forward's streaming and bookkeeping
// operators, ported from round 3's pin recipe step/recipes/vllm-0.35.0.py (88021c79a): rotary
// (layers_gpt_oss "rope", :693), the KV write (_fa3_attention_ops kvw, :628-636), and the head's
// embedding gather, final norm, sampler and input preparation (head_ops, :1020-1100). The work
// counts are the recipe's; the vLLM sources they read are cited there at 3b3ffc97.

// Package misc registers the forward roles whose problems are streaming kernels.
package misc

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	fcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/coll"
)

// ew is one streaming elementwise problem: elems elements, rd and wr bytes, cc CUDA-core and sfu
// SFU operations per element (step/shared.py ew).
func ew(row facts.RowID, elems, rd, wr, cc, sfu int64, flags uint32) op.Problem {
	var p op.Problem
	p.Row = row
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: motif.Shape{M: elems, N: rd, K: wr, Batch: cc, Groups: sfu, Flags: flags}}
	return p
}

// bytes per element of the stored formats the roles read (bf16 activations, fp32 logits and
// norms' residual stream, int64 indices).
const (
	bf16 int64 = 2
	fp32 int64 = 4
	i64  int64 = 8
)

// Rotary: YaRN rotary embedding over q and k, compiled by Inductor (gpt_oss.py:116-131;
// compilation.py:1549-1562): Tg·(Hq+Hk)·D elements, reading them and a cos/sin row per token.
func rotary(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	t := o.Padded(c)
	n := t * int64(l.Shape.Heads+l.Shape.KVHeads) * int64(l.Shape.HeadDim)
	return append(dst, ew(o.Row(l), n, n*bf16+t*int64(l.Shape.HeadDim)*fp32, n*bf16, 4, 0, forward.GraphFlag(l, c.Launch))), nil
}

// KVWrite: reshape_and_cache_flash (csrc/cache_kernels.cu), the split op outside piecewise graphs
// (compilation.py:971-995): the step's tokens, unpadded. Outside a full graph the attention split
// ops' Python work rides on this launch (plan.HostActions.EagerAttention, per layer).
func kvWrite(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	var p op.Problem
	p.Row = o.Row(l)
	s := motif.Shape{M: int64(c.Tokens), Groups: int64(l.Shape.KVHeads), N: int64(l.Shape.HeadDim), K: int64(l.Shape.Format.PayloadBits / 8)}
	if full(l, c) {
		s.Flags = forward.GraphFlag(l, c.Launch)
	} else {
		e := o.Plan.HostActions.EagerAttention
		s.Batch, s.HostViews, s.HostFrames = int64(math.Round(e.Ops)), int64(math.Round(e.Views)), int64(math.Round(e.Frames))
	}
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: s}
	return append(dst, p), nil
}

// full is whether the attention split ops run inside the step's graph: only a full graph
// captures them (compilation.py:971-995).
func full(l *plan.LoweredLayer, c *op.Counts) bool { return !l.Eager && c.Launch == plan.LaunchGraph }

// Embedding: the vocab-parallel gather (vocab_parallel_embedding.py:472-491), Tg·H elements.
// Shape.N is the hidden size; over a tensor-parallel group (Collective) the all-reduce follows.
func embedding(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	t, h := o.Padded(c), int64(l.Shape.N)
	g := forward.GraphFlag(l, c.Launch)
	dst = append(dst, ew(o.Row(l), t*h, t*h*bf16+t*i64, t*h*bf16, 1, 0, g))
	if l.Collective == nil || l.Collective.Group <= 1 {
		return dst, nil
	}
	row, err := o.RowFor(customAR.Library, customAR.Variant)
	if err != nil {
		return dst, err
	}
	return fcoll.AppendAllReduce(dst, row, t, h, l.Collective.Group, g), nil
}

// customAR is the row the embedding's tensor-parallel all-reduce is dispatched from
// (tensor_model_parallel_all_reduce, vocab_parallel_embedding.py:491; vLLM's all-reduce backend
// choice, the vLLM engine's allreduce kernel table, picks the kernel by size).
var customAR = struct{ Library, Variant string }{"vllm-csrc", "_C.custom_all_reduce"}

// FinalNorm: the final fused add+RMSNorm, reading and writing x and the residual. Shape.N is the
// hidden size.
func finalNorm(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	t, h := o.Padded(c), int64(l.Shape.N)
	return append(dst, ew(o.Row(l), t*h, t*h*fp32, t*h*fp32, 5, 0, forward.GraphFlag(l, c.Launch))), nil
}

// Sampler: MRV2 sample_tokens with the Gumbel sampler (sampler.py:225-355; gumbel.py:393-480;
// model_runner.py:2428), always eager. Shape.N is the full vocabulary (the logits are gathered);
// the rows are the requests (no speculative decoding).
//
// An entry on FlashInfer's fused top-k/top-p row (FISampler) is the path the plan's sampler states
// for requests whose top_k or top_p filter (layer 6, request_sampler; sampler.py:302-330,
// topk_topp_sampler.py:83-140@3b3ffc97): the fp32 copy, the temperature kernel when Shape.M is 1
// (states.py:108-119), FlashInfer's sampler over the rows and post_update; the streaming launches
// run on the Triton row (plan.ForwardRows). Round 3's head_ops (:1075-1085) runs the temperature
// kernel on every non-greedy path; the pin skips it at temperature 1.
func sampler(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	r, b := int64(c.Requests), int64(c.Requests)
	bv := r * int64(l.Shape.N)
	id := o.Row(l)
	if l.KernelImpl.Library == FISampler[0] && l.KernelImpl.Variant == FISampler[1] {
		tr, err := o.RowFor(tritonEW[0], tritonEW[1])
		if err != nil {
			return dst, err
		}
		dst = append(dst, ew(tr, bv, bv*bf16, bv*fp32, 1, 0, 0))
		if l.Shape.M == 1 {
			dst = append(dst, ew(tr, bv, bv*fp32, bv*fp32, 1, 0, 0))
		}
		var p op.Problem
		p.Row = id
		p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemReduction, Shape: motif.Shape{M: r, N: int64(l.Shape.N)}}
		return append(dst, p, ew(tr, b*postWords, b*postWords, b*postWords, 4, 0, 0)), nil
	}
	dst = append(dst, ew(id, bv, bv*bf16, bv*fp32, 1, 0, 0))
	if l.Shape.M == 1 { // the temperature kernel (states.py:108-119@3b3ffc97)
		dst = append(dst, ew(id, bv, bv*fp32, bv*fp32, 1, 0, 0))
	}
	return append(dst,
		ew(id, bv, bv*fp32, b*i64, 12, 2, 0),
		ew(id, b*gumbelBlocks, b*gumbelBlocks*i64, b*i64, 2, 0, 0),
		ew(id, b*postWords, b*postWords, b*postWords, 4, 0, 0)), nil
}

// greedySampler is plan.RoleGreedySampler: the logits cast to fp32 on the PyTorch row (Aten, or the
// engine's alias of it) and the argmax on the entry's row, both over B·V elements (Shape.N the full
// vocabulary, B the requests); eager or graphed as the entry states.
func greedySampler(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	if l.Shape.N <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): greedy sampler entry states vocabulary %d", l.Shape.N)
	}
	r, bv := int64(c.Requests), int64(c.Requests)*int64(l.Shape.N)
	at, err := o.RowFor(Aten[0], Aten[1])
	if err != nil {
		return dst, err
	}
	g := forward.GraphFlag(l, c.Launch)
	return append(dst, ew(at, bv, bv*bf16, bv*fp32, 1, 0, g), ew(o.Row(l), bv, bv*fp32, r*i64, 2, 0, g)), nil
}

// Aten is PyTorch's eager kernels' row, as the vLLM pin names it.
var Aten = [2]string{"pytorch", "aten"}

// FISampler is FlashInfer's fused top-k/top-p sampler row; tritonEW the row of the sampler's
// streaming launches.
var (
	FISampler = [2]string{"flashinfer", "top_k_top_p_sampling_from_logits"}
	tritonEW  = [2]string{"vllm-csrc", "triton.elementwise[jit]"}
)

// gumbelBlocks is the per-row partial maxima gumbel_combine reduces; postWords the bytes per row
// post_update touches (step/recipes/vllm-0.35.0.py:1074,1085).
const (
	gumbelBlocks int64 = 64
	postWords    int64 = 16
)

// PrepareInputs: the step's input preparation (model_runner.py:1491-1721; block_table.py:138-224),
// eager: the asynchronous host-to-device copy of B·64 + T·8 bytes, then three streaming kernels.
// The block-table rows per request are the recipe's guess (128).
func prepareInputs(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	b, t := int64(c.Requests), int64(c.Tokens)
	id := o.Row(l)
	var h op.Problem
	h.Row = o.Row(l)
	h.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemCopy, Shape: motif.Shape{M: b*h2dPerRequest + t*i64}}
	bt := b * blockTableRows
	return append(dst, h,
		ew(id, t, t*i64, t*2*i64, 4, 0, 0),
		ew(id, t, t*i64, t*i64, 2, 0, 0),
		ew(id, bt, bt*fp32, bt*fp32, 1, 0, 0)), nil
}

// speculativeGlue is plan.RoleSpeculativeGlue under asynchronous scheduling and greedy sampling, one eager launch after another
// (vLLM v0.25.1; the same calls from v0.20.0 to v0.27.0):
//
//   - a verify (v1/worker/gpu_model_runner.py): the last step's token and drafts are on the device, so their places are uploaded
//     and the ids gathered and scattered in (_prepare_input_ids), the positions follow the accepted counts
//     (_prepare_inputs), the logits' indices are uploaded and the drafts read back out (_calc_spec_decode_metadata). The
//     rejection sampler (v1/sample/rejection_sampler.py) splits the logits, samples the two parts apart and accepts;
//   - the drafter's passes (v1/spec_decode/llm_base_proposer.py propose): the first takes the accepted token, shifts the ids and
//     copies positions, hidden rows and slots into the proposer's buffers, then picks each request's row; a later one steps
//     its buffers on.
func speculativeGlue(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	b, t, v, id := int64(c.Requests), int64(c.Tokens), int64(l.Shape.N), o.Row(l)
	upload := func(n int64) {
		var p op.Problem
		p.Row, p.Desc = id, dispatch.ProblemDesc{Kind: dispatch.ProblemCopy, Shape: motif.Shape{M: n}}
		dst = append(dst, p)
	}
	kernel := func(launches int, elems, width int64) { // each reads and writes elems values of width bytes
		for range launches {
			dst = append(dst, ew(id, elems, elems*width, elems*width, 1, 0, 0))
		}
	}
	switch l.Shape.M {
	case shapeflag.GlueVerify:
		rows := int64(c.SampledRows)
		drafts := rows - b
		if drafts <= 0 { // a prompt chunk, or a step whose requests had no drafts yet
			return dst, nil
		}
		upload(b * i64) // the last tokens' places, here and in the last step
		upload(b * i64)
		kernel(2, b, i64)
		upload(drafts * i64) // the drafts'
		upload(drafts * i64)
		kernel(3, drafts, i64)
		upload(b * i64) // the positions
		upload(b * i64)
		upload(t * i64)
		kernel(1, t, i64)
		for _, n := range [5]int64{b, b, rows, drafts, b} { // the logits' indices and the counts before each request
			upload(n * i64)
		}
		kernel(1, rows, i64)
		kernel(2, drafts, i64)
		dst = append(dst, ew(id, b*v, b*v*bf16, b*v*bf16, 1, 0, 0), ew(id, drafts*v, drafts*v*bf16, drafts*v*bf16, 1, 0, 0)) // the split
		dst = append(dst, ew(id, drafts*v, drafts*v*fp32, drafts*v*fp32, 1, 0, 0))                                           // the clone
		kernel(2, b, i64)                                                                                                    // the second part's cast and argmax, whose rows the sampler's entry already counts
		kernel(2, rows, i64)                                                                                                 // the output's fill, and the acceptance
	case shapeflag.GlueDraft:
		k := int64(l.Shape.K)
		if c.Pass > 1 {
			kernel(3, b, i64) // the ids' cast and copy, and the kernel that steps positions, slots and lengths
			return dst, nil
		}
		upload(b * i64)
		kernel(2, b, i64) // the accepted token and the rejected count
		kernel(1, t, i64) // the ids moved by one, and the accepted token put behind them
		kernel(1, b, i64)
		kernel(2, t, i64)                                                                           // positions and slots
		kernel(2, b, i64)                                                                           // the slots' padding, and the lengths less what was rejected
		dst = append(dst, ew(id, b*k/bf16, b*k, b*k, 1, 0, 0), ew(id, b*k/bf16, b*k, b*k, 1, 0, 0)) // each request's row, for the head and the next pass
		kernel(2, b, i64)                                                                           // its position, and the drafts stacked
	default:
		return dst, fmt.Errorf("layer 5 (operators): speculative glue entry names no side of the step (%d)", l.Shape.M)
	}
	return dst, nil
}

// h2dPerRequest is the staged input bytes per request; blockTableRows the block-table entries
// gathered per request (guessed; step/recipes/vllm-0.35.0.py:1093,1097).
const (
	h2dPerRequest  int64 = 64
	blockTableRows int64 = 128
)

// Host: the step's host actions outside any launch (plan.HostActions), as the pin recipe composes
// them (step/recipes/vllm-0.35.0.py compose and host_terms, :1173-1220): one driver call per
// CUDA-graph replay (a full graph 1, a piecewise one Pieces, eager none), the torch.compile glue
// of every piece unless the step is one full graph, and the scheduler's chain on the step's host
// channel; the previous step's output processing on the update channel. Under a synchronous
// scheduler the device waits for both (EngineCore.step: schedule, execute, update in one loop), so
// the chain and the step's own update run in series with it and only the replays overlap the device.
func host(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	a := &o.Plan.HostActions
	if *a == (plan.HostActions{}) {
		return dst, fmt.Errorf("layer 5 (operators): the plan states no host actions")
	}
	b := float64(c.Requests)
	step := a.Chain
	step = step.Add(a.ChainPerRequest.Scale(b))
	var replays int64
	switch c.Launch {
	case plan.LaunchGraph:
		replays = 1
	case plan.LaunchPiecewise:
		replays = int64(a.Pieces)
	}
	if c.Launch != plan.LaunchGraph {
		step = step.Add(a.PieceGlue.Scale(float64(a.Pieces)))
	}
	upd := a.Update
	upd = upd.Add(a.UpdatePerRequest.Scale(b))
	row := o.Row(l)
	if !a.Async {
		return append(dst, hostProblem(row, plan.HostCount{}, replays, motif.HostStep), hostProblem(row, step.Add(upd), 0, motif.HostSerial)), nil
	}
	return append(dst, hostProblem(row, step, replays, motif.HostStep), hostProblem(row, upd, 0, motif.HostUpdate)), nil
}

func hostProblem(row facts.RowID, n plan.HostCount, replays, channel int64) op.Problem {
	var p op.Problem
	p.Row = row
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemNone, Shape: motif.Shape{M: int64(math.Round(n.Ops)), HostViews: int64(math.Round(n.Views)),
		HostFrames: int64(math.Round(n.Frames)), N: replays, Groups: channel}}
	return p
}

// hostGather is a lookup in a table held in host memory: one kernel that reads the rows of every token over the host link
// and writes them to GPU memory.
func hostGather(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	rows, bytes := int64(l.Shape.N), int64(l.Shape.K)
	if rows <= 0 || bytes <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): host gather entry (layer %d): %d rows a token of %d bytes", l.Layer, rows, bytes)
	}
	var p op.Problem
	p.Row = o.Row(l)
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemCopy, Shape: motif.Shape{M: o.Padded(c) * rows * bytes, Flags: forward.GraphFlag(l, c.Launch)}}
	return append(dst, p), nil
}

func init() {
	forward.RegisterRole(plan.RoleHostGather, forward.Role{Counts: hostGather})
	forward.RegisterRole(plan.RoleHost, forward.Role{Counts: host})
	forward.RegisterRole(plan.RoleRotary, forward.Role{Counts: rotary})
	forward.RegisterRole(plan.RoleKVWrite, forward.Role{Counts: kvWrite})
	forward.RegisterRole(plan.RoleEmbedding, forward.Role{Counts: embedding})
	forward.RegisterRole(plan.RoleFinalNorm, forward.Role{Counts: finalNorm})
	forward.RegisterRole(plan.RoleSampler, forward.Role{Counts: sampler})
	forward.RegisterRole(plan.RoleGreedySampler, forward.Role{Counts: greedySampler})
	forward.RegisterRole(plan.RolePrepareInputs, forward.Role{Counts: prepareInputs})
	forward.RegisterRole(plan.RoleSpeculativeGlue, forward.Role{Counts: speculativeGlue})
}
