# Breadth lowering: group `moe` (lower_moe.py)

Tables: `moe/moe` (863k rows, 18 kernel_sources), `moe/wideep_moe` (TRT-LLM WideEP compute),
`moe/wideep_context_moe` and `moe/wideep_generation_moe` (SGLang DeepEP expert compute).
Citation keys and paths are in the module docstring of `lower_moe.py`: COL = AISimulate collector
(`$BLIS_INV_CACHE/aisim-src/repo/python/aisimulate/collector`), VLLM/SGL/TRT = the engine clone at
the collection tag. Each launch's `cite` field holds the file:line for its structural choice.

## The workload on the measured rank (shared by every family)

The token distribution sets the per-expert token counts on the rank that is measured. The lowering
re-runs the collector's generators in numpy:

- **balanced:** `balanced_logits`, COL:helper.py:2780-2796. It is deterministic, so the counts are exact.
- **power_law_a:** COL:helper.py:3076-3176. The steps are: sample the counts, round them, cap each at T, fix the sum, swap the max-load EP rank to rank 0, then fill columns with `_assign_experts_from_counts`.
  - The round-robin argmin/argmax adjustment (:3047) is replaced by its water-fill limit.
  - The RNG is numpy, not torch, so the counts are a matched draw, not the same draw.
  - Power-law rows average 5 draws, because each collector times 5 logits sets per call and divides by 5 (COL:vllm/collect_moe.py:927-967, trtllm :742-785, sglang :1096-1124).
- **DeepEP uniform** (COL:wideep/sglang/collect_deepep_moe.py:472-516, 767-777): `N*topk//E` per local expert. Decode rows give 1 token per expert when that base is 0.
  - Context rows are padded to 128 per expert: the DeepGEMM contiguous layout aligns M to 128.

The statistics kept are:

- `tok0`: tokens with at least one local expert.
- `pairs`: local token-expert pairs.
- `n_act`: active local experts.
- `maxc`: the largest count on one expert.
- `t{BM}`: Σ_e ceil(c_e/BM), for BM in {1, 8, 16, 32, 48, 64, 128, 256}.

Sharding: local experts are E/ep and the local intermediate size is inter/tp. Remote pairs are
dropped, as vLLM's expert_map, TRT's start/end expert and SGLang's framework dispatcher do. There is
one exception.

**SGLang direct-Triton EP path.** COL:sglang/collect_moe.py:567-578 keeps only rank-0 tokens and
clamps remote ids to expert 0 with weight 0. Expert 0 therefore computes every remote pair (the
`_c` statistics). The direct path applies to a shape only if its case YAML carries no routing
override. With an override (DeepSeek/GLM grouped sigmoid and similar), the shape takes the framework
path, COL:1458-1468.

Timing protocol: `benchmark_with_power` replays a CUDA graph (COL:helper.py:211-440), so `graph=1`.
The exception is `wideep_context_moe`, which times eagerly with CUDA events around `run_moe_core`
(`graph=0`). Warm-up leaves the weights L2-warm only when they fit in L2; HBM bytes are compulsory.

## Families (kernel_source → structure)

### Triton fused_moe

kernel_sources: `vllm_fused_moe` (0.19), `vllm_unquantizedfusedmoe_triton_tritonexperts`,
`vllm_fp8moe_triton_tritonexperts`, and `sglang_fused_moe_triton` (bf16 and fp8_block).

Launches, in order:

1. Routing:
   - vLLM: topk_softmax / topkGating, one CTA per 4 rows (VLLM topk_softmax_kernels.cu:602-616).
   - SGLang: `select_experts`, plus the two copy_ launches of the direct path (COL:556-563).
   - SGLang direct EP path: a topk-id clamp instead of routing.
2. Input quant:
   - fp8 per-tensor: dynamic, so absmax then quant (2 launches; the absmax is guessed).
   - fp8_block: per_token_group_quant 1x128.
3. moe_align_block_size (VLLM moe_align_sum_kernels.cu:497-585):
   - one CTA if numel < 1024 and E ≤ 64;
   - otherwise align<<<2,1024>>> plus count_and_sort<<<numel/256>>>.
   - The padded length is EM = numel + E·(BM-1) (moe_align_block_size.py:74-80).
   - vLLM ≥ 0.24 skips the align (naive block assignment, fused_moe.py:1425-1471) when there is no expert map and T·topk·4 ≤ E.
4. `fused_moe_kernel` for w13 (N = 2I, K = H).
5. silu_and_mul.
6. Intermediate quant (fp8). For vLLM EP, also a zero_ of cache3.
7. `fused_moe_kernel` for w2 (N = H, K = I).
8. moe_sum. SGLang does a torch add for topk=2 and skips the sum for topk=1.

Grid: cdiv(EM,BM)·cdiv(N,BN) (fused_moe.py:706-770). Working CTAs are Σ_e ceil(c_e/BM)·cdiv(N,BN);
the rest exit early. Work is spread as the mean over all CTAs, so `waves·c_cta` sees the idle CTAs.

Tile selection:

- **vLLM:** `configs/E={E/ep},N={inter/tp},device_name=NVIDIA_H200[,dtype=fp8_w8a8[,block_shape=[128,128]]].json` at the collection tag, nearest batch key (fused_moe.py:999-1075). Otherwise the tag's `get_default_config`; ≥ 0.25 adds BN=64 for M ≤ 8 under fp8_block.
- **SGLang:** `configs/triton_*/…json`, newest Triton dir first (fused_moe_triton_config.py:52-150), else the default at :153-240. The direct path applies one config to both GEMMs through `override_config` (COL:1166-1181).
- The JSON actually hit is recorded in each GEMM launch's cite (`cfg=<file>` or `cfg=default`). A snapshot of the JSONs, with repo@tag:path, is in `moe_triton_configs.json`.

What is guessed:

- Registers: 64 + 1.5·BM·BN/threads.
- num_stages when the JSON omits it.
- The installed Triton version, which decides the SGLang directory.
- No GEMM launch is marked guessed=1 for structure.

### Marlin MoE

kernel_sources: `vllm_marlin_int4_moe`, `vllm_compressedtensors*marlin*`, `sglang_marlin_moe(_situ_as_silu)`.

Launches: routing, align, marlin w13, silu_and_mul, marlin w2, sum.

- block_size_m is the first of [8, 16, 32, 48, 64] with M·topk/E_local/bsm < 0.9 (marlin_moe.py:315-322).
- Thread configs: thread_m_blocks > 1 → (k64, n256); otherwise (k128, n128) (ops.cu:132-146).
- The grid is sms·blocks_per_sm and persistent (ops.cu:488-533).
- K is striped across SMs when there are fewer tiles than SMs.

guessed=1: the K-split and its global-reduction dependent steps, the dequant cost (1.5 CUDA-core ops
per weight element per m-tile), and blocks_per_sm = 1. The SITU rows run silu, as the collector
documents (COL:vllm/collect_moe.py:1-22).

### OAI triton_kernels matmul_ogs (gpt-oss mxfp4, bf16 activations)

kernel_sources: `vllm_gptossmxfp4moe_triton_oaitritonmxfp4expertsmonolithic`, `vllm_mxfp4_moe`,
`moe_torch_flow` (TRT TritonFusedMoE on Hopper, COL:trtllm/collect_moe.py:440-450), and
`sglang_fused_moe_triton|w4a16_mxfp4` (framework Mxfp4 method; mapped here, guessed).

