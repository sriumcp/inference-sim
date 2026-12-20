// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 5). Ports round 3's gpt-oss MoE op (step/recipes/
// vllm-0.35.0.py layers_gpt_oss "moe" through _moe_frame and breadth/lower_moe.py lower_oai; and
// step/recipes/_vdiff.py layers_gpt_oss MARLIN branch through lower_marlin, at 88021c79a), re-cited at
// vLLM@3b3ffc97.

// Package experts registers the experts role (plan.RoleExperts): a routed MoE layer's routing,
// grouped GEMMs and reduction. The plan's entry names the grouped GEMM's row, which selects the
// backend's launch sequence:
//
//   - triton_kernels matmul_ogs[jit] (vLLM OAITritonMxfp4ExpertsMonolithic, oracle/mxfp4.py:460-498):
//     the routing sequence, matmul_ogs w13 and w2, the top-k reduction, all on that row;
//   - vllm-csrc _moe_C.moe_wna16_marlin_gemm[ptx-jit] (MarlinExperts, moe_backend marlin,
//     oracle/mxfp4.py:434): the hidden pad, topk_softmax and moe_align_block_size (row vllm-csrc
//     _moe_C.routing), Marlin w13, the activation (vllm-csrc _C.act_and_mul), Marlin w2, the top-k
//     sum and the output slice (pytorch aten);
//   - vllm-csrc triton.moe[jit] (TritonExperts, moe_backend triton, block-FP8 weights): see triton.go;
//   - flashinfer cutlass_fused_moe (FlashInferExperts, block-FP8 weights under expert parallelism): see ficutlass.go.
//
// Entry Shape: M top_k, N the per-rank intermediate size (the model's, I / expert tensor-parallel
// size), K the hidden size, Experts the experts, Format the weight's stored format. The backend's
// padding of N and K is applied here (vllm/model_executor/layers/fused_moe/oracle/mxfp4.py:974-1058
// mxfp4_round_up_hidden_size_and_intermediate_size). One rank, no expert parallelism.
package experts

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// The rows the experts role names: the entry's grouped GEMM (one of the two backends) and the rows
// the Marlin sequence's other launches run, which the plan lists in ForwardRows.
var (
	OAI         = Row{"triton_kernels", "matmul_ogs[jit]"}
	Marlin      = Row{"vllm-csrc", "_moe_C.moe_wna16_marlin_gemm[ptx-jit]"}
	Routing     = Row{"vllm-csrc", "_moe_C.routing"}
	Activation  = Row{"vllm-csrc", "_C.act_and_mul"}
	Elementwise = Row{"pytorch", "aten"}
	// TritonMoE is vLLM's Triton fused_moe_kernel (TritonExperts, triton.go); Quant the per-token-group
	// activation quantization its block-FP8 path runs.
	TritonMoE = Row{"vllm-csrc", "triton.moe[jit]"}
	Quant     = Row{"vllm-csrc", "_C.per_token_group_fp8_quant"}
	// Humming is the Humming kernels' row (HummingIndexedExperts: a compressed-tensors WNA16 MoE on
	// compute capability 9.0, fused_moe/oracle/int_wna16.py:165-187 and quantization/utils/humming/
	// priority.py:11-49@3b3ffc97); its launch sequence is Marlin's (round 3, step/recipes/_arch_kimi.py:
	// 20-27: align, w13, activation, w2, sum; Layer 4 prices the GEMMs with Marlin's configuration).
	Humming = Row{"humming-kernels", "humming[jit]"}
)

// Int4G32 is the compressed-tensors int4 weight with one bf16 scale per 32 elements (Kimi-K2.5's
// routed experts, quantization_config group_size 32).
var Int4G32 = units.QuantFormat{PayloadBits: 4, ScaleBits: 16, BlockElements: 32}

// RouterGrouped is the entry's Shape.Heads for the grouped top-k router (use_grouped_topk,
// GroupedTopKRouter, fused_moe/router/router_factory.py:172-215@3b3ffc97); 0 is topk_softmax and 1
// sigmoid with a correction bias (triton.go).
const RouterGrouped = 2

// Row is a kernel row's library and variant.
type Row struct{ Library, Variant string }

// MXFP4 is the stored format the role lowers: 4-bit payload, an 8-bit scale per 32 elements.
var MXFP4 = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 32}

const bf16 = 2

func init() {
	forward.RegisterRole(plan.RoleExperts, forward.Role{Counts: counts})
}

func roundUp(x, m int64) int64 { return (x + m - 1) / m * m }

// problem is one problem on row of kind with shape s.
func problem(row facts.RowID, kind dispatch.ProblemKind, s motif.Shape) op.Problem {
	var p op.Problem
	p.Row = row
	p.Desc = dispatch.ProblemDesc{Kind: kind, Shape: s}
	return p
}

// stream is a streaming elementwise problem (the elementwise convention: M elements, N bytes read,
// K written, Batch CUDA-core and Groups SFU operations per element).
func stream(row facts.RowID, elems, rd, wr, cc, sfu int64, flags uint32) op.Problem {
	return problem(row, dispatch.ProblemElementwise, motif.Shape{M: elems, N: rd, K: wr, Batch: cc, Groups: sfu, Flags: flags})
}

