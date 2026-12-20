// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). The forward the layered pricing core reads (plan.PoolPlan.Forward, ForwardRows and
// HostActions), lowered by code analysis of vLLM 3b3ffc97 as round 3's pin recipe states it
// (step/recipes/vllm-0.35.0.py layers_gpt_oss, head_ops, host_terms and compose, 88021c79a).
// Only the pools that select the layered core get it, so every other plan is unchanged.

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	blisvllm "github.com/inference-sim/inference-sim/engines/vllm"
	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// forwardRow names a launch's kernel_impls row: its primitive, library and variant.
type forwardRow struct {
	prim         plan.Primitive
	lib, variant string
}

// The rows the gpt-oss forward launches on (engines/vllm/kernel_impls_layered.json; the
// selections are cited at each kernel's Layer 4 rule in engines/vllm/kernels and
// substrate/kernel/layered/dispatch).
var (
	rowCublas     = forwardRow{plan.PrimGEMM, "cublas", "cublasLtMatmul[precompiled]"}
	rowInductor   = forwardRow{plan.PrimElementwise, "pytorch", "inductor[triton-jit]"}
	rowKVWrite    = forwardRow{plan.PrimElementwise, "vllm-csrc", "_C.reshape_and_cache_flash"}
	rowFA3        = forwardRow{plan.PrimAttentionDecode, "vllm-flash-attn", "_vllm_fa3_C.fwd"}
	rowOAIMoE     = forwardRow{plan.PrimMoEGroupedGEMM, "triton_kernels", "matmul_ogs[jit]"}
	rowMarlinMoE  = forwardRow{plan.PrimMoEGroupedGEMM, "vllm-csrc", "_moe_C.moe_wna16_marlin_gemm[ptx-jit]"}
	rowARNorm     = forwardRow{plan.PrimAllReduce, "flashinfer", "trtllm_allreduce_fusion"}
	rowCustomAR   = forwardRow{plan.PrimAllReduce, "vllm-csrc", "_C.custom_all_reduce"}
	rowEmbedding  = forwardRow{plan.PrimGather, "vllm-csrc", "_C.vocab_parallel_embedding"}
	rowGather     = forwardRow{plan.PrimAllGather, "nccl", "ncclDevKernel"}
	rowTritonEW   = forwardRow{plan.PrimElementwise, "vllm-csrc", "triton.elementwise[jit]"}
	rowMoERouting = forwardRow{plan.PrimMoEGroupedGEMM, "vllm-csrc", "_moe_C.routing"}
	rowActAndMul  = forwardRow{plan.PrimElementwise, "vllm-csrc", "_C.act_and_mul"}
	rowAten       = forwardRow{plan.PrimElementwise, "pytorch", "aten"}
	// MiniMax-M2's rows (forward_arch.go): the Lamport q/k norm (_C_stable_libtorch, CMakeLists.txt:
	// 569-574), the fp32 gate (csrc/fp32_router_gemm.cu) and its bf16x3 CuTe DSL kernel, FlashInfer's
	// fused sampler, the Triton fused MoE.
	rowLamportQK     = forwardRow{plan.PrimElementwise, "vllm-csrc", "_C_stable_libtorch[other]"}
	rowFP32Router    = forwardRow{plan.PrimGEMM, "vllm-csrc", "_C.fp32_router_gemm+dsv3_fused_a_gemm"}
	rowCuteDSLLinear = forwardRow{plan.PrimGEMM, "vllm-csrc", "cute_dsl.linear[jit]"}
	rowFISampler     = forwardRow{plan.PrimElementwise, "flashinfer", "top_k_top_p_sampling_from_logits"}
	rowTritonMoE     = forwardRow{plan.PrimMoEGroupedGEMM, "vllm-csrc", "triton.moe[jit]"}
)

// allRows orders the rows an architecture adds beyond its base list (forwardBuilder.rows).
var allRows = []forwardRow{rowCublas, rowInductor, rowKVWrite, rowFA3, rowOAIMoE, rowMarlinMoE, rowARNorm, rowCustomAR,
	rowEmbedding, rowGather, rowTritonEW, rowMoERouting, rowActAndMul, rowAten, rowLamportQK, rowFP32Router,
	rowCuteDSLLinear, rowFISampler, rowTritonMoE}

// Host-action counts of the serve loop at 3b3ffc97, each one framework action (t_pyop), as the pin
// recipe counts them (step/recipes/vllm-0.35.0.py:1160 HOST_COUNTS; step/shared.py:309
// EAGER_COUNTS attn and piece; read again at the pin in attrib/host_counts_l6.json:
// piecewise.pieces, piecewise.piece_glue, attn.kv_cache_update).
var (
	hostChain            = plan.HostCount{Ops: 80}
	hostChainPerRequest  = plan.HostCount{Ops: 20}
	hostUpdate           = plan.HostCount{Ops: 20}
	hostUpdatePerRequest = plan.HostCount{Ops: 6}
	hostPieceGlue        = plan.HostCount{Ops: 1, Frames: 12}
	hostEagerAttention   = plan.HostCount{Ops: 20, Frames: 21}
)

