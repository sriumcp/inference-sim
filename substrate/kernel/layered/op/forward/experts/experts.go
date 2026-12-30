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
//   - flashinfer cutlass_fused_moe (FlashInferExperts, block-FP8 weights under expert parallelism, or per-tensor FP8
//     ones) and cute_dsl_fused_moe_bf16[cute-dsl] (FlashInferCuteDSLSm90Experts, bf16 weights): see ficutlass.go;
//   - sgl-deep-gemm m_grouped_fp8_gemm[jit] (SGLang's DeepGEMM experts) and deep_gemm
//     m_grouped_fp8_gemm_nt_contiguous[jit] (vLLM's): see deepgemm.go.
//
// Under expert parallelism (Shape.KVHeads the expert-parallel width, at least 2) the Marlin MXFP4 or MXFP8
// entry runs on the data-parallel expert group's tokens (marlinEP), as Humming's MXFP4 one with block-FP8
// activations does (hummingEP); the other rows refuse it.
//
// Entry Shape: M top_k, N the per-rank intermediate size (the model's, I / expert tensor-parallel
// size), K the hidden size, Experts the experts, Format the weight's stored format. The backend's
// padding of N and K is applied here (vllm/model_executor/layers/fused_moe/oracle/mxfp4.py:974-1058
// mxfp4_round_up_hidden_size_and_intermediate_size). One rank, no expert parallelism.
package experts

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math"
	"math/bits"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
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
	// 20-27: align, w13, activation, w2, sum; Layer 4 prices the GEMMs with Humming's own selection).
	Humming = Row{"humming-kernels", "humming[jit]"}
)

// TRTLLM is FlashInfer's TRT-LLM generated experts (vLLM's FLASHINFER_TRTLLM backends on compute capability 10).
var TRTLLM = Row{"flashinfer", "trtllm_gen_bmm"}

var bf16Weight = units.QuantFormat{PayloadBits: 16}

