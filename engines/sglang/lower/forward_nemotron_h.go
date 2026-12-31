// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). Nemotron-H's forward on the layered core, lowered by code analysis of SGLang c4af57ff
// (models/nemotron_h.py; layers/attention/mamba/mamba.py; layers/attention/hybrid_linear_attn_backend.py).

package lower

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// The rows Nemotron-H's forward adds (engines/sglang/kernel_impls_layered.json): the Mamba2 kernels on
// the Triton recurrent row (kernels/coverage.json: the mamba Triton tree) and FlashInfer's CUTLASS
// fused MoE.
var (
	rowRecurrent = forwardRow{plan.PrimRecurrentUpdate, "sglang", "triton.recurrent[jit]"}
	rowFICutlass = forwardRow{plan.PrimMoEGroupedGEMM, "flashinfer", "cutlass_fused_moe[jit]"}
	rowFA3GQA    = forwardRow{plan.PrimAttentionDecode, "sgl-flash-attn3", "flash_attn_varlen_func"}
)

// nemotronHArchs are the architectures lowerNemotronH lowers.
var nemotronHArchs = map[string]bool{"NemotronHForCausalLM": true}

// nemotronH is what one Nemotron-H forward needs of the graph, per rank: the Mamba2 mixer's heads,
// head dim, groups, state, conv width and channels, its in_proj and intermediate widths, its chunk.
type nemotronH struct {
	tp                     int
	sm100                  bool       // compute capability 10: FlashInfer's TRT-LLM attention and experts
	cache                  plan.Dtype // the KV cache's
	H, V                   int
	mHeads, mHeadDim       int
	mGroups, mState, mConv int
	mInProj, mInter        int
	entry                  func(int, string, forwardRow, plan.PrimitiveShape, bool) *plan.LoweredLayer
}

// mambaChunk is Nemotron-H's mamba_chunk_size: the checkpoint's config.json states chunk_size 128,
// which SGLang's NemotronHConfig reads over its own default of 256 (configs/nemotron_h.py:240-259;
// hybrid_linear_attn_backend.py:195-200). The catalog graph does not carry it.
const mambaChunk = 128

// nemotronHBackends are the attention backend, its page size and the experts' runner SGLang resolves for Nemotron-H by
// compute capability, the ones lowered.
var nemotronHBackends = map[int]struct {
	sm, attention, runner string
	page                  int
}{
	9:  {"sm_90a", "fa3", "flashinfer_cutlass", 1},
	10: {"sm_100a", "trtllm_mha", "flashinfer_trtllm", 64},
}

