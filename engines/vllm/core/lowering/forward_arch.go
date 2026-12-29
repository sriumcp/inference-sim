// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). The per-architecture decoder layers of the layered forward (forward.go), each lowered
// as round 3's pin recipe states it (step/recipes/vllm-0.35.0.py, 88021c79a), re-cited at 3b3ffc97.

package lowering

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"strconv"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// computeCapability10 is whether arch is a Blackwell datacenter part's: sm_100a (B200, GB200) or sm_103a (B300, GB300).
// vLLM and FlashInfer test the major capability alone (is_device_capability_family(100)).
func computeCapability10(arch string) bool { return strings.HasPrefix(arch, "sm_10") }

// forwardBuilder carries what a decoder layer's lowering reads and the rows its launches name
// beyond its entries (plan.ForwardRows).
type forwardBuilder struct {
	entry func(layer int, role string, r forwardRow, s plan.PrimitiveShape, coll bool, eager bool)
	H, tp int
	// ep is the expert-parallel width (1: none).
	ep  int
	eng vllmsettings.Settings
	// build is what the pool's named build runs where the pin runs something else.
	build engineconfig.Runs
	extra map[forwardRow]bool
	base  []forwardRow
	// head, when a layer sets it, adds the architecture's head entries after the sampler's.
	head func(last, vocab int)
	// last is the entry appended last (nil before any).
	last func() *plan.LoweredLayer
	// finalNorm, when a layer sets it, emits the head's final norm in place of the Inductor one.
	finalNorm func(last int)
	// eagerMin is the fewest padded tokens of an eager step under VLLM_COMPILE (the capture ceiling + 1,
	// where non-uniform steps up to it run piecewise graphs); 0 where the plan states no such ceiling.
	eagerMin int
	// mxfp4 is the MXFP4 MoE backend the plan states for the routed experts (selectMXFP4Backend), "" if none.
	mxfp4 string
	// arch is the rows' target architecture and kvBytes the KV cache's element bytes (plan.Cache).
	arch    string
	kvBytes float64
	// weights is the graph's weight type, which a node that states none has.
	weights model.DType
	// eagerAttention, when a layer sets it, replaces hostEagerAttention (the FA pair) in the plan's
	// host actions: the backend's own count of an attention layer's split operations.
	// scoresFilled is that a layer carries the step's fill of MiniMax-M3's index-score buffer.
	scoresFilled   bool
	eagerAttention *plan.HostCount
}

// join marks the last entry as the start of an overlap region (plan.LoweredLayer.Join).
func (f *forwardBuilder) join() {
	if l := f.last(); l != nil {
		l.Join = true
	}
}

// addShared adds the shared expert's output to the routed experts' once both streams are done (moe_runner.py shared_output +
// fused_output): one kernel with the routed scale in a compiled model; a model that runs eagerly launches row for each of steps.
func (f *forwardBuilder) addShared(layer, h int, row forwardRow, steps int) {
	f.addBase(row)
	for s := steps; s > 0; s-- {
		read := h * bf16Bytes
		if s == 1 {
			read *= 2
		}
		f.entry(layer, plan.RoleTokenStream, row, plan.PrimitiveShape{N: h, K: read, M: h * bf16Bytes, Heads: 1}, false, false)
		if s == steps {
			f.join()
		}
	}
}

// The gate of DeepSeek's width runs a kernel written for it up to smallRouterTokens tokens (gate_linear.py GateLinear.forward,
// csrc/moe/dsv3_router_gemm_float_out.cu).
const smallRouterTokens, smallRouterWidth = 16, 7168

// router is the gate over experts experts of hidden size h, which joins the auxiliary stream where joins, and, where casts, the cast of its bf16 scores to fp32, which the
// small kernel's callers launch as well.
func (f *forwardBuilder) router(layer, experts, h int, joins, casts bool) {
	var above plan.StepWhen
	if !f.build.NoSmallRouter && h == smallRouterWidth && (experts == 256 || experts == 384) {
		f.addBase(rowFP32Router)
		f.entry(layer, plan.RoleGateFP32, rowFP32Router, plan.PrimitiveShape{M: smallRouterTokens, N: experts, K: h, Format: bf16Format}, false, false)
		f.last().When.MaxTokens, f.last().Join = smallRouterTokens, joins
		above.MinTokens = smallRouterTokens + 1
	}
	f.entry(layer, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: experts, K: h, Format: bf16Format}, false, false)
	f.last().When, f.last().Join = above, joins
	if casts {
		f.addBase(rowAten)
		f.entry(layer, plan.RoleTokenStream, rowAten, plan.PrimitiveShape{N: experts, K: experts * bf16Bytes, M: experts * fp32Bytes, Heads: 1}, false, false)
	}
}

// lane puts the last entry on stream s at most max padded tokens (0: always).
func (f *forwardBuilder) lane(s, max int) {
	if l := f.last(); l != nil {
		l.Stream, l.StreamMaxTokens = s, max
	}
}