// trtllm is TrtLlmMxfp4ExpertsMonolithic and TrtLlmFp8ExpertsMonolithic (fused_moe/experts/trtllm_mxfp4_moe.py,
// trtllm_fp8_moe.py@3b3ffc97): one FlashInfer call runs the routing, both GEMMs and the reduction. Under expert
// parallelism the rank's experts run the expert group's tokens. MXFP4 weights take bf16 activations unless the
// entry's HeadDim states block-FP8 ones (ActFP8Group).
func trtllm(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, t, k, n, h, e int64, g uint32, dst []op.Problem) ([]op.Problem, error) {
	in, out := plan.DtypeFP8, plan.DtypeFP8
	if l.Shape.Format == MXFP4 {
		in = plan.DtypeMXFP4
		switch l.Shape.HeadDim {
		case shapeflag.ActFP8Group:
		case shapeflag.ActMXFP4:
			out = plan.DtypeMXFP4
		default:
			out = plan.DtypeBF16
		}
	} else if l.Shape.Format == NVFP4 {
		in, out = plan.DtypeNVFP4, plan.DtypeNVFP4 // TrtLlmNvFp4ExpertsMonolithic (trtllm_nvfp4_moe.py@3b3ffc97)
	} else if l.Shape.Format == Int4G32 {
		in, out = plan.DtypeINT4, plan.DtypeBF16 // TrtLlmMxint4ExpertsMonolithic (trtllm_mxint4_moe.py@3b3ffc97)
	} else if l.Shape.Format == bf16Weight {
		in, out = plan.DtypeBF16, plan.DtypeBF16 // flashinfer trtllm_bf16_moe
	} else if l.Shape.Format != FP8Block128 && l.Shape.Format != MXFP8 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): weight format %+v has no TRT-LLM lowering", l.Layer, l.Shape.Format)
	}
	s := motif.Shape{M: t, N: n, K: h, Batch: k, Groups: e, In: in, Out: out, Flags: g,
		Alike: min(int64(c.GroupAlikeTokens), t), Spread: int64(l.Shape.Spread), SpreadGrowth: int64(l.Shape.SpreadGrowth)}
	if l.Shape.Format == MXFP8 {
		s.Flags |= mm.FlagMicroscaled // Fp8QuantizationType.MxFp8 (trtllm_fp8_moe.py@3b3ffc97)
	}
	if l.Shape.HeadDim == shapeflag.ActivationNonGated {
		s.Flags |= mm.FlagNonGated
	}
	if l.Shape.Heads&shapeflag.Untuned != 0 {
		s.Flags |= mm.FlagUntuned
	}
	if l.Shape.Heads&shapeflag.PaddedToTile != 0 {
		s.Flags |= mm.FlagPaddedToTile
	}
	if l.Shape.Heads&shapeflag.HandsOverRows != 0 {
		s.Flags |= mm.FlagHandsOverRows
	}
	if l.Shape.Heads&shapeflag.RoutesApart != 0 {
		s.Flags |= mm.FlagRoutesApart
	}
	if ep := int64(l.Shape.KVHeads); ep > 1 {
		if l.Shape.Heads&shapeflag.OwnTokens == 0 {
			s.M = o.GroupTokens(c, int(ep))
			if picks := alikePicks(l, k, e, ep); picks > 0 {
				s.Alike, s.AlikePicks = min(int64(c.GroupAlikeTokens), s.M), picks
			}
		}
		s.Flags |= mm.EPFlags(ep)
		// The rows of the busiest rank over the group's tokens (Batch.ExpertRankTokens counts them so).
		tl := (int64(c.ExpertRankTokens)*ep + k - 1) / k
		if own := int64(c.Padded); c.Pass > 0 && t < own {
			// The rows were drawn over the target's step; a drafter's pass over fewer of them loads its busiest rank alike.
			tl = (tl*t + own - 1) / own
		}
		if tl > s.M {
			s.Busy = tl
		}
	}
	if l.Shape.Heads&(shapeflag.TunedBelow|shapeflag.TunedAbove) != 0 {
		at, bound := below(s.M), int64(l.Shape.Window)
		if l.Shape.Heads&shapeflag.TunedAbove != 0 {
			at = above(s.M)
		}
		if bound > 0 && at > bound {
			at = bound
			if l.Shape.Heads&shapeflag.DefaultPast != 0 {
				at, s.Flags = 0, s.Flags|mm.FlagUntuned
			}
		}
		s.Wide[0] = at
	}
	mega := l.Shape.Heads&shapeflag.MegaMoE != 0
	if mega {
		s.Flags |= mm.FlagMegaMoE
		s.Own = t // the ranks hold different rows in an eager step
		if l.Shape.Heads&shapeflag.MegaTilesV020 != 0 {
			s.Flags |= mm.FlagMegaV020
		}
		if l.Shape.Heads&shapeflag.MegaTilesV026 != 0 {
			s.Flags |= mm.FlagMegaV026
		}
	}
	if l.Shape.Heads&shapeflag.CastsBias != 0 {
		dst = append(dst, stream(o.Row(l), e, e*fp32, e*bf16, 0, 0, g))
	}
	if !mega && l.Shape.Heads&shapeflag.QuantizedApart == 0 {
		// A rank quantizes its own rows, then gathers the group's (prepare_finalize/naive_dp_ep.py).
		before := len(dst)
		dst = quantizer(o.Row(l), l.Shape, out, t, s.M, h, g, dst)
		s.Linked = len(dst) > before && g != 0 && l.Shape.Heads&shapeflag.LinkedToQuantizer != 0
	}
	experts := problem(o.Row(l), dispatch.ProblemGroupedGEMM, s)
	if mega {
		// The engine picks the experts of this rank's rows in a launch of its own.
		rRoute, err := o.RowIn(l, Routing.Library, Routing.Variant)
		if err != nil {
			return dst, err
		}
		return append(dst, problem(rRoute, dispatch.ProblemReduction, motif.Shape{M: t, Batch: k, Groups: e, Flags: g}), experts), nil
	}
	if l.Shape.Heads&shapeflag.SeparateSelection == 0 {
		return append(dst, experts), nil
	}
	return modular(o, l, t, k, h, e, g, s.M, experts, dst)
}

// alikePicks is how many of the k picks of the group's alike rows the busiest of ep ranks holds, in thousandths, as the entry
// states them; 0 where it does not.
func alikePicks(l *plan.LoweredLayer, k, e, ep int64) int64 {
	switch {
	case l.Shape.Heads&shapeflag.AlikeFirst != 0:
		return 1000 * min(k, e/ep)
	case l.Shape.Heads&shapeflag.AlikeByBias != 0:
		return int64(math.Round(mm.MostPicks(e, e/ep, k) / motifs.Ratio(1, 1000)))
	}
	return 0
}

