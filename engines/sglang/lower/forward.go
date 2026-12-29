// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 6). The forward the layered pricing core reads (plan.PoolPlan.Forward, ForwardRows and
// HostActions), lowered by code analysis of SGLang c4af57ff. Only a pool that selects the layered
// core gets it, so every other plan is unchanged; an architecture lowered here for no pool's
// settings is refused by name, and the layered core refuses a pool whose Forward is empty.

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
	"github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
)

// forwardRow names a launch's kernel_impls row: its primitive, library and variant.
type forwardRow struct {
	prim         plan.Primitive
	lib, variant string
}

// The rows SGLang's forward launches on (engines/sglang/kernel_impls_layered.json).
var (
	rowCublas      = forwardRow{plan.PrimGEMM, "cublas", "cublasLtMatmul[precompiled]"}
	rowFA3         = forwardRow{plan.PrimAttentionDecode, "sgl-flash-attn3", "flash_attn_varlen_func"}
	rowARFusion    = forwardRow{plan.PrimAllReduce, "flashinfer", "trtllm_allreduce_fusion[jit]"}
	rowJITAR       = forwardRow{plan.PrimAllReduce, "sglang", "jit.csrc[jit]"}
	rowJIT         = forwardRow{plan.PrimElementwise, "sglang", "jit.csrc[jit]"}
	rowJITMoE      = forwardRow{plan.PrimMoEGroupedGEMM, "sglang", "jit.csrc[jit]"}
	rowRMSNorm     = forwardRow{plan.PrimElementwise, "sglang-kernel", "rmsnorm"}
	rowTritonEW    = forwardRow{plan.PrimElementwise, "sglang", "triton.elementwise[jit]"}
	rowTritonGat   = forwardRow{plan.PrimGather, "sglang", "triton.elementwise[jit]"}
	rowAt          = forwardRow{plan.PrimElementwise, "pytorch", "at"}
	rowSumReduce   = forwardRow{plan.PrimMoEGroupedGEMM, "sglang-kernel", "moe_sum_reduce"}
	rowTritonMoE   = forwardRow{plan.PrimMoEGroupedGEMM, "sglang", "triton.moe[jit]"}
	rowFIAttention = forwardRow{plan.PrimAttentionDecode, "flashinfer", "attention[jit]"}
	rowFlashMLA    = forwardRow{plan.PrimAttentionDecode, "sgl-flash-mla", "flash_mla"}
	rowGroupedDG   = forwardRow{plan.PrimMoEGroupedGEMM, "sgl-deep-gemm", "m_grouped_fp8_gemm[jit]"}
	rowSparseTile  = forwardRow{plan.PrimAttentionDecode, "sglang", "dsa.tilelang[jit]"}
	rowGather      = forwardRow{plan.PrimAllGather, "nccl", "ncclDevKernel"}
)