Launches: topk, 3 routing-index kernels, matmul_ogs w13 with fused swiglu, matmul_ogs w2 with
scatter, and the topk reduce. Everything is guessed=1. The kernel set is from the engine wrapper;
BM = next_pow2(tokens/expert) clamped to 16..128, BN = 128, and the opt_flags heuristic was not lowered.

### CUTLASS grouped-GEMM MoE (TRT-LLM CutlassFusedMoE = FlashInfer cutlass_fused_moe)

kernel_sources: `moe_torch_flow_cutlass`, `moe_torch_flow_nongated` (relu2, N1 = I),
`vllm_fp8moe_flashinfer_cutlass_flashinferexperts` (fp8_block), `vllm_modeloptfp8moe_…` (fp8
per-tensor), `sglang_flashinfer_cutlass_moe` (bf16), and `wideep_moe` (below).

Launches (TRT moe_kernels.cu:4232-4300):

1. Routing:
   - TRT: renorm_moe_routing_op, or torch.topk + cast + softmax when E > 512 (routing.py:751-761).
   - vLLM / SGLang: topk_softmax.
2. Static fp8 quant (fp8 per-tensor only).
3. Prologue: fusedBuildExpertMapsSortFirstToken if T ≤ 256 (:478-490); otherwise 3 prefix-sum kernels.
4. expandInputRows.
5. computeStrides (TMA WS).
6. grouped GEMM1.
7. doActivation.
8. grouped GEMM2.
9. finalizeMoeRouting.

For fp8_block, a 1x128 activation quant precedes each GEMM (blockscale runner).

Tiles: the grouped sm90 candidates are 128x{16..256} and 256x128 (cutlass_heuristic.cpp:221-241),
plus the swap_ab tactic (:4509). The pick is made by the autotuner, which shows up in the lowering
as 3 alts:

- swap_ab, token tile = next_pow2(max tokens per expert);
- the same at half that tile;
- no-swap 128x128.

Per-tactic detail is guessed=1: stage count, persistent grid, separate rather than fused finalize,
and FlashInfer's default tactic when it is not autotuned.

### wideep_moe (TRT-LLM WideEP compute, fp8_block)

COL:wideep/trtllm/collect_moe_compute.py:1080-1180, accurate mode:

- the router runs on dp = T/ep rows over num_slots;
- fused_moe runs on `rank0_num_tokens` rows (that column is used directly), with local slots = num_slots/ep.

Load on the local slots:

- Non-EPLB rows: the power-law draw.
- EPLB rows: evenly spread at T·topk/ep pairs (guessed=1). The EPLB placement in helper.py:2822-3018 was not re-run.

### SGLang DeepEP expert compute (DeepGEMM fp8 grouped)

**Context** (eager), launches:

- 2 ep_scatter launches;
- m_grouped_fp8_gemm_nt_contiguous for w13, with M = Σ padded num_recv (BM = 128);
- silu_and_mul, then per-token-group quant;
- the contiguous GEMM for w2;
- ep_gather.

**Generation** (graph), launches:

- masked grouped GEMM for w13, with BM = 64 if expected_m ≤ 64, else 128;
- silu_and_mul_masked_post_quant;
- masked grouped GEMM for w2.

Hidden is padded to 128. guessed=1: the DeepGEMM grouped BN, which is fixed at 128 instead of
lowering the sm90 heuristic in src-deepgemm-sgl, and the exact ep_scatter/gather kernels.

## Self-check (prior coefficients, `waves` form; measured/predicted p10 / p50 / p90)

Every row of every table has at least one launch, and every numeric field is finite.

The `moe` table yields 16.2M launches (3 alts on the CUTLASS families); `wideep_moe` yields 122k,
`wideep_context_moe` 6.7k and `wideep_generation_moe` 2.2k. 60% of `moe` rows contain a guessed launch.

| table / kernel_source (dtype) | p10 | p50 | p90 | n |
|---|---|---|---|---|
| moe_torch_flow_cutlass bf16 / fp8 / fp8_block | 0.53 / 0.54 / 0.48 | 0.88 / 0.85 / 0.91 | 1.36 / 1.31 / 1.47 | 103k / 92k / 97k |
| moe_torch_flow_nongated bf16 / fp8 / fp8_block | 0.67 / 0.73 / 0.69 | 0.98 / 0.96 / 1.23 | 1.41 / 1.41 / 1.71 | 25.5k / 26.1k / 729 |
| moe_torch_flow (w4a16_mxfp4, OAI) | 1.36 | 2.03 | 3.14 | 3402 |
| sglang_fused_moe_triton bf16 / fp8_block | 0.80 / 0.69 | 1.14 / 0.98 | 1.83 / 1.33 | 127k / 119k |
| sglang_fused_moe_triton w4a16_mxfp4 (mapped to OAI, guessed) | 0.88 | 1.72 | 2.74 | 11.5k |
| sglang_flashinfer_cutlass_moe bf16 | 1.37 | **3.23** | 3.91 | 17.3k |
| sglang_marlin_moe int4_wo / mxfp4 / situ_as_silu | 0.71 / 0.93 / 1.20 | 1.80 / 1.75 / 1.47 | 4.63 / 2.84 / 2.79 | 25.2k / 3.1k / 488 |
| vllm_fused_moe (0.19) bf16 / fp8 / fp8_block | 0.58 / 0.49 / 0.70 | 0.88 / 0.80 / 0.99 | 1.14 / 1.02 / 1.25 | 13k / 13k / 10.2k |
| vllm_unquantizedfusedmoe_triton_tritonexperts | 0.62 | 0.89 | 1.11 | 52.9k |
| vllm_fp8moe_triton_tritonexperts | 0.86 | 1.06 | 1.52 | 22.4k |
| vllm_fp8moe_flashinfer_cutlass (fp8_block) | 0.51 | 0.96 | 1.45 | 30.2k |
| vllm_modeloptfp8moe_flashinfer_cutlass (fp8) | 1.38 | **3.49** | 5.34 | 45.9k |
| vllm_marlin_int4_moe (0.19) | 2.00 | **4.04** | 5.94 | 10.2k |
| vllm_compressedtensors marlin (wna16 / wna16moe / w4a4mxfp4 situ) | 0.86 / 0.75 / 1.01 | 1.44 / 1.10 / 1.55 | 2.34 / 2.22 / 2.43 | 2.1k / 1.1k / 2.9k |
| vllm_gptossmxfp4moe (OAI) | 0.97 | 1.29 | 1.87 | 5.8k |
| vllm_mxfp4_moe (0.19.1, OAI) | 1.40 | **3.06** | 13.3 | 1.7k |
| wideep_moe / wideep_compute_cutlass | 0.66 | 1.01 | 1.63 | 4.2k |
| wideep_context_moe / deepepmoe | 0.72 | 0.90 | 1.41 | 954 |
| wideep_generation_moe / deepepmoe | 0.74 | 0.97 | 1.11 | 720 |

### Ratios beyond 3x: what was checked

- **FlashInfer CUTLASS without autotune** (`vllm_modeloptfp8moe…` fp8, `sglang_flashinfer_cutlass_moe` bf16).
  - The ratio rises from 1.1 at T=1 to about 4.5 at T≥32, then stays near 3 up to T=16384.
  - Example: E=256, H=6144, I=2048, fp8, T=128 is measured at 14.3 ms. Streaming the 9.7 GB of weights once takes about 2 ms. TRT-LLM runs the same kernels autotuned (`moe_torch_flow_cutlass|fp8`) and sits at 0.85.
  - Reading: neither collector autotunes FlashInfer, so the default tactic (`tactic=-1` in FusedMoeRunner) is used. It is likely a different kernel or tile, perhaps not TMA-WS. It is not lowered, and the lowering's 3 alts do not contain it.