// below is the largest power of two of at most tokens (last_positive_power_of_2).
func below(tokens int64) int64 { return 1 << (bits.Len64(uint64(max(tokens, 1))) - 1) }

// above is the count of FlashInfer's finer list that a step of tokens rounds up to (map_to_hybrid_bucket): a power of two up to
// 256, then a multiple of 256 up to 2,048 and of 512 up to 4,096, then a power of two again.
func above(tokens int64) int64 {
	switch tokens = max(tokens, 1); {
	case tokens <= 256 || tokens > 4096:
		return 1 << bits.Len64(uint64(tokens-1))
	case tokens <= 2048:
		return (tokens + 255) / 256 * 256
	}
	return (tokens + 511) / 512 * 512
}

// modular is the launches the modular TRT-LLM classes make around FlashInfer's call: the top-k over this rank's t tokens
// (FusedTopKBiasRouter), the pack of the ids and weights of the m tokens the experts run and, for block FP8, the copy of
// FlashInfer's result into the caller's output (TrtLlmFp8ExpertsModular.apply, output.copy_).
func modular(o *forward.Lowerer, l *plan.LoweredLayer, t, k, h, e int64, g uint32, m int64, experts op.Problem, dst []op.Problem) ([]op.Problem, error) {
	rRoute, err := o.RowIn(l, Routing.Library, Routing.Variant)
	if err != nil {
		return dst, err
	}
	rEw, err := o.RowIn(l, Elementwise.Library, Elementwise.Variant)
	if err != nil {
		return dst, err
	}
	route := motif.Shape{M: t, Batch: k, Groups: e, Flags: g}
	if l.Shape.Heads&shapeflag.GroupedSelection != 0 {
		route.Flags = g | mm.FlagGroupedTopk
	} else if l.Shape.Format != MXFP4 {
		route.In, route.Flags = plan.DtypeFP32, g|mm.FlagBias // MiniMax's fp32 gate and sigmoid scores
	}
	const id, weight = 4, 4 // int32 ids; fp32 weights, and the packed int32
	rows := m * k
	dst = append(dst, problem(rRoute, dispatch.ProblemReduction, route))
	if l.Shape.Heads&shapeflag.PackInTorch != 0 {
		dst = append(dst, stream(rEw, rows, rows*id, rows*id, 1, 0, g), stream(rEw, rows, rows*weight, rows*bf16, 1, 0, g),
			stream(rEw, rows, rows*(id+bf16), rows*id, 1, 0, g))
	} else {
		dst = append(dst, stream(rEw, rows, rows*(id+weight), rows*id, 3, 0, g))
	}
	dst = append(dst, experts)
	if l.Shape.Format == FP8Block128 || l.Shape.Format == MXFP8 {
		dst = append(dst, stream(rEw, m*h, m*h*bf16, m*h*bf16, 0, 0, g))
	}
	return dst, nil
}

// Int4G32 is the compressed-tensors int4 weight with one bf16 scale per 32 elements (Kimi-K2.5's
// routed experts, quantization_config group_size 32).
var Int4G32 = units.QuantFormat{PayloadBits: 4, ScaleBits: 16, BlockElements: 32}

// Row is a kernel row's library and variant.
type Row struct{ Library, Variant string }

// MXFP4 is the stored format the role lowers: 4-bit payload, an 8-bit scale per 32 elements.
var MXFP4 = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 32}

// MXFP8 is e4m3 with an 8-bit scale per 32 elements.
var MXFP8 = units.QuantFormat{PayloadBits: 8, ScaleBits: 8, BlockElements: 32}

// NVFP4 is the 4-bit format with an e4m3 scale per 16 elements, whose activations are NVFP4 too.
var NVFP4 = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 16}

const (
	bf16 = 2
	fp32 = 4
)