// lowerNemotronH states Nemotron-H's forward for a pool that selects the layered core: tensor
// parallelism over one node, Triton Mamba kernels with an fp32 state, the decode in a full graph and the prefill eager
// (the prefill graph is disabled at start-up, pool.go prefillGraphDisabled), the checkpoint's own MTP chain, no all-to-all
// and no radix cache (its Mamba state tracking is not lowered). On compute capability 9: bf16 weights and KV, FA3 attention
// at page size 1 and FlashInfer's CUTLASS experts. On compute capability 10, at the pin alone: bf16 weights or modelopt's mix
// of bf16, per-tensor FP8 and NVFP4, and FlashInfer's TRT-LLM attention and experts.
func lowerNemotronH(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip, rel config.Release) error {
	arch := g.Global.Architecture
	major, _ := chip.CapabilityMajor()
	on, ok := nemotronHBackends[major]
	if !ok {
		return &NotLowered{Name: fmt.Sprintf("the layered forward of %s on compute capability %d", arch, major), Issue: issueLower}
	}
	sm, sm100 := on.sm, major == 10
	par := ParallelOf(a)
	tp := a.TpSize
	refuse := func(what string) error {
		return &NotLowered{Name: fmt.Sprintf("the layered forward of %s %s", arch, what), Issue: issueLower}
	}
	switch {
	case a.PpSize > 1 || a.AttnCpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp:
		return refuse(fmt.Sprintf("beyond tensor parallelism (pp %d, cp %d, attention dp %t)", a.PpSize, a.AttnCpSize, par.AttnDPEnabled))
	case a.SpeculativeAlgorithm != nil && !chainDrafts(a, g, p):
		return refuse(fmt.Sprintf("under speculative decoding %s (the MTP drafter is lowered for an EAGLE/NEXTN chain at top-k 1 on the "+
			"checkpoint's own speculator only)", *a.SpeculativeAlgorithm))
	case !a.DisableRadixCache:
		return refuse("with the radix cache (its Mamba state tracking is not lowered)")
	case sm100 && rel.Name != "":
		return refuse(fmt.Sprintf("on compute capability 10 in SGLang %s, whose code was read at %s alone", rel.Name, blissglang.Upstream.Commit))
	case a.AttentionBackend == nil || *a.AttentionBackend != on.attention:
		return refuse("on an attention backend other than " + on.attention)
	case a.KvCacheDtype != "auto" && a.KvCacheDtype != "bfloat16" && a.KvCacheDtype != "bf16" && (!sm100 || !kvFP8[a.KvCacheDtype]):
		return refuse("over kv_cache_dtype " + a.KvCacheDtype)
	case a.PageSize == nil || *a.PageSize != on.page:
		return refuse(fmt.Sprintf("at a page size other than %d", on.page))
	case a.Quantization != nil && (!sm100 || *a.Quantization != "modelopt_mixed"):
		return refuse("with quantization " + *a.Quantization)
	case sm100 && (a.Fp8GemmRunnerBackend != "auto" || a.Fp4GemmRunnerBackend != "auto"):
		return refuse(fmt.Sprintf("with fp8_gemm_runner_backend %s, fp4_gemm_runner_backend %s", a.Fp8GemmRunnerBackend, a.Fp4GemmRunnerBackend))
	case sm100 && a.EnableDeterministicInference:
		return refuse("under deterministic inference on compute capability 10")
	case sm100 && p.Drafts.Chain > 0 && (a.SpeculativeMoeRunnerBackend == nil || *a.SpeculativeMoeRunnerBackend != on.runner):
		return refuse("with a drafter's moe_runner_backend other than " + on.runner)
	case a.MoeRunnerBackend != on.runner || a2aBackend(a) != "none" || a.EnableEplb:
		return refuse(fmt.Sprintf("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a)))
	case a.MambaBackend != "triton" || (a.MambaSsmDtype != nil && *a.MambaSsmDtype != "float32"):
		return refuse("with a Mamba backend other than Triton over an fp32 state")
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other != plan.LaunchEager && p.Graphs.Other != "":
		return refuse(fmt.Sprintf("with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other))
	case g.Global.WeightDType != model.DTypeBF16:
		return refuse("over weights stored as " + string(g.Global.WeightDType))
	}
	n, err := nemotronHFacts(g, tp)
	if err != nil {
		return err
	}
	// FlashInfer's all-reduce fusion (resolution turns it on for Nemotron-H at tp > 1, overrides.py:
	// 1110-1185); its Layer 4 rule falls back to the plain all-reduce above 2048 tokens.
	arRow := rowJITAR
	if fusesAllReduce(a) && tp > 1 {
		arRow = rowARFusion
	}
	row := func(r forwardRow) plan.KernelImpl {
		if err != nil {
			return plan.KernelImpl{}
		}
		var k plan.KernelImpl
		k, err = blissglang.LayeredImplementation(string(r.prim), r.lib, r.variant, sm)
		return k
	}
	into := &p.Forward // the target's forward, then the drafter's (DraftLayers)
	n.sm100, n.cache = sm100, plan.DtypeBF16
	if kvFP8[a.KvCacheDtype] {
		n.cache = plan.DtypeFP8
	}
	entry := func(layer int, role string, r forwardRow, s plan.PrimitiveShape, coll bool) *plan.LoweredLayer {
		l := plan.LoweredLayer{Layer: layer, Primitive: r.prim, KernelImpl: row(r), Shape: s, Role: role}
		if coll && tp > 1 {
			l.Collective = &plan.Collective{Group: tp}
		}
		*into = append(*into, l)
		return &(*into)[len(*into)-1]
	}
	n.entry = entry
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack := g.Stack.Expand()
	entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: n.H}, true)
	for i, id := range stack {
		kind := kinds[id]
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		// the previous layer's partial sum's all-reduce, fused with the residual add and the input
		// RMSNorm; layer 0's input norm follows no all-reduce
		entry(i, plan.RoleAllReduceNorm, arRow, plan.PrimitiveShape{N: n.H}, i > 0)
		if e := n.layer(i, kind); e != nil {
			return e
		}
	}
	if err != nil {
		return err
	}
	last := len(stack) - 1
	// The head: the last layer's all-reduce and the final norm, lm_head over the sampled rows, the
	// logits all-gather, greedy sampling, the step's input preparation and its host actions (as Kimi's,
	// forward.go).
	head := func(at int) {
		entry(at, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: n.H}, true)
		entry(at, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: n.V / tp, K: n.H, Format: bf16Format}, false)
		if tp > 1 {
			entry(at, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: n.V}, true)
		}
	}
	head(last)
	if p.Drafts.Chain > 0 {
		// a verify's accepted Mamba states and conv windows, committed over every Mamba layer
		var layers int
		for _, id := range stack {
			if nodeOf(kinds[id], model.Op("RecurrentUpdate"), "") != nil {
				layers++
			}
		}
		entry(last, plan.RoleMamba2Commit, rowRecurrent, plan.PrimitiveShape{Experts: layers, Heads: n.mHeads / tp, HeadDim: n.mHeadDim,
			M: n.mState, N: n.mInter/tp + 2*(n.mGroups/tp)*n.mState, K: n.mConv}, false)
	}
	entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: n.V}, false).Eager = true
	entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	if err != nil {
		return err
	}
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	if p.Drafts.Chain > 0 {
		into = &p.DraftLayers
		if err := n.drafter(g, kinds, head, arRow); err != nil {
			return err
		}
		if err != nil {
			return err
		}
	}
	seen := map[plan.KernelImpl]bool{}
	for _, r := range append(append([]forwardRow(nil), auxRows...), rowJITMoE) {
		k := row(r)
		if err != nil {
			return err
		}
		if !seen[k] {
			seen[k] = true
			p.ForwardRows = append(p.ForwardRows, k)
		}
	}
	p.HostActions = nemotronHHostActions(a)
	p.Launches = nil
	return nil
}

