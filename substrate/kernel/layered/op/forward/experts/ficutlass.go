// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 5). Ports round 3's block-FP8 FlashInfer CUTLASS MoE op
// (step/recipes/vllm-0.35.0.py layers_minimax_m2 "moe" at ep > 1 through _moe_frame and breadth/lower_moe.py
// lower_cutlass, kernel_source vllm_fp8moe_flashinfer_cutlass_flashinferexperts, at 88021c79a), re-cited at
// vLLM@3b3ffc97 and FlashInfer 0.7.6.post1.

package experts

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// FICutlass is FlashInfer's CUTLASS fused MoE (vLLM FlashInferExperts, experts/flashinfer_cutlass_moe.py:282-425):
// the backend vLLM selects for block-FP8 experts on Hopper under expert parallelism (fused_moe/oracle/fp8.py:
// 128-138@3b3ffc97, "prefer Triton for TP and FI CUTLASS for EP").
var FICutlass = Row{"flashinfer", "cutlass_fused_moe"}

// ficutlass is FlashInferExperts with DeepSeek block-scale weights (use_deepseek_fp8_block_scale =
// quant_config.is_block_quantized, flashinfer_cutlass_moe.py:134), data parallelism 1: no all-to-all
// (fused_moe/config.py:1093-1096 use_all2all_kernels needs dp > 1, pcp > 1 or sequence parallelism), so every
// rank routes every token and runs its local experts; the tensor-parallel all-reduce of the output stays
// outside the experts (the layer's AR + norm entries):
//
//   - the router's top-k on vllm-csrc _moe_C.routing (topk_softmax, or topk_sigmoid with bias by Shape.Heads);
//   - flashinfer_cutlass_fused_moe on the entry's row with the unquantized bf16 input (a1q_scale None,
//     flashinfer_cutlass_moe.py:387-396): the row sort (scan), expandInputRows (copy), the w13 grouped GEMM
//     (N 2·intermediate, K hidden), doActivation (elementwise), the w2 grouped GEMM (N hidden, K intermediate,
//     FlagDown), finalizeMoeRouting (reduction).
//
// Entry Shape: as the role's, with KVHeads the expert-parallel width (0 or 1: one rank) and N the intermediate per
// expert (expert parallelism shards no expert: the MoE tensor-parallel size is 1). Gated SiLU only; the 128x128
// scale block only (the DeepSeek block-scale runner); hidden and intermediate multiples of 128.
func ficutlass(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, t, k, n, h, e int64, g uint32, dst []op.Problem) ([]op.Problem, error) {
	ep := max(int64(l.Shape.KVHeads), 1)
	if l.Shape.Format == BF16 || l.Shape.Format == MXFP4 || l.Shape.Format == NVFP4 || l.Shape.Format == FP8PerTensor {
		return ficutlassBF16(o, l, c, t, k, n, h, e, ep, g, dst)
	}
	if l.Shape.HeadDim != 0 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): activation %d has no block-FP8 lowering on %s",
			l.Layer, l.Shape.HeadDim, FICutlass.Variant)
	}
	if edgeOf(l.Shape.Format) != 128 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d) on %s %s: weight format %+v has no lowering "+
			"(128x128 block-FP8 only)", l.Layer, FICutlass.Library, FICutlass.Variant, l.Shape.Format)
	}
	if n%128 != 0 || h%128 != 0 || e%ep != 0 || !mm.EPWidthOK(ep) {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): intermediate %d, hidden %d, %d experts over %d ranks "+
			"are not lowered on %s", l.Layer, n, h, e, ep, FICutlass.Variant)
	}
	var lb plan.Dtype
	var rflag uint32
	switch l.Shape.Heads {
	case shapeflag.ScoringSoftmax:
	case shapeflag.ScoringSigmoidBias:
		lb, rflag = plan.DtypeFP32, mm.FlagBias
	default:
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): router scoring %d has no lowering", l.Layer, l.Shape.Heads)
	}
	rRoute, err := o.RowFor(Routing.Library, Routing.Variant)
	if err != nil {
		return dst, err
	}
	row := o.Row(l)
	f := g | mm.EPFlags(ep)
	shAt := func(m, nn, kk int64, flags uint32) motif.Shape {
		return motif.Shape{M: m, N: nn, K: kk, Batch: k, Groups: e, Spread: int64(l.Shape.Spread), SpreadGrowth: int64(l.Shape.SpreadGrowth), In: plan.DtypeFP8, Out: plan.DtypeBF16, Flags: f | flags}
	}
	sh := func(nn, kk int64, flags uint32) motif.Shape { return shAt(t, nn, kk, flags) }
	// The rank's own rows (expandInputRows, both grouped GEMMs, doActivation) are the busiest rank's: every rank
	// routes all t tokens and finalizes them, but the layer's combine waits for the rank holding the most rows.
	tl := busiestRankTokens(c, t, k, ep)
	busy := func(p op.Problem) op.Problem {
		p.Desc.Shape.Busy = tl
		return p
	}
	blk := mm.BlockFlags(128)
	return append(dst,
		problem(rRoute, dispatch.ProblemReduction, motif.Shape{M: t, Batch: k, Groups: e, In: lb, Flags: g | rflag}),
		problem(row, dispatch.ProblemScan, sh(0, 0, 0)),
		busy(problem(row, dispatch.ProblemCopy, shAt(t, 0, h, 0))),
		busy(problem(row, dispatch.ProblemGroupedGEMM, shAt(t, 2*n, h, blk))),
		busy(problem(row, dispatch.ProblemElementwise, shAt(t, n, 0, 0))),
		busy(problem(row, dispatch.ProblemGroupedGEMM, shAt(t, h, n, blk|mm.FlagDown))),
		problem(row, dispatch.ProblemReduction, sh(h, 0, 0))), nil
}