func counts(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	k, n, h, e := int64(l.Shape.M), int64(l.Shape.N), int64(l.Shape.K), int64(l.Shape.Experts)
	if k <= 0 || n <= 0 || h <= 0 || e <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): top_k %d, intermediate %d, hidden %d, experts %d", l.Layer, k, n, h, e)
	}
	t := max(o.Padded(c), 1)
	g := forward.GraphFlag(l, c.Launch)
	switch (Row{l.KernelImpl.Library, l.KernelImpl.Variant}) {
	case TritonMoE:
		return triton(o, l, t, k, n, h, e, g, dst)
	case FICutlass:
		return ficutlass(o, l, c, t, k, n, h, e, g, dst)
	}
	if c.ExpertRankTokens > 0 {
		// Only an expert-parallel backend has a busiest rank; the others run every expert on every rank.
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d) on %s %s runs one rank and does not read "+
			"the batch's drawn expert load (%d rows)", l.Layer, l.KernelImpl.Library, l.KernelImpl.Variant, c.ExpertRankTokens)
	}
	in, wflags := plan.DtypeMXFP4, uint32(0)
	switch l.Shape.Format {
	case MXFP4:
	case Int4G32:
		in, wflags = plan.DtypeINT4, mm.FlagScaleG32
	default:
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): weight format %+v has no lowering (MXFP4, int4 group 32)", l.Layer, l.Shape.Format)
	}
	gemm := func(row facts.RowID, nn, kk int64, down bool) op.Problem {
		s := motif.Shape{M: t, N: nn, K: kk, Batch: k, Groups: e, In: in, Out: plan.DtypeBF16, Flags: g | wflags}
		if down {
			s.Flags |= mm.FlagDown
		}
		return problem(row, dispatch.ProblemGroupedGEMM, s)
	}
	switch (Row{l.KernelImpl.Library, l.KernelImpl.Variant}) {
	case OAI:
		// TRITON (OAI) on CUDA: intermediate round_up 64, hidden unpadded (oracle/mxfp4.py:1056-1057).
		ip := roundUp(n, 64)
		row := o.Row(l)
		route := motif.Shape{M: t, Batch: k, Groups: e, Flags: g}
		dst = append(dst, problem(row, dispatch.ProblemScan, route),
			gemm(row, 2*ip, h, false), gemm(row, h, ip, true),
			problem(row, dispatch.ProblemReduction, motif.Shape{M: t, N: h, Batch: k, Flags: g}))
		return dst, nil
	case Marlin, Humming:
		if in == plan.DtypeMXFP4 && (Row{l.KernelImpl.Library, l.KernelImpl.Variant}) == Humming {
			return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): the Humming row is lowered for WNA16 weights", l.Layer)
		}
		return marlin(o, l, t, k, n, h, e, g, gemm, dst)
	}
	return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d) names row %s %s, which no expert lowering runs",
		l.Layer, l.KernelImpl.Library, l.KernelImpl.Variant)
}

// marlin is MarlinExperts at the pin: MARLIN pads the intermediate to 128 and the hidden to 256 on
// CUDA (oracle/mxfp4.py:1002-1007); round 3's _vdiff.py prices the hidden pad and the output slice
// as one streaming copy each (guessed). fused_marlin_moe (experts/marlin_moe.py:309-369): block size,
// moe_align_block_size, w13 (top_k = k), the activation over M·k rows (swigluoai_and_mul,
// fused_moe/activation.py:92,381), w2 (M·k rows, top_k 1) and torch.sum over k (no expert map).
func marlin(o *forward.Lowerer, l *plan.LoweredLayer, t, k, n, h, e int64, g uint32,
	gemm func(facts.RowID, int64, int64, bool) op.Problem, dst []op.Problem) ([]op.Problem, error) {
	ip, hp := roundUp(n, 128), roundUp(h, 256)
	if l.Shape.Format != MXFP4 {
		ip, hp = n, h // the MXFP4 oracle's padding; a WNA16 weight is used as stored
	}
	rRoute, err := o.RowFor(Routing.Library, Routing.Variant)
	if err != nil {
		return dst, err
	}
	rAct, err := o.RowFor(Activation.Library, Activation.Variant)
	if err != nil {
		return dst, err
	}
	rEw, err := o.RowFor(Elementwise.Library, Elementwise.Variant)
	if err != nil {
		return dst, err
	}
	row := o.Row(l)
	if hp != h {
		dst = append(dst, stream(rEw, t*hp, t*h*bf16, t*hp*bf16, 0, 0, g))
	}
	route := motif.Shape{M: t, Batch: k, Groups: e, Flags: g}
	if l.Shape.Heads == RouterGrouped {
		route.Flags |= mm.FlagGroupedTopk
	}
	rows := t * k
	dst = append(dst,
		problem(rRoute, dispatch.ProblemReduction, route),
		problem(rRoute, dispatch.ProblemScan, route),
		gemm(row, 2*ip, hp, false),
		stream(rAct, rows*ip, rows*2*ip*bf16, rows*ip*bf16, 6, 2, g),
		gemm(row, hp, ip, true),
		stream(rEw, t*hp, rows*hp*bf16, t*hp*bf16, k, 0, g))
	if hp != h {
		dst = append(dst, stream(rEw, t*h, t*hp*bf16, t*h*bf16, 0, 0, g))
	}
	return dst, nil
}
