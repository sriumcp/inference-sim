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

// AlwaysAligned, in a Triton experts entry's Shape.HeadDim, is SGLang's launch sequence: the blocks are aligned at every
// size (no naive assignment, _prepare_fused_moe_run, fused_moe_triton/fused_moe.py:387@v0.5.12), the activation and the
// quantization are two launches, and under expert parallelism the activation skips other ranks' rows (silu_and_mul's
// expert_ids, fused_moe.py:596-606).
const AlwaysAligned = 2

// AlwaysAlignedUntuned is AlwaysAligned on a device the engine has no tuned config file for.
const AlwaysAlignedUntuned = 3

// SummedInDown, added to either, is --enable-fused-moe-sum-all-reduce above two experts a token: the second GEMM adds
// its rows into the output, which one launch zeroes before it, and no launch sums over top_k (SGLang
// moe_runner/triton_utils/fused_moe.py:662-670,952-954,1053-1060 and fused_moe_triton_kernels.py:692-698@c4af57ff).
const SummedInDown = 4

// summedAbove is the experts a token above which SGLang sums in the second GEMM.
const summedAbove = 2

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
// Where the ranks of one tensor-parallel group split the experts (KVHeads the width, Heads as the role's, HeadDim
// AlwaysAligned), every rank routes and quantizes every token and runs its own experts' rows; the engine's activation
// skips the rows of other ranks' experts, and the second quantization and the top-k sum run over all rows.
//
// Over bf16 weights (SGLang's sequence only, _fused_moe_kernel_sequence@v0.5.11 with use_fp8_w8a8 false) nothing is quantized:
// the routing, the alignment, the two GEMMs with the activation between them, and the sum.
//
// The streaming kernels (the quantizations, the activation, moe_sum) are elementwise problems priced by the
// shared elementwise convention. Gated SiLU only; the intermediate and hidden sizes must be multiples of the
// block edge (no TP-shard padding, oracle/fp8.py pad_tp_shard_to_weight_blocks, is lowered).
func triton(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, t, k, n, h, e int64, g uint32, dst []op.Problem) ([]op.Problem, error) {
	edge, in := edgeOf(l.Shape.Format), plan.DtypeFP8
	unquantized := l.Shape.Format == bf16Weight && l.Shape.HeadDim >= AlwaysAligned
	if unquantized {
		edge, in = 1, plan.DtypeBF16
	}
	if edge == 0 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d) on %s %s: weight format %+v has no lowering "+
			"(block-FP8 with a 32, 64 or 128 edge, and bf16 on SGLang's sequence)", l.Layer, TritonMoE.Library, TritonMoE.Variant, l.Shape.Format)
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
	rRoute, err := o.RowIn(l, Routing.Library, Routing.Variant)
	if err != nil {
		return dst, err
	}
	rAct, err := o.RowIn(l, Activation.Library, Activation.Variant)
	if err != nil {
		return dst, err
	}
	rQuant, err := o.RowIn(l, Quant.Library, Quant.Variant)
	if err != nil {
		return dst, err
	}
	var fused bool
	blk := mm.BlockFlags(edge)
	if unquantized {
		blk = 0
	}
	naive := t*k*naiveFactor <= e
	mode, summed := l.Shape.HeadDim, false
	if mode >= SummedInDown {
		mode, summed = mode-SummedInDown, k > summedAbove
	}
	switch mode {
	case 0:
	case ActQuantFused:
		fused = edge == 128
	case AlwaysAligned, AlwaysAlignedUntuned:
		naive = false
		if mode == AlwaysAlignedUntuned {
			blk |= mm.FlagUntuned
		}
	default:
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): activation-quant mode %d has no lowering", l.Layer, l.Shape.HeadDim)
	}
	row := o.Row(l)
	ep := max(int64(l.Shape.KVHeads), 1)
	if e%ep != 0 || !mm.EPWidthOK(ep) || ep > 1 && l.Shape.HeadDim < AlwaysAligned {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): %d experts over %d ranks are not lowered on %s", l.Layer, e, ep, TritonMoE.Variant)
	}
	tl := busiestRankTokens(c, t, k, ep)
	gemm := func(nn, kk int64, flags uint32) op.Problem {
		f := g | blk | flags | mm.EPFlags(ep)
		if naive {
			f |= mm.FlagNaive
		}
		return problem(row, dispatch.ProblemGroupedGEMM, motif.Shape{M: t, N: nn, K: kk, Batch: k, Groups: e, Spread: int64(l.Shape.Spread), Busy: tl,
			In: in, Out: plan.DtypeBF16, Flags: f})
	}
	// fp8 payload and one fp32 scale per group of edge elements
	quant := func(rows, width int64) op.Problem {
		return stream(rQuant, rows*width, rows*width*bf16, rows*width+rows*(width/edge)*4, 5, 0, g)
	}
	rows := t * k
	own := max(max(t, tl)*k/ep, 1) // the rank's own rows
	dst = append(dst,
		problem(rRoute, dispatch.ProblemReduction, motif.Shape{M: t, Batch: k, Groups: e, In: lb, Flags: g | rflag}))
	if !unquantized {
		dst = append(dst, quant(t, h))
	}
	if naive {
		rEw, err := o.RowIn(l, Elementwise.Library, Elementwise.Variant)
		if err != nil {
			return dst, err
		}
		// torch.full((1,), numel·BLOCK_SIZE_M, dtype int32): one 4-byte element written
		dst = append(dst, stream(rEw, 1, 0, 4, 0, 0, g))
	} else {
		scan := motif.Shape{M: t, N: n, Batch: k, Groups: e / ep, Flags: g | blk | mm.FlagTriton}
		if unquantized {
			scan.In = in
		}
		dst = append(dst, problem(rRoute, dispatch.ProblemScan, scan))
	}
	dst = append(dst, gemm(2*n, h, 0))
	if fused {
		// silu·mul then the group's amax, scale and fp8 conversion, one pass: the gate and up read,
		// the fp8 payload and one fp32 scale per group written
		dst = append(dst, stream(rAct, rows*n, rows*2*n*bf16, rows*n+rows*(n/edge)*4, 6+5, 2, g))
	} else {
		dst = append(dst, stream(rAct, own*n, own*2*n*bf16, own*n*bf16, 6, 2, g))
		if !unquantized {
			dst = append(dst, quant(rows, n))
		}
	}
	if summed {
		return append(dst, stream(rRoute, t*h, 0, t*h*bf16, 0, 0, g), gemm(h, n, mm.FlagDown)), nil
	}
	dst = append(dst,
		gemm(h, n, mm.FlagDown),
		stream(rRoute, t*h, rows*h*bf16, t*h*bf16, k, 0, g))
	return dst, nil
}