// layerFunc lowers decoder layer i of kind.
type layerFunc func(f *forwardBuilder, i int, kind *model.LayerKind) error

// rows is the forward's extra rows: the architecture's in its order, then any other in table order.
func (f *forwardBuilder) rows(extra map[forwardRow]bool) []forwardRow {
	out := append([]forwardRow(nil), f.base...)
	seen := map[forwardRow]bool{}
	for _, r := range out {
		seen[r] = true
	}
	for _, r := range allRows {
		if extra[r] && !seen[r] {
			out = append(out, r)
			seen[r] = true
		}
	}
	return out
}

var (
	bf16Format  = units.QuantFormat{PayloadBits: 16}
	fp32Format  = units.QuantFormat{PayloadBits: 32}
	mxfp4Format = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 32}
	nvfp4Format = units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 16}
)

// gptOssLayer: gpt_oss.py:142-156 (qkv and o projections), :116-131 (YaRN rotary, Inductor);
// flash_attn.py:563-566,595,871-905 (FA3 with sinks; window W-1); gate_linear.py:87-92 (router);
// oracle/mxfp4.py:460-498 (MXFP4 experts); cuda.py:773-801 (AR + add-RMSNorm, two per layer).
func gptOssLayer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	f.base = []forwardRow{rowCustomAR, rowMoERouting, rowActAndMul, rowAten}
	att, ex := nodeOf(kind, model.Op("Attention"), ""), nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	router := nodeOf(kind, model.Op("GEMM"), "router")
	if att == nil || ex == nil || router == nil {
		return fmt.Errorf("layer 6 (engine lowering): gpt-oss layer kind %q lacks its attention, router or experts", kind.ID)
	}
	tp, H, entry := f.tp, f.H, f.entry
	hq, hk, d := att.NumQHeads/tp, max(att.NumKVHeads/tp, 1), att.HeadDim
	moe, activations := rowOAIMoE, 0
	switch f.mxfp4 {
	case mxfp4Marlin:
		moe = rowMarlinMoE
	case mxfp4Triton:
	case mxfp4Humming:
		// A stated humming: HummingIndexedExperts at bf16 activations (gpt-oss's checkpoint states no
		// MoE activation, so _humming_input_schema keeps Humming's BF16 default, oracle/mxfp4.py:1118-1128).
		f.base = append(f.base, rowHumming)
		moe = rowHumming
	case "":
		if f.eng.MoEBackend == "marlin" {
			moe = rowMarlinMoE
		} else if computeCapability10(f.arch) {
			// FLASHINFER_TRTLLM_MXFP4_BF16 leads gpt-oss's list and takes compute capability 10
			// (oracle/mxfp4.py _get_priority_backends_for_gpt_oss, trtllm_mxfp4_moe.py _supports_current_device).
			moe = rowTRTLLMMoE
			if f.eng.MXFP8MoEActivation {
				// FLASHINFER_TRTLLM_MXFP4_MXFP8 quantizes the activations before the fused call (oracle/mxfp4.py:361-364).
				activations = shapeflag.ActFP8Group
			}
		}
	default:
		return fmt.Errorf("layer 6 (engine lowering): gpt-oss's experts run on moe_backend %q at the pin; the layered forward lowers "+
			"the OAI Triton, Marlin and Humming kernels only (state moe_backend: marlin, triton or humming)", f.mxfp4)
	}
	library := 0
	switch {
	case moe == rowOAIMoE:
		if f.build.TritonKernels36 {
			library |= shapeflag.OAIKernels36
		}
		if f.build.RoutesTwice {
			library |= shapeflag.OAIRebuild
		}
	}
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: (hq + 2*hk) * d, K: H, Format: bf16Format}, false, false)
	entry(i, plan.RoleRotary, rowInductor, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d}, false, false)
	attention, cache, cacheDtype, err := f.cachedAttention(d)
	if err != nil {
		return err
	}
	entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: cache}, false, false)
	entry(i, plan.RoleAttention, attention, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Window: att.Window, Dtype: cacheDtype}, false, false)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: hq * d, Format: bf16Format}, false, false)
	f.allReduceNorm(i, H)
	entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: H, Format: bf16Format}, false, false)
	padded := H
	if moe == rowMarlinMoE || moe == rowTRTLLMMoE && (activations != shapeflag.ActFP8Group || f.build.PadsExperts) {
		padded = (H + mxfp4HiddenAlign - 1) / mxfp4HiddenAlign * mxfp4HiddenAlign
	}
	if padded > H { // moe_runner.py _maybe_pad_hidden_states: F.pad, one Inductor kernel
		entry(i, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: padded, K: H * bf16Bytes, M: padded * bf16Bytes, Heads: 1}, false, false)
	}
	entry(i, plan.RoleExperts, moe, plan.PrimitiveShape{M: ex.TopK, N: ex.N / tp, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: mxfp4Format, Heads: library, HeadDim: activations}, false, false)
	if padded > H && tp > 1 && (moe == rowMarlinMoE || f.build.PadsExperts) {
		f.allReduceThenNorm(i, padded, H)
	} else {
		f.allReduceNorm(i, H)
	}
	if moe == rowTRTLLMMoE && f.eagerMin > 0 {
		entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
		if l := f.last(); l != nil {
			l.EagerHost = &[]plan.HostTerm{{Count: gptOssEagerHost(f.build.PadsExperts, tp > 1), MinTokens: f.eagerMin}}
		}
	}
	return nil
}