// LayeredAliases are the rows SGLang runs the launches the Layer 5 roles name by vLLM's rows
// (forward.Lowerer.Aliases), each cited where SGLang chooses its kernel:
//   - the embedding's all-reduce: GroupCoordinator.all_reduce's custom all-reduce v2, a JIT kernel
//     (vocab_parallel_embedding.py:510-529; custom_all_reduce.py:385-410);
//   - PyTorch's eager kernels: SGLang's torch build names them "at" in its table;
//   - the gated MLP's activation: the JIT silu_and_mul (kernels/ops/activation/activation.py:218,283);
//   - the MLA auxiliaries: SGLang's Triton kernels (no launch of them is lowered: Kimi's attention
//     runs the absorbed path alone, mla_attention_qv);
//   - the Marlin experts: the JIT moe_wna16_marlin_gemm (fused_marlin_moe.py:23,332-426);
//   - FlashInfer's CUTLASS fused MoE: SGLang's JIT build of it (moe_runner/flashinfer_cutlass.py);
//   - FlashMLA: SGLang's build of it (sgl-kernel/cmake/flashmla.cmake);
//   - the host's actions outside any launch: SGLang's engine-host row.
func LayeredAliases() map[[2]string][2]string {
	jit := [2]string{rowJIT.lib, rowJIT.variant}
	return map[[2]string][2]string{
		{"flashinfer", "cutlass_fused_moe"}:                        {rowFICutlass.lib, rowFICutlass.variant},
		{"flashinfer", "trtllm_gen_bmm"}:                           {rowTRTExperts.lib, rowTRTExperts.variant},
		{"flashinfer", "BatchPrefillWithPagedKVCacheWrapper[fa2]"}: {rowTRTAttention.lib, rowTRTAttention.variant},
		{"flashinfer", "BatchMLAPagedAttentionWrapper[fa2]"}:       {rowFIAttention.lib, rowFIAttention.variant}, // layers/attention/flashinfer_mla_backend.py forward_extend
		{"deep_gemm", "fp8_gemm_nt[jit]"}:                          {rowDeepGEMM.lib, rowDeepGEMM.variant},
		{"vllm-csrc", "_C.per_token_group_fp8_quant"}:              jit,
		{"vllm-csrc", "_C_stable_libtorch[other]"}:                 jit, // sgl_kernel fast_topk (nsa_backend.py topk_transform)
		{"flashmla", "flash_mla_with_kvcache"}:                     {rowFlashMLA.lib, rowFlashMLA.variant},
		{"vllm-csrc", "triton.elementwise[jit]"}:                   jit, // DeepSeek-V4's compressors, inverse rotation and output quantization (jit_kernel/deepseek_v4.py)
		{"vllm-csrc", "triton.moe[jit]"}:                           {rowTritonMoE.lib, rowTritonMoE.variant},
		{"vllm-csrc", "triton.attention[jit]"}:                     {rowTritonAttention.lib, rowTritonAttention.variant},
		{"vllm", "engine-host"}:                                    {"sglang", "engine-host"},
		{"vllm-csrc", "_C.custom_all_reduce"}:                      jit,
		{"pytorch", "aten"}:                                        {rowAt.lib, rowAt.variant},
		{"pytorch", "inductor[triton-jit]"}:                        jit,
		{"vllm-csrc", "_C.attention_aux"}:                          {rowTritonEW.lib, rowTritonEW.variant},
		{"vllm-csrc", "_moe_C.moe_wna16_marlin_gemm[ptx-jit]"}:     jit,
	}
}

// LayeredRoleAliases are the experts role's: the Marlin path's routing (the JIT route_warp,
// topk.py:2166-2204, and the JIT or Triton moe_align_block_size, moe_align_block_size.py:146-188),
// its activation (the JIT silu_and_mul, fused_marlin_moe.py:379-380) and its top-k combine
// (sgl_kernel.moe_sum_reduce, fused_marlin_moe.py:17,453-461).
func LayeredRoleAliases() map[string]map[[2]string][2]string {
	jit := [2]string{rowJIT.lib, rowJIT.variant}
	return map[string]map[[2]string][2]string{plan.RoleExperts: {
		{"vllm-csrc", "_moe_C.routing"}: jit,
		{"vllm-csrc", "_C.act_and_mul"}: jit,
		{"pytorch", "aten"}:             {rowSumReduce.lib, rowSumReduce.variant},
	}}
}

// The rows the roles reach through RowFor and the aliases, which the plan lists in ForwardRows.
var auxRows = []forwardRow{rowCublas, rowAt, rowJIT, rowTritonEW, rowSumReduce, rowJITAR}

var (
	bf16Format = units.QuantFormat{PayloadBits: 16}
	int4G32    = units.QuantFormat{PayloadBits: 4, ScaleBits: 16, BlockElements: 32}
	kimiArchs  = map[string]bool{"KimiK25ForConditionalGeneration": true}
)

// wideDeepGEMM is DeepGEMM's row as the wheel sglang-kernel 0.4.2 carried it (config.Release.WideDeepGEMM).
func wideDeepGEMM(k plan.KernelImpl) plan.KernelImpl {
	k.Version, k.CodeHash = dispatch.WideDeepGEMM, "7f271b634f62b70ebe3e580f00299f372a6ded503aaae184cf87ae8044202518" // deep_gemm_cpp.abi3.so
	return k
}

