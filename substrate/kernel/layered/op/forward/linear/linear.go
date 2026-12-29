// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// Ports step/recipes/vllm-0.35.0.py at 3b3ffc97 (round 3, 88021c79a): the bf16 gemm() of the
// attention projections and the MoE router (rows: the step's graphed tokens, Tg) and of lm_head
// (rows: the sampled requests, B; no drafts).

// Package linear is Layer 5 for the dense linear roles: plan.RoleLinear, plan.RoleRouter and
// plan.RoleLMHead. A bf16 entry is one dispatch.ProblemGEMM in the cuBLAS shape convention
// (dispatch/cublas). A block-FP8 entry (FP8Block128) runs vLLM's FlashInferFp8DeepGEMMDynamicBlockScaledKernel
// (vllm/model_executor/kernels/linear/scaled_mm/flashinfer.py:236-321@3b3ffc97; round 3:
// step/recipes/vllm-0.35.0.py gemm(..., "fp8_block") at 88021c79a): torch.cond(M < 32, ...) (:309)
//
//   - M < 32: FlashInfer fp8_blockscale_gemm_sm90 on the bf16 activation, which quantizes it
//     internally (apply_input_quant False, :173) then runs its swap-AB GEMM: an elementwise problem
//     (the quantization) and a GEMM, both on the entry's row, FlashInferRow;
//   - M >= 32: per_token_group_quant_fp8 (group 128, column-major scales, :287-292) on GroupQuantRow,
//     then DeepGEMM fp8_gemm_nt (:298-303) on DeepGEMMRow, both from the plan's ForwardRows.
//
// The activation scales are column-major, not TMA-aligned (tma_aligned_scales defaults False,
// fp8_utils.py:665@3b3ffc97), so for M % 4 != 0 DeepGEMM copies them to the aligned layout inside
// fp8_gemm_nt (DeepGEMM e9ba7349 csrc/jit_kernels/impls/smxx_layout.hpp:96-112). Round 3 priced the
// pin as 'tma_aligned' (no copy, vllm-0.35.0.py FP8_SFA_LAYOUT); this port follows round 3 and emits
// no copy.
//
// Block-FP8 shapes: the GEMM is {M tokens, N, K, In fp8, Out bf16}, the quantization {M rows, K, In
// bf16, Out fp8} (motif/gemm fp8block.go), with N % 64 and K % 128 (vllm/utils/flashinfer.py:1424-1446).
//
// A block-FP8 entry that names ScaledMMRow runs CutlassFp8BlockScaledMMKernel (scaled_mm/cutlass.py:267-332
// @3b3ffc97), which the engine selects when the two kernels before it are unsupported (the engine
// lowering decides; vllm/model_executor/kernels/linear/__init__.py:528-540): QuantFP8 (group 1 x 128,
// column-major scales, :270-276) as vLLM's per_token_group_fp8_quant on GroupQuantRow, then
// ops.cutlass_scaled_mm with the group scales on the entry's row, at every M (no torch.cond). The GEMM
// carries gemm.FlagBlockScaled, which tells the row's Layer 4 rule that the scales are block scales.
// A block-FP8 entry that names DeepGEMMRow runs DeepGemmFp8BlockScaledMMKernel: the same quantization,
// then DeepGEMM fp8_gemm_nt, at every M.
package linear

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mgemm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	mmla "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mla"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// bf16 is the unquantized weight format: 16 bits, no scale.
var bf16 = units.QuantFormat{PayloadBits: 16}

// FP8Block128 is the block-FP8 weight format: an fp8 (e4m3) payload with one fp32 scale per 128 x 128
// block (weight_block_size [128, 128]).
var FP8Block128 = units.QuantFormat{PayloadBits: 8, ScaleBits: 32, BlockElements: 128 * 128}

// FP8PerChannel is an fp8 (e4m3) weight of depth k with one fp32 scale per output channel (a block
// of k elements): compressed-tensors' W8A8 channel strategy, whose activation is quantized per token
// at run time (compressed_tensors_w8a8_fp8.py:40-79@3b3ffc97).
func FP8PerChannel(k int) units.QuantFormat {
	return units.QuantFormat{PayloadBits: 8, ScaleBits: 32, BlockElements: k}
}

