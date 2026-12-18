# Breadth lowering: dense attention + encoder attention (H200, sm_90)

Code: `lower_attention.py` (`TABLES` covers 3 tables). Every row gets at least one launch, and every numeric field is finite.

**Timing protocol (all sources).** Every source is timed with `collector/helper.py:211-330` `benchmark_with_power`:
- The timed call is captured once into a CUDA graph and replayed; `graph=1` throughout.
- 3 warm-up iterations, then 6–20 runs (adaptive up to 3000).
- No L2 flush between runs, so small working sets are L2-warm.
- Metadata builders run before the graph (`builder.build`, `init_forward_metadata`). They are out of the timed region unless listed below.

Pins:
- vLLM: FA3/FA4 from vllm-project/flash-attention at the tag's `cmake/external_projects/vllm_flash_attn.cmake:42`:
  - v0.24.0 → `803020a8`
  - v0.25.0 → `2c839c33`
  - v0.30.0 → `506341a1`
  - `hopper/{tile_size.h, heuristics.h, flash_prepare_scheduler.cu}` are byte-identical across the three.
- SGLang FA3 is sgl-project/sgl-attn:
  - `65c54cc5` (`v0.5.14:sgl-kernel/CMakeLists.txt:84`)
  - `f89bc230` (`v0.5.21:python/sglang/kernels/aot/CMakeLists.txt:85`)
- TRT-LLM: tags `v1.3.0rc20` and `v1.3.0rc29`.

Shared pricing primitive: `fa_core`. It covers any FlashAttention-like tile loop; each tile is a (BM query rows × BN keys) block.

**Iteration count**
- Per (batch, head-tile) it is computed exactly (`tile_iters`).
- Rows are packed as query `r//g` when PackGQA is on.
- Causal masking is bottom-right aligned: keys ≤ q + sk − sq.
- A local window keeps keys in [q + sk − sq − wl, q + sk − sq].
- So causal does roughly half the tiles, and the window bounds the tile count.

**Per KV-block iteration**
- Tensor-core work: 2·BM·BN·(d_mma + dv_mma), using the padded tile and padded head dim the kernel actually issues. It is fp8-rate when the dots are e4m3.
- SFU: BM·BN exponentials.
- FP32 (CUDA-core) work: about 5·BM·BN + BM·dv.

**Bytes**
- HBM: Q + unique K/V + O.
- When split, the main kernel writes fp32 O_partial + LSE for every split.
- L2 traffic: K/V re-read once per tile iteration.

**Units and skew**
- units = b · head-tiles · m-blocks · splits.
- Persistent / dynamic schedulers: skew = max(1, (max-tile iterations / mean) / waves). This models LPT/atomic balancing, where only a long tile exceeding the wave average shows up.

## FA3: vLLM `vllm_flash_attn_fa3` (context, generation) and `vllm_vit_flash_attn_fa3` (encoder)

**Context and generation kernels, in order**
1. `reshape_and_cache_flash`
   - Why it is timed: `forward_includes_kv_cache_update = False` (`flash_attn.py:96` @v0.24; :79 @v0.25; :320 @v0.30), so the collector's `run()` calls `do_kv_cache_update` (`collector/vllm/collect_attn.py:300-307`).
   - Grid = tokens, block = min(Hkv·d, 512) (`csrc/libtorch_stable/cache_kernels.cu:741-806`).
   - It converts to fp8 with the k/v scale when the KV cache is fp8.
2. FA3 `flash_fwd` (persistent `VarlenDynamicPersistentTileScheduler`; `flash_fwd_launch_template.h:60-78`).
   - Tile: `tile_size_fwd_sm90(d_rounded, dv_rounded, causal, local, elem, paged_kv_non_TMA, one_mma_wg)` (`tile_size.h:9-90`).
   - Paged KV uses TMA only if `page_size % kBlockN == 0 && seqlen_q·g > kBlockM && !local` (`flash_api.cpp:434-444`).
     - With the collector's block_size = 64 (`collect_attn.py:99`), almost every case is PagedKVNonTMA. That uses the cp.async producer warpgroup and forces PackGQA.
   - `use_one_mma_wg` (1 MMA warpgroup, BM = 64) when hd ∈ {64, 128}, seqlen_q·g ≤ 64, and not local (`heuristics.h:10-14`).
   - Causal handling:
     - Decode with seqlen_q = 1 drops causal unless 64 < hd ≤ 128 with paged KV (`flash_api.cpp:609-615`).
     - A window is dropped if it is ≥ seqlen_k − 1.
   - fp8 KV: the query is quantized outside the timed region (`collect_attn.py:286-287`), so the whole kernel is e4m3 and uses the fp8 tile table (two-level accumulation). The tile table's own comment says "FP8 prefill ~0.54x of BF16 with two-level accum at hd256". Expect the fp8 rows to sit above bf16 in measured/predicted, and they do (1.5–2.1).
   - Splits:
     - vLLM passes `num_splits = max_num_splits` (`flash_attn.py:891`).
     - It is 32 when the token count is ≤ `max_cudagraph_capture_size` = min(2b, 512, 8192). That holds because the collector's default `CompilationConfig` has full cudagraphs (`flash_attn.py:367-391, 448-458`; `config/vllm.py:1685-1694`; `attention.py:30`).
     - Otherwise it is 0, and the heuristic `num_splits_heuristic` applies with varlen pretending batch = 1 (`flash_api.cpp:468-501`, `heuristics.h:31-60`).
     - The per-batch dynamic split is `clamp(ceil(nblk / ceil(1.1 · b · mblk · nblk · Hkv / 132)), 1, static)` (`flash_prepare_scheduler.cu:140-152`). It is 1 when b > 992.
   - CTA count = b · Hkv · m-blocks · splits, persistent over 132 SMs. occ = 1 (smem > 113 KB).