// serialDeepGEMM is DeepGEMM's row where its products launch without dependent launches (config.Release.SerialDeepGEMM).
func serialDeepGEMM(k plan.KernelImpl) plan.KernelImpl {
	k.Version = dispatch.SerialDeepGEMM
	return k
}

// stateAllReduceBuild names a release's own custom all-reduce on every row that may run it: the all-reduce's and
// FlashInfer's fusion, which leaves larger steps to it.
func stateAllReduceBuild(p *plan.PoolPlan, build string) {
	if build == "" {
		return
	}
	name := func(k *plan.KernelImpl) {
		if k.Library == rowJITAR.lib && k.Variant == rowJITAR.variant || k.Library == rowARFusion.lib && k.Variant == rowARFusion.variant {
			k.Version = build
		}
	}
	for _, ls := range [][]plan.LoweredLayer{p.Forward, p.DraftLayers} {
		for i := range ls {
			name(&ls[i].KernelImpl)
		}
	}
	for i := range p.ForwardRows {
		name(&p.ForwardRows[i])
	}
}

// stateSmallProducts names the release's own kernels for small bf16 products on every cuBLAS row but the head's, whose product is
// a plain matmul (srt/layers/logits_processor.py).
func stateSmallProducts(p *plan.PoolPlan, build string) {
	cublas := func(k *plan.KernelImpl) bool { return k.Library == rowCublas.lib && k.Variant == rowCublas.variant }
	for _, ls := range [][]plan.LoweredLayer{p.Forward, p.DraftLayers} {
		for i := range ls {
			if cublas(&ls[i].KernelImpl) && ls[i].Role != plan.RoleLMHead {
				ls[i].KernelImpl.Version = build
			}
		}
	}
	for i := range p.ForwardRows {
		if cublas(&p.ForwardRows[i]) {
			p.ForwardRows[i].Version = build
		}
	}
}

// fusesAllReduce is whether FlashInfer fuses an all-reduce with the residual sum and norm after it.
func fusesAllReduce(a *config.ServerArgs) bool {
	b := a.FlashinferAllreduceFusionBackend
	return b != nil && (*b == "auto" || *b == "trtllm")
}

