// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// Nemotron-H's hybrid layers and its MTP drafter on the layered forward (forward.go), by code analysis of vLLM 3b3ffc97
// (vllm/model_executor/models/nemotron_h.py, NH below, and nemotron_h_mtp.py; layers/mamba/mamba_mixer2.py, MM2;
// layers/fused_moe, FM) and FlashInfer 0.7.6.post1, for ModelOpt's FP8 checkpoint on compute capability 9 under expert
// parallelism within one tensor-parallel group.
//
// Graphs. NemotronHForCausalLM is not among the breakable architectures, so it runs under VLLM_COMPILE. A piecewise graph is
// split at the Mamba mixer's core (vllm::mamba_mixer2) and at the KV update and attention (config/compilation.py:971-995); the
// MoE's custom op stays inside a piece.
//
// Layers, at tensor parallelism above 1, each after the previous one's all-reduce fused with its residual add and RMS norm
// (AllReduceFusedAddRMSNorm, and with the static fp8 quantization behind it where an fp8 projection reads the norm:
// compilation/passes/fusion/allreduce_rms_fusion.py:656):
//
//   - Mamba (MM2:575-618): in_proj; the core over a state of its own (plan.RoleMamba2Core); the gated RMS norm, which with
//     more than one group is native PyTorch (MM2:180-200) and so one Inductor kernel with the quantization of what it writes;
//     out_proj. Per-tensor FP8 linears run CUTLASS's scaled_mm on Hopper, as Llama's do (forward_llama.go).
//   - Attention: qkv and o projections in bf16, no rotary embedding, the KV write and FlashAttention 3.
//   - MoE: the bf16 router and fc1_latent_proj; inside the custom op (FM/runner/moe_runner.py _forward_impl) the shared
//     expert, on the auxiliary stream up to VLLM_SHARED_EXPERTS_STREAM_TOKEN_THRESHOLD tokens (envs.py:338), and the routed
//     ones, every rank running its own experts over every token: the static quantization of the latent rows, topk_sigmoid with
//     the correction bias, FlashInfer's CUTLASS MoE (FM/oracle/fp8.py: its TRT-LLM kernels need compute capability 10); then
//     the routed scale, fc2_latent_proj and the sum. fc2 commutes with the reduction (NH:222), so one all-reduce follows, the
//     next norm's.
//
// The router at 16 tokens or fewer and the latent projections run low-latency kernels of vLLM's own (gate_linear.py ll_bf16);
// they are priced as cuBLAS products.

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

const (
	nemotronHArchitecture = "NemotronHForCausalLM"
	// nemotronHChunk is the checkpoint's mamba_chunk_size (config.json; the catalog graph does not carry it), and
	// nemotronHHeadDim and nemotronHState the geometry vLLM's tuned state update is read for (kernels/mamba).
	nemotronHChunk, nemotronHHeadDim, nemotronHState = 128, 64, 128
	nemotronHSharedMax                               = 256 // VLLM_SHARED_EXPERTS_STREAM_TOKEN_THRESHOLD (envs.py:338@3b3ffc97)
	// staticQuantOps are the operations of one element's static fp8 quantization: to fp32, the scale, the clamp at both
	// ends, to fp8 (input_quant_fp8.py QuantFP8; fusion/relu2_fp8_quant.py).
	staticQuantOps = 5
	reluSquaredOps = 3 // compare, multiply, back to bf16
)

// rowFICuteDSLMoE is FlashInfer's CuTe DSL MoE, the drafter's bf16 experts on Hopper.
var rowFICuteDSLMoE = forwardRow{plan.PrimMoEGroupedGEMM, "flashinfer", "cute_dsl_fused_moe_bf16[cute-dsl]"}

// fp8Whole is an fp8 weight with one scale for the whole of it, as the experts' entry states it.
var fp8Whole = units.QuantFormat{PayloadBits: 8}