3. Tail, one of two launches:
   - `flash_fwd_combine` when splits > 1: 256 threads, 8 or 16 rows per CTA (`flash_api.cpp:406-428`, `flash_fwd_combine_launch_template.h:60-80`).
   - Otherwise the `zero_()` of the tile semaphore. AOT `scheduler_metadata` was built outside the timed region, so `skip_scheduler_metadata_computation` holds (`flash_api.cpp:1275-1278`).
- The `prepare_varlen_num_blocks` kernel is not timed, because `get_scheduler_metadata` runs in `build`.

**Encoder** (`vit_attn_wrappers.py` → `flash_attn_varlen_func`, non-causal, not paged, no scheduler_metadata):
1. `prepare_varlen_num_blocks` (1 CTA) runs inside the timed call (`flash_fwd_launch_template.h:169-170`).
2. The main kernel: hd 72/80 → d_rounded 96 (tile 192×144); hd 104 → 128 (tile 128×160).
3. Combine, if the heuristic splits.

`guessed = 0`.

## FA3: SGLang `fa3` (context, generation) and `flash_attention_v3` (encoder)

Same kernel family, sgl-attn tile table (`sgl-attn@65c54cc:hopper/tile_size.h:9-70`). Differences from vLLM's table:
- hd ≤ 64: 192×(causal ‖ non-local paged → 128, else 192).
- hd128: non-paged 128×176.
- hd192/dv128: 128×128 non-paged.
- `use_one_mma_wg` also applies when local.

The `f89bc23` split heuristic uses total_q instead of pretending batch = 1 (`flash_api.cpp:448-459`).

**Collector setup**
- `page_size = 1` (`collector/sglang/collect_attn.py:427-428`), so PagedKVNonTMA always.
- num_splits = 0, i.e. the heuristic (`flashattention_backend.py:218-224` @v0.5.14).
- hd192 rows use dv = 128 (MiMo-V2 contract, `collect_attn.py:394-397`; `cases/models/MiMoV2FlashForCausalLM_cases.yaml:32`).

**Timed launches, in order**
1. Generation with fp8 KV only:
   - `q.to(fp8)` (`flashattention_backend.py:857-872`).
   - K and V `.to(fp8)` in `set_kv_buffer` (`memory_pool.py` MHATokenToKVPool.set_kv_buffer).
   - Context fp8 rows arrive already cast (`collect_attn.py:641-647`).
2. `store_cache` (fused JIT K+V scatter, `_set_kv_buffer_impl`).
   - Its grid is **guessed**: one CTA per token, 256 threads.
   - v0.5.14 with hd192/dv128 falls back to two `index_put` launches.
3. `prepare_varlen_num_blocks` (extend, and decode on SWA layers).
   - Decode on non-SWA layers uses scheduler_metadata precomputed in `init_forward_metadata` (`flashattention_backend.py:255-290`). Those rows instead get the semaphore `zero_()` when splits = 1.
4. The FA3 main kernel.
5. Combine, when splits > 1.

`guessed = 1` (store grid). The encoder rows are not guessed:
- They go through `sglang.jit_kernel.flash_attention` → the kernels-community `sgl-flash-attn3` build or the `sgl_kernel` fallback.
- (Round 2) The pin is exact, not a stand-in: `SGLANG_USE_SGL_FA3_KERNEL` defaults True and the collector does not override it, so the AOT sgl_kernel FA3 at the sgl-attn pin runs (sglang@v0.5.14:python/sglang/jit_kernel/flash_attention_v3.py:31-38 + srt/environ.py:602; sglang@v0.5.21:srt/environ.py:1311). The tile choice for hd ≤ 128 is the same in both tables except hd104 (BN 176 vs 160).

## SGLang `triton` (TritonAttnBackend; Gemma-4 profiles route SM90 to triton: `cases/models/Gemma4ForConditionalGeneration_cases.yaml:45,57`)

Collector setup:
- page_size = 1 and `max_kv_splits` = 8 (`collect_attn.py:116`).
- `get_num_kv_splits_triton` and kv_indices are built in `init_forward_metadata`, outside the timed region.

**Context**
1. Casts:
   - fp8 KV with bf16 attention: two K/V casts (`memory_pool.py:1421-1427`).
   - fp8 attention: q/k/v are cast outside the timed region.
2. `store_kvcache`:
   - v0.5.14: 128 threads; grid = ceil(T · nsplit / 4), with nsplit = 4/2/1 by row bytes (`jit_kernel/kvcache.py:77-83`). v0.5.21: thread-count heuristic, see Round 2.
