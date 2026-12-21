// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). Nemotron-H's forward on the layered core, lowered by code analysis of SGLang c4af57ff
// (models/nemotron_h.py; layers/attention/mamba/mamba.py; layers/attention/hybrid_linear_attn_backend.py).

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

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
	H, V                   int
	mHeads, mHeadDim       int
	mGroups, mState, mConv int
	mInProj, mInter        int
}

// mambaChunk is Nemotron-H's mamba_chunk_size: the checkpoint's config.json states chunk_size 128,
// which SGLang's NemotronHConfig reads over its own default of 256 (configs/nemotron_h.py:240-259;
// hybrid_linear_attn_backend.py:195-200). The catalog graph does not carry it.
const mambaChunk = 128

// lowerNemotronH states Nemotron-H's forward for a pool that selects the layered core: tensor
// parallelism over one node on sm_90a, bf16 weights and KV, FA3 attention at page size 1, Triton
// Mamba kernels with an fp32 state, FlashInfer's CUTLASS experts with no all-to-all, the decode in a
// full graph and the prefill eager (the prefill graph is disabled at start-up, pool.go
// prefillGraphDisabled), no speculation and no radix cache (its Mamba state tracking is not lowered).
func lowerNemotronH(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip) error {
	arch := g.Global.Architecture
	major, _ := chip.CapabilityMajor()
	if major != 9 {
		return &NotLowered{Name: fmt.Sprintf("the layered forward of %s on compute capability %d", arch, major), Issue: issueLower}
	}
	const sm = "sm_90a"
	par := ParallelOf(a)
	tp := a.TpSize
	refuse := func(what string) error {
		return &NotLowered{Name: fmt.Sprintf("the layered forward of %s %s", arch, what), Issue: issueLower}
	}
	switch {
	case a.PpSize > 1 || a.AttnCpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp:
		return refuse(fmt.Sprintf("beyond tensor parallelism (pp %d, cp %d, attention dp %t)", a.PpSize, a.AttnCpSize, par.AttnDPEnabled))
	case a.SpeculativeAlgorithm != nil:
		return refuse("under speculative decoding (the drafter and the Mamba state rollback are not lowered)")
	case !a.DisableRadixCache:
		return refuse("with the radix cache (its Mamba state tracking is not lowered)")
	case a.AttentionBackend == nil || *a.AttentionBackend != "fa3":
		return refuse("on an attention backend other than fa3")
	case a.KvCacheDtype != "auto" && a.KvCacheDtype != "bfloat16" && a.KvCacheDtype != "bf16":
		return refuse("over kv_cache_dtype " + a.KvCacheDtype)
	case a.PageSize == nil || *a.PageSize != 1:
		return refuse("at a page size other than 1")
	case a.Quantization != nil:
		return refuse("with quantization " + *a.Quantization)
	case a.MoeRunnerBackend != "flashinfer_cutlass" || a2aBackend(a) != "none" || a.EnableEplb:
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
	if b := a.FlashinferAllreduceFusionBackend; b != nil && *b == "auto" && tp > 1 {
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
	entry := func(layer int, role string, r forwardRow, s plan.PrimitiveShape, coll bool) *plan.LoweredLayer {
		l := plan.LoweredLayer{Layer: layer, Primitive: r.prim, KernelImpl: row(r), Shape: s, Role: role}
		if coll && tp > 1 {
			l.Collective = &plan.Collective{Group: tp}
		}
		p.Forward = append(p.Forward, l)
		return &p.Forward[len(p.Forward)-1]
	}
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
		if e := nemotronHLayer(entry, i, kind, n); e != nil {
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
	entry(last, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: n.H}, true)
	entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: n.V / tp, K: n.H, Format: bf16Format}, false)
	if tp > 1 {
		entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: n.V}, true)
	}
	entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: n.V}, false).Eager = true
	entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	if err != nil {
		return err
	}
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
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