// lowerForward states the forward of a pool that selects the layered core.
func lowerForward(p *plan.PoolPlan, a *config.ServerArgs, g, draft *model.Graph, chip *hardware.Chip, rel config.Release) error {
	// The scheduler process receives and prepares a prompt between two steps (run_batch follows recv_requests and
	// process_input_requests in one loop, scheduler.py event_loop_overlap).
	p.Host.AdmitsOnScheduler = true
	arch := g.Global.Architecture
	if nemotronHArchs[arch] {
		return lowerNemotronH(p, a, g, chip, rel)
	}
	if qwen35Archs[arch] || qwen4ExpArchs[arch] {
		return lowerQwen35Forward(p, a, g, chip, rel)
	}
	major, _ := chip.CapabilityMajor()
	if deepseekArchs[arch] || kimiArchs[arch] && major == 10 {
		return lowerDeepseek(p, a, g, chip, rel)
	}
	if arch == mistralLarge3 {
		return lowerMistral(p, a, g, chip, rel)
	}
	if arch == longcatNgram {
		return lowerLongcat(p, a, g, chip, rel)
	}
	if glm5NextArchs[arch] {
		return lowerGlm5Next(p, a, g, chip)
	}
	if museSparkArchs[arch] {
		return lowerMuseSpark(p, a, g, draft, chip, rel)
	}
	if deepseekV4Archs[arch] {
		return lowerDeepseekV4(p, a, g, chip, rel)
	}
	if gqaMoEArchs[arch] {
		return lowerGQAMoE(p, a, g, draft, chip, rel)
	}
	if arch == lagunaArch {
		return lowerLaguna(p, a, g, chip, rel)
	}
	if arch == glm4MoeArch {
		return lowerGlm4Moe(p, a, g, chip, rel)
	}
	if arch == config.InklingArch {
		return lowerInkling(p, a, g, chip, rel)
	}
	if config.IsMiniMaxM3(arch) {
		return lowerMiniMaxM3(p, a, g, draft, chip, rel)
	}
	if !kimiArchs[arch] {
		return &NotLowered{Name: "the layered forward of " + arch, Issue: issueLower}
	}
	if major != 9 {
		return &NotLowered{Name: fmt.Sprintf("the layered forward on compute capability %d", major), Issue: issueLower}
	}
	const sm = "sm_90a"
	par := ParallelOf(a)
	// tp is the ranks the MLP shards over; attnTP the attention's. Attention data parallelism is
	// lowered where every rank is its own attention group (attn_dp_size = tp, attention TP 1) and the
	// MLP runs tensor-parallel over the gathered tokens (require_mlp_tp_gather), with no all-to-all
	// backend and the vocabulary-parallel head (enable_dp_lm_head off).
	tp, attnTP, dp := a.TpSize, par.AttnTPSize, par.AttnDPEnabled
	if a.PpSize > 1 || a.AttnCpSize > 1 || (!dp && attnTP != tp) {
		return &NotLowered{Name: fmt.Sprintf("the layered forward of %s beyond tensor and attention data parallelism (pp %d, cp %d)", arch, a.PpSize, a.AttnCpSize), Issue: issueLower}
	}
	if dp {
		gather, gerr := RequireMLPTPGather(a)
		if gerr != nil {
			return gerr
		}
		if attnTP != 1 || par.NumDPRanks != tp || !gather || a.EnableDpLmHead || a.MoeDenseTpSize != nil {
			return &NotLowered{Name: fmt.Sprintf("the layered attention data parallelism of %s at attention tp %d over %d ranks (mlp gather %t, dp lm_head %t)",
				arch, attnTP, par.NumDPRanks, gather, a.EnableDpLmHead), Issue: issueLower}
		}
	}
	if b := a.AttentionBackend; b == nil || *b != "fa3" {
		return &NotLowered{Name: "the layered latent attention on a backend other than fa3", Issue: issueLower}
	}
	if d := a.KvCacheDtype; d != "auto" && d != "bfloat16" && d != "bf16" {
		return &NotLowered{Name: "the layered latent attention over kv_cache_dtype " + d, Issue: issueLower}
	}
	if a.PageSize == nil || *a.PageSize != 1 {
		return &NotLowered{Name: "the layered forward at a page size other than 1", Issue: issueLower}
	}
	if a.MoeRunnerBackend != "auto" || a2aBackend(a) != "none" {
		return &NotLowered{Name: "the layered experts under moe_runner_backend " + a.MoeRunnerBackend, Issue: issueLower}
	}
	// The absorbed path runs every step: a decode in its full graph, and a prefill in the breakable
	// graph, where the forward method is pinned to MLA (attention_backend_handler.py:106-111). A
	// prefill over the captured tokens would run MHA one-shot (:113-136), which is not lowered, so
	// the step budget must fit the prefill captures.
	if p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other != plan.LaunchPiecewise {
		return &NotLowered{Name: fmt.Sprintf("the layered latent attention with decode graphs %s and prefill graphs %s", p.Graphs.Decode, p.Graphs.Other), Issue: issueLower}
	}
	prefillMax := maxInt(a.CudaGraphConfig.Prefill.Bs)
	if prefillMax <= 0 || int(p.Batch.Tokens) > prefillMax {
		return &NotLowered{Name: fmt.Sprintf("the layered latent attention of a %d-token step over the %d-token prefill captures (MHA path)", p.Batch.Tokens, prefillMax), Issue: issueLower}
	}
	// FlashInfer's all-reduce fusion: never auto-enabled under attention data parallelism
	// (overrides.py:1175; config/models.go resolves it).
	fused := fusesAllReduce(a) && tp > 1

	var err error
	row := func(r forwardRow) plan.KernelImpl {
		if err != nil {
			return plan.KernelImpl{}
		}
		var k plan.KernelImpl
		k, err = blissglang.LayeredImplementation(string(r.prim), r.lib, r.variant, sm)
		return k
	}
	entry := func(layer int, role string, r forwardRow, s plan.PrimitiveShape, coll, eager bool) *plan.LoweredLayer {
		k := row(r)
		l := plan.LoweredLayer{Layer: layer, Primitive: r.prim, KernelImpl: k, Shape: s, Role: role, Eager: eager}
		if coll && tp > 1 {
			l.Collective = &plan.Collective{Group: tp}
		}
		p.Forward = append(p.Forward, l)
		return &p.Forward[len(p.Forward)-1]
	}
	H, V := g.Global.HiddenSize, g.Global.VocabSize
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	stack := g.Stack.Expand()
	arRow := rowJITAR
	if fused {
		arRow = rowARFusion
	}
	decodeMax := 0
	if len(p.Graphs.Buckets) > 0 {
		decodeMax = p.Graphs.Buckets[len(p.Graphs.Buckets)-1]
	}
	for i, id := range stack {
		kind := kinds[id]
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if i == 0 {
			// The Triton vocabulary-parallel embedding and its all-reduce (vocab_parallel_embedding.py:444-529);
			// under attention data parallelism the table is whole on every rank, with no all-reduce
			// (enable_tp = not is_dp_attention_enabled(), vocab_parallel_embedding.py:250-262).
			entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: H}, !dp, false)
		}
		sh := kimiShard{attnTP: attnTP, mlpTP: tp, dp: dp}
		if e := kimiLayer(entry, i, kind, sh, H, arRow, int(p.Graphs.Ceiling), decodeMax); e != nil {
			return e
		}
	}
	last := len(stack) - 1
	// The head: the last MLP's deferred all-reduce and fused_add_rmsnorm (residual/batch.py:135-188),
	// lm_head over the sampled rows (logits_processor.py:1416-1488), the logits all-gather
	// (triton_symm_mem_ag.py:451-536, priced as NCCL's all-gather), greedy sampling outside the graph
	// (the static-batch benchmark sends temperature 0, benchmark/one_batch_server.py:572-580; the
	// fp32 cast and the JIT argmax, sampler.py:142-347; tp_worker.py:776), then the step's input
	// preparation (overlap_utils.py:141-166; fa3 metadata, flashattention_backend.py:3279-3312) and
	// its host actions.
	//
	// Under attention data parallelism the last MLP's output is already combined (dp_scatter), so the
	// final norm is local; the head gathers the group's sampled rows (SUM_LEN, logits_processor.py:
	// 478-520), runs the vocabulary-parallel lm_head and logits all-gather over them, and copies this
	// rank's logits back out (dp_scatter, logits_processor.py:1607-1620); each rank samples its own.
	entry(last, plan.RoleAllReduceNorm, rowJITAR, plan.PrimitiveShape{N: H}, !dp, false)
	if dp {
		entry(last, plan.RoleDPGather, rowJITAR, plan.PrimitiveShape{N: H, M: 1}, true, false)
	}
	entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: H, Format: bf16Format}, false, false)
	if tp > 1 {
		entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true, false)
	}
	if dp {
		entry(last, plan.RoleDPScatter, rowJITAR, plan.PrimitiveShape{N: V, M: 1}, true, false)
	}
	entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: V}, false, true)
	entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if err != nil {
		return err
	}
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	seen := map[plan.KernelImpl]bool{}
	for _, r := range auxRows {
		k := row(r)
		if err != nil {
			return err
		}
		if !seen[k] {
			seen[k] = true
			p.ForwardRows = append(p.ForwardRows, k)
		}
	}
	p.HostActions = hostActions(a, len(stack))
	// The forward states every launch, the all-reduce fusion's included (its Layer 4 rule reads the
	// step's tokens), so the plan's per-layer launch changes, today's core's statement of that
	// fusion, are not stated again for this pool.
	p.Launches = nil
	return nil
}