// quantizer is what the engine launches to quantize the experts' activations before it calls FlashInfer: vLLM's
// moe_kernel_quantize_input (fused_moe/utils.py@3b3ffc97) and SGLang's moe_runner/flashinfer_trtllm.py. Block FP8 takes a
// second launch, the copy of the scales to one row a block over all the experts' rows (a1q_scale.t().contiguous()), unless
// the quantizer writes them in that order. bf16 activations need neither.
func quantizer(row facts.RowID, shape plan.PrimitiveShape, act plan.Dtype, rows, all, h int64, g uint32, dst []op.Problem) []op.Problem {
	const (
		quantOps = 5  // scale, clamp and round an element, as humming's
		word     = 4  // an fp32 scale
		block    = 16 // elements under one scale byte in NVFP4
		micro    = 32 // and in MXFP8
	)
	in := rows * h
	switch {
	case act == plan.DtypeNVFP4:
		return append(dst, stream(row, in, in*bf16, in/2+in/block, quantOps, 0, g))
	case act != plan.DtypeFP8:
		return dst
	case shape.Format != FP8Block128:
		return append(dst, stream(row, in, in*bf16, in+in/micro, quantOps, 0, g))
	}
	dst = append(dst, stream(row, in, in*bf16, in+in/shapeflag.ActFP8Group*word, quantOps, 0, g))
	if shape.Heads&shapeflag.ScalesInOrder == 0 {
		scales := all * h / shapeflag.ActFP8Group
		dst = append(dst, stream(row, scales, scales*word, scales*word, 0, 0, g))
	}
	return dst
}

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

// counts is the entry's problems. A verify's rows come in runs, one a request, and the tokens of a run pick alike, which every
// kernel's experts see.
func counts(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	from := len(dst)
	dst, err := problems(o, l, c, dst)
	if fresh := mm.FreshOfRuns(int64(max(c.Tokens, 1)), int64(c.SampledRows), int64(c.Requests)); err == nil && fresh > 0 && c.Pass == 0 {
		for i := from; i < len(dst); i++ {
			if dst[i].Desc.Kind == dispatch.ProblemGroupedGEMM {
				dst[i].Desc.Shape.Fresh = fresh
			}
		}
	}
	return dst, err
}

// problems is the entry's kernels at the step's token counts.
func problems(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	k, n, h, e := int64(l.Shape.M), int64(l.Shape.N), int64(l.Shape.K), int64(l.Shape.Experts)
	if k <= 0 || n <= 0 || h <= 0 || e <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): top_k %d, intermediate %d, hidden %d, experts %d", l.Layer, k, n, h, e)
	}
	t := max(o.Padded(c), 1)
	g := forward.GraphFlag(l, c.Launch)
	entry := Row{l.KernelImpl.Library, l.KernelImpl.Variant}
	for _, r := range []Row{TRTLLM, TritonMoE, FICutlass, FICuteDSL, DeepGEMM, OAI, Marlin, Humming} {
		if o.Stands(l, r.Library, r.Variant) {
			entry = r // an engine's own row for a launch sequence the role names (forward.Lowerer.Aliases)
			break
		}
	}
	switch entry {
	case TRTLLM:
		return trtllm(o, l, c, t, k, n, h, e, g, dst)
	case TritonMoE:
		return triton(o, l, c, t, k, n, h, e, g, dst)
	case FICutlass:
		return ficutlass(o, l, c, t, k, n, h, e, g, dst)
	case FICuteDSL:
		return ficuteDSL(o, l, c, t, k, n, h, e, g, dst)
	case DeepGEMM:
		return deepGEMM(o, l, c, t, k, n, h, e, g, dst)
	case DeepGEMMContiguous:
		return deepGEMMContiguous(o, l, c, t, k, n, h, e, g, dst)
	}
	ep := int64(max(l.Shape.KVHeads, 1))
	if ep > 1 && (Row{l.KernelImpl.Library, l.KernelImpl.Variant}) == Marlin && (l.Shape.Format == MXFP4 || l.Shape.Format == MXFP8) {
		return marlinEP(o, l, c, t, k, n, h, e, ep, g, dst)
	}
	if ep > 1 && entry == Humming && l.Shape.Format == MXFP4 && l.Shape.HeadDim == shapeflag.ActFP8Group {
		return hummingEP(o, l, c, t, k, n, h, e, ep, g, dst)
	}
	if ep > 1 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d) on %s %s is not lowered under expert parallelism %d",
			l.Layer, l.KernelImpl.Library, l.KernelImpl.Variant, ep)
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
	case MXFP8:
		in, wflags = plan.DtypeFP8, mm.FlagMicroscaled
	default:
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): weight format %+v has no lowering (MXFP4, MXFP8, int4 group 32)", l.Layer, l.Shape.Format)
	}
	gemm := func(row facts.RowID, nn, kk int64, down bool) op.Problem {
		// The group's alike dummy rows route as one pattern (kernel.Batch.GroupAlikeTokens).
		s := motif.Shape{M: t, N: nn, K: kk, Batch: k, Groups: e, In: in, Out: plan.DtypeBF16, Flags: g | wflags,
			Alike: min(int64(c.GroupAlikeTokens), t), Spread: int64(l.Shape.Spread), SpreadGrowth: int64(l.Shape.SpreadGrowth)}
		if down {
			s.Flags |= mm.FlagDown
		}
		return problem(row, dispatch.ProblemGroupedGEMM, s)
	}
	switch entry {
	case OAI:
		// TRITON (OAI) on CUDA: intermediate round_up 64, hidden unpadded (oracle/mxfp4.py:1056-1057).
		ip := roundUp(n, 64)
		row := o.Row(l)
		route := motif.Shape{M: t, Batch: k, Groups: e, Flags: g}
		if l.Shape.Heads&shapeflag.OAIRebuild != 0 {
			route.Flags |= mm.FlagRebuild
		}
		up, down := gemm(row, 2*ip, h, false), gemm(row, h, ip, true)
		if l.Shape.Heads&shapeflag.OAIKernels36 != 0 {
			for _, s := range []*motif.Shape{&route, &up.Desc.Shape, &down.Desc.Shape} {
				s.Flags |= mm.FlagKernels36
			}
		}
		dst = append(dst, problem(row, dispatch.ProblemScan, route),
			up, down,
			problem(row, dispatch.ProblemReduction, motif.Shape{M: t, N: h, Batch: k, Flags: g}))
		return dst, nil
	case Humming:
		if in == plan.DtypeMXFP4 {
			return humming(o, l, t, k, n, h, e, g, gemm, dst)
		}
		if l.Shape.HeadDim != 0 {
			return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): block-FP8 activations on Humming are lowered over MXFP4 weights", l.Layer)
		}
		return marlin(o, l, t, k, n, h, e, g, gemm, dst)
	case Marlin:
		return marlin(o, l, t, k, n, h, e, g, gemm, dst)
	}
	return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d) names row %s %s, which no expert lowering runs",
		l.Layer, l.KernelImpl.Library, l.KernelImpl.Variant)
}