3. `_fwd_kernel`:
   - Grid (b, H, ceil(isl/BM)); BM×BN = 64×64 for hd256 and 32×64 for hd512 (`extend_attention.py:93-100`).
   - 8 warps, 1 stage (`:122, 622`).
   - No GQA packing, so K/V are re-read per q-head (from L2).
   - The causal loop starts at 0. The window only masks and does not prune (`:445-489`), so the lowering counts causal tiles.
   - occ: 2 for hd256, 1 for hd512, from the smem estimate (**guessed**).

**Decode**
1. Casts (fp8).
2. `store_kvcache`.
3. Stage 1:
   - G > 1: `_fwd_grouped_kernel_stage1`. Grid (b, Hkv, 8); BLOCK_H = 16 (padded rows), BLOCK_N = 32, 4 warps, 2 stages. With fp8 KV, Q is cast to fp8 in-kernel, so the dots are e4m3 (`decode_attention.py:344, 429-516`).
   - G = 1: `_fwd_kernel_stage1`, CUDA-core `tl.sum` (`:182-246`).
   - Splits: s = min(ceil(132 · max(log2(L/64), 1) / (b·Hkv)), 8) (`metadata.py:12-60`).
   - Per-split length rounds up to 32 (`:324-326`). CTAs with z ≥ s exit; the lowering counts only live CTAs.
   - hd256 SWA: reads min(L, W−1) tokens, but s comes from the full L (`triton_backend.py:1369-1402`).
4. Stage 2: grid (b, H), merges the splits by LSE (`:597-645`).

## vLLM `vllm_triton_attn` (v0.30.0, hd512, fp8 KV)

**Why this backend is used**
- FLASH_ATTN is rejected: hd512 upgrades to FA4, and FA4 is fp8-capable only on SM100 (`flash_attn.py:419-432`, `fa_utils.py:306-308`).
- (Round 2) The backend is the collector's override: head_dim > 256 with fp8 KV forces TRITON_ATTN (aisim@ee219cc60e:python/aisimulate/collector/vllm/collect_attn.py:170-190, mirroring Gemma-4's uniform-backend policy). KV page 16 (collect_attn.py:200-202).

**Kernels**
1. Triton `reshape_and_cache_kernel_flash`: grid (T, ceil(Hkv·D/TILE)), 16 warps (`triton_reshape_and_cache_flash.py:417-432`).
2. `kernel_unified_attention`:
   - BLOCK_M = 16 rows = 16/G queries × G heads; TILE 32 (fp8); fp8 dots.
   - 2D grid (q-blocks, Hkv). 3D split (16 segments) only if seqlen_q = 1 and b ≤ 128 // Hkv (`triton_unified_attention.py:789-804, 1046-1055`; `triton_attn.py:139-152`).
   - num_warps/stages are Triton defaults; occ = 2 is **guessed**.
3. 3D only: `reduce_segments` (`:1170-1193`).

`guessed = 1`.

## vLLM `vllm_flash_attn_fa4` (hd512 bf16 KV)

**Why FA4:** `get_flash_attn_version` upgrades to FA4 for head_size > 256 on SM90 (`fa_utils.py:125-142` @v0.24).

**Kernels**
1. `reshape_and_cache_flash`.
2. CuTe-DSL `FlashAttentionForwardSm90`:
   - 64×64 tile, 1 stage, 384 threads (2 MMA warpgroups + producer).
   - PV is split 256/256 across the warpgroups. QK^T is assumed computed by both (**guessed**: `qk_mult = 2`).
   - PackGQA when G > 1; v0.24/v0.25: TMA paged KV, since page 64 = tile_n (vllm-fa@803020a `flash_attn/cute/interface.py:151-153, 861-870`; @2c839c3 :151-153, 939-948). v0.30: page 16 → paged NON-TMA cp.async (Round 2).
3. Combine (tile_m 8, k_block 128), when splits > 1.

**Splits**
- vLLM passes `max_num_splits` = 32 when T ≤ min(2b, 512), else 0, i.e. the FA4 heuristic (`interface.py:258-270, 575-576`).
- FA4 allocates `out_partial[num_splits, …]` and does not clamp to the KV blocks (`:588-591`).
- So the lowering runs all 32 split CTAs (b · Hkv · 32 for decode). Empty splits still store fp32 partials, and the combine reads all 32.
- One stage with 1 CTA/SM leaves no cross-CTA latency hiding. So the per-CTA chain (page table → K → V → partial store) repeats every wave: dep = 3 · waves.
- This explains the v0.24/v0.25 decode rows well (median 1.1; it rises to about 3 at b = 512 with short L).

`guessed = 1`.

**Unresolved (v0.30.0):** at b ≤ 16 with L ≥ 1k, measured time grows linearly in L at about 150 GB/s per (b, Hkv = 2). That looks like no split and about 2 CTAs, which contradicts the num_splits = 32 that the v0.30 source passes (`flash_attn.py:1370`). v0.30 FA4 has a "SM90 SplitKV uses a fixed split count" path (`interface.py:1176-1189` @506341a) that was not traced further. These rows sit at ratio 4–25 and are left as they are.

## TRT-LLM `torch_flow` (TrtllmAttention → `thop.attention`; on SM90 only `FallbackFmha` is available, `attention_backend/fmha/fallback.py:75`)