// gpt-oss's Python a layer on FlashInfer's TRT-LLM experts, which runs only in a step above the capture ceiling, net of a frame per launch, by code
// analysis. The pieces it shares with MiniMax-M2's layer on FlashInfer's experts are that layer's counted ones (minimaxEagerEP).
//   - gptOssEagerExperts (v0.20.2): moe_forward and the monolithic path below it (moe_runner.py _forward_impl, _apply_quant_method;
//     modular_kernel.py FusedMoEKernelMonolithicImpl.apply) 95 frames, 3 operations, 51 views; the MXFP8 quantizer (no_dp_ep.py _quantize_input;
//     mxfp8_e4m3_quantize allocates the values and the scales) 6, 2, 0; TrtLlmMxfp4ExpertsMonolithic.apply (the cast logits, the output) 24, 2, 0;
//     FlashInfer's call with one tuner lookup, which allocates the ids and the weights (fused_moe/core.py) 75, 4, 28; the attention beyond the split
//     pair 3, 0, 3.
//   - gptOssEagerOlder: the releases whose quantization method calls FlashInfer itself (quantization/mxfp4.py apply, up to v0.16), with no runner, kernel or
//     prepare step between: 65 frames and 2 operations fewer.
//   - gptOssEagerReduces: the two all-reduces under tensor parallelism.
var (
	gptOssEagerExperts = plan.HostCount{Ops: 11, Views: 82, Frames: 203}
	gptOssEagerOlder   = plan.HostCount{Ops: 9, Views: 48, Frames: 138}
	gptOssEagerReduces = plan.HostCount{Ops: 2, Views: 44, Frames: 32}
)

func gptOssEagerHost(older, reduces bool) plan.HostCount {
	n := gptOssEagerExperts
	if older {
		n = gptOssEagerOlder
	}
	if reduces {
		n = n.Add(gptOssEagerReduces)
	}
	return n
}

// mxfp4HiddenAlign is what Marlin's and TRT-LLM's MXFP4 experts round the hidden size to (oracle/mxfp4.py
// mxfp4_round_up_hidden_size_and_intermediate_size).
const mxfp4HiddenAlign = 256

// allReduceNorm is a residual all-reduce and the RMS norm after it: one FlashInfer call, or, in a release whose
// optimization levels leave fuse_allreduce_rms off (engineconfig.Runs.AllReduceApart), vLLM's own all-reduce, then the norm.
func (f *forwardBuilder) allReduceNorm(layer, h int) {
	if f.build.AllReduceApart {
		f.allReduceThenNorm(layer, h, h)
		return
	}
	if f.build.ClonesReduced && f.tp > 1 {
		f.entry(layer, plan.RoleTokenStream, rowInductor, cloneShape(h), false, false)
	}
	f.entry(layer, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: h}, true, false)
}

// cloneShape is a launch that copies one bf16 row of h a token.
func cloneShape(h int) plan.PrimitiveShape {
	return plan.PrimitiveShape{N: h, K: h * bf16Bytes, M: h * bf16Bytes}
}

// allReduceThenNorm is vLLM's own all-reduce of the reduced width, then the RMS norm of the first h.
func (f *forwardBuilder) allReduceThenNorm(layer, reduced, h int) {
	f.entry(layer, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: reduced}, true, false)
	f.entry(layer, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: h, K: 2 * h * bf16Bytes, M: 2 * h * bf16Bytes, Heads: rmsNormOps}, false, false)
}

const (
	bf16Bytes  = 2
	fp32Bytes  = 4
	rmsNormOps = 5 // an RMS norm's CUDA-core operations per element (square, sum, scale, weight, add)
)

// fp32GateMaxTokensSM90 is the most tokens fp32_router_gemm takes on sm90 when the bf16x3 kernel is
// allowed (gate_linear.py:443-445 _SM90_FP32_ROUTER_GEMM_MAX_TOKENS, :572-587@3b3ffc97); the
// fp32 kernel exists for these (hidden, experts) only (:54-60 FP32_SUPPORTED_SHAPES).
const fp32GateMaxTokensSM90 = 24

// fp32LinearGate is gateAboveLinear, or op/forward/gate's AboveLinearTF32 where VLLM_FLOAT32_MATMUL_PRECISION lets
// torch round fp32 products to TF32: the worker passes it to torch.set_float32_matmul_precision
// (vllm/v1/worker/gpu_worker.py:122-124@v0.20.0). A value vLLM does not list stops its startup and is refused.
func (f *forwardBuilder) fp32LinearGate() (int, error) {
	switch p := f.eng.Float32MatmulPrecision; p {
	case "", "highest":
		return shapeflag.AboveLinear, nil
	case "high", "medium":
		return shapeflag.AboveLinearTF32, nil
	default:
		return 0, fmt.Errorf("layer 6 (engine lowering): env VLLM_FLOAT32_MATMUL_PRECISION=%q is not highest, high or medium (vllm/envs.py)", p)
	}
}

