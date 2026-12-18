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