Collector setup:
- `tokens_per_block = 64` for rc20 (aic@dec5f4cd2:collector/trtllm/collect_attn.py:147), 32 for rc29 (aisim@3c6b058f2f:python/aisimulate/collector/trtllm/collect_attn.py:100-119,198; see Round 2); RoPE neox with rope dim 128 (`collect_attn.py:200`).
- Generation fp8-KV rows pass `out_scale`, so attention output is fp8.

**Context** (`common/attentionOp.cpp` enqueueContext)
1. `computeSeqAndPaddingOffsets`: grid b, 256 threads (`:1639`, `gptKernels.cu:339-340`).
2. `applyBiasRopeUpdateKVCacheV2`:
   - BLOCK = 256 (192 for hd192); tokens per CTA = BLOCK / (Dh/8); grid (x, H_q) (`unfusedAttentionKernels_2_template.h:1273-1277, 1617-1651`).
   - The body of `calGridSizeWithBestEfficiency` was not found, so the CTA cap is **guessed** (~132 · 2048/BLOCK).
3. fmha_v2 SM90 warp-specialized:
   - 384 threads; Q tile 128 rows of one head (no GQA packing).
   - KV tile 256/128/64 (bf16, d ≤ 64/128/256) or 256/128 (e4m3).
   - Persistent over min(tiles, 132) with an atomic tile counter. Causal skips tiles; for sliding windows the lowering assumes the kernel also prunes below the window (**guessed**).
   - Source: `fmhaRunner.cpp:325, 365-435`; `fmha_v2/setup.py:4141-4400`; `warpspec/kernel_traits.h:221`.
4. fp8 FMHA when:
   - rc20: `attn_dtype` is fp8, or the KV cache is fp8 (paged-context forced on SM90, `trtllm.py:1432-1435`; `thop/attentionOp.cpp:1155`).
   - rc29: only `attn_dtype` fp8 (`thop/attentionOp.cpp:1354`).
   - The rc20 rows with fp8 KV and bf16 attention should abort per source (`common/attentionOp.cpp:681`), yet they exist. They are lowered as fp8 FMHA with guessed = 1.

**Generation**
- XQA when 1 < G ≤ 32 and `Hkv · b · max(1, ⌊L/128⌋) · 4 ≥ 132` (`decoderXQARunner.cpp:133-152`; `kernelUtils.cpp:56-62, 104-146`). Otherwise MMHA.
- XQA, fp8 KV: the sm90 QGMMA kernel.
  - 384 threads; M = roundUp(G, 8) heads; 64-token KV tile; e4m3 dots.
  - RoPE and KV append are fused, except hd64, which gets a preprocessing kernel.
- XQA, bf16 KV: preprocessing kernel, then `mha.cu` HMMA.
  - 256 threads; M = roundUp(G, 16).
- multiBlock (both XQA kernels) is m = ⌊L/128⌋, then m = min(m, round(√(8m))), throttled when the wave count exceeds 8 (`decoderXQARunnerUtils.h:404-438`).
  - The merge happens in-kernel: the last CTA re-reads the partials, so dep = 3.
  - Window rows: multiBlock uses the full L while the tile count uses the window.
- MMHA:
  - One CTA per (Q head, batch, seq-tile); CUDA-core dots; K/V re-read per Q head from L2.
  - Fused RoPE, KV append and merge.
  - Multi-block only when B·H < 132 (`attentionOp.cpp:1011-1018`, `decoderMaskedMultiheadAttentionLaunch.h:100-149`).
  - Block-size tuning to 512/1024 is ignored (**guessed**).

**Encoder**
1. `computeSeqAndPaddingOffsets`.
2. `applyBiasRopeUpdateKVCacheV2` (no RoPE; BLOCK 256/288/160).
3. fmha_v2 HGMMA, non-causal, with D padded to min(roundUp(d, 64), nextPow2(d)), so hd72/80 compute at 128.

## Self-check: measured / predicted at `PRIOR_MU`, "waves" form (p10 / median / p90)

| table | source (collections) | p10 | med | p90 |
|---|---|---|---|---|
| context | vLLM fa3 (3) | 0.82 | 1.29 | 2.1–2.2 |
| context | SGLang fa3 (2) | 0.63–0.65 | 1.03–1.06 | 1.34–1.40 |
| context | TRT-LLM (2) | 0.92–0.94 | 1.35 | 1.95–1.99 |
| context | vLLM fa4 (3) | 0.78–0.84 | 0.92–0.97 | 1.41–1.49 |
| context | SGLang triton (2) | 0.86–0.88 | **2.8–2.9** | **5.4** |
| context | vLLM triton (1) | 0.96 | **3.9** | **5.1** |
| generation | vLLM fa3 (3) | 0.69 | 0.90 | 1.6 |
| generation | SGLang fa3 (2) | 0.43–0.46 | 0.65–0.69 | 1.3 |
| generation | TRT-LLM (2) | 0.93–0.95 | 1.45 | 2.9–3.0 |
| generation | vLLM fa4 0.24/0.25 | 0.78 | 1.13–1.15 | 3.0 |
| generation | vLLM fa4 0.30 | 0.84 | 1.52 | **8.3** |
| generation | SGLang triton (2) | 0.41–0.42 | 0.78 | 2.0 |
| generation | vLLM triton (1) | 0.70 | 1.24 | 2.8 |
| encoder | vLLM vit fa3 (3) | 0.83–0.84 | 1.00–1.01 | 1.19–1.20 |
| encoder | SGLang fa3 (2) | 0.88–0.89 | 1.04–1.05 | 1.23–1.26 |
| encoder | TRT-LLM (2) | 0.82–0.83 | 1.12–1.13 | 1.24–1.32 |