// chainDrafts is whether the pool's speculation is a chain the MTP drafters here lower: EAGLE (or
// NEXTN, its alias) over the checkpoint's own MTP module at top-k 1, a chain of speculative_num_steps
// drafts verified as num_draft_tokens = steps + 1 rows (EAGLEWorkerV2, speculative/eagle_worker_v2.py:
// 1710-1800@c4af57ff), with the pool's drafter passes stated (pool.go DraftPasses).
func chainDrafts(a *config.ServerArgs, g *model.Graph, p *plan.PoolPlan) bool {
	alg := *a.SpeculativeAlgorithm
	// a chain (Drafts.Chain, never set beside a tree's top-k above 1) of num_steps drafts
	return (alg == "EAGLE" || alg == "NEXTN") && a.SpeculativeNumSteps != nil && a.SpeculativeNumDraftTokens != nil && *a.SpeculativeNumDraftTokens == *a.SpeculativeNumSteps+1 &&
		p.Drafts.Chain == *a.SpeculativeNumSteps && p.Drafts.FirstPassRows == plan.FirstPassScheduled &&
		g.Speculator != nil && g.Speculator.Method == "mtp" && !a.EnableMultiLayerEagle
}

// drafter states NemotronHForCausalLMMTP's forward, one pass (models/nemotron_h_mtp.py@c4af57ff):
// the shared embedding (the target's VocabParallelEmbedding, its all-reduce), the first layer's start
// projections (enorm and hnorm over the embedding and the target's hidden state, their concat, eh_proj
// column-parallel with its output gathered: gather_output, :45-115), then the speculator's stack of the
// target's own layer kinds (mtp_hybrid_override_pattern: attention then MoE, :200-307), the last one's end
// norm, and the shared lm_head over the sampled rows with its logits gather and the greedy argmax
// (draft_topk1_postprocess / argmax, speculative/eagle_worker_v2.py:960-985,1490-1500). The core runs it
// Drafts.Chain times a step: once over the target's scheduled rows (the draft extend,
// _draft_extend_for_decode at num_draft_tokens rows a request, :1367-1500) and the rest one row a
// drafting request (draft_forward's steps - 1 passes, :912-985).
func (n *nemotronH) drafter(g *model.Graph, kinds map[string]*model.LayerKind, head func(int), arRow forwardRow) error {
	entry, tp, H := n.entry, n.tp, n.H
	ids := g.Speculator.Stack.Expand()
	if len(ids) == 0 {
		return fmt.Errorf("layer 6 (engine lowering): Nemotron-H's speculator states no layers")
	}
	entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: H}, true)
	entry(0, plan.RoleFinalNorm, rowTritonEW, plan.PrimitiveShape{N: H}, false) // enorm
	entry(0, plan.RoleFinalNorm, rowTritonEW, plan.PrimitiveShape{N: H}, false) // hnorm
	entry(0, plan.RoleTokenStream, rowAt, plan.PrimitiveShape{N: 2 * H, K: 4 * H, M: 4 * H, Heads: 1}, false)
	entry(0, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H / tp, K: 2 * H, Format: bf16Format}, false)
	if tp > 1 {
		entry(0, plan.RoleAllGather, rowGather, plan.PrimitiveShape{N: H}, true) // eh_proj's gathered output, a row a token
	}
	for i, id := range ids {
		kind := kinds[id]
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): the speculator's layer %d kind %q is not in the graph", i, id)
		}
		if nodeOf(kind, model.Op("RecurrentUpdate"), "") != nil {
			return fmt.Errorf("layer 6 (engine lowering): Nemotron-H's MTP layer %d is a Mamba layer; SGLang's drafter has none", i)
		}
		entry(i, plan.RoleAllReduceNorm, arRow, plan.PrimitiveShape{N: H}, i > 0)
		if err := n.layer(i, kind); err != nil {
			return err
		}
	}
	head(len(ids) - 1)
	entry(len(ids)-1, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: n.V}, false)
	return nil
}

