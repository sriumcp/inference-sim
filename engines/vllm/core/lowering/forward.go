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
	"github.com/inference-sim/inference-sim/substrate/contracts/units"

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
)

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

// lowerForward states the forward of a pool that selects the layered core. An architecture it
// does not lower yet leaves Forward empty, and the layered core refuses the pool naming Layer 6.
func lowerForward(p *plan.PoolPlan, g *model.Graph, eng vllmsettings.Settings, tp, pp int, arch string) error {
	if g.Global.Architecture != "GptOssForCausalLM" {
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
	bf16 := units.QuantFormat{PayloadBits: 16}
	mxfp4 := units.QuantFormat{PayloadBits: 4, ScaleBits: 8, BlockElements: 32}
	moe := rowOAIMoE
	if eng.MoEBackend == "marlin" {
		moe = rowMarlinMoE
	}
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack := g.Stack.Expand()
	for i, id := range stack {
		kind := kinds[id]
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		att, ex := nodeOf(kind, model.Op("Attention"), ""), nodeOf(kind, model.Op("GroupedGEMM"), "experts")
		router := nodeOf(kind, model.Op("GEMM"), "router")
		if att == nil || ex == nil || router == nil {
			return fmt.Errorf("layer 6 (engine lowering): gpt-oss layer kind %q lacks its attention, router or experts", id)
		}
		hq, hk, d := att.NumQHeads/tp, max(att.NumKVHeads/tp, 1), att.HeadDim
		if i == 0 {
			entry(0, plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: H}, true, false)
		}
		// gpt_oss.py:142-156 (qkv and o projections), :116-131 (YaRN rotary, Inductor);
		// flash_attn.py:563-566,595,871-905 (FA3 with sinks; window W-1); gate_linear.py:87-92
		// (router); oracle/mxfp4.py:460-498 (MXFP4 experts); cuda.py:773-801 (AR + add-RMSNorm, two per layer).
		entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: (hq + 2*hk) * d, K: H, Format: bf16}, false, false)
		entry(i, plan.RoleRotary, rowInductor, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d}, false, false)
		entry(i, plan.RoleKVWrite, rowKVWrite, plan.PrimitiveShape{KVHeads: hk, HeadDim: d, Format: bf16}, false, false)
		entry(i, plan.RoleAttention, rowFA3, plan.PrimitiveShape{Heads: hq, KVHeads: hk, HeadDim: d, Window: att.Window, Dtype: plan.DtypeBF16}, false, false)
		entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: hq * d, Format: bf16}, false, false)
		entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: H}, true, false)
		entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: H, Format: bf16}, false, false)
		entry(i, plan.RoleExperts, moe, plan.PrimitiveShape{M: ex.TopK, N: ex.N / tp, K: H, Experts: ex.Experts, Format: mxfp4}, false, false)
		entry(i, plan.RoleAllReduceNorm, rowARNorm, plan.PrimitiveShape{N: H}, true, false)
	}
	last := len(stack) - 1
	// The head (step/recipes/vllm-0.35.0.py head_ops): final norm, lm_head over the sampled rows,
	// the logits all-gather (logits_processor.py:91-96,126-137), the sampler and the input
	// preparation (model_runner.py:1491-1721,2288-2493; eager), then the step's host actions.
	entry(last, plan.RoleFinalNorm, rowInductor, plan.PrimitiveShape{N: H}, false, false)
	entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: H, Format: bf16}, false, false)
	if tp > 1 {
		entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true, false)
	}
	entry(last, plan.RoleSampler, rowTritonEW, plan.PrimitiveShape{N: V}, false, true)
	entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if err != nil {
		return err
	}
	commit := blisvllm.Upstream.Commit
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "vllm", Version: blisvllm.Upstream.Version, Variant: "engine-host", Arch: arch, CodeHash: commit, Toolkit: "cpython"}})
	for _, r := range []forwardRow{rowCustomAR, rowMoERouting, rowActAndMul, rowAten} {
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
		Pieces: 2*len(stack) + 1, PieceGlue: hostPieceGlue, EagerAttention: hostEagerAttention}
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