// kimiLayer: KimiK25ForConditionalGeneration's text tower is DeepseekV2ForCausalLM
// (models/kimi_k25.py; models/deepseek_v2.py). Per layer, at c4af57ff:
//   - the input all-reduce + residual + RMSNorm (FlashInfer's fusion for steps of at most 2048
//     tokens, layer_boundary/residual/add_norm.py:141-161; fusions/allreduce.py:83-124); layer 0's
//     input norm follows no all-reduce (layernorm.py:201-267);
//   - fused_qkv_a_proj_with_mqa on cuBLAS (deepseek_v2.py:2632-2661; for at most 16 tokens SGLang runs
//     the JIT dsv3_fused_a_gemm, priced on cuBLAS: kernels/BASIS.md);
//   - q_a_layernorm and kv_a_layernorm, two sgl_kernel rmsnorm launches, the kv_a one on the
//     auxiliary stream in graph capture (forward_mla.py:551-559);
//   - q_b_proj (deepseek_v2.py:2670-2685; forward_mla.py:636-642);
//   - the absorbed path: q_nope·w_kc (torch.bmm, forward_mla.py:784), the JIT rope over q_pe and k_pe
//     (forward_mla.py:802-809; kernels/ops/attention/rope.py:147-246), the JIT set_mla_kv_buffer
//     (mem_cache/memory_pool.py:5186-5210), FA3 with q = q_rope and qv = q_nope
//     (flashattention_backend.py:2690-2708 decode, 2291-2309 extend), attn·w_vc (forward_mla.py:
//     1210-1219);
//   - o_proj (forward_mla.py:154-160) and the post-attention all-reduce + norm (fusions/allreduce.py:191-208);
//   - the MoE: the bf16 gate (deepseek_v2.py:575-613; tiny_gemm_bf16 at most 16 tokens, priced on
//     cuBLAS), the int4 group-32 experts on Marlin (op/forward/experts with the aliases above), and the
//     shared expert on the auxiliary stream in a full graph (forward_normal_dual_stream,
//     deepseek_v2.py:1153-1166, 1185-1358; the breakable prefill graph runs it on the main stream);
//     layer 0's dense MLP.
//
// Under attention data parallelism (kimiShard.dp) every rank runs the attention whole (attention TP
// 1: all heads, the linears replicated, no all-reduce after o_proj); the input and post-attention
// residual + RMSNorm are local; and the MLP (the router, experts and shared expert, or layer 0's
// dense MLP) runs tensor-parallel over the group's gathered tokens, between a dp_gather after the
// post-attention norm and a dp_scatter that also carries the MLP's all-reduce
// (layer_boundary/{prepare,exit}.py; layers/dp_attention.py).
func kimiLayer(entry func(int, string, forwardRow, plan.PrimitiveShape, bool, bool) *plan.LoweredLayer, i int, kind *model.LayerKind,
	sh kimiShard, H int, arRow forwardRow, window, decodeMax int) error {
	tp := sh.attnTP
	att := nodeOf(kind, model.Op("Attention"), "")
	qkvA, qB, oP := nodeOf(kind, model.Op("GEMM"), "qkv_a_proj"), nodeOf(kind, model.Op("GEMM"), "q_b_proj"), nodeOf(kind, model.Op("GEMM"), "o_proj")
	if att == nil || qkvA == nil || qB == nil || oP == nil || att.AttentionKind != model.AttentionMLA || att.NumKVHeads != 1 {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q lacks its MLA attention or projections", kind.ID)
	}
	lat, rope := att.KVLoRARank, att.QKRopeHeadDim
	qk, vd := att.PrefillQKHeadDim, att.PrefillVHeadDim
	nope, ql := qk-rope, qkvA.N-lat-rope
	if lat <= 0 || rope <= 0 || nope <= 0 || vd <= 0 || ql <= 0 || att.NumQHeads%tp != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q: latent %d, rope %d, nope %d, v %d, q latent %d over %d ranks",
			kind.ID, lat, rope, nope, vd, ql, tp)
	}
	hl := att.NumQHeads / tp
	entry(i, plan.RoleAllReduceNorm, arRow, plan.PrimitiveShape{N: H}, i > 0 && !sh.dp, false)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: qkvA.N, K: H, Format: bf16Format}, false, false)
	entry(i, plan.RoleMLANorms, rowRMSNorm, plan.PrimitiveShape{N: ql}, false, false)
	kv := entry(i, plan.RoleMLANorms, rowRMSNorm, plan.PrimitiveShape{N: lat}, false, false)
	kv.Stream = 1
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: hl * qk, K: ql, Format: bf16Format}, false, false)
	entry(i, plan.RoleRotary, rowJIT, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: rope}, false, false)
	entry(i, plan.RoleMLAKVWrite, rowJIT, plan.PrimitiveShape{KVHeads: 1, HeadDim: lat + rope, Format: bf16Format}, false, false)
	entry(i, plan.RoleMLAAttentionQV, rowFA3, plan.PrimitiveShape{Heads: hl, KVHeads: 1, HeadDim: lat, N: nope, K: rope, M: vd,
		Window: window, Dtype: plan.DtypeBF16}, false, false)
	entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: H, K: oP.K / tp, Format: bf16Format}, false, false)
	entry(i, plan.RoleAllReduceNorm, arRow, plan.PrimitiveShape{N: H}, !sh.dp, false)
	dualMax := decodeMax
	if sh.dp {
		entry(i, plan.RoleDPGather, rowJITAR, plan.PrimitiveShape{N: H, K: customARMaxBytes}, true, false)
		defer entry(i, plan.RoleDPScatter, rowJITAR, plan.PrimitiveShape{N: H, K: customARMaxBytes}, true, false)
		// The full decode graph runs the shared expert on the side stream at every captured size
		// (deepseek_v2.py:1153-1166): over the gathered rows, the group's padded decode buckets.
		dualMax = decodeMax * sh.mlpTP
	}
	tp = sh.mlpTP
	if ex := nodeOf(kind, model.Op("GroupedGEMM"), "experts"); ex != nil {
		router, sg := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GEMM"), "shared_gate_up")
		if router == nil || sg == nil || ex.TopK <= 0 || ex.N%tp != 0 || sg.N%(2*tp) != 0 {
			return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q lacks its router or shared expert, or does not shard over %d ranks", kind.ID, tp)
		}
		entry(i, plan.RoleRouter, rowCublas, plan.PrimitiveShape{N: router.N, K: H, Format: bf16Format}, false, false)
		entry(i, plan.RoleExperts, rowJITMoE, plan.PrimitiveShape{M: ex.TopK, N: ex.N / tp, K: H, Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: int4G32,
			Heads: shapeflag.RouterGrouped}, false, false)
		entry(i, plan.RoleGatedMLP, rowCublas, plan.PrimitiveShape{N: sg.N / 2 / tp, K: H, M: dualMax, Format: bf16Format}, false, false)
		return nil
	}
	gu := nodeOf(kind, model.Op("GEMM"), "mlp_gate_up")
	if gu == nil || gu.N%(2*tp) != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Kimi-K2.5 layer kind %q lacks its dense MLP, or does not shard over %d ranks", kind.ID, tp)
	}
	entry(i, plan.RoleGatedMLP, rowCublas, plan.PrimitiveShape{N: gu.N / 2 / tp, K: H, Format: bf16Format}, false, false)
	return nil
}

// customARMaxBytes is the custom all-reduce v2's workspace, SGLANG_CUSTOM_ALL_REDUCE_V2_MAX_SIZE_KB
// at its default 16 MiB (environ.py:1784, 261-266; custom_all_reduce_v2.py:97, 213-244): a graphed
// decode gathers its summed rows by all-reduce only while they fit it (dp_attention.py:223-249).
const customARMaxBytes = 16 << 20

// kimiShard is a Kimi layer's sharding: the attention's ranks, the MLP's, and whether the MLP runs
// over the attention data-parallel group's gathered tokens.
type kimiShard struct {
	attnTP, mlpTP int
	dp            bool
}

func nodeOf(k *model.LayerKind, op model.Op, role string) *model.Node {
	for i := range k.Nodes {
		if k.Nodes[i].Op == op && (role == "" || k.Nodes[i].Role == role) {
			return &k.Nodes[i]
		}
	}
	return nil
}