// nemotronHLayer is one Nemotron-H layer after its input all-reduce and norm, at c4af57ff:
//
//   - Mamba2 (MambaMixer2, mamba.py:471-768): in_proj (column-parallel), the core (plan.RoleMamba2Core:
//     the Triton conv and the selective state space), the gated RMSNorm (Mixer2RMSNormGated, one group of
//     intermediate/n_groups per group on the rank: the fused Triton norm, mixer2_rms_norm_gated.py:
//     120-142), out_proj (row-parallel, its all-reduce deferred to the next layer's input).
//   - attention (nemotron_h.py:749-756): qkv_proj (the q heads split over the ranks, the KV heads
//     replicated where there are fewer than ranks), the KV store into the page-1 cache (a JIT store,
//     priced as a stream), FA3, o_proj; no rotary embedding.
//   - MoE (_forward_core_shared_routed_overlap, nemotron_h.py:369-430, taken on CUDA with no all-to-all
//     backend): the shared expert on the main stream (up_proj, the JIT relu2, down_proj: column- then
//     row-parallel), beside the routed path on the alternate stream: the router GEMM (torch.mm with fp32
//     out over the replicated gate), fc1_latent_proj (replicated; dsv3_fused_a_gemm at 1-16 tokens,
//     priced on cuBLAS as Kimi's fused A GEMM is, kernels/BASIS.md), the experts (FlashInfer's CUTLASS
//     MoE, relu2 non-gated, each expert's intermediate split over the ranks, with SGLang's Triton
//     moe_fused_gate routing, topk.py:2159-2217) and the routed scaling (output.mul_, unquant.py:1786-
//     1802); then, after the streams join, fc2_latent_proj (replicated, adding the shared output through
//     the GEMM's addend, nemotron_h.py:471-484).
func nemotronHLayer(entry func(int, string, forwardRow, plan.PrimitiveShape, bool) *plan.LoweredLayer, i int, kind *model.LayerKind, n nemotronH) error {
	tp, H := n.tp, n.H
	if r := nodeOf(kind, model.Op("RecurrentUpdate"), ""); r != nil {
		out := nodeOf(kind, model.Op("GEMM"), "mixer_out")
		if out == nil {
			return fmt.Errorf("layer 6 (engine lowering): Nemotron-H Mamba2 layer kind %q lacks its out_proj", kind.ID)
		}
		hl, gl, il := n.mHeads/tp, n.mGroups/tp, n.mInter/tp
		entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: n.mInProj / tp, K: H, Format: bf16Format}, false)
		entry(i, plan.RoleMamba2Core, rowRecurrent, plan.PrimitiveShape{Heads: hl, HeadDim: n.mHeadDim, KVHeads: gl, M: n.mState,
			N: il + 2*gl*n.mState, K: n.mConv, Window: mambaChunk}, false)
		entry(i, plan.RoleMamba2Norm, rowRecurrent, plan.PrimitiveShape{N: n.mInter / n.mGroups, K: gl}, false)
		entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: il, Format: bf16Format}, false)
		return nil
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
		entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: (hq + 2*hkv) * d, K: H, Format: bf16Format}, false)
		entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: kv, K: kv * 2, M: kv * 2, Heads: 1}, false)
		entry(i, plan.RoleAttention, rowFA3GQA, plan.PrimitiveShape{Heads: hq, KVHeads: hkv, HeadDim: d, Dtype: plan.DtypeBF16}, false)
		entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: hq * d, Format: bf16Format}, false)
		return nil
	}
	ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	router, up, down := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GEMM"), "shared_up"), nodeOf(kind, model.Op("GEMM"), "shared_down")
	fc1, fc2 := nodeOf(kind, model.Op("GEMM"), "routed_expert_down_proj"), nodeOf(kind, model.Op("GEMM"), "routed_expert_up_proj")
	if ex == nil || router == nil || up == nil || down == nil || fc1 == nil || fc2 == nil || ex.LatentSize <= 0 || ex.TopK <= 0 ||
		ex.N%tp != 0 || up.N%tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Nemotron-H layer kind %q is not a latent MoE with a shared expert over %d ranks", kind.ID, tp)
	}
	sh := up.N / tp
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: sh, K: H, Format: bf16Format}, false).Join = true
	entry(i, plan.RoleTokenStream, rowJIT, plan.PrimitiveShape{N: sh, K: sh * 2, M: sh * 2, Heads: 2}, false)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: sh, Format: bf16Format}, false)
	alt := func(l *plan.LoweredLayer) { l.Stream = 1 }
	alt(entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: H, Format: bf16Format}, false))
	alt(entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: ex.LatentSize, K: H, Format: bf16Format}, false))
	alt(entry(i, plan.RoleExperts, rowFICutlass, plan.PrimitiveShape{M: ex.TopK, N: ex.N / tp, K: ex.LatentSize, Experts: ex.Experts,
		Format: bf16Format, Heads: scoringSigmoidBias, HeadDim: activationNonGated}, false))
	alt(entry(i, plan.RoleTokenStream, rowAt, plan.PrimitiveShape{N: ex.LatentSize, K: ex.LatentSize * 2, M: ex.LatentSize * 2, Heads: 1}, false))
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: ex.LatentSize, Format: bf16Format}, false).Join = true
	return nil
}

// scoringSigmoidBias is the experts entry's router scoring: sigmoid with the fp32 correction bias
// (op/forward/experts ScoringSigmoidBias).
const scoringSigmoidBias = 1

// activationNonGated is the experts entry's relu² (mlp_hidden_act relu2): w13 is the up projection alone
// (op/forward/experts ActivationNonGated).
const activationNonGated = 1

// nemotronHHostActions are Kimi's overlap-scheduler host actions (hostActions; the scheduler, the
// worker and the decode graph's replay are the same code) plus the hybrid backend's Mamba metadata on a
// graphed decode (_replay_metadata, hybrid_linear_attn_backend.py:856-898): count_nonzero over the
// CPU seq_lens and the int() of it, the fused_replay_state_indices launch, and the ForwardMetadata it
// builds: {3 ops, 4 views, 18 frames} counted from those lines. With no attention layer in a break,
// EagerAttention is zero: the prefill runs eager whole.
func nemotronHHostActions(a *config.ServerArgs) plan.HostActions {
	h := hostActions(a, 0)
	h.Chain = h.Chain.Add(plan.HostCount{Ops: 3, Views: 4, Frames: 18})
	h.Pieces, h.PieceGlue, h.EagerAttention = 0, plan.HostCount{}, plan.HostCount{}
	return h
}
