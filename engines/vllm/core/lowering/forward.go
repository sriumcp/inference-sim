// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). The forward the layered pricing core reads (plan.PoolPlan.Forward, ForwardRows and
// HostActions), lowered by code analysis of vLLM 3b3ffc97 as round 3's pin recipe states it
// (step/recipes/vllm-0.35.0.py layers_gpt_oss, head_ops, host_terms and compose, 88021c79a).
// Only the pools that select the layered core get it, so every other plan is unchanged.

package lowering

import (
	"cmp"
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/enginefacts"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	blisvllm "github.com/inference-sim/inference-sim/engines/vllm"
	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// pinnedFlashInfer is the FlashInfer release the pin requires (requirements/cuda.txt@3b3ffc97), which its CuTe DSL linears run.
const pinnedFlashInfer = "0.7.6.post1"

// forwardRow names a launch's kernel_impls row: its primitive, library and variant.
type forwardRow struct {
	prim         plan.Primitive
	lib, variant string
}

// The rows the gpt-oss forward launches on (engines/vllm/kernel_impls_layered.json; the
// selections are cited at each kernel's Layer 4 rule in engines/vllm/kernels and
// substrate/kernel/layered/dispatch).
var (
	rowCublas   = forwardRow{plan.PrimGEMM, "cublas", "cublasLtMatmul[precompiled]"}
	rowInductor = forwardRow{plan.PrimElementwise, "pytorch", "inductor[triton-jit]"}
	rowKVWrite  = forwardRow{plan.PrimElementwise, "vllm-csrc", "_C.reshape_and_cache_flash"}
	rowFA3      = forwardRow{plan.PrimAttentionDecode, "vllm-flash-attn", "_vllm_fa3_C.fwd"}
	// rowXQA is the FlashInfer backend's SM90 decode (forward_arch.go cachedAttention).
	// rowTRTAttn is the FlashInfer backend on compute capability 10 (engines/vllm/kernels/trtattn).
	rowTRTAttn = forwardRow{plan.PrimAttentionDecode, "flashinfer", "BatchPrefillWithPagedKVCacheWrapper[fa2]"}
	// rowFA4Cute is FlashAttention 4, the latent prefill on compute capability 10 (forward_kimi.go).
	rowFA4Cute   = forwardRow{plan.PrimAttentionDecode, "vllm-flash-attn", "cute.flash_attn_varlen_func[jit]"}
	rowXQA       = forwardRow{plan.PrimAttentionDecode, "flashinfer", "xqa_batch_decode_with_kv_cache"}
	rowOAIMoE    = forwardRow{plan.PrimMoEGroupedGEMM, "triton_kernels", "matmul_ogs[jit]"}
	rowTRTLLMMoE = forwardRow{plan.PrimMoEGroupedGEMM, "flashinfer", "trtllm_gen_bmm"}
	rowMarlinMoE = forwardRow{plan.PrimMoEGroupedGEMM, "vllm-csrc", "_moe_C.moe_wna16_marlin_gemm[ptx-jit]"}
	// rowMarlinLinear is the dense Marlin GEMM, which MXFP8 linears run on compute capability 9.0 (forward_m3.go).
	rowMarlinLinear = forwardRow{plan.PrimGEMM, "vllm-csrc", "_C.gptq_marlin_gemm"}
	rowARNorm       = forwardRow{plan.PrimAllReduce, "flashinfer", "trtllm_allreduce_fusion"}
	rowCustomAR     = forwardRow{plan.PrimAllReduce, "vllm-csrc", "_C.custom_all_reduce"}
	rowEmbedding    = forwardRow{plan.PrimGather, "vllm-csrc", "_C.vocab_parallel_embedding"}
	rowGather       = forwardRow{plan.PrimAllGather, "nccl", "ncclDevKernel"}
	rowTritonEW     = forwardRow{plan.PrimElementwise, "vllm-csrc", "triton.elementwise[jit]"}
	rowMoERouting   = forwardRow{plan.PrimMoEGroupedGEMM, "vllm-csrc", "_moe_C.routing"}
	rowActAndMul    = forwardRow{plan.PrimElementwise, "vllm-csrc", "_C.act_and_mul"}
	rowAten         = forwardRow{plan.PrimElementwise, "pytorch", "aten"}
	// MiniMax-M2's rows (forward_arch.go): the Lamport q/k norm (_C_stable_libtorch, CMakeLists.txt:
	// 569-574), the fp32 gate (csrc/fp32_router_gemm.cu) and its bf16x3 CuTe DSL kernel, FlashInfer's
	// fused sampler, the Triton fused MoE.
	rowLamportQK     = forwardRow{plan.PrimElementwise, "vllm-csrc", "_C_stable_libtorch[other]"}
	rowFP32Router    = forwardRow{plan.PrimGEMM, "vllm-csrc", "_C.fp32_router_gemm+dsv3_fused_a_gemm"}
	rowCuteDSLLinear = forwardRow{plan.PrimGEMM, "vllm-csrc", "cute_dsl.linear[jit]"}
	rowFISampler     = forwardRow{plan.PrimElementwise, "flashinfer", "top_k_top_p_sampling_from_logits"}
	rowTritonMoE     = forwardRow{plan.PrimMoEGroupedGEMM, "vllm-csrc", "triton.moe[jit]"}
	// rowDeepGEMMMoE is DeepGEMM's grouped GEMM, MiniMax-M3's MXFP8 experts in an early build (forward_m3.go).
	rowDeepGEMMMoE = forwardRow{plan.PrimMoEGroupedGEMM, "deep_gemm", "m_grouped_fp8_gemm_nt_contiguous[jit]"}
	// FlashInfer's CUTLASS fused MoE (block-FP8 experts under expert parallelism, forward_arch.go minimaxExperts).
	rowFICutlassMoE = forwardRow{plan.PrimMoEGroupedGEMM, "flashinfer", "cutlass_fused_moe"}
)

// allRows orders the rows an architecture adds beyond its base list (forwardBuilder.rows).
var allRows = []forwardRow{rowCublas, rowInductor, rowKVWrite, rowFA3, rowOAIMoE, rowTRTLLMMoE, rowMarlinMoE, rowARNorm, rowCustomAR,
	rowEmbedding, rowGather, rowTritonEW, rowMoERouting, rowActAndMul, rowAten, rowLamportQK, rowFP32Router,
	rowCuteDSLLinear, rowFISampler, rowTritonMoE, rowTileLang, rowDeepGEMM, rowFlashMLA, rowAttnAux, rowHumming, rowFICutlassMoE,
	rowTritonRecur, rowFIGDN, rowGemmaNorm, rowXQA, rowTRTAttn, rowFA4Cute, rowMarlinLinear, rowDeepGEMMMoE, rowRMSNorm, rowLamportGather, rowLamportScatter, rowTritonAttn, rowTritonGEMM, rowFICuteDSLMoE}

// Host-action counts of the serve loop at 3b3ffc97, each one framework action (t_pyop), as the pin
// recipe counts them (step/recipes/vllm-0.35.0.py:1160 HOST_COUNTS; step/shared.py:309
// EAGER_COUNTS attn and piece; read again at the pin in attrib/host_counts_l6.json:
// piecewise.pieces, piecewise.piece_glue, attn.kv_cache_update).
var (
	hostChain            = plan.HostCount{Ops: 80}
	hostChainPerRequest  = plan.HostCount{Ops: 20}
	hostUpdate           = plan.HostCount{Ops: 20}
	hostUpdatePerRequest = plan.HostCount{Ops: 6}
	// A synchronous pool runs the same loops in series with the step, so what one request costs shows. Read at v0.13.0,
	// the last release that is synchronous by default, one decoded token and one cache group, they are Python frames, not
	// framework actions: Scheduler.schedule and KVCacheManager.allocate_slots with the coordinator's and the manager's
	// calls, _make_cached_request_data and the runner's _update_states (29); update_from_output with
	// _update_request_with_output, the block hasher, check_stop and the request's properties (14).
	hostSyncChainPerRequest  = plan.HostCount{Frames: 29}
	hostSyncUpdatePerRequest = plan.HostCount{Frames: 14}
	hostPieceGlue            = plan.HostCount{Ops: 1, Frames: 10}
	// hostEagerAttention is one attention layer's split operations on FlashAttention, the cache write and the attention, counted
	// as hostEagerAttentionXQA is (attrib/host_counts_l6.json attn.kv_cache_update, attn.forward_fa).
	hostEagerAttention = plan.HostCount{Ops: 4, Views: 16, Frames: 38}
	// hostEagerAttentionXQA is one attention layer's split operations on the FlashInfer backend with
	// XQA decode (sm90, fp8 cache), read line by line at 3b3ffc97 with FlashInfer 0.7.6.post1, torch
	// 2.14.0 and CPython 3.14 (attrib/host_counts_l6.json attn.forward_flashinfer_xqa, which lists every
	// frame and binding), net of the two launches' own frames: the split group's inlined function
	// (compilation/codegen.py:64-89); the attention half (OpOverload.__call__, the 8 wrapper and context
	// frames of attention.py:845-878, FlashInferImpl.forward flashinfer.py:2613-3240 with its helpers,
	// two Enum property reads of two frames each, Tensor.split through torch._VF, and FlashInfer's two
	// @flashinfer_api auto-dump wrappers of 5 frames each, api_logging.py:2343-2373) 50 frames, 1 dispatch
	// and 58 metadata or view bindings; the KV-update half (attention.py:805-827, flashinfer.py:3327-3380)
	// 10 frames, 2 dispatches and 2 views. A one-request decode reads 2 more strides (torch_utils.py:168-180).
	hostEagerAttentionXQA = plan.HostCount{Ops: 3, Views: 60, Frames: 61}
)

// hostAdmission is one prompt token's render-path work at 3b3ffc97 for a text prompt (a
// /v1/completions request; no chat template), by code analysis:
//   - Encode 1: the render pool (_SwappableExecutor over a ThreadPoolExecutor of
//     renderer_num_workers threads, vllm/renderers/base.py:95-118,162-182) runs only
//     _tokenize_text_prompt (:839-854); the HF fast tokenizer wraps one text as a batch of one
//     (transformers v5.25.1 tokenization_utils_tokenizers.py:1057,1099) and tokenizers 0.23.3's
//     encode_batch releases the interpreter lock for the encode (bindings/python/src/tokenizer.rs:1328,
//     py.detach); Rayon splits batch items only (tokenizers/src/tokenizer/mod.rs:1339-1342), so one
//     worker encodes each token once. Each worker has its own tokenizer copy (base.py:241-242,
//     tokenizers/hf.py:39-112): no lock between workers.
//   - Serial 4: interpreter-held boxed passes over the ids, under the one lock of the API-server
//     process: Encoding.ids to a Python list (encoding.rs:134, tokenization_utils_tokenizers.py:816),
//     max and min over the ids (renderers/base.py:520-521, from v1/engine/input_processor.py:725),
//     and array("i", ids) for the out-of-band send (v1/engine/core_client.py:93). The two
//     reference-copy passes (the attention mask of cached small ints, :820; list(token_ids),
//     base.py:816) cost a tenth of a boxed pass each and are not counted.
var hostAdmission = plan.AdmissionCounts{Encode: 1, Serial: 4}

// admissionWork is hostAdmission with the encodes the build's own libraries make of a token.
func admissionWork(build engineconfig.Runs) plan.AdmissionCounts {
	a := hostAdmission
	if build.EncodeWork > 0 {
		a.Encode = build.EncodeWork
	}
	return a
}

// lowerForward states the forward of a pool that selects the layered core. An architecture it
// does not lower yet leaves Forward empty, and the layered core refuses the pool naming Layer 6.
func lowerForward(p *plan.PoolPlan, g *model.Graph, eng vllmsettings.Settings, tp, pp, ep int, arch string, sms int, sp *SamplerPath, draft *model.Graph) error {
	var layer layerFunc
	var qwen4 *qwen4Exp
	var glm5 *glm5Next
	pieces := 0 // the piecewise graph's pieces; 0: one per layer plus one (attention split ops)
	switch g.Global.Architecture {
	case "GptOssForCausalLM":
		layer = gptOssLayer
	case "MiniMaxM2ForCausalLM":
		layer = minimaxM2Layer
	case "MiniMaxM3SparseForConditionalGeneration":
		layer = minimaxM3Layer
	case "Gemma4ForConditionalGeneration":
		var err error
		if layer, err = gemma4Layer(tp, p.Cache.ElementBytes); err != nil {
			return err
		}
	case "LlamaForCausalLM":
		if err := llamaForward(p, g); err != nil {
			return nil // unquantized weights or a bf16 cache: not lowered yet, and the layered core refuses the pool naming Layer 6
		}
		layer = llamaLayer(p.Graphs, p.Cache.ElementBytes)
	case "DeepseekV4ForCausalLM":
		layer = dsv4Layer
	case "DeepseekV41ForCausalLM":
		var err error
		if layer, err = dsv41Layer(p, g, eng); err != nil {
			return err
		}
	case "KimiK25ForConditionalGeneration":
		layer = kimiLayer
	case "GlmMoeDsaForCausalLM":
		layer = glmLayer(p, g)
	case "Qwen3_5ForConditionalGeneration", "Qwen3_5MoeForConditionalGeneration":
		var err error
		if layer, err = qwen35Layer(p, g, len(g.Stack.Expand()), eng.EnablePrefixCaching == nil || *eng.EnablePrefixCaching); err != nil {
			return err
		}
		pieces = len(g.Stack.Expand()) + 1 // one eager break per layer (forward_qwen35.go)
	case qwen4ExpArchitecture:
		var err error
		if qwen4, err = newQwen4Exp(p, g, arch, sms, tp, ep, &eng); err != nil {
			return err
		}
		layer = qwen4.layer
		pieces = len(g.Stack.Expand()) + 1 + ngramBreaks
	case glm5NextArchitecture:
		var err error
		if glm5, err = newGLM5Next(p, g, arch, tp, ep, &eng); err != nil {
			return err
		}
		layer, pieces = glm5.layer, glm5.pieces(g)
	case nemotronHArchitecture:
		var err error
		if layer, err = nemotronHLayer(p, g, eng, arch, tp, ep, len(g.Stack.Expand())); err != nil {
			return err
		}
		pieces = nemotronHPieces(g)
	default:
		return nil
	}
	if pp > 1 {
		return fmt.Errorf("layer 6 (engine lowering): the layered forward of %s is lowered for one pipeline stage, not %d", g.Global.Architecture, pp)
	}
	build := engineconfig.RunsOf(eng.VLLMBuild)
	row := func(r forwardRow) (plan.KernelImpl, error) {
		k, err := blisvllm.LayeredImplementation(string(r.prim), r.lib, r.variant, arch)
		if r == rowCuteDSLLinear {
			k.Version = cmp.Or(build.FlashInfer, pinnedFlashInfer)
		}
		if r == rowDeepGEMM && (build.SerialDeepGEMM || build.SerialBlockQuantizer && !computeCapability10(arch)) {
			k.Version = plan.NoDependentLaunch
		}
		return k, err
	}
	var err error
	into := &p.Forward // the target's forward, then the drafter's (DraftLayers)
	entry := func(layer int, role string, r forwardRow, s plan.PrimitiveShape, coll bool, eager bool) {
		if err != nil {
			return
		}
		var k plan.KernelImpl
		if k, err = row(r); err != nil {
			return
		}
		l := plan.LoweredLayer{Layer: layer, Primitive: r.prim, KernelImpl: k, Shape: s, Role: role, Eager: eager}
		if coll && tp > 1 {
			l.Collective = &plan.Collective{Group: tp}
		}
		*into = append(*into, l)
	}
	H, V := g.Global.HiddenSize, g.Global.VocabSize
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack := g.Stack.Expand()
	extra := map[forwardRow]bool{}
	eagerMin := 0
	if p.Graphs.Other == plan.LaunchPiecewise && p.Graphs.Ceiling > 0 {
		// A step above the capture ceiling runs the split graph without CUDA graphs, and every opaque
		// custom op runs its Python body (cuda_graph.py:230-325 falls through to the runnable).
		eagerMin = int(p.Graphs.Ceiling) + 1
	}
	f := &forwardBuilder{entry: entry, H: H, tp: tp, ep: max(ep, 1), eng: eng, build: build, extra: extra, eagerMin: eagerMin, mxfp4: mxfp4Library(p.MoE.Experts),
		arch: arch, kvBytes: p.Cache.ElementBytes, weights: g.Global.WeightDType, last: func() *plan.LoweredLayer {
			if len(*into) == 0 {
				return nil
			}
			return &(*into)[len(*into)-1]
		}}
	for i, id := range stack {
		kind := kinds[id]
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if i == 0 {
			entry(0, plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: H}, true, false)
		}
		if err := layer(f, i, kind); err != nil {
			return err
		}
	}
	last := len(stack) - 1
	unrecorded(*into, eagerMin)
	// The head (step/recipes/vllm-0.35.0.py head_ops): final norm, lm_head over the sampled rows,
	// the logits all-gather (logits_processor.py:91-96,126-137), the sampler and the input
	// preparation (model_runner.py:1491-1721,2288-2493; eager), then the step's host actions.
	if f.finalNorm != nil {
		f.finalNorm(last)
	} else {
		entry(last, plan.RoleFinalNorm, rowInductor, plan.PrimitiveShape{N: H}, false, false)
	}
	entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: H, Format: bf16Format}, false, false)
	if tp > 1 {
		entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true, false)
	}
	srow, sshape, err2 := samplerEntry(sp, V)
	if err2 != nil {
		return err2
	}
	if srow != rowTritonEW {
		extra[rowTritonEW] = true
	}
	entry(last, plan.RoleSampler, srow, sshape, false, true)
	if f.head != nil {
		f.head(last, V)
	}
	entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false, true)
	proposes := p.Drafts.Enabled() && g.Global.Architecture != enginefacts.ArchDeepseekV41 // V4.1 has a proposer of its own
	if proposes {
		entry(last, plan.RoleSpeculativeGlue, rowTritonEW, plan.PrimitiveShape{N: V, M: shapeflag.GlueVerify}, false, true)
	}
	if err != nil {
		return err
	}
	if pieces == 0 {
		// A layer's split ops (the KV update and the attention) form one split group, so the graph
		// has a piece before each layer's group and one after the last: split_graph keeps consecutive
		// splitting ops together (compilation/backends.py:562-573@3b3ffc97; Attention.forward issues
		// the two back to back, attention.py:612-631) and folds a lone torch.empty between them into
		// the piece before (:423-460, the MLA layer's output buffer, mla_attention.py:1075).
		pieces = len(stack) + 1
	}
	eagerAttention := hostEagerAttention
	if f.eagerAttention != nil {
		eagerAttention = *f.eagerAttention
	}
	commit := blisvllm.Upstream.Commit
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "vllm", Version: blisvllm.Upstream.Version, Variant: "engine-host", Arch: arch, CodeHash: commit, Toolkit: "cpython"}})
	if p.Drafts.Enabled() {
		context, drafter := func() error { return eagle3Context(f, p, draft, last) }, func() error { return eagle3Drafter(f, draft) }
		if g.Global.Architecture == "DeepseekV4ForCausalLM" && draft == nil {
			context, drafter = func() error { return dsv4DraftContext(f, p, g) }, func() error { return dsv4Drafter(f, p, g) }
		}
		if qwen4 != nil {
			context, drafter = func() error { return qwen4ExpDraftContext(f, p, g) }, func() error { return qwen4.drafter(g) }
		}
		if glm5 != nil {
			context, drafter = func() error { return glm5.draftContext(f, g) }, func() error { return glm5.drafter(g) }
		}
		if g.Global.Architecture == "GlmMoeDsaForCausalLM" && draft == nil {
			context, drafter = func() error { return glmDraftContext(f, p, g) }, func() error { return glmDrafter(f, g) }
		}
		if g.Global.Architecture == enginefacts.ArchDeepseekV41 {
			context, drafter = func() error { return dsv41DraftContext(f, p, g) }, func() error { return dsv41Drafter(f, p, g) }
		}
		if draft != nil && draft.Global.Architecture == archM3DSpark {
			context, drafter = func() error { return m3DraftContext(f, p, draft) }, func() error { return m3Drafter(f, p, draft) }
		}
		if g.Global.Architecture == nemotronHArchitecture && draft == nil {
			context, drafter = func() error { return nemotronHDraftContext(f, p, g) }, func() error { return nemotronHDrafter(f, g) }
		}
		if err := context(); err != nil {
			return err
		}
		into = &p.DraftLayers
		row := 2 * H // the hidden states a row brings the drafter
		if draft == nil {
			if n := roleNode(kindOf(g, g.Speculator.Stack.Expand()[0]), "hc_attn_fn"); n != nil {
				row = 2 * n.K
			}
		}
		if proposes {
			entry(0, plan.RoleSpeculativeGlue, rowTritonEW, plan.PrimitiveShape{N: V, K: row, M: shapeflag.GlueDraft}, false, true)
		}
		if err := drafter(); err != nil {
			return err
		}
		if err != nil {
			return err
		}
	}
	for _, r := range f.rows(extra) {
		k, err := row(r)
		if err != nil {
			return err
		}
		p.ForwardRows = append(p.ForwardRows, k)
	}
	// Asynchronous scheduling, unstated, resolves to on at the pin (vllm/config/scheduler.py async_scheduling; the recipe's
	// _async_of).
	async, chain, update := eng.AsyncScheduling == nil || *eng.AsyncScheduling, hostChainPerRequest, hostUpdatePerRequest
	if !async {
		chain, update = hostSyncChainPerRequest, hostSyncUpdatePerRequest
	}
	linkLaunches(p, build, arch)
	tuneExperts(p, build)
	p.HostActions = plan.HostActions{Async: async,
		Chain: hostChain, ChainPerRequest: chain, Update: hostUpdate, UpdatePerRequest: update,
		Pieces: pieces, PieceGlue: hostPieceGlue, EagerAttention: eagerAttention, Admission: admissionWork(build)}
	return nil
}

func nodeOf(k *model.LayerKind, op model.Op, role string) *model.Node {
	for i := range k.Nodes {
		if k.Nodes[i].Op == op && (role == "" || k.Nodes[i].Role == role) {
			return &k.Nodes[i]
		}
	}
	return nil
}