var fp32GateShapes = map[[2]int]bool{{3072, 256}: true, {6144, 128}: true, {5120, 256}: true, {4096, 352}: true, {8192, 256}: true}

// minimaxM2Layer: minimax_m2.py:301-313 (fp8 block qkv and o projections), the TP q/k RMSNorm
// (minimax_rms_norm/rms_norm_tp.py:209-252), neox rotary (minimax_m2.py:194-203,243; native ->
// Inductor), FA3 (flash_attn.py), the fp32-weight gate (gate_linear.py:336-346,545-591), the
// block-FP8 experts (Triton at expert parallelism 1: fused_moe/oracle/fp8.py:128-138,543-547) and two
// AR + add-RMSNorm (cuda.py:773-801).
func minimaxM2Layer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	f.base = []forwardRow{rowCustomAR, rowTritonEW, rowCuteDSLLinear}
	f.base = append(f.base, fp8LinearRows...)
	if f.ep > 1 {
		f.base = append(f.base, rowMoERouting)
	} else {
		f.base = append(f.base, tritonMoERows...)
	}
	att, ex := nodeOf(kind, model.Op("Attention"), ""), nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	router := nodeOf(kind, model.Op("GEMM"), "router")
	if att == nil || ex == nil || router == nil {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M2 layer kind %q lacks its attention, router or experts", kind.ID)
	}
	// The NVFP4 checkpoint keeps its attention projections in bf16 (the graph's weight_dtype) and quantizes the
	// experts alone, weights and activations.
	nvfp4 := ex.WeightDType == model.DTypeNVFP4
	experts, expertN, err := minimaxExperts(f, ex.N)
	if err != nil {
		return err
	}
	expertFormat := fp8BlockMoEFormat
	if nvfp4 {
		if experts != rowTRTLLMMoE {
			return fmt.Errorf("layer 6 (engine lowering): MiniMax-M2's NVFP4 experts are lowered on FlashInfer's TRT-LLM kernels (compute capability 10) only")
		}
		expertFormat = nvfp4Format
	}
	if router.WeightDType != "fp32" || !fp32GateShapes[[2]int{f.H, router.N}] {
		return fmt.Errorf("layer 6 (engine lowering): MiniMax-M2's gate (hidden %d, experts %d, weight %q) has no fp32_router_gemm instance", f.H, router.N, router.WeightDType)
	}
	actQuant, err := f.tritonActQuant(experts)
	if err != nil {
		return err
	}
	tp, H, entry := f.tp, f.H, f.entry
	hq, hk, d := att.NumQHeads/tp, max(att.NumKVHeads/tp, 1), att.HeadDim
	qkvRow, oRow, linearFormat := rowCublas, rowCublas, bf16Format
	if !nvfp4 {
		linearFormat = fp8BlockFormat
		if qkvRow, err = f.fp8BlockLinearRow((hq+2*hk)*d, H); err != nil {
			return err
		}
		if oRow, err = f.fp8BlockLinearRow(H, hq*d); err != nil {
			return err
		}
	}
	entry(i, plan.RoleLinear, qkvRow, plan.PrimitiveShape{N: (hq + 2*hk) * d, K: H, Format: linearFormat}, false, false)
	qkNorm := rowLamportQK
	if f.build.QKNormApart {
		qkNorm = rowTritonEW // the variances cross vLLM's own all-reduce between two Inductor kernels
	}
	entry(i, plan.RoleQKNorm, qkNorm, plan.PrimitiveShape{N: (hq + hk) * d}, true, false)
	// Partial rotary: the model's rotary_dim (64, config.json) is not in the catalog graph, so the
	// rotary prices the full head dim (a graph gap: round 3 reads rotary_dim from config.json).
	entry(i, plan.RoleRotary, rowInductor, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d}, false, false)
	attRow, cache, cacheDtype, err := f.cachedAttention(d)
	if err != nil {
		return err
	}
	entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: cache}, false, false)
	entry(i, plan.RoleAttention, attRow, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Window: att.Window, Dtype: cacheDtype}, false, false)
	entry(i, plan.RoleLinear, oRow, plan.PrimitiveShape{N: H, K: hq * d, Format: linearFormat}, false, false)
	f.allReduceNorm(i, H)
	gateMax, gateAbove := fp32GateMaxTokensSM90, 0
	linearGate, err := f.fp32LinearGate()
	if err != nil {
		return err
	}
	if f.build.LinearGate {
		gateMax, gateAbove = f.build.LinearGateRows, linearGate
	}
	entry(i, plan.RoleGateFP32, rowFP32Router, plan.PrimitiveShape{M: gateMax, N: router.N, K: H, Heads: gateAbove, Format: fp32Format}, false, false)
	scoring := shapeflag.ScoringSigmoidBias
	if experts == rowTRTLLMMoE {
		scoring = shapeflag.OwnTokens
	}
	if experts == rowTRTLLMMoE && f.build.PacksExpertsInTorch {
		scoring |= shapeflag.SeparateSelection | shapeflag.PackInTorch
		f.addBase(rowMoERouting)
		f.addBase(rowAten)
	}
	// Across data-parallel ranks the group's tokens are gathered before the experts and scattered after them
	// (fused_moe/prepare_finalize/naive_dp_ep.py:112-208), as MiniMax-M3's are (m3Experts).
	across := f.ep > 1 && tp == 1
	if across {
		if experts != rowTRTLLMMoE {
			return fmt.Errorf("layer 6 (engine lowering): MiniMax-M2's experts across data-parallel ranks are lowered on FlashInfer's TRT-LLM kernels only")
		}
		scoring &^= shapeflag.OwnTokens // the group's tokens, not this rank's own
		scoring |= f.paddingPicks(!f.build.PacksExpertsInTorch)
		f.addBase(rowGather)
		f.addBase(rowReduceScatter)
		entry(i, plan.RoleMoEDispatch, rowGather, plan.PrimitiveShape{N: H, M: ex.TopK}, false, false)
		f.last().Collective = &plan.Collective{Group: f.ep}
	}
	entry(i, plan.RoleExperts, experts, plan.PrimitiveShape{M: ex.TopK, N: expertN, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: expertFormat,
		Heads: scoring, KVHeads: f.ep, HeadDim: actQuant}, false, false)
	if across {
		entry(i, plan.RoleMoECombine, rowReduceScatter, plan.PrimitiveShape{N: H}, false, false)
		f.last().Collective = &plan.Collective{Group: f.ep}
	}
	f.allReduceNorm(i, H)
	if f.eagerMin > 0 {
		// The layer's opaque custom ops run their Python bodies only in an eager step (padded tokens above
		// the capture ceiling); csa's eager-host role prices the counts on the step's host channel.
		entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
		if l := f.last(); l != nil {
			l.EagerHost = new(minimaxEagerHost(f.ep > 1, f.eagerMin))
		}
	}
	return nil
}