**Outliers that were investigated:**
- **Triton context, about 4.7× at large isl.** The ratio is flat in isl, so it is not a counting error. BM = 32/64 tiles with 8 warps most likely lower to `mma.sync` rather than wgmma. The schema has no field for MMA instruction class. Structural unknown.
- **vLLM FA3 fp8.** Two-level accumulation and the V transpose; see the tile-table comment above.
- **FA4 v0.30.** See the unresolved note above.
- **Small-batch decode below 1 (SGLang).** These rows are dominated by the number of launches times the prior `t_launch`/`c_cta`. That is a coefficient question, not a structural one.

## Round 1 (structural changes; prior coefficients, `waves`, medians before → after)

Triton pins: torch 2.11.0 → Triton 3.6.0 (SGLang v0.5.14), torch 2.13.0 → Triton 3.7.1 (SGLang v0.5.21, vLLM v0.30.0) (`pytorch@v2.11.0/v2.13.0:.ci/docker/triton_version.txt`). `supportMMA(op, 3)` is the same at both versions (`triton@v3.6.0:lib/Analysis/Utility.cpp:895-924`, `v3.7.1:926-955`), so `lowering/triton_mma.py` holds.

1. **SGLang `_fwd_kernel` (context).** 8 warps, `num_stages = 1` (`extend_attention.py:622`).
   - hd256: BM×BN = 64×64. Both dots are MMAv3.
     - QK^T is chained into PV, so `warpsPerTileV3` puts all 8 warps on M (`AccelerateMatmul.cpp:138-147`). The 64-row tile is then covered by two warpgroups, so `qk_mult=2`.
     - P relayout costs 1 chain round per block.
   - hd512: BM = 32, so both dots fall back to MMAv2 (`mma_v2=1`).
     - fp8 dots under MMAv2 on sm90 are upcast to fp16 (`AccelerateMatmul.cpp:906-933`). They are priced at the bf16 rate, plus a cvt per 2 elements.
     - Chained v2 dots with M < N put the warps on N (`:98-104`). That makes 2 cross-warp reduction rounds per block, plus the serial k-steps of the ≤2-fragment accumulators (`mma2_kchain`).
   - `num_stages = 1`: no load pipelining (`AssignLatencies.cpp:241-247`), so `u_gdep = 2` per KV block.
   - The SWA `SKIP_TILE` test adds 1 round.
   - Median: 2.77/2.93 → **1.09/1.15**.
2. **SGLang decode grouped stage1.** BLOCK_H = 16, 4 warps, so MMAv2 with fp8 promotion plus the chain. Median 0.78 → 0.74/0.75. No change for small batches: the launch-floor coefficient question remains.
3. **vLLM `kernel_unified_attention` (2D/3D).** BLOCK_M = 16, Triton defaults 4 warps / 3 stages (`triton@v3.7.1:third_party/nvidia/backend/compiler.py:107-109`).
   - MMAv2 for both dots.
   - The collector passes an fp8 query (`collect_attn.py:285-286`), so the fp8 promotion applies, plus the chain.
   - Context 3.92 → **0.94** (p90 5.1 → 1.5). Generation 1.24 → 1.14.
4. **vLLM FA3, fp8 two-level accumulation.** The PV wgmma backs up O, clears it, then re-adds it: 2 FP32 ops per O element per block (`vllm-fa@*:hopper/utils.h:238-251,320-326`). sgl-attn has no such code. Context median 1.28 → 1.27.
   - The fp8 rows stay high. The V transpose (`Transpose_V`, `mainloop_fwd_sm90_tma_gmma_ws.hpp:57,919-925`) runs in the producer warpgroup, overlapped with the MMA. Code does not show it on the critical path, so it is **not modelled**.

**Unexplained, left as is.**
- **FA4 v0.30 decode (median 1.52, p90 8.3).** v0.30's own `flash_attn_interface.py:405-424` passes `num_splits = max_num_splits` straight to `_flash_attn_fwd`.
  - `aot_schedule` is FA3-only (`flash_attn.py:651`), so no scheduler metadata exists. The `SM90 SplitKV fixed-count` raise (`cute/interface.py:1176-1189`) does not fire.
  - The source therefore still says 32 splits. The data looks like 1 split.
  - The collector ref `ee219cc6` is not in the AISimulate clone, so I could not see what `max_num_splits` it built. **No change.**
- **SGLang hd256 decode, G = 1, fp8 KV, below 1 (0.4–0.6).** This looks like a launch-floor coefficient issue.

## Round 2 (audit_dense FIX/UNVERIFIABLE items; prior coefficients, `waves`, medians before → after)