// nemotronHFacts reads the forward's widths off the graph and checks they shard over tp ranks as
// SGLang shards them (MambaMixer2: heads, intermediate and groups split over the ranks when the groups
// divide, mamba.py:240-265; the latent projections and the router replicated, nemotron_h.py:265-341).
func nemotronHFacts(g *model.Graph, tp int) (nemotronH, error) {
	n := nemotronH{tp: tp, H: g.Global.HiddenSize, V: g.Global.VocabSize}
	for i := range g.LayerKinds {
		k := &g.LayerKinds[i]
		r := nodeOf(k, model.Op("RecurrentUpdate"), "")
		if r == nil {
			continue
		}
		in := nodeOf(k, model.Op("GEMM"), "recurrent_in_proj")
		if r.RecurrentKind != model.RecurrentMamba2 || in == nil || r.NumHeads <= 0 || r.IntermediateSize%r.NumHeads != 0 {
			return n, fmt.Errorf("layer 6 (engine lowering): Nemotron-H layer kind %q is not a Mamba2 mixer with its in_proj", k.ID)
		}
		n.mHeads, n.mHeadDim, n.mGroups, n.mState, n.mConv = r.NumHeads, r.IntermediateSize/r.NumHeads, r.NumGroups, r.StateSize, r.ConvKernel
		n.mInter, n.mInProj = r.IntermediateSize, in.N
	}
	switch {
	case n.mHeads == 0:
		return n, fmt.Errorf("layer 6 (engine lowering): Nemotron-H graph states no Mamba2 mixer")
	case n.mHeads%tp != 0 || n.mGroups%tp != 0 || n.mInProj%tp != 0 || n.mInter%tp != 0 || n.V%tp != 0:
		return n, &NotLowered{Name: fmt.Sprintf("the layered Nemotron-H Mamba2 mixer over %d ranks (%d heads, %d groups: SGLang widens the groups)", tp, n.mHeads, n.mGroups), Issue: issueLower}
	case n.mInProj != 2*n.mInter+2*n.mGroups*n.mState+n.mHeads:
		return n, fmt.Errorf("layer 6 (engine lowering): Nemotron-H in_proj %d is not 2·%d + 2·%d·%d + %d", n.mInProj, n.mInter, n.mGroups, n.mState, n.mHeads)
	}
	return n, nil
}