- **vLLM 0.19 `vllm_marlin_int4_moe`.** The ratio is about 4.5 at every T. The 0.24+ Marlin rows are at 1.1-1.5. So the 0.19 timed call ran something else (old collector, act_order or is_k_full, eager timing?). Unresolved.
- **`vllm_mxfp4_moe` (0.19.1) and OAI in general.** The matmul_ogs opt_flags and routing kernels are guessed.

No coefficient was fitted and no lowering was tuned to these ratios.

## Round 1 (structural changes, each from source; prior coefficients, `waves`, median measured/predicted before -> after)

1. **FlashInfer CUTLASS fused MoE, no autotune** (`vllm_modeloptfp8moe…` fp8 3.49 -> 1.56; `sglang_flashinfer_cutlass_moe` bf16 3.23 -> 1.71).
   - FlashInfer 0.6.12 / 0.6.13 / 0.6.18(.post1) (vLLM 0.24/0.25/0.30 Dockerfile `FLASHINFER_VERSION`; SGLang 0.5.14/0.5.21 pyproject). `autotuner.py search_cache` finds no entry (bundled configs are B200/GB200 only), so it falls back to tactic -1. `fused_moe/core.py` passes `[-1,-1]`.
   - `flashinfer_cutlass_fused_moe_binding.cu setRunnerProfiles` picks `mAllProfiles.front()` for GEMM1 and `mAllProfiles[gemm1_count]` for GEMM2.
   - `moe_gemm_template_dispatch.h getConfigs` lists the TMA-WS configs first and appends the finalize and swap_ab copies after them. In `cutlass_heuristic.cpp get_candidate_tiles_sm90` (grouped, not weight-only), the first config is `CtaShape128x16x128B` with cluster 1x1x1.
   - The default is therefore a 128-token x 16-output-feature tile: no swap_ab, finalize not fused, cooperative (`moe_gemm_tma_ws_launcher.inl:436-442`). It is lowered as the single alt, with `guessed=0`.
   - fp8_block is unchanged. Its DeepSeek block-scale runner ignores the tactic.
   - What remains is about 2x at T=16-256, falling to about 1x at large T. Not explained: the per-tile cost of N=16 tiles (epilogue, TMA descriptor setup per group) is not lowered.
2. **vLLM 0.19 `vllm_marlin_int4_moe` is not Marlin** (4.04 -> 1.87).
   - The h200 0.19.0 data came from aiconfigurator@ed15900c, `collector/vllm/collect_moe_v2.py`. It times only `fused_experts(... int4_w4a16_moe_quant_config(block_shape=[0,128]))`, with topk computed outside the timed region.
   - In VLLM@v0.19.0 `fused_moe.py`, that call dispatches to `moe_wna16` CUDA (CUDA-core half2 FMA, atomicAdd over K-blocks, `output.zero_()`) when pairs/E ≤ 6, and otherwise to Triton `fused_moe_kernel_gptq_awq` with 12 dequant ops per weight element per CTA. Block configs are taken verbatim from `get_moe_wna16_block_config`.
   - From 0.24 on, the collector builds `FusedMoE`, which selects Marlin. That is what changed between the versions.
   - The CUDA-core op counts are guessed (`guessed=1`). What remains is about 1.9x, flat in T.
3. **Triton fused_moe** (all versions): `mma_v2` per config, from `lowering/triton_mma.py`. The `supportMMA` rule is identical in Triton release/3.5.x-3.7.x, the Triton versions pinned through torch 2.9.1-2.13.
   - block-fp8 (`accumulator += tl.dot(a,b)*a_scale*b_scale`, the triton_quant.md Part A pattern) gets `u_chain = u_gdep = k-blocks`, 3 promotion ops per accumulator element per k-block, and `ilp = occupancy`. Idle early-exit CTAs carry no chain.
   - 0.19 rows have no router launch and no dynamic absmax (static scales, `collect_moe_v2.py:407-414`). Naive block assignment applies at 0.19 too.
   - Medians: vllm_fused_moe fp8_block 0.99 -> 0.98, sglang fp8_block 0.98 -> 0.94, vllm tritonexperts fp8_block 1.06 -> 1.00. The p10-p90 spread narrowed for vLLM.
4. **host_ops, eager `wideep_context_moe`**: 23 framework ops (SGL@v0.5.10 = v0.5.6.post2 `moe_runner/deep_gemm.py:134-215,497-614`), plus 2 `tma_align_input_scale` launches (`DEEPGEMM_SCALE_UE8M0=False` on sm90). Median 0.90 -> 0.68 at the prior `t_pyop` of 15 us. This is a prior-coefficient effect only.

Unchanged: Marlin 0.24+, OAI matmul_ogs, TRT CUTLASS, DeepEP generation.

## Round 2

This round applies the moe FIX verdicts of `audit/audit_moe_sparse_comm.json`. Each launch's cite now ends with three things:
- `ROW=<engine>@<tag>`: the installed engine of that collection.
- `COL=<collector>@<commit>`: the collector that produced the rows (`COLLECTOR` dict).
- `UNVERIFIABLE: …` with `guessed=1`, for the four audit UNVERIFIABLE entries (`UNVERIFIABLE` dict).

TRT rc29 moved two paths and the cites are re-pathed accordingly:
- `kernels/moe/cutlass/moe_kernels.cu`;
- `_torch/moe/fused_moe/`.

Rows the audit EXCLUDEs are dropped by the runner and not lowered.

### Changes

**Gating**
- **TRT rc29 `moe_torch_flow_nongated` is lowered gated.**
  - The collector passes `activation_type` only if `create_moe` accepts it (AISim@3c6b058f:collector/trtllm/collect_moe.py:589-590).
  - `create_moe` takes `activation` instead (TRT@v1.3.0rc29:tensorrt_llm/_torch/moe/fused_moe/create_moe.py:268-285).
  - So `SwigluActivation()` ran (activation.py:260).
- **Nemotron relu2 shapes are non-gated (`RELU2_SHAPES`).**
  - Applies to vLLM ≥0.24 Triton and FlashInfer, SGLang 0.5.14+ Triton and Marlin, and all SGLang FlashInfer rows.
  - vLLM: relu2_no_mul (collect_moe.py@d5bad971c:96-101) runs as 2 torch launches (VLLM@v0.24.0 fused_moe/activation.py:167-169).
  - SGLang: square(relu) (SGL@v0.5.14 triton_utils/fused_moe.py:673-674).
  - On CUTLASS it is one doActivation.
  - vLLM 0.19 and SGLang 0.5.10 rows stay gated.

**SGLang Triton paths**
- **Framework vs direct path, from each row's producing case YAML.**
  - The case YAML is read per collection: src-aic@e23be5a79 for 0.5.14, AISim@5c0f54a5 for 0.5.20/0.5.21. The HEAD YAMLs are no longer read.
  - The condition is at collect_moe.py@e23be5a79:1069-1081.
  - int4_wo and w4a16_mxfp4 always take the framework path.
  - 0.5.10 (src-aic@af05a670a) has only the direct path:
    - EP>1: rank-0 workload, plus the `topk_ids` clamp, with no router.
    - EP=1: select_experts plus 3 buffer copies.
  - Framework EP rows add a `local_expert_mapping` gather (guessed).
- **The 0.5.10 reduction follows the collector patch:**
  - k==2: add;
  - T≤32 and k>2: torch.sum + mul_;
  - otherwise moe_sum_reduce.