// MiniMax-M2's eager-step Python per decoder layer at 3b3ffc977c (Hopper, TP > 1), net of one frame
// per kernel launch (t_host prices it), by code analysis (attrib/host_counts_l6.json
// eager_prefill.custom_ops_minimax_m2 and eager_prefill.custom_ops_minimax_m2_ep):
//   - minimaxEagerTriton (expert parallelism 1, Triton fp8 block MoE): MoE body 228 frames, 12 ops, 130
//     views (moe_runner.py:126 -> routed_experts.py:292 -> modular_kernel.py:2039 -> triton_moe.py:316 ->
//     fused_moe.py:877); attention beyond the split pair 3, 0, 3; fp32 router gemm (gate_linear.py:545)
//     18, 2, 8; q/k norm (rms_norm_tp.py:209, Lamport, T <= 2048) 1, 1, 2; two hidden all-reduces
//     (custom_all_reduce.py:511) 32, 4, 12.
//   - minimaxEagerEP (expert parallelism, FlashInfer CUTLASS experts, FlashInfer 0.7.6.post1): the shared
//     MoE chain (runner, fused_topk_bias router, modular kernel, NoDPEP prepare/finalize, which skips the
//     activation quant: flashinfer_cutlass_moe.py:161, no_dp_ep.py:21; workspace) 107, 4, 51;
//     FlashInferExperts.apply and vLLM's wrapper (flashinfer_cutlass_moe.py:282-426,
//     vllm/utils/flashinfer.py:263) 24, 1, 0; FlashInfer's outer cutlass_fused_moe (fused_moe/core.py:
//     1813-1940, api_logging.py:2321) 30, 0, 19; the inner one with its two AutoTuner.choose_one cache
//     lookups (core.py:1265-1361; autotuner/autotuner.py:2676,5073,5022,4375) 81, 3, 15; fp32 router gemm
//     18, 2, 8; q/k norm 1, 1, 2; two hidden all-reduces on symmetric-memory multimem at TP 8
//     (cuda_communicator.py:399-468, symm_mem.py:130,140) 32, 2, 44.
//   - Above 2048 tokens the q/k norm leaves the Lamport kernel (rms_norm_tp.py:153,30): +19 frames, +5 ops,
//     +8 views with Triton experts' TP, +21, +4, +8 at TP 8 (estimated +-30%).
//
// No per-layer host-device synchronisation on either path (no .item/.cpu/.tolist/nonzero/synchronize;
// FlashInfer's runMoe, flashinfer_cutlass_fused_moe_binding.cu:340-512, copies nothing to the host).
var (
	minimaxEagerTriton      = plan.HostCount{Ops: 19, Views: 155, Frames: 279}
	minimaxEagerTritonWide  = plan.HostCount{Ops: 5, Views: 8, Frames: 19}
	minimaxEagerEP          = plan.HostCount{Ops: 13, Views: 139, Frames: 293}
	minimaxEagerEPWide      = plan.HostCount{Ops: 4, Views: 8, Frames: 21}
	minimaxQKNormLamportMax = 2048 // rms_norm_tp.py:209 (the Lamport kernel's token ceiling)
)