// busiestRankTokens is the tokens at which the evenly loaded rank receives the rows the busiest expert-parallel
// rank receives (op.Counts.ExpertRankTokens, kernel.Batch.ExpertRankTokens: R rows over the step's c.Padded
// routed tokens), at the t tokens the launches run at: t·R·ep / (k·Padded), never below t (the busiest rank holds
// at least the mean). With no drawn load (0), or one rank, it is 0: every rank evenly loaded.
func busiestRankTokens(c *op.Counts, t, k, ep int64) int64 {
	if c.ExpertRankTokens <= 0 || ep <= 1 || c.Padded <= 0 {
		return 0
	}
	f := float64(c.ExpertRankTokens) * float64(ep) / (float64(k) * float64(c.Padded))
	return max(t, int64(math.Round(float64(t)*f)))
}

// BF16 is the unquantized bf16 weight (no scale).
var BF16 = units.QuantFormat{PayloadBits: 16}

// FP8PerTensor is an fp8 weight with one scale for the whole of it.
var FP8PerTensor = units.QuantFormat{PayloadBits: 8}

// ficutlassBF16 is FlashInfer's CUTLASS fused MoE over unquantized bf16, MXFP4 or per-tensor FP8 weights (SGLang FlashInferCutlassMoE on
// sm90, moe_runner/flashinfer_cutlass.py, at FlashInfer v0.7.4; motif/moe/ficutlass_bf16.go): the router's top-k,
// the row sort, expandInputRows, the w13 grouped GEMM (with the strides kernel), doActivation, the w2 grouped
// GEMM and finalizeMoeRouting, over bf16 activations. Four pairs of weight and activation are lowered: bf16
// with a non-gated activation (Nemotron-H), MXFP4 with the clamped SwiGLU (gpt-oss, _fused_experts_flashinfer_mxfp4_cutlass,
// whose pad and trim of the hidden width are entries of their own) and per-tensor FP8 with a non-gated activation, whose
// rows are fp8 already (vLLM 3b3ffc97 quantizes them ahead of the call, an entry of its own: fused_moe/prepare_finalize/
// no_dp_ep.py _quantize_input) and whose activation writes fp8 for the w2 GEMM; and, on compute capability 10, NVFP4 with the
// plain gated SiLU, whose rows and activation the call quantizes itself (motif/moe/ficutlass_nvfp4.go). The experts are tensor-parallel over the intermediate (N the per-rank intermediate) or
// expert-parallel at KVHeads.
func ficutlassBF16(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, t, k, n, h, e, ep int64, g uint32, dst []op.Problem) ([]op.Problem, error) {
	weights, up, act, rows := plan.DtypeBF16, n, mm.FlagNonGated, plan.DtypeBF16
	switch l.Shape.Format {
	case MXFP4:
		weights, up, act = plan.DtypeMXFP4, 2*n, mm.FlagClampedGLU
	case FP8PerTensor:
		weights, rows = plan.DtypeFP8, plan.DtypeFP8
	case NVFP4:
		weights, up, act, rows = plan.DtypeNVFP4, 2*n, 0, plan.DtypeNVFP4
	}
	activation := map[units.QuantFormat]int{MXFP4: shapeflag.ActivationClampedGLU, NVFP4: 0, BF16: shapeflag.ActivationNonGated, FP8PerTensor: shapeflag.ActivationNonGated}
	if want, ok := activation[l.Shape.Format]; !ok || l.Shape.HeadDim != want || weights == plan.DtypeNVFP4 && (ep > 1 || n%16 != 0 || h%16 != 0) {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): %s over %s weights with activation %d has no lowering",
			l.Layer, FICutlass.Variant, weights, l.Shape.HeadDim)
	}
	if n%8 != 0 || h%8 != 0 || e%ep != 0 || !mm.EPWidthOK(ep) {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): intermediate %d, hidden %d, %d experts over %d ranks "+
			"are not lowered on bf16 %s", l.Layer, n, h, e, ep, FICutlass.Variant)
	}
	var lb plan.Dtype
	var rflag uint32
	switch l.Shape.Heads {
	case shapeflag.ScoringSoftmax:
	case shapeflag.ScoringSigmoidBias:
		lb, rflag = plan.DtypeFP32, mm.FlagBias
	default:
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): router scoring %d has no lowering", l.Layer, l.Shape.Heads)
	}
	rRoute, err := o.RowIn(l, Routing.Library, Routing.Variant)
	if err != nil {
		return dst, err
	}
	row := o.Row(l)
	f := g | mm.EPFlags(ep)
	shAt := func(m, nn, kk int64, flags uint32) motif.Shape {
		return motif.Shape{M: m, N: nn, K: kk, Batch: k, Groups: e, Spread: int64(l.Shape.Spread), SpreadGrowth: int64(l.Shape.SpreadGrowth), In: weights, Out: plan.DtypeBF16, Flags: f | flags}
	}
	kept := func(m, nn, kk int64, flags uint32) motif.Shape { // a launch over the rows as they are stored between the GEMMs
		s := shAt(m, nn, kk, flags)
		s.Out = rows
		return s
	}
	tl := busiestRankTokens(c, t, k, ep)
	busy := func(p op.Problem) op.Problem {
		p.Desc.Shape.Busy = tl
		return p
	}
	first := len(dst) + 1
	dst = append(dst,
		problem(rRoute, dispatch.ProblemReduction, motif.Shape{M: t, Batch: k, Groups: e, In: lb, Flags: g | rflag}),
		problem(row, dispatch.ProblemScan, kept(t, 0, 0, 0)),
		busy(problem(row, dispatch.ProblemCopy, kept(t, 0, h, 0))),
		busy(problem(row, dispatch.ProblemGroupedGEMM, shAt(t, up, h, 0))),
		busy(problem(row, dispatch.ProblemElementwise, kept(t, n, 0, act))),
		busy(problem(row, dispatch.ProblemGroupedGEMM, shAt(t, h, n, mm.FlagDown))),
		problem(row, dispatch.ProblemReduction, shAt(t, h, 0, 0)))
	for i := first; i < len(dst) && weights == plan.DtypeNVFP4 && g != 0; i++ {
		dst[i].Desc.Shape.Linked = true // every launch of the call is a dependent one (motif/moe/ficutlass_nvfp4.go)
	}
	return dst, nil
}