- **w2 uses the `_down.json` configs on the SGLang framework path.**
  - Lookup order: the exact installed Triton dir first, then newest-first. The up config's BLOCK_SIZE_M is kept (SGL@v0.5.21 fused_moe_triton_config.py:54-177, 264-330).
  - New functions `build_down_cache` and `down_cfg`.
  - Hits on H200 are E=256/N=512 bf16 and fp8_block, plus those listed in the audit. Every other shape falls back to the up config.
- **The SGLang `num_stages` default is 3,** the Triton default. The round-1 value of 2 was a guess.
- **SGLang `w4a16_mxfp4` on the Triton runner is bf16 fused_moe.** The weights are upcast at load (SGL@v0.5.14 quantization/mxfp4.py:861-880). It is not matmul_ogs.

**vLLM TritonExperts under EP (≥0.24)**
- Alignment runs over global E with remote tiles. Their CTAs write zeros inside the GEMM launch, counted as extra HBM.
- One `expert_map` gather is added (moe_align_block_size.py@v0.24.0:97-101).
- `zero_cache3` is kept for 0.19 only.

**Routers, per model and version** (`vllm_router_kind`, `trt_router_kind`, `_router`)
- vLLM:
  - grouped_topk;
  - fused_topk_bias;
  - Llama4 (6 launches, including apply_router_weight_on_input);
  - gemma4;
  - topk_softmax.
- SGLang: biased grouped TopK on framework shapes.
- TRT:
  - torch-path thresholds per tag: E>128 or k>8 at rc10 (routing.py:465); E>512 or k>16 at rc20/rc23;
  - rc29 DeepSeekV3-declared shapes use `noaux_tc` (collector 3c6b058f:543-566).

**CUTLASS prologue**
- The fused prologue also requires topk ∈ {1,2,4,6,8} (moe_kernels.cu@rc20:511-549).

**fp8_block on CUTLASS paths** (TRT torch_flow, wideep, vLLM FlashInfer)
- Lowered as one DeepGEMM-JIT grouped-GEMM alt instead of CUTLASS tactics (TRT fp8_blockscale_gemm_kernel.cuh:854-893; FI@v0.6.12 same file :1461-1500).
- The internal 1x128 activation quant is included.
- Heuristic: expected_m = cdiv(rows·k, E_global). expected_m <32 → swapAB; otherwise block_m 64/128 with block_n 16..128 by waves.
- Not guessed.

**Marlin**
- vLLM:
  - 0.24/0.25: `output.zero_()` when EP (marlin_moe.py:175-176);
  - 0.30: M is rescaled to M·E_local/E_global before block_size_m (:305-316).
- SGLang:
  - workspace zeros on every version;
  - cache3 zero_ on framework EP;
  - 0.5.21: the cache13 zeros and `moe_align_single_token`;
  - mxfp4: torch.sum / moe_topk_sum reduction;
  - 0.5.10 EP: the clamp path.

**OAI (matmul_ogs)**
- topk_softmax dropped; triton_kernels routing launches are used instead.
- TRT adds the EP-prune launches.
- TRT rc29 adds unfused w13 plus 5 `swiglu_torch` launches (fused_moe_triton.py@rc29:59-86, 489-505).
- Still guessed.

**WideEP and DeepEP**
- `wideep_moe`:
  - 1 power-law draw;
  - rc10 torch router over E=num_slots;
  - fp8_block via DeepGEMM-JIT.
- DeepEP context, uniform rows: unpadded counts (src-aic@9bfd8e68c collect_wideep_deepep_moe.py:202-207). Power-law rows keep the pad to 128.
- DeepEP GEMM tile sizes:
  - block_n from the DeepGEMM sgl@ffe2b6b9 heuristic;
  - block_m/block_n for masked GEMMs from the same heuristic;
  - 1D2D promotion: u_chain = k-blocks, 2 ops per accumulator element per k-block.
- DeepEP generation:
  - two `transpose_fp32` launches (grid (cdiv(mn,64), El), 512 threads);
  - `silu_and_mul_masked_post_quant` grid (I/128, 64|32, El) with 32 threads.

**Citations**
- Every cite is repointed to the tagged engine source and the producing collector commit.
- `wna16_v19` now cites v0.19 for its alignment and flow.

### Self-check

`medians.py moe after_moe.json` → problems `[]`: every row has at least 1 launch and every field is finite.

Median measured/predicted at PRIOR_MU, waves form:

| table / kernel_source | n | before | after | guessed share |
|---|---:|---:|---:|---:|
| moe / moe_torch_flow | 3402 | 2.03 | 1.55 | 1.00 |
| moe / moe_torch_flow_cutlass | 292734 | 0.87 | 0.85 | 0.76 |
| moe / moe_torch_flow_nongated | 52320 | 0.97 | 0.89 | 1.00 |
| moe / sglang_flashinfer_cutlass_moe | 17334 | 1.71 | 2.08 | 1.00 |
| moe / sglang_fused_moe_triton | 256932 | 1.03 | 0.99 | 0.59 |
| moe / sglang_marlin_moe | 28269 | 1.79 | 1.38 | 1.00 |
| moe / sglang_marlin_moe_situ_as_silu | 488 | 1.47 | 1.42 | 1.00 |
| moe / vllm_compressedtensorsw4a4mxfp4moe_marlin_marlinexperts_situ_as_silu | 2916 | 1.55 | 1.50 | 1.00 |
| moe / vllm_compressedtensorswna16marlinmoe_marlin_marlinexperts | 2106 | 1.44 | 1.28 | 1.00 |
| moe / vllm_compressedtensorswna16moe_marlin_marlinexperts | 1053 | 1.10 | 1.12 | 1.00 |
| moe / vllm_fp8moe_flashinfer_cutlass_flashinferexperts | 30213 | 0.96 | 0.91 | 0.23 |
| moe / vllm_fp8moe_triton_tritonexperts | 22356 | 1.02 | 1.01 | 0.22 |
| moe / vllm_fused_moe | 36288 | 0.91 | 0.91 | 0.00 |
| moe / vllm_gptossmxfp4moe_triton_oaitritonmxfp4expertsmonolithic | 5832 | 1.29 | 1.25 | 1.00 |
| moe / vllm_marlin_int4_moe | 10206 | 1.87 | 1.87 | 0.25 |
| moe / vllm_modeloptfp8moe_flashinfer_cutlass_flashinferexperts | 45927 | 1.56 | 1.63 | 0.10 |
| moe / vllm_mxfp4_moe | 1701 | 3.06 | 2.96 | 1.00 |
| moe / vllm_unquantizedfusedmoe_triton_tritonexperts | 52893 | 0.88 | 0.90 | 0.15 |
| wideep_context_moe / deepepmoe | 954 | 0.68 | 0.71 | 1.00 |
| wideep_generation_moe / deepepmoe | 720 | 0.97 | 0.90 | 0.00 |
| wideep_moe / wideep_compute_cutlass | 4158 | 1.01 | 0.88 | 1.00 |

By collection:
- rc29 nongated moved from 1.23 to 0.91, in line with rc10-rc23 (0.87-0.89).
- `moe_torch_flow` moved from about 2.0-2.4 to 1.54-1.56. Before, rc29 was 2.36, out of step with rc10/rc20 at about 1.93; the three versions now agree.
- SGLang Marlin moved from 1.5-2.0 to 1.13-1.63.