// fp8PerTensor is an fp8 weight with one scale for the whole of it.
var fp8PerTensor = units.QuantFormat{PayloadBits: 8}

// quantOps are the CUDA-core operations of an element _static_quant_fp8 quantizes (sglang/kernels/ops/quantization/fp8_kernel.py:
// 852-882): to fp32, scale, clamp at both ends, to fp8.
const quantOps = 5

// product is one linear of a layer, n by k on this rank: SGLang's bf16 path; per-tensor FP8 (ModelOptFp8LinearMethod.apply on
// compute capability 10, apply_fp8_linear_bmm_flashinfer, fp8_utils.py:3085-3132): the Triton static quantization of its input,
// then FlashInfer's bmm_fp8, cuBLASLt's product; or NVFP4 (ModelOptFp4LinearMethod, runner auto): FlashInfer's quantizer and
// generated product. join is whether it waits for both streams.
func (n *nemotronH) product(i int, node *model.Node, out, in, stream int, join bool) error {
	on := func(l *plan.LoweredLayer) *plan.LoweredLayer { l.Stream = stream; return l }
	switch t := node.WeightDType; {
	case t == "" || t == model.DTypeBF16:
		on(n.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: out, K: in, Format: bf16Format}, false)).Join = join
		return nil
	case t == model.DTypeFP8 && n.sm100 && out%16 == 0 && in%16 == 0:
		on(n.entry(i, plan.RoleTokenStream, rowTritonEW, plan.PrimitiveShape{N: in, K: in * bf16Bytes, M: in, Heads: quantOps}, false)).Join = join
		on(n.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: out, K: in, Format: fp8PerTensor}, false))
		return nil
	case t == "nvfp4" && n.sm100:
		on(n.entry(i, plan.RoleLinear, rowFP4Linear, plan.PrimitiveShape{N: out, K: in, Format: nvfp4Format}, false)).Join = join
		return nil
	}
	return &NotLowered{Name: fmt.Sprintf("Nemotron-H's %s of %d by %d over %s weights on the layered core", node.Role, out, in, node.WeightDType), Issue: issueLower}
}