// humming is HummingIndexedExperts over MXFP4 weights (fused_moe/experts/fused_humming_moe.py:902-997
// @3b3ffc97): the MXFP4 oracle's Humming padding (the intermediate to 64, the hidden size unpadded:
// oracle/mxfp4.py:1056-1057), the router's top-k and moe_align_block_size (row vllm-csrc
// _moe_C.routing, prepare_humming_moe_kwargs :801-878), the w13 GEMM, the w2 input pass
// (process_input with the activation: SiLU-and-mul over the gate-up output), the w2 GEMM and
// moe_fused_mul_sum over the top-k rows. Under block-FP8 activations (Shape.HeadDim ActFP8Group)
// Humming quantizes each GEMM's input itself (may_process_input, :320-380): the w13 input pass
// quantizes the hidden states to e4m3 per 128-element group, and the w2 pass writes e4m3 and its
// group scales; both GEMMs read FP8 activations.
func humming(o *forward.Lowerer, l *plan.LoweredLayer, t, k, n, h, e int64, g uint32,
	gemm func(facts.RowID, int64, int64, bool) op.Problem, dst []op.Problem) ([]op.Problem, error) {
	a8 := false
	switch l.Shape.HeadDim {
	case 0:
	case shapeflag.ActFP8Group:
		a8 = true
	default:
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): Humming's activations are bf16 or block FP8 in groups of %d, not %d",
			l.Layer, shapeflag.ActFP8Group, l.Shape.HeadDim)
	}
	ip := roundUp(n, 64)
	rRoute, err := o.RowIn(l, Routing.Library, Routing.Variant)
	if err != nil {
		return dst, err
	}
	rAct, err := o.RowIn(l, Activation.Library, Activation.Variant)
	if err != nil {
		return dst, err
	}
	rEw, err := o.RowIn(l, Elementwise.Library, Elementwise.Variant)
	if err != nil {
		return dst, err
	}
	row := o.Row(l)
	route := motif.Shape{M: t, Batch: k, Groups: e, Flags: g}
	if l.Shape.Heads == shapeflag.RouterGrouped {
		route.Flags |= mm.FlagGroupedTopk
	}
	rows := t * k
	g13, g2 := gemm(row, 2*ip, h, false), gemm(row, h, ip, true)
	dst = append(dst, problem(rRoute, dispatch.ProblemReduction, route), problem(rRoute, dispatch.ProblemScan, route))
	if !a8 {
		return append(dst, g13,
			stream(rAct, rows*ip, rows*2*ip*bf16, rows*ip*bf16, 6, 2, g),
			g2,
			stream(rEw, t*h, rows*h*bf16, t*h*bf16, k, 0, g)), nil
	}
	rQuant, err := o.RowIn(l, Quant.Library, Quant.Variant)
	if err != nil {
		return dst, err
	}
	g13.Desc.Shape.Flags |= mm.FlagActFP8
	g2.Desc.Shape.Flags |= mm.FlagActFP8
	// The group quantization's operations per element, as the block-FP8 Triton path counts them.
	const quantOps = 5
	q := func(rows, width int64) int64 { return rows*width + rows*(width/shapeflag.ActFP8Group)*4 }
	return append(dst,
		stream(rQuant, t*h, t*h*bf16, q(t, h), quantOps, 0, g),
		g13,
		stream(rAct, rows*ip, rows*2*ip*bf16, q(rows, ip), 6+quantOps, 2, g),
		g2,
		stream(rEw, t*h, rows*h*bf16, t*h*bf16, k, 0, g)), nil
}