// Python work outside any graph, per layer (ops, metadata reads, frames; one frame per launch is the launch's own), read at the
// pin in the units of forward_dsv4.go's counts (±30%):
//   - nemotronHCore, every step the core runs outside a full graph: the custom op's entry, the layer and context lookups and
//     conv_ssm_forward's splits; with decode or verify rows the two update wrappers and their strides and expands; with prefill
//     rows causal_conv1d_fn and the five wrappers of the chunked scan;
//   - nemotronHMoE, in a step above the capture ceiling, where the compiled graph runs without CUDA graphs and each custom op
//     runs its Python: the MoE chain and FlashInfer's calls as MiniMax-M2's under expert parallelism (minimaxEagerEP, less its
//     fp32 router, q/k norm and all-reduces), the quantizer, and the shared expert's two linears and activation;
//   - ehAR, the all-reduce fused ahead of every layer, there too;
//   - nemotronHDraftHost, every pass of the drafter: the glue of its graph's two pieces, and the head's module and selections.
var (
	nemotronHCore        = ehSum(ehCop, ehV(13), plan.HostCount{Frames: 5})
	nemotronHCoreDecode  = ehSum(ehV(14), ehTri, ehV(18), ehTri, ehV(26), plan.HostCount{Frames: 6})
	nemotronHScanWrapper = ehSum(ehTri, ehV(8), plan.HostCount{Frames: 2})
	nemotronHCorePrefill = ehSum(ehV(15), ehTri, ehV(26), plan.HostCount{Frames: 3}, nemotronHScanWrapper, nemotronHScanWrapper, nemotronHScanWrapper,
		nemotronHScanWrapper, nemotronHScanWrapper)
	nemotronHMoE = ehSum(plan.HostCount{Ops: 8, Views: 85, Frames: 242}, plan.HostCount{Ops: 3, Views: 3, Frames: 12},
		plan.HostCount{Ops: 6, Views: 8, Frames: 20}, ehTri)
	nemotronHDraftHost = ehSum(hostPieceGlue, hostPieceGlue, ehMod, plan.HostCount{Ops: 2}, ehV(4))
)

// nemotronH is the layer builder of one forward.
type nemotronH struct {
	n     int // the stack's layers
	block int // the mamba block size under prefix caching (0: off)
	// draft is the drafter's stack: its launches between the graphs' pieces are eager in every step.
	draft bool
}

// nemotronHLayer is the layerFunc for Nemotron-H, or why its deployment is not lowered.
func nemotronHLayer(p *plan.PoolPlan, g *model.Graph, eng vllmsettings.Settings, arch string, tp, ep, n int) (layerFunc, error) {
	refuse := func(format string, a ...any) (layerFunc, error) {
		return nil, fmt.Errorf("layer 6 (engine lowering): the layered forward of Nemotron-H is lowered "+format, a...)
	}
	mode, breakable, _ := compileMode(eng, g.Global.Architecture)
	switch {
	case eng.VLLMBuild != "":
		return refuse("at the pin alone, not for vllm_build %q", eng.VLLMBuild)
	case arch != "sm_90a":
		return refuse("on compute capability 9.0, not %s", arch)
	case ep <= 1 || ep != tp:
		return refuse("under expert parallelism over the tensor-parallel group (enable_expert_parallel), not at tensor parallelism %d with %d expert ranks", tp, ep)
	case breakable || mode != "VLLM_COMPILE":
		return refuse("under VLLM_COMPILE, not compilation mode %s (breakable CUDA graphs: %t)", mode, breakable)
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other != plan.LaunchPiecewise:
		return refuse("with full graphs of uniform steps and piecewise ones of the others, not %s and %s", p.Graphs.Decode, p.Graphs.Other)
	case p.Cache.ElementBytes != bf16Bytes:
		return refuse("over a bf16 KV cache, not one of %g bytes an element", p.Cache.ElementBytes)
	case eng.MambaSSMCacheDType != "" && eng.MambaSSMCacheDType != "auto" && eng.MambaSSMCacheDType != "float32":
		return refuse("over the float32 recurrent state it defaults to (models/config.py NemotronHForCausalLMConfig), not mamba_ssm_cache_dtype %s", eng.MambaSSMCacheDType)
	case eng.MambaCacheDType != "" && eng.MambaCacheDType != "auto" && eng.MambaCacheDType != "bfloat16":
		return refuse("over a convolution state of the model's bf16, not mamba_cache_dtype %s", eng.MambaCacheDType)
	case eng.MoEBackend != "" && eng.MoEBackend != "auto":
		return refuse("on the experts' backend vLLM selects, not moe_backend %q", eng.MoEBackend)
	case eng.EPLB != nil || eng.DBO != nil:
		return refuse("without expert load balancing or dual-batch overlap")
	}
	for _, s := range []string{eng.AttentionBackend, eng.AttentionConfigBackend} {
		if b, err := parseAttentionBackend(s); err != nil || b != "" && b != "FLASH_ATTN" {
			return refuse("on FlashAttention, not attention_backend %q", s)
		}
	}
	h := &nemotronH{n: n}
	if eng.EnablePrefixCaching == nil || *eng.EnablePrefixCaching {
		h.block = int(p.PageTokens)
	}
	return h.layer, nil
}

