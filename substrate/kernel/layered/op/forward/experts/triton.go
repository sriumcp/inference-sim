// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 5). Ports round 3's block-FP8 Triton MoE op (step/recipes/
// vllm-0.35.0.py layers_minimax_m2 "moe" through _moe_frame and breadth/lower_moe.py lower_triton, kernel_source
// vllm_fp8moe_triton_tritonexperts, at 88021c79a), re-cited at vLLM@3b3ffc97.

package experts

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// BlockFP8 is the stored format of block-FP8 weights with square scale blocks of edge x edge elements: an 8-bit
// payload and one fp32 scale per block (the checkpoint's [128, 128], or the edge refine_fp8_moe_block_shape
// refines it to, vllm/model_executor/layers/fused_moe/oracle/fp8.py:317-344@3b3ffc97).
func BlockFP8(edge int) units.QuantFormat {
	return units.QuantFormat{PayloadBits: 8, ScaleBits: 32, BlockElements: edge * edge}
}

// FP8Block128 is BlockFP8(128), the checkpoint format (fp8_w8a8, block_shape [128, 128]).
var FP8Block128 = BlockFP8(128)

// The router scoring functions a Triton experts entry states in Shape.Heads (the plan has no field for it).
const (
	// ScoringSoftmax: topk_softmax (FusedTopKRouter).
	ScoringSoftmax = 0
	// ScoringSigmoidBias: topk_sigmoid with a score-correction bias (fused_topk_bias,
	// router/fused_topk_bias_router.py:144-236@3b3ffc97), over fp32 router logits (MiniMax-M2's fp32 gate).
	ScoringSigmoidBias = 1
)

// naiveFactor is _prepare_expert_assignment's sparsity margin (fused_moe.py:1787-1797@3b3ffc97): with no expert
// map, weights in device memory, a discrete GPU and not wNa16, naive block assignment runs when
// tokens·top_k·4 <= experts.
const naiveFactor = 4

// ActQuantFused, in a Triton experts entry's Shape.HeadDim, states that DeepGEMM's E8M0 scales are not in
// use (is_deep_gemm_e8m0_used false, utils/deep_gemm.py:196-217@3b3ffc97), so a gated SiLU over 128-edge
// blocks runs the fused silu_and_mul_per_block_quant (triton_moe.py:661-673); 0 is the default env (E8M0
// in use: silu_and_mul, then the quantization).
const ActQuantFused = 1

// edgeOf is the square block edge of a BlockFP8 format, 0 if f is none.
func edgeOf(f units.QuantFormat) int64 {
	for _, e := range []int{32, 64, 128} {
		if f == BlockFP8(e) {
			return int64(e)
		}
	}
	return 0
}