Source: `audit/audit_dense.json` (attention, generation_attention, encoder_attention entries). Every
change cites the collector commit that produced the rows and the engine/kernel pin installed then.

Structural:
1. **vLLM 0.30.0 FA4 (hd512 bf16, context + generation) ran paged NON-TMA KV.** The 0.30 collector asks the
   backend for its page (aisim@ee219cc60e:python/aisimulate/collector/vllm/collect_attn.py:125-128,200-202 +
   vllm/utils.py:617-642): `FlashAttentionBackend.get_preferred_block_size(DEFAULT_BLOCK_SIZE=16)` = 16
   (vllm@v0.30.0:vllm/v1/attention/backends/flash_attn.py:322-327, vllm/v1/attention/backend.py:150-158,
   vllm/config/cache.py:71). 16 != tile_n 64 → `paged_kv_non_tma` (vllm-fa@506341a:flash_attn/cute/interface.py:1364,
   1528-1537). In that path (flash_fwd_sm90.py:71, 620-638, 1018-1036) the 128-thread producer warpgroup
   gathers each 64-key tile from 4 pages with 16-byte cp.async (paged_kv.py:211-247), after reading the
   page-table entries with a plain load (`load_page_table`, paged_kv.py:137-156) whose result the
   cp.async addresses need (`compute_X_ptr`, :159-172). Non-TMA takes the non-overlapped producer loop
   (flash_fwd_sm90.py:1116 `not intra_wg_overlap or not use_tma_KV`, page-table load at :1130), with
   num_stages = 1 for hd512 (interface.py:1528). Lowered as `u_gdep = 1` per KV block (the page-table
   round trip; `gdep_per_iter=1`), launch renamed `fa4_fwd_sm90_paged_cpasync`; bytes unchanged.
   Medians: context 0.973 → 0.832, generation 1.523 → 1.426 (n = 697 / 928). The decode residual is
   smaller but not explained (still 1.43 at prior); remaining candidates (cp.async issue rate of 32
   × 16-B copies per producer thread per tile; MMA register cap 224 vs 240 at :307-308) have no
   schema field. Still guessed=1 (qk_mult and the per-CTA chain).
2. **SGLang 0.5.21 store_cache (FA3 and Triton rows)**: v0.5.21 replaced the nsplit 4/2/1 rule by a
   thread-count heuristic (sglang@v0.5.21:python/sglang/kernels/ops/kvcache/kvcache.py:25-48: start at 32
   threads/row, double while per-thread K and V bytes are multiples of 8 and sum >= 64) and a grid of
   ceil(T·threads/32 / w) CTAs of w warps, w = 1/2/4/8 by total warps vs 132·{1,2,4}
   (kernels/jit/csrc/elementwise/kvcache.cuh:169-181; PDL launch, no schema field). One launch also
   for asymmetric K/V (memory_pool.py:150-175), so the FA3 0.5.21 `store_cache` is no longer guessed.
   Medians: context fa3 0.5.21 1.026 → 1.090, generation fa3 0.5.21 0.652 → 0.656, triton 0.5.21
   1.266 → 1.263 / 0.777 → 0.778.
3. **vLLM 0.30.0 FA3: page = 16** (same collector cites as item 1), passed through `fa3_rows(page=)`.
   The TMA test (vllm-fa@506341a:hopper/flash_api.cpp:473) was already false for every row (PagedKVNonTMA),
   so 0 rows change, as the audit found (median 1.275 / 0.904 unchanged).

Citation-only:
- FA4 cites per pin (`C_FA4`): 803020a interface.py:151-153,258-270,573-591,741,861-870; 2c839c3
  :151-153,323-335,641-669,820,939-948; 506341a :175-177,345-357,434-452,982-992,1364,1528-1537;
  combine kernel lines per pin (2466-2476 / 2611-2621 / 4036-4046).
- FA3 flash_api.cpp at 506341a (`_fapi`): get_num_splits :498-531, TMA test :473, combine :436-458,
  semaphore zero :1300-1303 (audit); vit prepare :1053-1058. Earlier pins keep 803020a/2c839c3 lines
  (identical there).
- vLLM 0.30 TRITON_ATTN: backend = collector override (aisim@ee219cc60e collect_attn.py:170-190), fp8
  query :358-359, page 16 (a TILE 32 KV block spans 2 pages; not modelled).
- vLLM 0.25.0: runtime vllm@dd10e03f95 (v0.25.0rc3+1) recorded beside the v0.25.0 cites;
  reshape_and_cache_flash lines per tag (v0.24 :741-806, v0.25 :746-811, v0.30 :814-880 with grid(num_tokens) block(min(H*d,512)) at :879-880, same structure).
- SGLang 0.5.21 Triton: re-cited to python/sglang/kernels/ops/attention/ (old triton_ops/ paths do not
  exist at v0.5.21): extend tiles :118-125, warps :147, kernel :327-780, grid + num_stages :1004-1010
  (sm90 CUDA unchanged: num_stages 1; compact grid is HIP-only :990-1003); decode grouped :768-838,
  stage1 :413-500, stage2 :904-1030. bf16→fp8 casts memory_pool.py:2584-2627.