// FP8PerTensor is an fp8 (e4m3) weight with one scale for the whole of it (modelopt's FP8 checkpoints). Its activation
// arrives fp8 with one scale too, quantized by an entry of the engine's own.
var FP8PerTensor = units.QuantFormat{PayloadBits: 8}

// NVFP4 is the 4-bit format with an e4m3 scale per 16 elements. Its linear is one launch sequence with the activation's
// quantization inside (motif/gemm KernelFP4Linear).
var NVFP4 = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 16}

// MXFP8 is e4m3 with an e8m0 scale per 32 elements, on the same launcher.
var MXFP8 = units.QuantFormat{PayloadBits: 8, ScaleBits: 8, BlockElements: 32}

// FusedInput is the operand type of a linear whose launch takes bf16 activations as they are or quantizes its own, "" for any other format.
func FusedInput(f units.QuantFormat) plan.Dtype {
	switch f {
	case NVFP4:
		return plan.DtypeNVFP4
	case MXFP8:
		return plan.DtypeFP8
	}
	return ""
}

// Row is a kernel row's library and variant.
type Row struct{ Library, Variant string }

// The rows a block-FP8 entry runs: the entry names FlashInferRow; the plan lists DeepGEMMRow and
// GroupQuantRow in ForwardRows.
var (
	FlashInferRow = Row{"flashinfer", "fp8_blockscale_gemm_sm90[jit]"}
	DeepGEMMRow   = Row{"deep_gemm", "fp8_gemm_nt[jit]"}
	// TRTRow is FlashInfer's TRT-LLM generated block-FP8 GEMM, which takes the same quantized activations.
	TRTRow = Row{"flashinfer-cubin", "trtllm_gemm"}
	// BlockwiseRow is SGLang's CUTLASS build of the same GEMM, and TritonRow what it falls back to where a side of the
	// weight is not a multiple of 128 (cutlass_w8a8_block_fp8_linear_with_fallback).
	TritonRow     = Row{"sglang", "triton.gemm[jit]"}
	BlockwiseRow  = Row{"sglang-kernel", "fp8_blockwise_scaled_mm"}
	GroupQuantRow = Row{"vllm-csrc", "_C.per_token_group_fp8_quant"}
	// ScaledMMRow is CUTLASS scaled_mm, which a per-channel fp8 entry and a block-FP8 entry both name.
	ScaledMMRow = Row{"vllm-csrc", "_C.cutlass_scaled_mm"}
	// bmmFP8Row is cuBLASLt, which FlashInfer's bmm_fp8 calls for a per-tensor fp8 entry (csrc/bmm_fp8.cu); its fp8 product
	// was read on compute capability 10 alone (motif/gemm Cublas).
	bmmFP8Row = Row{"cublas", "cublasLtMatmul[precompiled]"}
)

const sm100 = "sm_100a"

// swapRows is the dynamic kernel's switch (scaled_mm/flashinfer.py:309@3b3ffc97: input.shape[0] < 32).
const swapRows = 32

// rowOf is the entry's row, or the row an engine's own stands for (forward.Lowerer.Aliases).
func rowOf(o *forward.Lowerer, l *plan.LoweredLayer) Row {
	for _, r := range [...]Row{DeepGEMMRow, TRTRow, BlockwiseRow, ScaledMMRow, FlashInferRow} {
		if o.Stands(l, r.Library, r.Variant) {
			return r
		}
	}
	return Row{l.KernelImpl.Library, l.KernelImpl.Variant}
}

// FP8Row is the row the forward runs a block-FP8 GEMM on where no entry of its own names one: the TRT-LLM kernels or
// SGLang's CUTLASS build where the plan lists them, DeepGEMM otherwise.
func FP8Row(o *forward.Lowerer) Row {
	for _, r := range [...]Row{TRTRow, BlockwiseRow} {
		if _, ok := o.RowOK(r.Library, r.Variant); ok {
			return r
		}
	}
	return DeepGEMMRow
}

// blockSide is the side of a weight's scale block.
const blockSide = 128