Every median is inside 0.3-3x. Tails left as-is, since they are cost-model misfits, not lowering errors:
- **`sglang_flashinfer_cutlass_moe`** (median 2.08; 29% of rows >3x).
  - All rows are Nemotron relu2 bf16 on the FlashInfer default tactic. The ratio peaks at T 16-128 (3.2).
  - The non-gated fix halves FC1 and moves the median further from 1. The audit verdict is followed regardless.
  - The cause is the same as the round-1 "FlashInfer CUTLASS without autotune" finding: the default tactic is not lowered.
- **`vllm_mxfp4_moe`** (UNVERIFIABLE, guessed; median 2.96, half the rows >3x). Unchanged from round 1.
- **`vllm_marlin_int4_moe`** (0.19, 1.87). Unchanged and unresolved.
- **`wideep_context_moe`** (0.71). The DeepGEMM contiguous kernel is predicted slower than measured.

## Round 3

Source-only changes (no theta, no residual tuning). Before/after median measured/predicted at the r2-light
theta (`results/breadth-h200_sxm-r2-light.json`, waves); self-check: every row has a launch, all fields finite.

1. **Marlin MoE is mma.sync, not wgmma (item 4).** `mma_v2 = 1` on `marlin_moe_w13/w2`.
   - vLLM: `VLLM@v0.24.0/v0.25.0/v0.30.0:csrc/libtorch_stable/quantization/marlin/marlin_mma.h:9-126` holds only
     `mma.sync.aligned.m16n8k16/m16n8k8` (no wgmma in the file); called from
     `csrc/libtorch_stable/moe/marlin_moe_wna16/marlin_template.h:1416-1421` (v0.25; v0.30 `:1208-1213`).
   - SGLang: `SGL@v0.5.10/v0.5.14:python/sglang/jit_kernel/csrc/gemm/marlin_moe/marlin_template.h:1314-1317 / 1300-1303`,
     `SGL@v0.5.21:python/sglang/kernels/jit/csrc/gemm/marlin_moe/marlin_template.h:1310-1313`, mma from
     `.../gemm/marlin/marlin_template.h:88-130` (mma.sync only). v0.5.10 has no AOT sgl-kernel Marlin MoE.
   - Dequant counts re-derived (2 ops per issue slot, as for the wna16 paths), per B element per CTA:
     int4 `kU4B8` bf16 with group scales (`dequant_skip_flop` false, `marlin_template.h:364-368`): per 4 elements
     2 lop3 + 1 shift (`dequant.h:173-188`) + 2 hsub2 (`:190-199`) + 2 hmul2 scale (`marlin_template.h:108-121`,
     `:1408-1411`) = 7 instr -> **3.5 ops/elem**; mxfp4 `kFE2M1f` bf16 e8m0 scales: 2x(and, shr, lop3) + shl +
     2 hmul2 bias (`dequant.h:433-470`) + 2 hmul2 scale = 11 instr -> **5.5 ops/elem** (was 1.5 for both).
   - At r2 theta eps_mma2 = 1.0 (its bound), so the change seen here is the dequant count; mma_v2 = 1 now ties
     these families to eps_mma2 at the next refit (BOUNDS_R3 item 4: the missing downward pull).

   | family | before | after |
   |---|---|---|
   | sglang_marlin_moe (0.5.10 / 0.5.14 / 0.5.21) | 1.458 (1.706 / 1.215 / 1.178) | 1.206 (1.382 / 1.097 / 1.003) |
   | sglang_marlin_moe_situ_as_silu | 1.401 | 0.967 |
   | vllm ...w4a4mxfp4moe_marlin (0.24 / 0.25 / 0.30) | 1.521 (1.609 / 1.564 / 1.437) | 1.094 (1.195 / 1.182 / 0.942) |
   | vllm ...wna16marlinmoe_marlin (0.24 / 0.25) | 1.336 | 1.154 |
   | vllm ...wna16moe_marlin (0.30) | 1.136 | 0.924 |

2. **vLLM >= 0.25 Triton fp8 SWAP_AB (items 8/9).** `enable_swap_ab` = sm90 and BLOCK_SIZE_M < 64 and
   BLOCK_SIZE_N >= 64, fp8_w8a8 only (`VLLM@v0.25.0:vllm/model_executor/layers/fused_moe/utils.py:452-458`,
   `fused_moe.py:761-764`; kernel `:437-454,492-495,522-530,541-542` runs `tl.dot(b, a)` and transposes; v0.30.0
   `fused_moe.py:790-792`; absent at v0.24.0). The MMA's M side is BLOCK_SIZE_N, so the `triton_mma` rule is
   evaluated on (BN, BM): BM=16 tiles become MMAv3 (were priced mma_v2 = 1). Bytes and FLOPs unchanged; no
   median moves at r2 theta (eps_mma2 = 1.0).

3. **MiniMax-M2.7 shape (H 3072, I 1536, E 256, k 8), vLLM 0.25: what the code does and does not explain.**
   Present in `moe/moe`: Triton fp8_block tp 1/2/4 and FlashInfer CUTLASS fp8_block ep 2..256, 27 token counts.
   - Checked, no step at 2048 -> 3072 in code: no H200 config JSON for E=256, N in {1536, 768, 384} at v0.25.0
     (only N=256, 512: `git ls-tree v0.25.0 vllm/model_executor/layers/fused_moe/configs`), so
     `get_default_config` (BM 64, BN 128, BK 128, GROUP_SIZE_M 32 for M > 64) holds at every M > 64; no MoE
     chunking at v0.25.0 (no `VLLM_FUSED_MOE_CHUNK_SIZE` in `envs.py`; `modular_kernel.py:1042-1100` allocates
     one chunk); no tactic or align-kernel change at that M.
   - The step is tile quantisation, already lowered: balanced routing gives T*k/E = 64 rows per expert at 2048
     (one BM=64 tile) and 96 at 3072 (two tiles, the second half empty). The GEMMs leave the weight-streaming
     regime (2048: 1.06) for the compute/serial regime, where measured/predicted rises to 1.24 (3072) and 1.41
     (16384); predicted step 1.29x vs measured 1.51x. FlashInfer CUTLASS shows the same drift without a step
     (1.21 at 2048 -> 1.57 at 16384). Shared cause is on the compute side of block-fp8 MMAs (serial
     wgmma-wait-promote, eps_fp8), not a config bucket: left in the error budget, unexplained by code.
   - Small M (item 9, 16-64 tokens, tp 1/2/4): measured/predicted 0.90-0.97. These rows are pure weight
     streaming (n_act = 256 experts under the collector's balanced routing; hbm = all expert weights; kernel
     reaches ~4.5 TB/s = 94% of datasheet). The over-price is the fitted eta_hbm (0.918) plus the smooth max with
     the L2 term at p = 2.19 (~3%), i.e. coefficients/evaluator form, not structure. Config at these M:
     BM 16, BN 128 (64 for M <= 8), BK 128, GROUP_SIZE_M 1 for M <= 16 else 32 (`get_default_config`), now
     swap-AB MMAv3. A step-level composition that routes uniformly at random activates fewer distinct experts
     (about 256(1-e^{-Tk/256})) than the collector's balanced rows: that is the step composer's input, not this table's.

## Round 3b

Source-only changes: no theta was fitted, no lowering was tuned to a residual, and no FPM sealed cell was read.
Validation uses the AISimulate `moe/*` rows at the r3b theta (`results/breadth-h200_sxm-r3b.json`, waves form).
The figures are median measured/predicted. "Large" means num_tokens ≥ 2048 and "decode" means 128-512. The
self-check passed: all 863k `moe` rows are priced, and every prediction is finite and positive. The scripts are
in `$BLIS_INV_CACHE/scratch-moe-r3b/` (`evalm.py`, `probe.py`). They are not committed.