// nemotronHPieces is the pieces of the target's piecewise graph: it breaks once in every Mamba layer, at the core, and once in
// every attention layer, at the KV update and the attention behind it.
func nemotronHPieces(g *model.Graph) int {
	pieces := 1
	for _, id := range g.Stack.Expand() {
		if k := kindOf(g, id); k != nil && (nodeOf(k, model.Op("RecurrentUpdate"), "") != nil || nodeOf(k, model.Op("Attention"), "") != nil) {
			pieces++
		}
	}
	return pieces
}

// product is one linear of out by in on this rank, over bf16 or per-tensor FP8 weights.
func (h *nemotronH) product(f *forwardBuilder, i, out, in int, dtype model.DType) error {
	switch dtype {
	case "", model.DTypeBF16:
		f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: out, K: in, Format: bf16Format}, false, false)
	case model.DTypeFP8:
		f.addBase(rowScaledMM)
		f.entry(i, plan.RoleLinear, rowScaledMM, plan.PrimitiveShape{N: out, K: in, Format: fp8PerChannel(in)}, false, false)
	default:
		return fmt.Errorf("layer 6 (engine lowering): Nemotron-H's %d by %d projection over %s weights is not lowered", out, in, dtype)
	}
	return nil
}

func (h *nemotronH) layer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	rec, att, first := nodeOf(kind, model.Op("RecurrentUpdate"), ""), nodeOf(kind, model.Op("Attention"), ""), projection(kind)
	switch {
	case i > 0:
		f.allReduceNorm(i, f.H)
	case first == model.DTypeFP8: // the embedding's all-reduce is its own; the norm quantizes
		f.entry(0, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: f.H, K: f.H * bf16Bytes, M: f.H, Heads: rmsNormOps + staticQuantOps}, false, false)
	default:
		f.entry(0, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: f.H, K: f.H * bf16Bytes, M: f.H * bf16Bytes, Heads: rmsNormOps}, false, false)
	}
	var host []plan.HostTerm
	var err error
	switch {
	case rec != nil:
		host, err = h.mamba(f, i, kind, rec)
	case att != nil:
		err = h.attention(f, i, kind, att)
	default:
		host, err = h.moe(f, i, kind)
	}
	if err != nil {
		return err
	}
	if f.eagerMin > 0 {
		host = append(host, plan.HostTerm{Count: ehAR, MinTokens: f.eagerMin})
	}
	window := 0
	if h.draft {
		window = shapeflag.OwnLaunches
		if i == 0 {
			host = append(host, plan.HostTerm{Count: nemotronHDraftHost})
		}
	}
	f.addBase(rowCustomAR) // the embedding's
	f.addBase(rowTritonEW)
	f.entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{Window: window}, false, true)
	if l := f.last(); l != nil {
		l.EagerHost = &host
	}
	if i == h.n-1 && !h.draft {
		f.finalNorm = func(last int) { f.allReduceNorm(last, f.H) }
		if h.block > 0 {
			// The runner's prefix-cache align kernel, once a step outside any graph, as Qwen3.5's (forward_qwen35.go).
			f.head = func(last, _ int) {
				f.entry(last, plan.RoleGDNStream, rowTritonRecur, plan.PrimitiveShape{N: 64, K: 64 * 8, M: 64 * 8, Heads: 2, HeadDim: 1}, false, true)
			}
		}
	}
	return nil
}