// layer is one Nemotron-H layer after its input all-reduce and norm, at c4af57ff:
//
//   - Mamba2 (MambaMixer2, mamba.py:471-768): in_proj (column-parallel), the core (plan.RoleMamba2Core:
//     the Triton conv and the selective state space), the gated RMSNorm (Mixer2RMSNormGated, one group of
//     intermediate/n_groups per group on the rank: the fused Triton norm, mixer2_rms_norm_gated.py:
//     120-142), out_proj (row-parallel, its all-reduce deferred to the next layer's input).
//   - attention (nemotron_h.py:749-756): qkv_proj (the q heads split over the ranks, the KV heads
//     replicated where there are fewer than ranks), the KV store into the cache (a JIT store, priced as a
//     stream), FA3 or on compute capability 10 the TRT-LLM kernels, o_proj; no rotary embedding.
//   - MoE (_forward_core_shared_routed_overlap, nemotron_h.py:369-430, taken on CUDA with no all-to-all
//     backend): the shared expert on the main stream (up_proj, the JIT relu2, down_proj: column- then
//     row-parallel), beside the routed path on the alternate stream: the router GEMM (torch.mm with fp32
//     out over the replicated gate), fc1_latent_proj (replicated; dsv3_fused_a_gemm at 1-16 tokens,
//     priced on cuBLAS as Kimi's fused A GEMM is, kernels/BASIS.md) and the experts; then, after the
//     streams join, fc2_latent_proj (replicated), whose bf16 product adds the shared output as its addend
//     and whose FP8 one leaves the sum to a launch of its own (_apply_latent_projection, nemotron_h.py:470-490).
//     The experts on compute capability 9 are FlashInfer's CUTLASS MoE, relu2 non-gated, each expert's
//     intermediate split over the ranks, with SGLang's Triton moe_fused_gate routing (topk.py:2159-2217),
//     then the routed scaling (output.mul_, unquant.py:1786-1802). On 10 one FlashInfer call routes with the
//     fp32 bias, runs both products with relu2 inside the first, and scales (moe_runner/flashinfer_trtllm.py:
//     trtllm_bf16_moe, or trtllm_fp4_block_scale_moe behind the quantization of its input).
func (n *nemotronH) layer(i int, kind *model.LayerKind) error {
	entry, tp, H := n.entry, n.tp, n.H
	if r := nodeOf(kind, model.Op("RecurrentUpdate"), ""); r != nil {
		in, out := nodeOf(kind, model.Op("GEMM"), "recurrent_in_proj"), nodeOf(kind, model.Op("GEMM"), "mixer_out")
		if in == nil || out == nil {
			return fmt.Errorf("layer 6 (engine lowering): Nemotron-H Mamba2 layer kind %q lacks its projections", kind.ID)
		}
		hl, gl, il := n.mHeads/tp, n.mGroups/tp, n.mInter/tp
		if err := n.product(i, in, n.mInProj/tp, H, 0, false); err != nil {
			return err
		}
		entry(i, plan.RoleMamba2Core, rowRecurrent, plan.PrimitiveShape{Heads: hl, HeadDim: n.mHeadDim, KVHeads: gl, M: n.mState,
			N: il + 2*gl*n.mState, K: n.mConv, Window: mambaChunk}, false)
		entry(i, plan.RoleMamba2Norm, rowRecurrent, plan.PrimitiveShape{N: n.mInter / n.mGroups, K: gl}, false)
		return n.product(i, out, H, il, 0, false)
	}
	if att := nodeOf(kind, model.Op("Attention"), ""); att != nil {
		qkv, o := nodeOf(kind, model.Op("GEMM"), "qkv_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj")
		if qkv == nil || o == nil || att.AttentionKind != model.AttentionGQA || att.NumQHeads%tp != 0 || att.HeadDim <= 0 {
			return fmt.Errorf("layer 6 (engine lowering): Nemotron-H attention layer kind %q is not GQA over %d ranks with its projections", kind.ID, tp)
		}
		hq, hkv := att.NumQHeads/tp, max(att.NumKVHeads/tp, 1)
		if att.NumKVHeads >= tp && att.NumKVHeads%tp != 0 || att.NumKVHeads < tp && tp%att.NumKVHeads != 0 {
			return fmt.Errorf("layer 6 (engine lowering): Nemotron-H attention: %d KV heads over %d ranks", att.NumKVHeads, tp)
		}
		d := att.HeadDim
		kv := 2 * hkv * d
		if err := n.product(i, qkv, (hq+2*hkv)*d, H, 0, false); err != nil {
			return err
		}
		entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: kv, K: kv * bf16Bytes, M: kv * n.cache.Bits() / 8, Heads: 1}, false)
		attention := rowFA3GQA
		if n.sm100 {
			attention = rowTRTAttention
		}
		entry(i, plan.RoleAttention, attention, plan.PrimitiveShape{Heads: hq, KVHeads: hkv, HeadDim: d, Dtype: n.cache}, false)
		return n.product(i, o, H, hq*d, 0, false)
	}
	ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	router, up, down := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GEMM"), "shared_up"), nodeOf(kind, model.Op("GEMM"), "shared_down")
	fc1, fc2 := nodeOf(kind, model.Op("GEMM"), "routed_expert_down_proj"), nodeOf(kind, model.Op("GEMM"), "routed_expert_up_proj")
	if ex == nil || router == nil || up == nil || down == nil || fc1 == nil || fc2 == nil || ex.LatentSize <= 0 || ex.TopK <= 0 ||
		ex.N%tp != 0 || up.N%tp != 0 || router.WeightDType != "" && router.WeightDType != model.DTypeBF16 {
		return fmt.Errorf("layer 6 (engine lowering): Nemotron-H layer kind %q is not a latent MoE with a shared expert over %d ranks", kind.ID, tp)
	}
	const alternate = 1
	sh, latent := up.N/tp, ex.LatentSize
	if err := n.product(i, up, sh, H, 0, true); err != nil {
		return err
	}
	entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: sh, K: sh * 2, M: sh * 2, Heads: 2}, false)
	if err := n.product(i, down, H, sh, 0, false); err != nil {
		return err
	}
	entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: H, Format: bf16Format}, false).Stream = alternate
	if err := n.product(i, fc1, latent, H, alternate, false); err != nil {
		return err
	}
	experts := plan.PrimitiveShape{M: ex.TopK, N: ex.N / tp, K: latent, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(),
		Format: bf16Format, HeadDim: shapeflag.ActivationNonGated}
	switch t := ex.WeightDType; {
	case t == "nvfp4" && n.sm100:
		experts.Format = nvfp4Format
	case t != "" && t != model.DTypeBF16:
		return &NotLowered{Name: "Nemotron-H's routed experts over " + string(t) + " weights on the layered core", Issue: issueLower}
	}
	if n.sm100 {
		experts.Heads = shapeflag.OwnTokens | shapeflag.PaddedToTile // the intermediate is padded to 128 (flashinfer_trtllm_moe.py)
		entry(i, plan.RoleExperts, rowTRTExperts, experts, false).Stream = alternate
	} else {
		experts.Heads = shapeflag.ScoringSigmoidBias
		entry(i, plan.RoleExperts, rowFICutlass, experts, false).Stream = alternate
		entry(i, plan.RoleTokenStream, rowAt, plan.PrimitiveShape{N: latent, K: latent * 2, M: latent * 2, Heads: 1}, false).Stream = alternate
	}
	if err := n.product(i, fc2, H, latent, 0, true); err != nil {
		return err
	}
	if fc2.WeightDType == model.DTypeFP8 {
		entry(i, plan.RoleTokenStream, rowAt, plan.PrimitiveShape{N: H, K: 2 * H * bf16Bytes, M: H * bf16Bytes, Heads: 1}, false)
	}
	return nil
}