### Changes

1. **Triton block-fp8 k-loop** (`C_TRI_KLOOP`, applied to every fused_moe fp8_block row).
   - Compiler versions that ran:
     - torch 2.11 ships triton 3.6.0. This covers vLLM 0.24/0.25 and SGLang 0.5.14.
     - torch 2.13 ships triton 3.7.1. This covers vLLM 0.30 and SGLang 0.5.20/0.5.21.
     - Source: pytorch@v2.11.0/v2.13.0 `.ci/docker/triton_version.txt`.
   - The dot's result feeds the scale multiply, so Triton inserts `wait{pendings=0}` after every dot. This is rule 2
     of `WGMMAPipeline.cpp dotCanBeProperlyAsync` in both versions. The result is one lockstep warpgroup per CTA,
     so `ilp` = 1 (SCHEMA.md). Round 1 had set `ilp` = occupancy.
   - Promote cost, counted from the expression each kernel writes:
     - vLLM: `dot*a_scale*b_scale + acc` compiles to FMUL + FFMA, 4 ops. Cited at v0.19.0:521, v0.24.0:502,
       v0.25.0:523-525, v0.30.0:550-552, v0.31.0:548-550 and 3b3ffc977c2a:615-623 (the pin has a scalar `b_scale`
       but still issues 2 instructions).
     - SGLang with `BLOCK_SIZE_N ≤ group_n`: `dot*(a_scale*b_scale) + acc` compiles to one FFMA, 2 ops. Cited at
       v0.5.10 :494-497,570-573, v0.5.14 :498, v0.5.21 :513.
     - Both were 3 ops before.
   - Medians, large: vLLM 0.24-0.31 1.372 → 1.343; vLLM 0.19 1.233 → 1.214; SGLang 1.135 → 1.128. These rows stay
     L2-bound: `l2_bytes` re-reads the A and B tiles per CTA, and that term dominates the compute term.
2. **vLLM ≥ 0.29 refined fp8 block shape.**
   - Rule: when I/tp is not a multiple of 128, the scale block becomes [g, g] with g = gcd(128, I/tp, H) ≥ 32.
     Only Triton accepts that key. No H200 JSON has `block_shape=[g,g]`, so the defaults run: BN = BK = g.
   - Cites: VLLM@v0.30.0 `oracle/fp8.py:272-302`, `quantization/fp8.py:505-539`, `fused_moe.py:1320-1353,1095-1106`.
     The same code is at v0.29.0, v0.31.0 and 3b3ffc977c2a:317-346.
   - It explains why 0.30 rows with I/tp ∈ {64, 192, 320, 448, 704} sat at 2-4.7x. Rows with I/tp a multiple of
     128 were at 1.3x.
   - Effect on refined rows: large 2.53 → 2.08, small 2.26 → 1.79. The remaining ~2x is not explained by code.
     These rows have twice the k-blocks, each with a synchronous scale load, and the fitted `lat` of 124 ns is
     about one L2 hit.
3. **MXFP8 MoE at the pin: Humming W8A16** (`WB["w8a16_mxfp8"]` note; kernel_source `vllm_mxfp8moe_humming`).
   - On sm90, TRTLLM, DeepGEMM and CuTe-DSL are SM100-only for MXFP8, and `prioritize_humming` puts HUMMING ahead
     of MARLIN at cc 90. Humming takes (kMxfp8Static, kMxfp8Dynamic) with bf16 activations, and
     `humming-kernels==0.1.20` is a pinned requirement.
   - Cites: VLLM@3b3ffc977c2a `oracle/mxfp8.py:17-33,119-160`, `humming/priority.py:11-48`,
     `fused_humming_moe.py:447-566`, `requirements/cuda.txt:32-33`.
   - Humming's source is not in the clones. It is priced with the Triton bf16 structure over 1-byte weights plus
     e8m0/32 scales, `guessed=1`.
   - `step/recipes/vllm-0.35.0.py` now routes graphs with `quant_method: mxfp8` to it. Before, every MiniMax-M3
     checkpoint was priced as bf16 Triton.
   - Effect on one MoE layer, M3 B32: TP4 0.90 → 0.48 ms; TP4+EP4 0.98 → 0.52 ms.
4. **vLLM MoE Marlin exec config** (`C_MARLIN_EXEC`, `_marlin_exec`).
   - The thread config with the most resident CTAs wins, from VLLM@v0.25.0 `ops.cu`:
     - small/large lists at :132-146;
     - cache size at :183-224;
     - `allow_count` = min(255·1024/(regs·thr·4), smem/(cache+1536)), capped at 4 or 2 and cut by the small-work
       rule, at :274-341;
     - 4 stages at :448;
     - grid = sms·blocks_per_sm at :531.
     - The same code is at v0.30.0. Round 3 had used 1 CTA/SM and the first config.
   - `_moe_C` ships no sm_90 SASS, only PTX that is JIT-compiled at load (`lowering/cubin_facts.yaml`). Registers
     are therefore guessed at 201, the median of the shipped sm90 dense marlin. `mma_v2` = 1 is kept.
   - Medians: decode 0.94 → 1.01; large 1.02 → 1.02.
5. **vLLM 0.19 `moe_wna16` CUDA.**
   - Registers are 32 (shipped binary, `cubin_facts.yaml`), not the 128 assumed before.
   - `float res[64]` is indexed by the runtime m, so it lives in local memory (VLLM@v0.25.0 `moe_wna16.cu:90,195-208`).
     That adds 8 B of L2 traffic and 2 instructions per (token, n, 8-wide k step).
   - Medians: 2.44 → 2.36; decode 2.59 → 2.53. The ~2.4x gap remains unexplained.