// projection is the weight type of the layer's first projection, whose input its norm writes.
func projection(kind *model.LayerKind) model.DType {
	for _, role := range []string{"recurrent_in_proj", "qkv_proj"} {
		if n := roleNode(kind, role); n != nil {
			return n.WeightDType
		}
	}
	return ""
}

func (h *nemotronH) mamba(f *forwardBuilder, i int, kind *model.LayerKind, rec *model.Node) ([]plan.HostTerm, error) {
	in, out := roleNode(kind, "recurrent_in_proj"), roleNode(kind, "mixer_out")
	tp, heads, groups, inter, state := f.tp, rec.NumHeads, rec.NumGroups, rec.IntermediateSize, rec.StateSize
	switch {
	case in == nil || out == nil || rec.RecurrentKind != model.RecurrentMamba2 || in.WeightDType != model.DTypeFP8 || out.WeightDType != model.DTypeFP8:
		return nil, fmt.Errorf("layer 6 (engine lowering): Nemotron-H layer kind %q is not a Mamba2 mixer between fp8 projections", kind.ID)
	case heads <= 0 || heads%tp != 0 || groups <= 1 || groups%tp != 0 || inter != heads*nemotronHHeadDim || state != nemotronHState ||
		in.N != 2*inter+2*groups*state+heads || out.K != inter:
		return nil, fmt.Errorf("layer 6 (engine lowering): Nemotron-H's Mamba2 mixer of %d heads, %d groups, state %d and width %d is not lowered over %d ranks (vLLM "+
			"repeats the groups that do not divide, and its tuned state update is read for heads of %d and a state of %d)", heads, groups, state, inter, tp, nemotronHHeadDim, nemotronHState)
	}
	hl, gl, il := heads/tp, groups/tp, inter/tp
	if err := h.product(f, i, in.N/tp, f.H, in.WeightDType); err != nil {
		return nil, err
	}
	f.addBase(rowTritonRecur)
	f.addBase(rowAten)
	f.entry(i, plan.RoleMamba2Core, rowTritonRecur, plan.PrimitiveShape{Heads: hl, HeadDim: nemotronHHeadDim, KVHeads: gl, M: state,
		N: il + 2*gl*state, K: rec.ConvKernel, Window: nemotronHChunk, Experts: h.block}, false, false)
	// the core's output and the gate read, the gate's SiLU, the product's mean square over a group, the scale, the weight, fp8 written
	f.entry(i, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: il, K: 2 * il * bf16Bytes, M: il,
		Heads: siluGateOps + rmsNormOps - 1 + staticQuantOps, KVHeads: siluGateSFU}, false, false)
	return []plan.HostTerm{{Count: nemotronHCore}, {Count: nemotronHCoreDecode, Decode: true}, {Count: nemotronHCorePrefill, Prefill: true}},
		h.product(f, i, f.H, il, out.WeightDType)
}

func (h *nemotronH) attention(f *forwardBuilder, i int, kind *model.LayerKind, att *model.Node) error {
	qkv, o := roleNode(kind, "qkv_proj"), roleNode(kind, "o_proj")
	tp, d := f.tp, att.HeadDim
	if qkv == nil || o == nil || att.AttentionKind != model.AttentionGQA || att.NumQHeads%tp != 0 || d <= 0 || qkv.N != (att.NumQHeads+2*att.NumKVHeads)*d ||
		att.NumKVHeads >= tp && att.NumKVHeads%tp != 0 || att.NumKVHeads < tp && tp%max(att.NumKVHeads, 1) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Nemotron-H attention layer kind %q is not grouped-query attention over %d ranks", kind.ID, tp)
	}
	if projection(kind) == model.DTypeFP8 || o.WeightDType == model.DTypeFP8 {
		return fmt.Errorf("layer 6 (engine lowering): Nemotron-H's attention is lowered over the bf16 projections its FP8 checkpoint keeps, not fp8 ones")
	}
	hq, hk := att.NumQHeads/tp, max(att.NumKVHeads/tp, 1)
	if err := h.product(f, i, (hq+2*hk)*d, f.H, qkv.WeightDType); err != nil {
		return err
	}
	f.extra[rowKVWrite], f.extra[rowFA3] = true, true
	f.entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: bf16Format}, false, h.draft)
	f.entry(i, plan.RoleAttention, rowFA3, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Dtype: plan.DtypeBF16}, false, h.draft)
	return h.product(f, i, f.H, hq*d, o.WeightDType)
}