// The routing sort's keys are the expert ids and a sentinel per expert held elsewhere, below 2·e (CubKeyValueSorter,
// csrc/moe/permute_unpermute_kernels/moe_permute_unpermute_kernel.cu@3b3ffc97). CUB sorts up to radixTile pairs of int32 in
// one block, one launch (Policy900's SingleTilePolicy, 256 threads of 19 items); above, a histogram and a scan ahead of one
// pass per radixDigit bits of the key (InvokeOnesweep; cub/device/dispatch/dispatch_radix_sort.cuh, NVIDIA/cccl v2.7.0).
const (
	radixTile  = 256 * 19
	radixDigit = 8
)

// sortPairs is cub::DeviceRadixSort::SortPairs over n int32 keys and values below limit, as streams on row.
func sortPairs(row facts.RowID, n, limit int64, g uint32, dst []op.Problem) []op.Problem {
	const word = 4
	pass := stream(row, n, 2*n*word, 2*n*word, 1, 0, g)
	if n <= radixTile {
		return append(dst, pass)
	}
	passes := roundUp(int64(bits.Len64(uint64(limit-1))), radixDigit) / radixDigit
	bins := passes << radixDigit
	dst = append(dst, stream(row, n, n*word, bins*word, 1, 0, g), stream(row, bins, bins*word, bins*word, 1, 0, g))
	for ; passes > 0; passes-- {
		dst = append(dst, pass)
	}
	return dst
}