6. **OAI matmul_ogs opt_flags, vLLM ≥ 0.24** (`C_OAI_FLAGS`).
   - Settings, from TK=triton@v3.5.1 `opt_flags.py` / `opt_flags_nvidia.py` / `matmul_ogs.py:356-371` /
     `routing.py:81-85` and VLLM@v0.25.0 `mxfp4_utils.py:36-89`:
     - block_m = clamp(next_pow2(T·k // E), 16, 128);
     - block_n = 256 for N > 128 (HopperMXScaleLayout, 8 warps);
     - block_k = 128, split_k = 1;
     - not persistent (no TMA for 4-bit weights on sm90);
     - grid = `n_blocks`·cdiv(N, BN);
     - BM < 64 → mma.sync.
   - vLLM 0.30 and the pin choose the triton_kernels tag conditionally. The v3.5.1 rules are assumed for them.
     The `dot_scaled` upcast cost stays guessed.
   - Medians: decode 1.643 → 1.382; large 1.319 → 1.318.

Checked against the code, no change:
- FlashInfer CUTLASS fp8_block. `_dgjit_best` equals FI@v0.6.13 `jit_utils.cuh get_best_gemm_config`, and the
  dispatch threshold of 32 matches `fp8_blockscale_gemm_kernel.cuh:1461-1500`.
- vLLM 0.25 Triton config. `get_default_config` (fused_moe.py:1238-1292): BM 16 if M ≤ 64, else 64, BN 128, BK 128.
  No H200 JSON exists for MiniMax-M2.7.

### Large-M and decode medians per backend (before → after)

| backend | large | decode | n (large) |
|---|---|---|---|
| vLLM Triton fp8_block 0.24-0.31 | 1.372 → 1.343 | 1.116 → 1.111 | 5796 |
| FlashInfer CUTLASS fp8_block (DeepGEMM-JIT) | 1.293 → 1.293 | 1.032 | 7833 |
| FlashInfer CUTLASS fp8 default tactic | 1.093 | 2.321 | 11907 |
| OAI matmul_ogs (vLLM) | 1.319 → 1.318 | 1.643 → 1.382 | 1512 |
| vLLM Marlin | 1.023 | 0.942 → 1.013 | 1575 |
| SGLang Triton fp8_block | 1.135 → 1.128 | 1.106 → 1.100 | 30765 |
| TRT CUTLASS | 1.126 | 0.972 | 75894 |
| DeepGEMM (SGLang DeepEP) | 0.786 | 0.990 | 882 |

### The 2048 → 3072 step (MiniMax-M2.7 shape, vLLM 0.25, balanced)

| backend | measured | predicted (before → after) | residual |
|---|---|---|---|
| Triton tp1/2/4 | 1.536 | 1.241 → 1.260 | 1.22 |
| FlashInfer CUTLASS ep2-256 | 1.167 | 1.135 | 1.03 |

The Triton step is tile quantisation: 64 → 96 rows per expert means BM = 64 goes from 1 to 2 tiles, and that part
is lowered. The residual is per-tile cost. Measured, each extra tile sweep costs ~0.85 ms at tp1, about 28% of
fp8 peak; the model prices it at ~38%.

The same kernel and config in SGLang measures 1.2-1.3x faster than vLLM on identical shapes. The code differences
are vLLM's `[BN]`-vector `b_scale`, the second FMUL and the K masks. With L2-bound pricing none of these moves the
price. The named missing input is registers per thread, hence occupancy, which Triton JIT leaves out of every
shipped binary and which cannot be compiled here (no Linux Triton/ptxas). It stays in the error budget.

## Round 3c: the FlashInfer/TRT block-scale path and DeepGEMM grouped, from source (2026-12-18)

Source: FI@v0.6.12, v0.6.13 and v0.6.18 (vLLM 0.24, 0.25 and 0.30). The block-scale files are identical across
the three: `fp8_blockscale_gemm{.cu,_kernel.cuh}`, `deep_gemm/*` and the BlockScaleFC1/FC2 sequence. TRT@v1.3.0rc10,
rc20 and rc29 hold the same code. Every citation is in the `C_SC1X128`, `C_DG_TILE` and `C_DG_VALID` constants.

### What ran

- **Tactic.** Nothing is autotuned for fp8 block.
  - `flashinfer_cutlass_fused_moe_binding.cu:631-633`: profiling returns early.
  - `:816-822`: one fixed CUTLASS config is set, and the block-scale path never reads it.
  - The GEMM config comes from DeepGEMM's `get_best_gemm_config` on every call. That function is
    deterministic: block_m 64 or 128, block_n 16..128 by waves, stages up to 232448 B, and multicast 1 for
    grouped GEMMs (`jit_utils.cuh:214-227`).
  - The kernel is NVRTC-JIT'd and cached by shape name (`compiler.cuh:268-275`).
  - JIT is live because `get_cutlass_fused_moe_module` sets the include dirs (`fused_moe/core.py:290-296`).
- **The cubin kernel does not run.** `cooperative_1x128_by_128x128_fp8_gemm_kernel` (the cubin's 87/152-register
  rows) is the fallback when DeepGEMM is disabled. The registers of the JIT kernel are set by
  `setmaxnreg`: 40 for the TMA warpgroup and 232 for the math warpgroups (`fp8_gemm_impl.cuh:186-187`).
- **Scheduler.**
  - Persistent, with grid = SMs and tiles taken group-major with stride gridDim (`scheduler.cuh:409-434`).
  - Per tile: one unpipelined B-scale `__ldg`, then a barrier, then the epilogue
    (STSM → barrier → TMA store → `wait_group.read`).
  - Per k-block: WGMMA → `wait<0>` → FFMA promotion.
- **The missing kernel was `scale_1x128_kernel`.** It runs before each grouped GEMM.
  - Launch: `min(SMs, …)` blocks of 256 threads, so 8 warps per SM.
  - Each warp handles one 1×128 group per iteration: scalar loads, a 5-round shuffle max, then stores.
  - Iterations are serial because there is no `__restrict__` and no unroll.
  - It was priced as a bandwidth-bound elementwise kernel. Its cost is now 1 round trip + 5 chain steps per
    iteration, plus the expert walk.
- **Lowering changes.**
  - The DeepGEMM k-chain uses `u_mchain` when 2 math warpgroups drift (BM 128) and `u_chain` when there is 1.
  - In the SGLang masked layout, warpgroups past `masked_m` skip their work (`mma_rows`).

### Median measured/predicted at r3b θ (no refit)

after1 = the snapshot launch.py. after2 = after1 plus `u_mchain`, priced with a frozen copy of the current
launch.py. The before lowering prices identically under both.

| family | range | before | after1 | after2 |
|---|---|---|---|---|
| FI CUTLASS fp8_block | ≥2048 | 1.293 | 0.976 | 1.053 |
| | 128-512 | 1.032 | 0.967 | 0.973 |
| TRT CUTLASS fp8_block | ≥2048 | 1.214 | 0.897 | 0.947 |
| | 128-512 | 0.955 | 0.857 | 0.866 |
| TRT WideEP | ≥2048 | 1.309 | 1.003 | 1.075 |
| DeepEP context | ≥2048 | 0.773 | 0.761 | 0.829 |
| DeepEP generation | ≥2048 | 0.831 | 0.837 | 0.945 |

Other families did not change (max |Δpred| = 0).

### What the table shows

- **FI no longer drifts with T.** Before, the ratio rose from 1.21 to 1.83 between 2048 and 16384 tokens. After2
  it runs 0.95 → 1.11.
- **The decode ratios point at θ.** The FI and TRT decode ratios now sit below 1. The 5 shuffle rounds and the
  smem walk are priced at t_chain = 130 ns, which is the refit's job.
- **Residual.**
  - One group of rows is not explained: the DeepSeek-V3 shape (7168/2048/E256) on FI.
  - At T = 16384 and EP ≥ 16 it measures ~10 ms and grows ~0.6 µs per token. The Kimi E384 rows at the same EP
    measure 1 ms and predict within 1.4×.
  - No lowered kernel accounts for the gap, so the cause is unknown.

## Round 3x: under-predicted families at r3x-physical θ (no refit; snapshot ~/.cache/blis-invariance/scratch-moe-r3x)

Geometric-mean measured/predicted, before → after.

- **vllm_mxfp4 w4a16 (vLLM 0.19): 3.95 → 1.50. A harness entry (`C_MXFP4_NOEP`).**
  - The collector builds `FusedMoE(ep_size=…)` under a default VllmConfig.
  - vLLM@v0.19.0 `use_ep` requires `enable_expert_parallel`, which is off by default (`config.py:1084-1087`).
  - So every row runs all E experts: measured t is identical for ep 1..128 and halves with tp.
  - These rows are now lowered with ep = 1.
  - Backend: `_get_priority_backends` puts FI-TRTLLM (sm100) and CK (ROCm) first, then TRITON. `triton_kernels`
    is vendored, so TRITON (OAI matmul_ogs) runs, as already lowered.
- **sglang FI CUTLASS bf16 and vLLM modelopt fp8 FI CUTLASS: 2.3 and 1.9, unchanged. Not fixed yet.**
  - Measured time follows weight bytes at ~1 TB/s at every M and scales as 1/(tp·ep).
  - The default tactic is the 128×16 tile, so each 16-feature weight slice carries a full 128-row A tile through
    TMA and smem.
  - This waits for the fixed smem-bandwidth term (smem_bytes per unit) in launch.py.
- **vllm_marlin_int4_moe (vLLM 0.19): 2.1, unchanged. The kernel is not Marlin.**
  - `fused_experts(int4_w4a16, block [0,128])` runs `moe_wna16` CUDA when T·k/E_l ≤ 6.
  - Otherwise it runs Triton `fused_moe_kernel_gptq_awq` with BM 16/32/64, BN 64, BK 32 and no
    num_warps/num_stages in the config, so the Triton defaults 4/3 apply (`fused_moe.py:1141-1161,1259-1272`).
    That matches the lowering.
  - Measured: ~0.43 TB/s weight streaming at mid M, i.e. ~1.2 µs per BK = 32 k-iteration per resident-CTA slot
    at the assumed occupancy of 4.
  - Missing input: registers and TTGIR pipelining of the b / b_scale loads, which feed the dot through the
    dequant. Waiting for the CI compile agent.
- **moe_torch_flow mxfp4 (TRT rc10/20/29): 1.8, unchanged.**
  - Triton 3.6.0 `triton_kernels`, with `TRITON_MOE_MXFP4_NUM_WARPS` defaulting to 4
    (`fused_moe_triton.py:733`), so HopperMXScaleLayout gives block_n = 2·4·2·8 = 128
    (`opt_flags_nvidia.py:18-25`). That matches the lowering.
  - At large M, measured ≈ 27% of bf16 peak against 59% priced.
  - Missing input: the 4-warp dot_scaled upcast codegen (ops per weight element, registers and occupancy) from
    the CI compile agent.

### Round 3x: smem_bytes for the CUTLASS TMA-WS and DeepGEMM MoE GEMMs (`C_SMEM_TMAWS`, `_smem_tile`)

The cost is charged per tile. For each 128 B of K it is:

- TMA writes of the full A box (rows past the expert's tokens are zero-filled but still written) plus the B box;
- the wgmma reads: each consumer warpgroup reads its own 64-row A slice and the whole B tile;
- the DeepGEMM A scales.

On top of that, the epilogue costs the st.shared of the BM×BN output plus the TMA-store read of it.

The 128×16 fallback has 2 cooperative warpgroups, so it moves 38.9 KB of smem per 2 KB of weight.

Geometric-mean measured/predicted at r3x-physical θ (snapshot `~/.cache/blis-invariance/scratch-moe-r3s`):

| family | before | after |
|---|---|---|
| sglang FI CUTLASS bf16 | 2.36 / 2.24 | 1.63 / 1.55 |
| vLLM modelopt FI CUTLASS fp8 | 1.89 / 1.90 / 1.84 | 1.43 / 1.43 / 1.40 |
| DeepGEMM (FI / TRT fp8_block) | — | moved ≤ 1% |

The residual is 1.6-1.9 at T = 16-512 and 1.0-1.2 above 4096. Its cause is not identified yet.

### Round 3x: fixed per-expert and per-tile work in the FI CUTLASS fallback at small T (`C_PTR_ARRAY`, `_ptr_array_chain`)

Source: CUTLASS v4.4.0. FI@v0.6.13's `3rdparty/cutlass` is v4.4.0-30-gb46b16d0, which is not fetchable offline.

- **On the consumer critical path, per group change** (2 cooperative warpgroups, `:961-1021`): 3 unpipelined round
  trips.
  - Acquire the epilogue store tensormap.
  - Load `ptr_D` and the stride.
  - Release the rewritten descriptor with `tensormap.cp_fenceproxy`.
  - +1 round trip for fp8, for the per-group alpha scale.
- **Per tile:** NamedBarrier, plus the store-read wait, = 2 on-chip steps.
- **Hidden (not charged):** the producer's A/B descriptor update (pointer loads, `tensormap.replace`, release,
  acquire, descriptor fetch) runs ahead of the consumers, behind the stages.
- **Tile scheduler:** groups are walked 32 at a time, each step 1 load + 5 shuffles + a ballot.
- **Group changes per CTA** ≈ min(tiles per CTA, active experts). Raster is AlongN, so a CTA changes group every
  1-2 tiles.
- **The small kernels** (routing, prefix sums, expand, activation, finalize) are ≈ 3.5-14 µs each in this regime.
  That is < 1% of these rows, so they are left as they are.

Geometric-mean measured/predicted at T = 16-512, r3x-physical θ, with smem_bytes in both columns:

| family | before | after |
|---|---|---|
| sglang FI CUTLASS bf16 | 1.854 | 1.620 |
| modelopt FI CUTLASS fp8 | 1.650 | 1.328 |

The remaining gap is about 0.38 µs per 128 B k-block, against 0.15 µs of smem. The TMA engine's rate for
zero-filling the 125 OOB rows of the A box is not in source: named missing input.

### Round 3x: Marlin MxFp8 for MiniMax-M3 (`C_MARLIN_MXFP8`, kernel_source `vllm_mxfp8moe_marlin`)

- **Source.** The image's commit (g454b47db8) is not on upstream, so the pin 3b3ffc977c is used: guessed.
- **8-bit lowering** in `lower_marlin` / `_marlin_exec`:
  - `pack_factor = 32/8`, so the B smem cache doubles; group 32 with e8m0 scales; 4 stages.
  - Same thread configs and allow_count rule as the 4-bit path.
  - fp8→bf16 dequant (`dequant.h:357-374`) + group-scale multiply = 3.5 ops per weight per tile.
  - mma.sync; regs 201 (guessed).
- **Recipe.** `vllm-0.35.0.py` uses it when `moe_backend == marlin`, replacing the refusal.
- **Not lowered:** the optional QAT activation emulation.

### Round 3k: TRT TritonMXFP4 (`moe_torch_flow` w4a16_mxfp4) eager glue launches (`C_OAI_T_GLUE`)

Read at TRT-LLM v1.3.0rc10/rc20 (`tensorrt_llm/_torch/modules/fused_moe/fused_moe_triton.py`) and rc29
(`tensorrt_llm/_torch/moe/fused_moe/fused_moe_triton.py`). These torch ops sit in the timed region, are captured
into the graph, and were not lowered:
- every tag: `_maybe_pad_activation` pads H to `k_alignment` 128 (rc29 :984, :1452-1458). `F.pad` ->
  `constant_pad_nd` (pytorch@v2.9.0 `aten/src/ATen/native/PadNd.cpp:29-108`) = `fill_` + `copy_` when H % 128 != 0
  (gpt-oss H = 2880 -> 2944), else `clone()`: 2 or 1 kernels.
- rc29 only: `TritonEPRouter.__call__` builds `scatter_valid_mask = row_sorted_indx != -1` and
  `gather_indx = torch.div(col_sorted_indx, k, 'trunc')` (:303-330): 2 elementwise kernels; and
  `_maybe_remove_padding` now materialises the slice with `.contiguous()` (:1534-1547): 1 copy when H was padded.
  rc10/rc20 keep the slice a view and pass GatherIndx/ScatterIndx straight through (rc20 :224-243, :1368-1376).

Refit r3k (physical-safe, both changes of this round): bias -0.646 -> -0.543, error 0.476 -> 0.419, S2 0.431 -> 0.376.
The remainder is the matmul_ogs throughput at T >= 32 (measured ~27% of bf16 peak against ~59% priced; Round 3x
note above): still waiting on the 4-warp dot_scaled codegen from the CI compile agent.