// triton is TritonExperts at the pin (moe_backend triton, expert-parallel size 1), with the no-EP prepare and
// finalize (vllm/model_executor/layers/fused_moe/experts/triton_moe.py:316-836):
//
//   - the router's top-k on vllm-csrc _moe_C.routing (topk_softmax, or topk_sigmoid with bias by Shape.Heads);
//   - the input's per-token-group fp8 quantization, groups of the block's K edge (moe_kernel_quantize_input ->
//     per_token_group_quant_fp8 -> torch.ops._C.per_token_group_fp8_quant, quantization/utils/fp8_utils.py:
//     659-740), row vllm-csrc _C.per_token_group_fp8_quant;
//   - moe_align_block_size on the routing row, or under naive block assignment the one-element
//     torch.full of num_tokens_post_padded on the aten row (fused_moe.py:1798-1808);
//   - fused_moe_kernel w13 (N 2·intermediate, K hidden), row vllm-csrc triton.moe[jit];
//   - silu_and_mul over the token-expert rows (row vllm-csrc _C.act_and_mul) then their per-token-group
//     quantization: the unfused branch, taken when DeepGEMM's E8M0 scales are in use (triton_moe.py:695-722;
//     is_deep_gemm_e8m0_used, utils/deep_gemm.py:196-217, VLLM_USE_DEEP_GEMM and _E8M0 default 1, envs.py:
//     218-220); when they are not (Shape.HeadDim ActQuantFused, the engine's lowering reads the env) and the
//     block is 128, the one fused ops.silu_and_mul_per_block_quant (triton_moe.py:661-673,
//     csrc/quantization/fused_kernels/fused_silu_mul_block_quant.cu, a vllm::silu_and_mul kernel of the
//     _C.act_and_mul row);
//   - fused_moe_kernel w2 (N hidden, K intermediate, top_k 1 over the rows);
//   - ops.moe_sum over top_k (triton_moe.py:824-836, csrc/moe/moe_align_sum_kernels.cu:830), routing row.
//
// The streaming kernels (the quantizations, the activation, moe_sum) are elementwise problems priced by the
// shared elementwise convention. Gated SiLU only; the intermediate and hidden sizes must be multiples of the
// block edge (no TP-shard padding, oracle/fp8.py pad_tp_shard_to_weight_blocks, is lowered).
func triton(o *forward.Lowerer, l *plan.LoweredLayer, t, k, n, h, e int64, g uint32, dst []op.Problem) ([]op.Problem, error) {
	edge := edgeOf(l.Shape.Format)
	if edge == 0 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d) on %s %s: weight format %+v has no lowering "+
			"(block-FP8 with a 32, 64 or 128 edge only)", l.Layer, TritonMoE.Library, TritonMoE.Variant, l.Shape.Format)
	}
	if n%edge != 0 || h%edge != 0 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): intermediate %d or hidden %d is not a multiple "+
			"of the %d-element scale block; the TP-shard padding is not lowered", l.Layer, n, h, edge)
	}
	var lb plan.Dtype
	var rflag uint32
	switch l.Shape.Heads {
	case ScoringSoftmax:
	case ScoringSigmoidBias:
		lb, rflag = plan.DtypeFP32, mm.FlagBias
	default:
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): router scoring %d has no lowering", l.Layer, l.Shape.Heads)
	}
	rRoute, err := o.RowFor(Routing.Library, Routing.Variant)
	if err != nil {
		return dst, err
	}
	rAct, err := o.RowFor(Activation.Library, Activation.Variant)
	if err != nil {
		return dst, err
	}
	rQuant, err := o.RowFor(Quant.Library, Quant.Variant)
	if err != nil {
		return dst, err
	}
	var fused bool
	switch l.Shape.HeadDim {
	case 0:
	case ActQuantFused:
		fused = edge == 128
	default:
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): activation-quant mode %d has no lowering", l.Layer, l.Shape.HeadDim)
	}
	row := o.Row(l)
	blk := mm.BlockFlags(edge)
	naive := t*k*naiveFactor <= e
	gemm := func(nn, kk int64, flags uint32) op.Problem {
		f := g | blk | flags
		if naive {
			f |= mm.FlagNaive
		}
		return problem(row, dispatch.ProblemGroupedGEMM, motif.Shape{M: t, N: nn, K: kk, Batch: k, Groups: e, Spread: int64(l.Shape.Spread),
			In: plan.DtypeFP8, Out: plan.DtypeBF16, Flags: f})
	}
	// fp8 payload and one fp32 scale per group of edge elements
	quant := func(rows, width int64) op.Problem {
		return stream(rQuant, rows*width, rows*width*bf16, rows*width+rows*(width/edge)*4, 5, 0, g)
	}
	rows := t * k
	dst = append(dst,
		problem(rRoute, dispatch.ProblemReduction, motif.Shape{M: t, Batch: k, Groups: e, In: lb, Flags: g | rflag}),
		quant(t, h))
	if naive {
		rEw, err := o.RowFor(Elementwise.Library, Elementwise.Variant)
		if err != nil {
			return dst, err
		}
		// torch.full((1,), numel·BLOCK_SIZE_M, dtype int32): one 4-byte element written
		dst = append(dst, stream(rEw, 1, 0, 4, 0, 0, g))
	} else {
		dst = append(dst, problem(rRoute, dispatch.ProblemScan, motif.Shape{M: t, N: n, Batch: k, Groups: e, Flags: g | blk | mm.FlagTriton}))
	}
	dst = append(dst, gemm(2*n, h, 0))
	if fused {
		// silu·mul then the group's amax, scale and fp8 conversion, one pass: the gate and up read,
		// the fp8 payload and one fp32 scale per group written
		dst = append(dst, stream(rAct, rows*n, rows*2*n*bf16, rows*n+rows*(n/edge)*4, 6+5, 2, g))
	} else {
		dst = append(dst,
			stream(rAct, rows*n, rows*2*n*bf16, rows*n*bf16, 6, 2, g),
			quant(rows, n))
	}
	dst = append(dst,
		gemm(h, n, mm.FlagDown),
		stream(rRoute, t*h, rows*h*bf16, t*h*bf16, k, 0, g))
	return dst, nil
}