// hummingEP is HummingGroupedExperts over MXFP4 weights with block-FP8 activations, across data-parallel ranks
// (fused_humming_moe.py:1011-1128, moe_permute_unpermute.py:145-322, csrc/moe/moe_permute_unpermute_op.cu@3b3ffc97):
//
//   - the router's top-k and the hidden states' group quantization, both over this rank's t tokens: block-FP8 activations are
//     quantized ahead of the dispatch (_prequantizes_dispatch_activation; get_humming_moe_quant_config states the group), which
//     gathers them so (coll RoleMoEDispatch, the entry's Format);
//   - moe_permute over the group's tg tokens: two fills and copies of the ids, their mapping to this rank's experts, the
//     sort, the experts' offsets, and the copy of each row routed here into its expert's place; then, in PyTorch, the scales
//     gathered by the same order (a clamp, a division and an index over all tg·k rows);
//   - the w13 GEMM, the activation with its quantization, bounded to the rows routed here, and the w2 GEMM;
//   - moe_unpermute, the weighted sum of a token's rows held here.
//
// Rows routed here are the busiest rank's (Batch.ExpertRankTokens). The rank holds e/ep experts unsharded, as marlinEP's.
func hummingEP(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, t, k, n, h, e, ep int64, g uint32, dst []op.Problem) ([]op.Problem, error) {
	if e%ep != 0 || !mm.EPWidthOK(ep) || h%shapeflag.ActFP8Group != 0 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): %d experts over %d ranks, hidden %d", l.Layer, e, ep, h)
	}
	var rows [4]facts.RowID
	for i, r := range []Row{Routing, Activation, Elementwise, Quant} {
		var err error
		if rows[i], err = o.RowIn(l, r.Library, r.Variant); err != nil {
			return dst, err
		}
	}
	rRoute, rAct, rEw, rQuant := rows[0], rows[1], rows[2], rows[3]
	const (
		word     = 4 // an int32 or an fp32 scale
		quantOps = 5 // the group quantization's operations per element, as humming's
	)
	tg, ip := o.GroupTokens(c, int(ep)), roundUp(n, 64)
	busy := busiestRankTokens(c, tg, k, ep)
	all, own := tg*k, max((max(tg, busy)*k+ep-1)/ep, 1)
	scales := h / shapeflag.ActFP8Group * word
	quantized := func(rows, width int64) int64 { return rows * (width + width/shapeflag.ActFP8Group*word) }
	gemm := func(nn, kk int64, flags uint32) op.Problem {
		return problem(o.Row(l), dispatch.ProblemGroupedGEMM, motif.Shape{M: tg, N: nn, K: kk, Batch: k, Groups: e,
			Spread: int64(l.Shape.Spread), SpreadGrowth: int64(l.Shape.SpreadGrowth), Busy: busy, In: plan.DtypeMXFP4, Out: plan.DtypeBF16, Flags: g | flags | mm.FlagActFP8 | mm.EPFlags(ep)})
	}
	index := stream(rEw, all, all*word, all*word, 1, 0, g)
	dst = append(dst,
		problem(rRoute, dispatch.ProblemReduction, motif.Shape{M: t, Batch: k, Groups: e, Flags: g}),
		stream(rQuant, t*h, t*h*bf16, quantized(t, h), quantOps, 0, g),
		index, index, index, index)
	dst = sortPairs(rEw, all, 2*e, g, dst)
	return append(dst,
		index,
		stream(rEw, own*h, own*h, own*h, 0, 0, g),
		index, index, stream(rEw, all*(h/shapeflag.ActFP8Group), all*scales, all*scales, 0, 0, g),
		gemm(2*ip, h, 0),
		stream(rAct, own*ip, own*2*ip*bf16, quantized(own, ip), 6+quantOps, 2, g),
		gemm(h, ip, mm.FlagDown),
		stream(rEw, tg*h, own*h*bf16, tg*h*bf16, k, 0, g)), nil
}