// moe is the latent MoE. Over bf16 weights, the drafter's, no launch quantizes and the experts run FlashInfer's CuTe DSL kernels,
// which vLLM ranks first on Hopper (FM/oracle/unquantized.py:75-90).
func (h *nemotronH) moe(f *forwardBuilder, i int, kind *model.LayerKind) ([]plan.HostTerm, error) {
	n := func(role string) *model.Node { return roleNode(kind, role) }
	ex, router, fc1, fc2, up, down := n("experts"), n("router"), n("routed_expert_down_proj"), n("routed_expert_up_proj"), n("shared_up"), n("shared_down")
	if ex == nil || router == nil || fc1 == nil || fc2 == nil || up == nil || down == nil || ex.LatentSize <= 0 || !ex.Ungated || up.N%f.tp != 0 || ex.Experts%f.ep != 0 {
		return nil, fmt.Errorf("layer 6 (engine lowering): Nemotron-H layer kind %q is not a latent non-gated MoE with a shared expert over %d ranks", kind.ID, f.tp)
	}
	fp8 := ex.WeightDType == model.DTypeFP8
	if !fp8 && ex.WeightDType != model.DTypeBF16 || up.WeightDType != ex.WeightDType || down.WeightDType != ex.WeightDType {
		return nil, fmt.Errorf("layer 6 (engine lowering): Nemotron-H's experts are lowered over per-tensor FP8 weights, or bf16 ones, with a shared expert alike, not %s beside %s",
			ex.WeightDType, up.WeightDType)
	}
	latent, sh := ex.LatentSize, up.N/f.tp
	quantize := func(w int) {
		f.addBase(rowTritonEW)
		f.entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: w, K: w * bf16Bytes, M: w, Heads: staticQuantOps}, false, false)
	}
	f.entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: f.H, Format: bf16Format}, false, false)
	if err := h.product(f, i, latent, f.H, fc1.WeightDType); err != nil {
		return nil, err
	}
	// The custom op: the shared expert, forked first, beside the routed experts.
	aside := func() { f.lane(1, nemotronHSharedMax) }
	row, format := rowFICuteDSLMoE, bf16Format
	if fp8 {
		row, format = rowFICutlassMoE, fp8Whole
		quantize(latent)
		f.join()
	}
	f.addBase(rowMoERouting)
	f.addBase(row)
	f.entry(i, plan.RoleExperts, row, plan.PrimitiveShape{M: ex.TopK, N: ex.N, K: latent, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(),
		Format: format, Heads: shapeflag.ScoringSigmoidBias, KVHeads: f.ep, HeadDim: shapeflag.ActivationNonGated}, false, false)
	if !fp8 {
		f.join()
	}
	if fp8 {
		quantize(f.H)
		aside()
	}
	if err := h.product(f, i, sh, f.H, up.WeightDType); err != nil {
		return nil, err
	}
	aside()
	act := plan.PrimitiveShape{N: sh, K: sh * bf16Bytes, M: sh * bf16Bytes, Heads: reluSquaredOps}
	if fp8 { // fusion/relu2_fp8_quant.py
		act.M, act.Heads = sh, reluSquaredOps+staticQuantOps
	}
	f.addBase(rowTritonEW)
	f.entry(i, plan.RoleTokenStream, rowTritonEW, act, false, false)
	aside()
	if err := h.product(f, i, f.H, sh, down.WeightDType); err != nil {
		return nil, err
	}
	aside()
	// The routed scale over the latent rows once both are done, fc2 and the sum.
	f.entry(i, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: latent, K: latent * bf16Bytes, M: latent * bf16Bytes, Heads: 1}, false, false)
	f.join()
	if err := h.product(f, i, f.H, latent, fc2.WeightDType); err != nil {
		return nil, err
	}
	f.entry(i, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: f.H, K: 2 * f.H * bf16Bytes, M: f.H * bf16Bytes, Heads: 1}, false, false)
	if f.eagerMin == 0 {
		return nil, nil
	}
	return []plan.HostTerm{{Count: nemotronHMoE, MinTokens: f.eagerMin}}, nil
}