// minimaxEagerHost is a MiniMax-M2 layer's eager host terms: paid from eagerMin padded tokens, with the
// q/k norm's non-Lamport path above its ceiling.
func minimaxEagerHost(ep bool, eagerMin int) []plan.HostTerm {
	base, wide := minimaxEagerTriton, minimaxEagerTritonWide
	if ep {
		base, wide = minimaxEagerEP, minimaxEagerEPWide
	}
	return []plan.HostTerm{{Count: base, MinTokens: eagerMin}, {Count: wide, MinTokens: max(eagerMin, minimaxQKNormLamportMax+1)}}
}

// The vLLM kernel classes a block-FP8 linear can select on sm90 (kernels/linear/__init__.py:528-540@3b3ffc97).
const (
	FP8LinearFlashInferDeepGEMM = "FlashInferFp8DeepGEMMDynamicBlockScaledKernel"
	FP8LinearDeepGEMM           = "DeepGemmFp8BlockScaledMMKernel"
	FP8LinearCutlass            = "CutlassFp8BlockScaledMMKernel"
)

// fp8BlockLinearKernel is the first supported kernel of vLLM's list given the two env switches and
// whether the layer's shape fits (see fp8BlockLinearRow).
func fp8BlockLinearKernel(deepGEMM, flashInferBlockScale, fits bool) string {
	switch {
	case deepGEMM && flashInferBlockScale && fits:
		return FP8LinearFlashInferDeepGEMM
	case deepGEMM && fits:
		return FP8LinearDeepGEMM
	}
	return FP8LinearCutlass
}

// FP8BlockLinearKernel is the block-FP8 linear kernel the engine selects on sm90 for a layer whose
// shape fits (N % 64 == 0, K % 128 == 0), given the run's VLLM_USE_DEEP_GEMM and
// VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER (empty is unstated, default on): the lowering's own rule,
// which `blis score` compares with the kernel a measured run's server log names.
func FP8BlockLinearKernel(useDeepGEMM, blockScaleFlashInfer string) (string, error) {
	dg, err := envOn("VLLM_USE_DEEP_GEMM", useDeepGEMM)
	if err != nil {
		return "", err
	}
	fi, err := envOn("VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER", blockScaleFlashInfer)
	if err != nil {
		return "", err
	}
	return fp8BlockLinearKernel(dg, fi, true), nil
}

// fp8BlockLinearRow is the row of a block-FP8 linear of n output and k input features on sm90: the first
// supported kernel of vLLM's list (vllm/model_executor/kernels/linear/__init__.py:528-540@3b3ffc97),
//
//   - FlashInferFp8DeepGEMMDynamicBlockScaledKernel (rowFP8Linear) when FlashInfer's block-scale GEMM and
//     DeepGEMM are both supported (BlockScaledMMLinearKernel.py:190-209: base and fallback) and both can
//     implement the shape (N % 64, K % 128: vllm/utils/flashinfer.py:1424-1446, utils/deep_gemm.py:1175-1194);
//   - DeepGemmFp8BlockScaledMMKernel (rowDeepGEMM) when DeepGEMM alone is (scaled_mm/deep_gemm.py:47-88);
//   - CutlassFp8BlockScaledMMKernel (rowScaledMM) otherwise (scaled_mm/cutlass.py:267-315: any shape with
//     1 x 128 activation groups).
//
// FlashInfer's is off when VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER is 0 (vllm/envs.py:1825-1827,
// utils/flashinfer.py:1414-1420), DeepGEMM's when VLLM_USE_DEEP_GEMM is 0 (envs.py:1730,
// utils/deep_gemm.py:165-171); both default on. The row's other launches join ForwardRows.
func (f *forwardBuilder) fp8BlockLinearRow(n, k int) (forwardRow, error) {
	dg, err := envOn("VLLM_USE_DEEP_GEMM", f.eng.UseDeepGEMM)
	if err != nil {
		return forwardRow{}, err
	}
	fi, err := envOn("VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER", f.eng.BlockScaleFP8FlashInfer)
	if err != nil {
		return forwardRow{}, err
	}
	r := rowScaledMM
	// FlashInfer's kernel needs compute capability 9.0 exactly (is_device_capability(90),
	// vllm/utils/flashinfer.py:915-921, v0.24.0).
	switch fp8BlockLinearKernel(dg, fi && !computeCapability10(f.arch), n%64 == 0 && k%128 == 0) {
	case FP8LinearFlashInferDeepGEMM:
		r = rowFP8Linear
	case FP8LinearDeepGEMM:
		r = rowDeepGEMM
	}
	if r == rowScaledMM && fp8BlockFormat == (units.QuantFormat{PayloadBits: 8, ScaleBits: 32, BlockElements: k}) {
		// The per-channel format of this depth has the block format's size, and the layered linear
		// reads a CUTLASS entry of that size as per-channel (op/forward/linear): refuse, not misprice.
		return forwardRow{}, fmt.Errorf("layer 6 (engine lowering): a block-FP8 CUTLASS linear of depth %d has the size of a per-channel fp8 weight; the plan's format cannot tell them apart", k)
	}
	if r != rowFP8Linear {
		f.addBase(fp8LinearRows[1])
		if r == rowScaledMM {
			f.addBase(rowScaledMM)
		}
	}
	return r, nil
}