// FP8GEMM is a block-FP8 GEMM on row: the group quantization of its activations, then the GEMM.
func FP8GEMM(o *forward.Lowerer, row Row, m, n, k int64, flags uint32, dst []op.Problem) ([]op.Problem, error) {
	if row == BlockwiseRow && (n%blockSide != 0 || k%blockSide != 0) {
		row = TritonRow
	}
	q, err := o.RowFor(GroupQuantRow.Library, GroupQuantRow.Variant)
	if err != nil {
		return dst, err
	}
	r, err := o.RowFor(row.Library, row.Variant)
	if err != nil {
		return dst, err
	}
	return append(dst,
		op.Problem{Row: q, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise,
			Shape: motif.Shape{M: m, K: k, In: plan.DtypeBF16, Out: plan.DtypeFP8, Flags: flags}}},
		op.Problem{Row: r, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM,
			Shape: motif.Shape{M: m, N: n, K: k, In: plan.DtypeFP8, Out: plan.DtypeBF16, Flags: flags}}}), nil
}

// Tokens is a linear or router entry's problem: M the step's padded tokens at its capture bucket
// (forward.Lowerer.Padded), times the rows a token has where the entry states them (Shape.M; 0 is one),
// N and K the entry's per-rank Shape.
func Tokens(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	return gemm(o, l, c, o.Padded(c)*int64(max(l.Shape.M, 1)), dst)
}

// Rows is lm_head's problem: M the step's requests (one sampled row each), N the vocabulary on
// this rank and K the hidden size, from the entry's Shape.
func Rows(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	return gemm(o, l, c, int64(c.Requests), dst)
}

func gemm(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, m int64, dst []op.Problem) ([]op.Problem, error) {
	if l.Shape.N <= 0 || l.Shape.K <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): %s entry (layer %d) has N %d, K %d", l.Role, l.Layer, l.Shape.N, l.Shape.K)
	}
	row := rowOf(o, l)
	// A per-channel format of depth 16384 has the size of FP8Block128. A block-FP8 entry naming
	// FlashInferRow or DeepGEMMRow is told apart by its row; on ScaledMMRow, which both run, the entry
	// is read as per-channel, and the engine lowering refuses to state a block-FP8 CUTLASS entry of
	// that depth (the vLLM engine's lowering, fp8BlockLinearRow).
	if l.Shape.Format == FP8PerTensor && (row == ScaledMMRow || row == bmmFP8Row && l.KernelImpl.Arch == sm100) ||
		l.Shape.Format == FP8PerChannel(l.Shape.K) && row != FlashInferRow && row != DeepGEMMRow && row != TRTRow && row != BlockwiseRow {
		// The activation arrives fp8 with per-token scales, or one for all (quantized by the producing kernel or an
		// act_quant entry); the entry's row runs the scaled GEMM.
		s := motif.Shape{M: m, N: int64(l.Shape.N), K: int64(l.Shape.K), In: plan.DtypeFP8, Out: plan.DtypeBF16,
			Flags: forward.GraphFlag(l, c.Launch)}
		return append(dst, op.Problem{Row: o.Row(l), Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: s}}), nil
	}
	if l.Shape.Format == FP8Block128 {
		return fp8Block(o, l, c, m, dst)
	}
	if in := FusedInput(l.Shape.Format); in != "" {
		return Fused(o, l, in, m, int64(l.Shape.N), int64(l.Shape.K), forward.GraphFlag(l, c.Launch), dst), nil
	}
	if l.Shape.Format != bf16 {
		return dst, fmt.Errorf("layer 5 (operators): %s entry (layer %d) stores %+v; the dense linear roles price bf16, block-FP8 and, on the rows read for it, per-tensor FP8 weights", l.Role, l.Layer, l.Shape.Format)
	}
	s := motif.Shape{M: m, N: int64(l.Shape.N), K: int64(l.Shape.K), In: plan.DtypeBF16, Out: plan.DtypeBF16,
		Flags: forward.GraphFlag(l, c.Launch)}
	return append(dst, op.Problem{Row: o.Row(l), Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: s}}), nil
}