- SGLang 0.5.21 FA3: q cast flashattention_backend.py:1328-1335, scheduler metadata :393-420,930-935,
  set_kv_buffer memory_pool.py:2584-2627 (the audit's :1920 is the abstract base method).
- TRT-LLM rc29: page 32 recorded in the XQA cite. XQA sm90 (byte-identical rc20 → rc29,
  cpp/kernels/xqa/mha_sm90.cu) loads a 32-token page into its 64-token tile as nbPagesPerTile = 2 TMA
  loads (:231-233, 310, 2035-2055; TOKENS_PER_PAGE via nvrtcWrapper.cpp:182). Bytes are the same and the
  loads stay TMA-pipelined, so no field changes and nothing is newly guessed. XQA cite path fixed to
  cpp/kernels/xqa/. The rc29 paged-context FMHA page dependence was not re-checked.
- Encoder: the SGLang FA3 pin is exact (doc fix above); vit prepare line at 506341a.
- rc20 context fp8-KV/bf16 rows (25,674): already guessed=1; score separately (no change).

No UNVERIFIABLE entries in this group. Self-check: all 3 tables, every row has >= 1 launch, all
fields finite (`problems []`).

## Round 3

Sources: BOUNDS_R3.md section 3 (items 2, 3, 5) and the step oracle (item 7: vLLM FA3 with fp8 KV). Every change comes from code; nothing is tuned to residuals. The ratios below are measured/predicted at the **r2-light theta** (waves form, all rows, audit exclusions applied). Self-check: every row has a launch and all fields are finite.

**1. FA3 softmax/MMA overlap.** Affects every FA3 user here: vLLM/SGLang context and generation, and the encoder ViT. The code is at vllm-fa@803020a and is identical at 2c839c3 and 506341a; sgl-attn 65c54cc and f89bc23 have the same structure.
- Consumer warpgroups: `hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp:92,127`. AtomLayoutQK = kBlockM/64, so NumMmaWarpGroups = kBlockM/64 (1, 2 or 3).
- With two or more WGs, each WG's softmax runs while another WG's GEMMs hold the tensor pipe:
  - ping-pong under `warp_scheduler_barrier_sync/arrive` (`:367-371` UseSchedulerBarrier, `:953-990`);
  - or free drift when the barrier is off (bf16 hdim > 128; fp8 hdim < 128).
- `IntraWGOverlap` is the 4th element of `tile_size_fwd_sm90` (`hopper/tile_size.h:9-90`). Its `fwd_step` (`:1212-1278`) issues QK of block n and PV of block n+1 asynchronously, then runs softmax of n while PV is in flight.
- Encoding (`fa3_streams`, `fa3_overlap`): ilp = NWG when NWG >= 2; when NWG == 1, ilp = 2 with IntraWGOverlap and 1 without. Round 2 had ilp = 1, i.e. tc + cc + sfu in series.
- Checked, unchanged:
  - The split-KV combine (`flash_fwd_combine_launch_template.h:20-85`, `flash_fwd_combine_kernel.h:220-325`) is already a separate launch: 256 threads, kBlockM 8/16, a varlen grid of ceil(total_q*H/kBlockM) + b (the round-2 grid omits the "+ b").
  - Causal n-block pruning: `tile_iters` follows `block.h` get_n_block_min_max.

**2. vLLM FA3 with fp8 KV (item 7).** Only vLLM's FA fork has two-level FP8 accumulation (`hopper/utils.h:238-251,320-326`, unless FLASHATTENTION_DISABLE_FP8_TWO_LEVEL_ACCUMULATION is set; absent in sgl-attn).
- Mechanism:
  - Every non-zero-init fp8 gemm copies and clears the live accumulator with ordinary register moves before the wgmma batch.
  - It adds the backup back right after the batch is issued. The PV gemm is called with wg_wait = -1 in `fwd_step`, mainloop `:1256`.
  - Non-wgmma writes to accumulator registers inside a wgmma pipeline stage make ptxas serialize the kernel's wgmma.mma_async.
- Evidence: `tile_size.h:76`, "FP8 prefill ~0.54x of BF16 with two-level accum at hd256". In the data, the measured fp8/bf16 time ratio at isl >= 4k is:

  | hd | vLLM FA3 | SGLang FA3 |
  |---|---|---|
  | 64 | 1.04 | 0.83 |
  | 128 | 1.12 | 0.84 |
  | 192 | 1.32 | 0.77 |
  | 256 | 1.64 | 0.69 |
- Encoding: each fp8 wgmma (k = 32) exposes its latency: u_chain per KV block = (round_hd(d) + kBlockN)/32 per WG. It is NWG times that when the scheduler barrier serialises the WGs' GEMMs (fp8: hdim >= 128 and >= 2 WGs, `:367-369`). A single WG also loses its intra-WG overlap.
- guessed = 1 on those rows: the serialization is ptxas behaviour, not readable from source.
- The audit confirms the Q quant is outside the timed region (`flash_attn.py:283-284`), so no launch was added for it.

**3. FA4 hd512 `qk_mult = 2` (item 3) is the code's structure, not a guess.**
- hd512 sets `atom_layout_n = 2` for BOTH tiled MMAs (`flash_attn/cute/flash_fwd_sm90.py:101-110` @803020a/2c839c3, `:107-116` @506341a).
- The QK atom is wgmma m64 x n(tile_n = 64) x k16 (cutlass@v4.7.1 `python/CuTeDSL/cutlass/utils/hopper_helpers.py:92-170`, instruction shape `(*tiler_mn, 16)`).
- The 64x64 S tile is one atom, so the second WG's N coordinate indexes a size-1 (stride-0) rest mode. Both WGs therefore compute the full 64x64x512 S.
- The softmax does no cross-WG reduction (`softmax.py:42-45,79`: per-thread `fmax_reduce` plus a quad shuffle). That is only correct if each WG holds whole rows.
- PV is split into 2 x 256 V columns.
- Overlap:
  - FwdConfig(64, 64, mma_pv_is_rs = False, intra_wg_overlap = True) (`interface.py:151-153`, `:175-177` @506341a);
  - use_scheduler_barrier = (num_wg >= 2 and hdim <= 128) = False (`flash_fwd_sm90.py:228-245`, `:286-301` @506341a);
  - so the two WGs drift and ilp = 2 (was 1).
- FlashMLA sparse makes the opposite choice, and the code shows it: S once per block, split across WGs (LOWER_sparse.md Round 3). The two lowerings are now each read from their own source and are not in conflict.
- The rows stay guessed = 1 for the other round-2 reasons (pipeline stages, paging).

**4. Triton extend attention (item 5): no structural error found.**
- `_get_block_sizes_for_extend_attention` on sm90 is the same at v0.5.14 (`srt/layers/attention/triton_ops/extend_attention.py:36-124`) and v0.5.21 (`kernels/ops/attention/extend_attention.py:55-150`):
  - Lq <= 128: 128x64; Lq <= 256: 64x64; else 32x64;
  - num_warps 8 for Lq > 64;
  - num_stages 1 on CUDA (`_get_num_stages_for_extend_attention :152-164`).
- MMAv3 eligibility (triton@v3.6.0 `lib/Analysis/Utility.cpp:895-924`):
  - BM 64 -> wgmma, with the chained QK dot's warps all on M (`AccelerateMatmul.cpp:138-147`), so QK is replicated across the 2 WGs; PV is (4, 2).
  - BM 32 -> mma.sync.
- Dots are still made async at num_stages = 1 (`SoftwarePipeliner.cpp:37-45`: `asyncLaunchDots` when stages >= 1).
- The data agrees with the version split:
  - At isl >= 4k, hd256 reaches 97 TF in bf16 and 170 TF in fp8 (fp8 is native and faster, so wgmma).
  - hd512 reaches 97 TF in bf16 and 78 TF in fp8 (the fp8 -> fp16 promote is slower, so mma.sync).
- So the rule is right per head dim. Unexplained: hd256 runs at ~10% of peak, measured/predicted 2.6-3.3. The named missing input is the ptxas report for `_fwd_kernel` at hd256 / 8 warps (spills, or wgmma serialization), which cannot be produced here (no sm90 ptxas on this host).

**Before -> after (median; p90/p10 spread):**

| (table, kernel_source) | median | spread |
|---|---|---|
| context / SGLang `fa3` | 1.03 -> 1.33 | 1.45 -> 1.80 |
| context / `vllm_flash_attn_fa3` | 1.28 -> 1.41 | 1.88 -> 1.73 |
| context / `vllm_flash_attn_fa4` | 1.26 -> 1.35 | 1.98 -> 1.74 |
| encoder / `flash_attention_v3` | 0.93 -> 1.65 | 1.83 -> 1.43 |
| encoder / `vllm_vit_flash_attn_fa3` | 0.94 -> 1.55 | 1.64 -> 1.48 |
| generation / SGLang `fa3` | 0.91 -> 0.98 | 1.97 -> 2.19 |
| generation / `vllm_flash_attn_fa3` | 1.21 -> 1.18 | 1.66 -> 1.61 |
| generation / `vllm_flash_attn_fa4` | 1.74 -> 1.86 | 3.80 -> 3.88 |

vLLM 0.25 FA3 by KV dtype:

| | bf16 | fp8 |
|---|---|---|
| context | 1.19 -> 1.43 | 1.51 -> 1.39 |
| generation | 1.09 -> 1.16 | 1.34 -> 1.23 |

The fp8/bf16 inversion is now carried by structure.

Reading these numbers:
- The level shift is expected at this theta. r2-light's sfu_rate is 0.26x its prior, and BOUNDS_R3 shows it was pulled down by encoder FA3 priced in series. A refit is needed before judging the level.
- The encoder isl profile flattened: 1.15 -> 0.75 from short to long isl before; 1.35 -> 1.65 after.
- Still open: with the overlap encoded, long-isl FA3 is under-predicted (SGLang ctx 1.57 at 12k even at PRIOR_MU) unless eps_bf16 is about 0.65, below cuBLAS. The evaluator's per-unit form `max(tc, (tc+cc+sfu)/ilp)` has two gaps:
  - no partial-overlap term;
  - no `cc+sfu` floor: when non-tensor work exceeds tensor work, ilp > 1 prices below the non-tensor pipe time.

  Suggested evaluator form (launch.py is not this group's file): `max(tc, cc+sfu, (tc+cc+sfu)/ilp)`.