// nemotronHHostActions are Kimi's overlap-scheduler host actions (hostActions; the scheduler, the
// worker and the decode graph's replay are the same code) plus the hybrid backend's Mamba metadata on a
// graphed decode (_replay_metadata, hybrid_linear_attn_backend.py:856-898): count_nonzero over the
// CPU seq_lens and the int() of it, the fused_replay_state_indices launch, and the ForwardMetadata it
// builds: {3 ops, 4 views, 18 frames} counted from those lines. With no attention layer in a break,
// EagerAttention is zero: the prefill runs eager whole.
func nemotronHHostActions(a *config.ServerArgs) plan.HostActions {
	return hybridHostActions(a, plan.LaunchEager, 0)
}

// hybridHostActions is a hybrid model's: under breakable prefill graphs each of its mixers breaks the graph
// (radix_attention.py and radix_linear_attention.py, eager_on_graph).
func hybridHostActions(a *config.ServerArgs, prefill plan.Launch, mixers int) plan.HostActions {
	h := hostActions(a, mixers)
	h.Chain = h.Chain.Add(plan.HostCount{Ops: 3, Views: 4, Frames: 18})
	if prefill != plan.LaunchPiecewise {
		h.Pieces, h.PieceGlue, h.EagerAttention = 0, plan.HostCount{}, plan.HostCount{}
	}
	return h
}