// FICuteDSL is FlashInfer's CuTe DSL fused MoE on Hopper (vLLM FlashInferCuteDSLSm90Experts, experts/
// flashinfer_cutedsl_sm90_moe.py@3b3ffc97): the backend vLLM ranks first for bf16 experts on compute capability 9
// (fused_moe/oracle/unquantized.py).
var FICuteDSL = Row{"flashinfer", "cute_dsl_fused_moe_bf16[cute-dsl]"}

// ficuteDSL is that backend over bf16 weights with a non-gated activation or the clamped SwiGLU, whose first product has both
// halves (swigluoai_uninterleave, interleaved when the weights are loaded): the router's top-k, then moe_sort, the gathering
// w13 GEMM with the activation inside, the w2 GEMM and moe_unpermute (motif/moe/cutedsl_sm90.go). No row is expanded and no
// launch activates. Entry Shape: as ficutlass's.
func ficuteDSL(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, t, k, n, h, e int64, g uint32, dst []op.Problem) ([]op.Problem, error) {
	ep := max(int64(l.Shape.KVHeads), 1)
	up, act := n, mm.FlagNonGated
	if l.Shape.HeadDim == shapeflag.ActivationClampedGLU {
		up, act = 2*n, mm.FlagClampedGLU
	}
	if l.Shape.Format != BF16 || l.Shape.HeadDim != shapeflag.ActivationNonGated && (l.Shape.HeadDim != shapeflag.ActivationClampedGLU || n%32 != 0) || l.Shape.Heads != shapeflag.ScoringSigmoidBias ||
		n%8 != 0 || h%8 != 0 || e%ep != 0 || !mm.EPWidthOK(ep) {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): intermediate %d, hidden %d, %d experts over %d ranks, "+
			"weight format %+v, activation %d, scoring %d are not lowered on %s", l.Layer, n, h, e, ep, l.Shape.Format, l.Shape.HeadDim, l.Shape.Heads, FICuteDSL.Variant)
	}
	rRoute, err := o.RowIn(l, Routing.Library, Routing.Variant)
	if err != nil {
		return dst, err
	}
	row := o.Row(l)
	sh := func(nn, kk int64, flags uint32) motif.Shape {
		return motif.Shape{M: t, N: nn, K: kk, Batch: k, Groups: e, Spread: int64(l.Shape.Spread), SpreadGrowth: int64(l.Shape.SpreadGrowth),
			In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: g | mm.EPFlags(ep) | flags}
	}
	gemm := func(nn, kk int64, flags uint32) op.Problem {
		s := sh(nn, kk, flags)
		s.Busy = busiestRankTokens(c, t, k, ep)
		return problem(row, dispatch.ProblemGroupedGEMM, s)
	}
	return append(dst,
		problem(rRoute, dispatch.ProblemReduction, motif.Shape{M: t, Batch: k, Groups: e, In: plan.DtypeFP32, Flags: g | mm.FlagBias}),
		problem(row, dispatch.ProblemScan, sh(0, 0, 0)),
		gemm(up, h, act),
		gemm(h, n, mm.FlagDown),
		problem(row, dispatch.ProblemReduction, sh(h, 0, 0))), nil
}