// fp8Block is the block-FP8 entry's two problems at m rows (see the package comment).
func fp8Block(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, m int64, dst []op.Problem) ([]op.Problem, error) {
	n, k := int64(l.Shape.N), int64(l.Shape.K)
	switch row := rowOf(o, l); row {
	case TRTRow, BlockwiseRow:
		return FP8GEMM(o, row, max(m, 1), n, k, forward.GraphFlag(l, c.Launch), dst)
	case ScaledMMRow, DeepGEMMRow:
		return quantThenGEMM(o, l, c, max(m, 1), n, k, dst)
	}
	if n%64 != 0 || k%128 != 0 {
		return dst, fmt.Errorf("layer 5 (operators): %s entry (layer %d): block-FP8 N %d, K %d (N %% 64, K %% 128; vLLM picks another kernel)", l.Role, l.Layer, n, k)
	}
	if rowOf(o, l) != FlashInferRow {
		return dst, fmt.Errorf("layer 5 (operators): %s entry (layer %d): a block-FP8 entry names %s %s, not %s %s",
			l.Role, l.Layer, l.KernelImpl.Library, l.KernelImpl.Variant, FlashInferRow.Library, FlashInferRow.Variant)
	}
	m = max(m, 1)
	g := forward.GraphFlag(l, c.Launch)
	qs := motif.Shape{M: m, K: k, In: plan.DtypeBF16, Out: plan.DtypeFP8, Flags: g}
	gs := motif.Shape{M: m, N: n, K: k, In: plan.DtypeFP8, Out: plan.DtypeBF16, Flags: g}
	qRow, gRow := o.Row(l), o.Row(l)
	if m >= swapRows {
		var err error
		if qRow, err = o.RowFor(GroupQuantRow.Library, GroupQuantRow.Variant); err != nil {
			return dst, err
		}
		if gRow, err = o.RowFor(DeepGEMMRow.Library, DeepGEMMRow.Variant); err != nil {
			return dst, err
		}
	}
	return append(dst,
		op.Problem{Row: qRow, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise, Shape: qs}},
		op.Problem{Row: gRow, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: gs}}), nil
}

// quantThenGEMM is a block-FP8 entry on ScaledMMRow or DeepGEMMRow: the group quantization on
// GroupQuantRow, then the entry's GEMM (block-scaled on ScaledMMRow), at m rows.
func quantThenGEMM(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, m, n, k int64, dst []op.Problem) ([]op.Problem, error) {
	qRow, err := o.RowFor(GroupQuantRow.Library, GroupQuantRow.Variant)
	if err != nil {
		return dst, err
	}
	g := forward.GraphFlag(l, c.Launch)
	gf := g
	if rowOf(o, l) == ScaledMMRow {
		gf |= mgemm.FlagBlockScaled
	}
	return append(dst,
		op.Problem{Row: qRow, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemElementwise,
			Shape: motif.Shape{M: m, K: k, In: plan.DtypeBF16, Out: plan.DtypeFP8, Flags: g}}},
		op.Problem{Row: o.Row(l), Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM,
			Shape: motif.Shape{M: m, N: n, K: k, In: plan.DtypeFP8, Out: plan.DtypeBF16, Flags: gf}}}), nil
}

// Batched is torch.bmm: each token's Shape.Heads rows, each times a weight of its own, on cuBLAS as the latent attention's.
func Batched(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	if l.Shape.N <= 0 || l.Shape.K <= 0 || l.Shape.Heads <= 0 || l.Shape.Format != bf16 {
		return dst, fmt.Errorf("layer 5 (operators): %s entry (layer %d): %d products of N %d, K %d over %+v (bf16 only)", l.Role, l.Layer, l.Shape.Heads, l.Shape.N, l.Shape.K, l.Shape.Format)
	}
	s := motif.Shape{M: max(o.Padded(c), 1), N: int64(l.Shape.N), K: int64(l.Shape.K), Batch: int64(l.Shape.Heads), In: plan.DtypeBF16, Out: plan.DtypeBF16,
		Flags: forward.GraphFlag(l, c.Launch) | mmla.FlagMLA}
	return append(dst, op.Problem{Row: o.Row(l), Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: s}}), nil
}

func init() {
	forward.RegisterRole(plan.RoleBatchedLinear, forward.Role{Counts: Batched})
	forward.RegisterRole(plan.RoleLinear, forward.Role{Counts: Tokens})
	forward.RegisterRole(plan.RoleRouter, forward.Role{Counts: Tokens})
	forward.RegisterRole(plan.RoleLMHead, forward.Role{Counts: Rows})
}