// marlinEP is MarlinExperts under the naive data-parallel expert dispatch (DeepSeek-V4 DP-EP on sm90:
// "Using MarlinExperts" with MoEPrepareAndFinalizeNaiveDPEPModular). The router's top-k runs on this
// rank's own t tokens before prepare (fused_moe/runner/moe_runner.py: select_experts, then
// prepare_finalize.prepare), the dispatch gathers the group's tg tokens (coll RoleMoEDispatch), and
// fused_marlin_moe runs on all tg with the expert map (experts/marlin_moe.py:309-369@v0.25.1):
// moe_align_block_size over tg x k ids and the global experts (ids outside this rank's e/ep map to -1);
// the two Marlin GEMMs over the rows routed to this rank's e/ep experts (the busiest rank's drawn
// assignments, Batch.ExpertRankTokens, else tg·k/ep); the activation over all tg·k rows of its
// intermediate cache and the top-k sum over tg (both sized by M·top_k, not by the routed rows). The
// intermediate is not sharded (expert-parallel MoE tensor-parallel size 1, fused_moe/config.py
// FusedMoEParallelConfig.make). MXFP8 weights are MiniMax-M3's at 93d8f834, where fused_marlin_moe takes its block size from
// all tg tokens over this rank's experts (M is not scaled to them first), and every rank already holds the tokens where
// the ranks share a tensor-parallel group (MarlinOwnTokens).
func marlinEP(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, t, k, n, h, e, ep int64, g uint32, dst []op.Problem) ([]op.Problem, error) {
	if e%ep != 0 {
		return dst, fmt.Errorf("layer 5 (operators): experts entry (layer %d): %d experts over %d ranks", l.Layer, e, ep)
	}
	tg := t
	if l.Shape.Format != MXFP8 || l.Shape.Heads&shapeflag.MarlinOwnTokens == 0 {
		tg = o.GroupTokens(c, int(ep))
	}
	el := e / ep
	rows := (tg*k + ep - 1) / ep
	if c.ExpertRankTokens > 0 {
		rows = max(rows, int64(c.ExpertRankTokens))
	}
	alike, picks := min(int64(c.GroupAlikeTokens), tg), alikePicks(l, k, e, ep)
	if picks > 0 && alike > 0 {
		rows = max(rows, ((tg-alike)*k+ep-1)/ep+(alike*picks+999)/1000) // the rank that holds the most of their picks
	}
	tl := max((rows+k-1)/k, 1) // the local GEMMs' token count: tl·k rows over el experts
	in, wflags := plan.DtypeMXFP4, uint32(0)
	var local, global [3]int64 // the tokens each problem's block size is picked at, over el and over e experts
	ip, hp := roundUp(n, 128), roundUp(h, 256)
	if l.Shape.Format == MXFP8 {
		in, wflags, ip, hp = plan.DtypeFP8, mm.FlagMicroscaled, n, h
		local[0], global[0] = tg, tg*ep
	} else if l.Shape.Heads&shapeflag.MarlinGroupBlocks != 0 {
		local[0], global[0] = tg, tg*ep
	}
	gemm := func(row facts.RowID, nn, kk int64, down bool) op.Problem {
		// tl tokens over el experts leave an expert idle nearly as often as the group's tokens over all e do, at any spread.
		s := motif.Shape{M: tl, N: nn, K: kk, Batch: k, Groups: el, Spread: int64(l.Shape.Spread), SpreadGrowth: int64(l.Shape.SpreadGrowth), In: in, Out: plan.DtypeBF16, Flags: g | wflags, Wide: local}
		if down {
			s.Flags |= mm.FlagDown
		}
		return problem(row, dispatch.ProblemGroupedGEMM, s)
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
		dst = append(dst, stream(rEw, tg*hp, tg*h*bf16, tg*hp*bf16, 0, 0, g))
	}
	top := marlinRouter(l, motif.Shape{M: t, Batch: k, Groups: e, Flags: g})
	align := motif.Shape{M: tg, Batch: k, Groups: e, Flags: g, Wide: global}
	all := tg * k
	dst = append(dst,
		problem(rRoute, dispatch.ProblemReduction, top),
		problem(rRoute, dispatch.ProblemScan, align),
		gemm(row, 2*ip, hp, false),
		stream(rAct, all*ip, all*2*ip*bf16, all*ip*bf16, 6, 2, g),
		gemm(row, hp, ip, true),
		stream(rEw, tg*hp, all*hp*bf16, tg*hp*bf16, k, 0, g))
	if hp != h {
		dst = append(dst, stream(rEw, tg*h, tg*hp*bf16, tg*h*bf16, 0, 0, g))
	}
	return dst, nil
}

// marlinRouter is route, the router's top-k ahead of the Marlin experts, as the entry's Shape.Heads states it.
func marlinRouter(l *plan.LoweredLayer, route motif.Shape) motif.Shape {
	switch {
	case l.Shape.Heads == shapeflag.RouterGrouped:
		route.Flags |= mm.FlagGroupedTopk
	case l.Shape.Format == MXFP8 && l.Shape.Heads&shapeflag.MarlinSigmoid != 0:
		route.In = plan.DtypeFP32
		route.Flags |= mm.FlagBias
	}
	return route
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
	rRoute, err := o.RowIn(l, Routing.Library, Routing.Variant)
	if err != nil {
		return dst, err
	}
	rAct, err := o.RowIn(l, Activation.Library, Activation.Variant)
	if err != nil {
		return dst, err
	}
	rEw, err := o.RowIn(l, Elementwise.Library, Elementwise.Variant)
	if err != nil {
		return dst, err
	}
	row := o.Row(l)
	if hp != h {
		dst = append(dst, stream(rEw, t*hp, t*h*bf16, t*hp*bf16, 0, 0, g))
	}
	route := motif.Shape{M: t, Batch: k, Groups: e, Flags: g}
	if l.Shape.Heads == shapeflag.RouterGrouped {
		route.Flags |= mm.FlagGroupedTopk
	}
	rows := t * k
	dst = append(dst,
		problem(rRoute, dispatch.ProblemReduction, marlinRouter(l, route)),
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