// Python of a decoder layer's opaque custom operations beyond their kernel launches, run only in an
// eager step (a padded token count above the capture ceiling: the split graph runs without CUDA
// graphs and every custom op runs its Python body). Counted by hand at 3b3ffc977c, net of one frame
// per launch (the per-launch t_host covers it), Hopper; attrib/host_counts_l6.json
// eager_prefill.custom_ops_minimax_m2 and eager_prefill.custom_ops_gpt_oss carry the chains:
//   - MiniMax-M2 (TP>1, Triton fp8 block MoE, FlashInfer): MoE body moe_runner.py:126 ->
//     routed_experts.py:292 -> modular_kernel.py:2039 -> triton_moe.py:316 -> fused_moe.py:877 (228
//     frames, 12 ops, 130 views); FlashInfer prefill beyond the counted pair (flashinfer.py:2613: 3
//     frames, 3 views); fp32 router gemm (gate_linear.py:545, 18 frames, 2 ops, 8 views), q/k norm
//     (rms_norm_tp.py:209, 1, 1, 2), two hidden all-reduces (custom_all_reduce.py:511, 2 x (16, 2, 6)).
//   - gpt-oss (Marlin MXFP4): MoE body through marlin_moe.py:725 (169 frames, 8 ops, 70 views); no
//     other opaque op at TP 1 (attention beyond the pair: 0).
var (
	hostEagerLayerMiniMaxM2 = plan.HostCount{Ops: 19, Views: 155, Frames: 279}
	hostEagerLayerGptOss    = plan.HostCount{Ops: 8, Views: 70, Frames: 169}
)

// lowerForward states the forward of a pool that selects the layered core. An architecture it
// does not lower yet leaves Forward empty, and the layered core refuses the pool naming Layer 6.
func lowerForward(p *plan.PoolPlan, g *model.Graph, eng vllmsettings.Settings, tp, pp int, arch string, sp *SamplerPath) error {
	var layer layerFunc
	var eagerLayer plan.HostCount
	switch g.Global.Architecture {
	case "GptOssForCausalLM":
		layer, eagerLayer = gptOssLayer, hostEagerLayerGptOss
	case "MiniMaxM2ForCausalLM":
		layer, eagerLayer = minimaxM2Layer, hostEagerLayerMiniMaxM2
	default:
		return nil
	}
	if pp > 1 {
		return fmt.Errorf("layer 6 (engine lowering): the layered forward of %s is lowered for one pipeline stage, not %d", g.Global.Architecture, pp)
	}
	row := func(r forwardRow) (plan.KernelImpl, error) {
		return blisvllm.LayeredImplementation(string(r.prim), r.lib, r.variant, arch)
	}
	var err error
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
		p.Forward = append(p.Forward, l)
	}
	H, V := g.Global.HiddenSize, g.Global.VocabSize
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack := g.Stack.Expand()
	extra := map[forwardRow]bool{}
	f := &forwardBuilder{entry: entry, H: H, tp: tp, eng: eng, extra: extra}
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
	// The head (step/recipes/vllm-0.35.0.py head_ops): final norm, lm_head over the sampled rows,
	// the logits all-gather (logits_processor.py:91-96,126-137), the sampler and the input
	// preparation (model_runner.py:1491-1721,2288-2493; eager), then the step's host actions.
	entry(last, plan.RoleFinalNorm, rowInductor, plan.PrimitiveShape{N: H}, false, false)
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
	entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if err != nil {
		return err
	}
	commit := blisvllm.Upstream.Commit
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "vllm", Version: blisvllm.Upstream.Version, Variant: "engine-host", Arch: arch, CodeHash: commit, Toolkit: "cpython"}})
	for _, r := range f.rows(extra) {
		k, err := row(r)
		if err != nil {
			return err
		}
		p.ForwardRows = append(p.ForwardRows, k)
	}
	// Asynchronous scheduling, unstated, resolves to on at the pin (vllm/config/scheduler.py
	// async_scheduling; the recipe's _async_of): a synchronous pool keeps Async false and the
	// layered host role refuses it.
	p.HostActions = plan.HostActions{Async: eng.AsyncScheduling == nil || *eng.AsyncScheduling,
		Chain: hostChain, ChainPerRequest: hostChainPerRequest, Update: hostUpdate, UpdatePerRequest: hostUpdatePerRequest,
		Pieces: 2*len(stack) + 1, PieceGlue: hostPieceGlue, EagerAttention: hostEagerAttention,
		EagerLayer: eagerLayer, Layers: len(stack)}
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