// cachedAttention is the attention row of a layer whose cache holds keys and values as they are, and the cache format and type
// its KV write and attention read. With attention_backend FLASHINFER on sm_90a and an fp8 cache, the decode rows run XQA
// (flashinfer.py:1197-1248: can_use_trtllm_attention holds on SM90 for decode, vllm/utils/flashinfer.py:
// 884-931, unless attention_config.use_trtllm_attention is false; head dims 16-256 in steps of 16, :946-947;
// DCP, which reverts it (:1235-1246), is not in this forward's layouts; FlashInfer's cubins assumed present) on mha_sm90 (flashinfer/xqa.py:385-392@f0f9df2b), and the KV
// write stores fp8 (reshape_and_cache_flash, flashinfer.py:3370). The prefill rows of that call run
// FlashInfer's native fp8 prefill, priced by the XQA rule's stand-in (engines/vllm/kernels/xqa). Any other
// backend, cache or device keeps FA3 over a bf16 cache, as before: FA3 is the backend vLLM selects for this
// layer by default on SM90, and the bf16-cache and non-XQA FlashInfer kernels are not lowered.
func (f *forwardBuilder) cachedAttention(d int) (forwardRow, units.QuantFormat, plan.Dtype, error) {
	b, err := parseAttentionBackend(f.eng.AttentionBackend)
	if err != nil {
		return forwardRow{}, units.QuantFormat{}, "", err
	}
	if b == "" {
		if b, err = parseAttentionBackend(f.eng.AttentionConfigBackend); err != nil {
			return forwardRow{}, units.QuantFormat{}, "", err
		}
	}
	xqa := b == backendFlashInfer && f.arch == "sm_90a" && f.kvBytes == 1 &&
		(f.eng.UseTRTLLMAttention == nil || *f.eng.UseTRTLLMAttention) && d >= 16 && d <= 256 && d%16 == 0
	if xqa {
		f.eagerAttention = &hostEagerAttentionXQA
		return rowXQA, fp8CacheFormat, plan.DtypeFP8, nil
	}
	// On compute capability 10 the TRT-LLM kernels run both phases on an fp8 cache: the query is fp8 then
	// (flashinfer.py:643-655), which use_trtllm_attention requires them for (vllm/utils/flashinfer.py:424-427).
	if r := f.defaultAttention(); r != rowTRTAttn || f.kvBytes != 1 {
		return r, bf16Format, plan.DtypeBF16, nil
	}
	f.eagerAttention = &hostEagerAttentionXQA
	return rowTRTAttn, fp8CacheFormat, plan.DtypeFP8, nil
}

// defaultAttention is the row vLLM selects for attention with no backend stated: FLASH_ATTN (FA3), and on compute
// capability 10 FLASHINFER (vllm/platforms/cuda.py _get_backend_priorities), unless flash attention is stated.
func (f *forwardBuilder) defaultAttention() forwardRow {
	if computeCapability10(f.arch) {
		for _, s := range []string{f.eng.AttentionBackend, f.eng.AttentionConfigBackend} {
			if b, err := parseAttentionBackend(s); err != nil || b != "" && b != backendFlashInfer {
				return rowFA3
			}
		}
		return rowTRTAttn
	}
	return rowFA3
}

// tritonActQuantFused and tritonUntuned are op/forward/experts ActQuantFused and AlwaysAlignedUntuned (the plan has no
// field for them). The second is v0.17.0's Triton experts under expert parallelism on Blackwell: aligned blocks, two
// launches for the activation, and no tuned configuration file for the device ("Using default MoE config").
const (
	tritonActQuantFused = 1
	tritonUntuned       = 3
)

