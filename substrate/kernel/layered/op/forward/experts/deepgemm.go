// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 5).

package experts

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// DeepGEMM is the grouped GEMM of SGLang's DeepGEMM experts (moe_runner_backend deep_gemm), and AttentionAux the row of an
// engine's own Triton kernels that gather and scatter rows.
var (
	DeepGEMM     = Row{"sgl-deep-gemm", "m_grouped_fp8_gemm[jit]"}
	AttentionAux = Row{"vllm-csrc", "_C.attention_aux"}
)

// maskedRows is the multiple the masked layout's rows an expert are rounded to (moe_ep_deepgemm_preprocess: m_max).
const maskedRows = 256

// deepGEMM is SGLang's DeepGEMM experts over block-FP8 weights on compute capability 9, without an all-to-all
// (layers/moe/moe_runner/deep_gemm.py pre_permute_standard_to_deep_gemm, _run_masked_gemm and
// post_permute_deep_gemm_to_standard; kernels/ops/moe/ep_moe_kernels.py moe_ep_deepgemm_preprocess, all at c4af57ff). Every
// rank routes and quantizes every token and runs the rows of its own experts:
//
//   - the router's top-k, and the index that gives a token-expert row its place (fused_moe_dispatch_index);
//   - the tokens' group quantization, and its rows copied into the experts' slabs (fill_gateup_input);
//   - the slabs' scales transposed and aligned (get_mn_major_tma_aligned_tensor): of the slabs whole;
//   - the masked grouped GEMM w13, the activation with its quantization in one launch, the masked grouped GEMM w2;
//   - the weighted sum of a token's rows (post_reorder_deepgemm).
//
// A step whose slabs would take over a quarter of the free memory runs the compact layout instead, the same rows and tiles
// packed end to end; it is priced as the masked one.
func deepGEMM(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, t, k, n, h, e int64, g uint32, dst []op.Problem) ([]op.Problem, error) {
	ep := max(int64(l.Shape.KVHeads), 1)
	const group = 128
	if edgeOf(l.Shape.Format) != group || n%group != 0 || h%group != 0 || e%ep != 0 || !mm.EPWidthOK(ep) || l.Shape.Heads != shapeflag.ScoringSoftmax {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d) on %s: format %+v, intermediate %d, hidden %d, %d experts over %d ranks, router scoring %d are not lowered",
			l.Layer, DeepGEMM.Variant, l.Shape.Format, n, h, e, ep, l.Shape.Heads)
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
	rMove, err := o.RowIn(l, AttentionAux.Library, AttentionAux.Variant)
	if err != nil {
		return dst, err
	}
	row := o.Row(l)
	tl := busiestRankTokens(c, t, k, ep)
	gemm := func(nn, kk int64, flags uint32) op.Problem {
		return problem(row, dispatch.ProblemGroupedGEMM, motif.Shape{M: t, N: nn, K: kk, Batch: k, Groups: e, Spread: int64(l.Shape.Spread), SpreadGrowth: int64(l.Shape.SpreadGrowth), Busy: tl,
			In: plan.DtypeFP8, Out: plan.DtypeBF16, Flags: g | flags | mm.BlockFlags(group) | mm.EPFlags(ep)})
	}
	const word = 4 // an index, or an fp32 scale
	quantized := func(rows, width int64) int64 { return rows*width + rows*(width/group)*word }
	rows, own := t*k, max(max(t, tl)*k/ep, 1)
	slabs := e / ep * (t/maskedRows + 1) * maskedRows
	scales := slabs * (h / group)
	return append(dst,
		problem(rRoute, dispatch.ProblemReduction, motif.Shape{M: t, Batch: k, Groups: e, Flags: g}),
		stream(rMove, rows, rows*word, rows*word, 2, 0, g),
		stream(rQuant, t*h, t*h*bf16, quantized(t, h), 5, 0, g),
		stream(rMove, own*h, quantized(own, h), quantized(own, h), 0, 0, g),
		stream(row, scales, scales*word, scales*word, 0, 0, g),
		gemm(2*n, h, 0),
		stream(rAct, own*n, own*2*n*bf16, quantized(own, n), 6+5, 2, g),
		gemm(h, n, mm.FlagDown),
		stream(rMove, t*h, own*h*bf16, t*h*bf16, k, 0, g)), nil
}