// nemotronHDraftContext states the MTP drafter's passes: the proposer runs the module once a drafted token, the first time over
// every row the target ran, because the module keeps a KV cache of its own (v1/spec_decode/llm_base_proposer.py propose).
func nemotronHDraftContext(f *forwardBuilder, p *plan.PoolPlan, g *model.Graph) error {
	s := f.eng.Speculative
	if s == nil || s.Method != "mtp" || g.Speculator == nil || g.Speculator.Method != "mtp" || p.Drafts.Chain <= 0 || p.Drafts.Adaptive || s.AttentionBackend != "" {
		return fmt.Errorf("layer 6 (engine lowering): under speculative decoding Nemotron-H's layered forward is lowered for a chain of the checkpoint's own MTP module (method mtp)")
	}
	p.Drafts.FirstPassRows, p.Drafts.PassRequests = plan.FirstPassScheduled, plan.PassRequestsAll // vllmsettings.DraftPasses
	return nil
}

// nemotronHDrafter is one pass of NemotronHMTP (models/nemotron_h_mtp.py): the shared embedding, the norms of the embedding and
// of the target's hidden state, their concatenation, eh_proj (column-parallel, its output gathered), the module's own layers, the
// last one's end norm, and outside its graphs the shared head over the sampled rows and the greedy token. The compiled module
// runs piecewise graphs whatever the target's step runs, split at its attention.
func nemotronHDrafter(f *forwardBuilder, g *model.Graph) error {
	H, V, tp := f.H, g.Global.VocabSize, f.tp
	ids := g.Speculator.Stack.Expand()
	if len(ids) == 0 || H%tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Nemotron-H's MTP module of %d layers over %d ranks is not lowered", len(ids), tp)
	}
	// The proposer copies the target's hidden states to its input buffer.
	f.addBase(rowAten)
	f.entry(0, plan.RoleTokenStream, rowAten, plan.PrimitiveShape{N: H, K: H * bf16Bytes, M: H * bf16Bytes}, false, true)
	f.entry(0, plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: H}, true, false)
	for range 2 { // enorm and hnorm
		f.entry(0, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: H, K: H * bf16Bytes, M: H * bf16Bytes, Heads: rmsNormOps}, false, false)
	}
	f.entry(0, plan.RoleTokenStream, rowInductor, plan.PrimitiveShape{N: 2 * H, K: 2 * H * bf16Bytes, M: 2 * H * bf16Bytes, Heads: 1}, false, false)
	f.entry(0, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H / tp, K: 2 * H, Format: bf16Format}, false, false)
	f.addBase(rowGather)
	f.entry(0, plan.RoleAllGather, rowGather, plan.PrimitiveShape{N: H}, true, false)
	h := &nemotronH{n: len(ids), draft: true}
	for i, id := range ids {
		kind := kindOf(g, id)
		if kind == nil || nodeOf(kind, model.Op("RecurrentUpdate"), "") != nil {
			return fmt.Errorf("layer 6 (engine lowering): Nemotron-H's MTP layer %d (kind %q) is not in the graph, or is a Mamba layer, which its drafter is not lowered with", i, id)
		}
		if err := h.layer(f, i, kind); err != nil {
			return err
		}
	}
	last := len(ids) - 1
	f.allReduceNorm(last, H) // the end norm
	f.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: H, Format: bf16Format}, false, true)
	f.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true, true)
	f.entry(last, plan.RoleGreedySampler, rowAten, plan.PrimitiveShape{N: V}, false, true)
	return nil
}