// tritonActQuant is the Triton experts entry's activation-quant mode (Shape.HeadDim, op/forward/experts
// ActQuantFused): fused when DeepGEMM's E8M0 scales are not in use. is_deep_gemm_e8m0_used
// (vllm/utils/deep_gemm.py:196-217@3b3ffc97) needs DeepGEMM supported (VLLM_USE_DEEP_GEMM, envs.py:1730;
// the arch, the package and nvcc assumed present, as fp8BlockLinearRow assumes) and VLLM_USE_DEEP_GEMM_E8M0
// (envs.py:218-220, default on); without them TritonExperts runs silu_and_mul_per_block_quant
// (experts/triton_moe.py:661-673). 0 for any other experts row.
func (f *forwardBuilder) tritonActQuant(experts forwardRow) (int, error) {
	if experts != rowTritonMoE {
		return 0, nil
	}
	if computeCapability10(f.arch) && f.ep > 1 {
		f.addBase(rowActAndMul)
		return tritonUntuned, nil
	}
	dg, err := envOn("VLLM_USE_DEEP_GEMM", f.eng.UseDeepGEMM)
	if err != nil {
		return 0, err
	}
	e8, err := envOn("VLLM_USE_DEEP_GEMM_E8M0", f.eng.UseDeepGEMME8M0)
	if err != nil {
		return 0, err
	}
	if dg && e8 {
		return 0, nil
	}
	return tritonActQuantFused, nil
}

// addBase appends r to the architecture's rows once.
func (f *forwardBuilder) addBase(r forwardRow) {
	for _, x := range f.base {
		if x == r {
			return
		}
	}
	f.base = append(f.base, r)
}

// envOn reads a vLLM boolean env var as vLLM does, bool(int(value)), "" being unstated (default on); a
// value int() refuses stops the engine at startup, and the lowering refuses it.
func envOn(name, v string) (bool, error) {
	if v == "" {
		return true, nil
	}
	x, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return false, fmt.Errorf("layer 6 (engine lowering): env %s=%q is not an integer (vllm/envs.py reads bool(int(...)))", name, v)
	}
	return x != 0, nil
}

// minimaxExperts is the experts' row and per-rank intermediate size. Hopper block-FP8 experts (activation
// kFp8Dynamic128Sym, weights kFp8Static128BlockSym) prefer Triton without expert parallelism and FlashInfer
// CUTLASS with it (fused_moe/oracle/fp8.py:128-138@3b3ffc97); moe_backend names one explicitly
// (oracle/fp8.py:53, map_fp8_backend). Under expert parallelism the MoE tensor-parallel size is 1
// (fused_moe/config.py FusedMoEParallelConfig.make: use_ep sets tp_size 1, ep_size tp x dp), so no expert is
// sharded; the entry's KVHeads carries the width (op/forward/experts ficutlass.go). The preference for Triton dates from
// v0.17.0: before it the list is the same for every part and FlashInfer CUTLASS leads it on Hopper
// (oracle/fp8.py AVAILABLE_BACKENDS@v0.16.0).
func minimaxExperts(f *forwardBuilder, n int) (forwardRow, int, error) {
	b := f.eng.MoEBackend
	if computeCapability10(f.arch) && (b == "" || b == "auto") {
		// FLASHINFER_TRTLLM leads the FP8 list off compute capability 9 (oracle/fp8.py _get_priority_backends).
		if f.ep > 1 {
			return rowTRTLLMMoE, n, nil
		}
		return rowTRTLLMMoE, n / f.tp, nil
	}
	if computeCapability10(f.arch) && b == "triton" && f.ep > 1 {
		return rowTritonMoE, n, nil // v0.17.0 on Blackwell
	}
	if f.ep > 1 {
		if b != "" && b != "auto" && b != "flashinfer_cutlass" {
			return forwardRow{}, 0, fmt.Errorf("layer 6 (engine lowering): MiniMax-M2's experts under expert parallelism are lowered on "+
				"FlashInfer CUTLASS; moe_backend %q is not", b)
		}
		return rowFICutlassMoE, n, nil
	}
	if (b == "" || b == "auto") && f.build.CutlassExperts {
		return rowFICutlassMoE, n / f.tp, nil
	}
	if b != "" && b != "triton" && b != "auto" {
		return forwardRow{}, 0, fmt.Errorf("layer 6 (engine lowering): MiniMax-M2's experts are lowered on the Triton backend; moe_backend %q is not", b)
	}
	return rowTritonMoE, n / f.tp, nil
}

// samplerEntry is the sampler's row and shape for the plan's sampler path (requestSampler): the
// Gumbel sampler when no top-k/top-p filter runs, FlashInfer's fused top-k/top-p sampler when it
// replaces the masking pass; Shape.M 1 when the temperature kernel runs. min_p and the unfused
// masking pass are not lowered.
func samplerEntry(sp *SamplerPath, vocab int) (forwardRow, plan.PrimitiveShape, error) {
	s := plan.PrimitiveShape{N: vocab}
	if sp == nil {
		return rowTritonEW, s, nil
	}
	if sp.Temperature {
		s.M = 1
	}
	switch {
	case sp.MinP:
		return forwardRow{}, s, fmt.Errorf("layer 6 (engine lowering): the sampler's min-p pass is not lowered for the layered core (path %s)", sp)
	case sp.TopKTopP && !sp.Fused:
		return forwardRow{}, s, fmt.Errorf("layer 6 (engine lowering): the sampler's unfused top-k/top-p masking pass is not lowered for the layered core (path %s)", sp)
	case sp.TopKTopP:
		return rowFISampler, s, nil
	}
	return rowTritonEW, s, nil
}
