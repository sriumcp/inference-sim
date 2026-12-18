# Breadth lowering, group `mla` (`lower_mla.py`)

Tables: `mla/{context_mla, generation_mla, mla_context_module, mla_generation_module, wideep_context_mla,
wideep_generation_mla}`, `mla_bmm/mla_bmm`, `glm53_attention/glm53_attention_module` (h200_sxm, 98,893 rows).
Every row gets at least one launch, every numeric field is finite, one alt per row. Self-check script:
`$BLIS_INV_CACHE/mla/check.py` (output `check_out.txt` next to it).

Collector code is read at aisim `8ae6b658`. Engine sources: vLLM `v0.24.0`/`v0.31.0`, SGLang `v0.5.14`,
TRT-LLM `v1.3.0rc20`, FlashMLA `vllm-project/FlashMLA@a6ec2ba` (vLLM 0.24's `cmake/external_projects/flashmla.cmake:22`).
The FA3 tile and split rules come from upstream `Dao-AILab/flash-attention@0d03763` `hopper/`, **not** from
vLLM's pinned fork `vllm-project/flash-attention@803020a` or sgl-kernel's copy. That drift is an open item.

## Timing protocol (all tables)

`helper.benchmark_with_power` captures the call in a CUDA graph by default (`helper.py:211-301`), so `graph=1`.
- SGLang and TRT-LLM bare MLA: 3 or 10 warm-ups, then the graph is replayed.
- vLLM module: the graph is required (`collect_mla_module.py:1145-1160`, it refuses eager timing). Norms use
  the eager `vllm_c` kernels (`enable_engine_fused_ops`, `vllm/utils.py:516`).
- TRT-LLM module: graph (`trtllm/collect_mla_module.py:927-937`).
- wideep: generation is a graph, but **context is eager** (`graph=0`, `sglang/collect_mla_module.py:1549-1553`).
- glm53: the module graph is replayed, and latency is the union of CUPTI GPU-busy intervals. Launch gaps are
  therefore not in the measurement, although the launches are still `graph=1`.

Local `num_heads` is the per-GPU head count: `tp_size` only names which total/TP pair produced it
(`collect_mla.py:262-286`).

## Shared kernel structures

| structure | grid / tile / split | citation |
|---|---|---|
| FA3, absorbed MLA (`q=q_rope` d64, `qv=q_nope` dv512, shared 576 latent) | tile 64x64 and PackGQA (varlen ⇒ pack; Hk=1, the H query heads are packed into M). Split: the static heuristic with batch=1 bounds a dynamic split `min(ceil(nb/ceil(1.1·B·mt·nb/132)), static)`. Persistent. Launches: `prepare_varlen_num_blocks` (when the caller passes no scheduler metadata), main, combine when split>1 | tile_size.h:13-40, heuristics.h:9-58, flash_api.cpp:442-470,607-658, flash_prepare_scheduler.cu:140-160 |
| FA3 MHA prefill d192/dv128, causal | 128x128, not packed. Causal n-blocks counted per m-tile, with skew = last/mean tile | tile_size.h:36 |
| FlashMLA sm90 dense decode | 64 (s_q·h_q) × 64 tokens. Grid (m_blocks, 1, num_sm_parts), num_sm_parts = max(132/m_blocks, 1). Work is split by the sched meta (block 64, fixed overhead 5 blocks per request). The skew is the busiest part's payload over the mean, and dep = requests per part + 1. Combine is always launched. The sched-meta kernel is in the call only when no metadata is passed | FlashMLA dense_decode.h:79,105-123,197-220; config.h:5-9 |
| TRT-LLM FlashMLA | same structure, traits<576,64,64,8>. Metadata is precomputed in Python (outside the timing); combine grid b·h·sq | flash_fwd_mla_kernel.h:850-873; attentionOp.cpp:1232 |
| GEMM | bf16 = cuBLAS, non-persistent. fp8_block = DeepGEMM-like 1D2D, persistent, plus a 1x128 activation-quant launch. BM 64 if M≤64, else 128. BN = the largest of {128,64,32,16} that gives ≥0.8·132 CTAs. FLOPs are tile-quantised | guessed=1; lowering/cublas_bf16.md, deepgemm_fp8_block.md, vllm_fp8_linear.md |
| elementwise / rowwise | 2048 elements/CTA, occ 8; rowwise = one CTA per token | generic |

## Per (table, kernel_source)

- **context_mla / generation_mla, SGLang `flash_attention`** (0.5.14, 0.5.21): this is fa3, absorbed MLA for
  both phases (collect_mla.py:59-70,370-383; flashattention_backend.py:1164-1270 extend and 1524-1566 decode).
  Launches:
  - `set_mla_kv_buffer`
  - for fp8 KV only: `get_key_buffer().to(bf16)`, an fp8→bf16 cast of the **whole pool** (B·Lk+1 tokens)
  - FA3 prepare, main, combine
  - Context is causal over Lq=Lk=isl. Generation has Lq=1, Lk=step+1, and FA turns causal off when seqlen_q=1.
- **context_mla, TRT-LLM `default`**: kernels are `buildDecoderInfo` (guessed), MLA rope + latent-cache write
  (guessed), the fp8 QKV quant (fp8 KV only; collector line 657 says SM90 quantises context QKV), and fmha_v2
  sm90 d192/dv128 causal. The fmha_v2 tile (128x128) and its non-split, non-persistent form are **guessed**.
- **generation_mla, TRT-LLM `default`**: `mla_rope_generation` (cache append, q rope, and q fp8 quant for fp8
  KV), then FlashMLA (fp8 kernel for fp8 KV) and combine.
- **mla_context_module / mla_generation_module, vLLM** (`FLASH_ATTN`, `FLASH_ATTN_MLA`, `FLASHMLA`):
  - Common to every row (layers/mla.py:121-182): fused_qkv_a (7168→2112), q_a_layernorm, q_b, kv_a_layernorm,
    rotary, q_pe setitem copy, concat_and_cache_mla.
  - **`FLASH_ATTN` rows are prefill**: kv_b_proj, k concat, FA3 d192 prefill, o_proj.
  - **`FLASHMLA` and `FLASH_ATTN_MLA` rows run the decode path, including context rows with isl ≤128 or
    ≤512.** These thresholds are the reorder_batch_threshold, flashmla.py:121 and flashattn_mla.py:118. The
    decode path is: W_UK_T bmm (bf16), attention, W_UV bmm (bf16), o_proj.
    - For FA-MLA the scheduler metadata is precomputed and the split is capped at 32.
    - For FlashMLA fp8, a q concat+quant launch is **guessed**, and the dense-fp8 kernel uses 656 B/token.
  - With gemm_type fp8_block every linear becomes quant + block-fp8 GEMM (backend guessed).
- **TRT-LLM `default`, same module tables** (attention.py:1701-1765, 2008-2056, 2509-2690):
  - Common: kv_a_proj_with_mqa, the two norms (aux-stream overlap ignored), q_b and the latent concat.
  - Context: kv_b_proj, k_nope copy, the context attention above, o_proj.
  - Generation: k-bmm, then mla_rope_generation, FlashMLA + combine, v-bmm, o_proj.
    - bf16: the bmms are `bmm_out`.
    - fp8_block: each bmm is quant_1x128_permute102 + fp8_block_scaling_bmm + `copy_` (sm90 branch, :1151-1176).
- **wideep_context_mla / wideep_generation_mla, SGLang `fa3` and `flashinfer`** (0.5.6.post2, 0.5.10, legacy
  collector not in the tree): **every row is guessed=1**. The current collector shows fp8_block linears and fp8
  KV (collect_mla_module.py:1336-1350).
  - Context = MHA prefill: kv_b_proj, k concat, FA3 d192 (FlashInfer ragged prefill is assumed to be the same
    FA3-template structure).
  - Generation = absorbed: per_tensor_quant_mla_fp8 (2 Triton launches) + cuBLASLt fp8 bmm on each side, with
    an MLA decode of FA3-qv shape and fp8 KV. No pool cast is emitted.
- **mla_bmm**: kernels and FLOP shapes come from the collector code.
  - `vllm_torch_bmm`, `sglang_torch_bmm`, `trtllm_bmm_out`: one cuBLAS batched GEMM, batch=H.
    - pre: M=T, N=512, K=128
    - post: M=T, N=128, K=512
  - `sglang_sgl_kernel_bmm_fp8` and `sglang_flashinfer_bmm_fp8`: two Triton quant launches, grid (T,H)
    (fp8_kernel.py:1593-1636), then the cuBLASLt fp8 bmm. The 0.5.21 flashinfer variant's collector is not in
    the tree; it is assumed to be the same cuBLASLt bmm.
  - `trtllm_fp8_block_scaling_bmm_out`: quant + block-fp8 bmm.
- **glm53_attention_module** (sglang 0.5.20 `DeepseekV2AttentionMLA` fp8_block projections; vLLM 0.31.0
  `Glm5NextMLAAttention` bf16 projections):
  - The boundary comes from README.glm53flash_attention.md: projections and norms, q_b, the IndexPool indexer,
    the absorbed bmms, KV write, sparse MLA, o_proj.
  - Rows: prefill has T=B·x and Lk=prefix+x; decode has T=B and Lk=x.
  - Indexer (wq_b, wk+gate, k-norm, pool compress, q Hadamard/fp8):
    - fp8 MQA logits over Lk/4 pools, then head reduce, then a top-512-pool select expanded to 2048 tokens
      (sparse_indexer.py:327-353).
    - Rows with Lk ≤ 2048 skip the scoring (:244-264).
  - Sparse MLA: each token attends min(Lk, 2048) latent rows with d=dv=512. Heads are padded to a 64-head
    tile; the tile is **guessed**.
  - Most of this structure is guessed=1 (0.81 of launches).

## Self-check at the prior coefficients (waves form), measured/predicted

| table | rows | median | p10 | p90 | share outside 0.3-3x |
|---|---|---|---|---|---|
| context_mla | 12320 | 0.95 | 0.73 | 1.28 | 0.001 |
| generation_mla | 15928 | 0.92 | 0.71 | 1.74 | 0.007 |
| mla_context_module | 23301 | 0.78 | 0.62 | 1.07 | 0 |
| mla_generation_module | 35328 | 0.84 | 0.63 | 1.24 | 0 |
| wideep_context_mla | 1920 | 1.15 | 0.58 | 2.96 | 0.085 |
| wideep_generation_mla | 2112 | 0.56 | 0.42 | 0.77 | 0.002 |
| mla_bmm | 6148 | 0.84 | 0.63 | 1.11 | 0 |
| glm53_attention_module | 1836 | 1.01 | 0.68 | 1.28 | 0 |

The per-(collection, kernel_source, dtype) medians are all between 0.47 and 1.31 (`check_out.txt`).

Two lowering errors were found and fixed during the check, with no tuning:
- FlashMLA L2 traffic had counted Q once per sm-part.
- FlashMLA skew had treated the overhead blocks as compute, which gave a 5x over-prediction at large batch.

## Structural unknowns, largest first

1. **wideep context: a per-request cost we do not model.** At isl=1, latency grows about 5.7 µs per request
   (B=1024 takes 5.9 ms), and there is a ~600 µs floor at B=1. This suggests host or per-request work inside
   the eager timed region of the legacy collector, which is not in the tree. 8.5% of these rows fall outside
   3x.
2. **SGLang fa3 fp8-KV generation runs about 2x slower than predicted at large B·Lk.** The whole-pool
   fp8→bf16 `.to()` is the dominant term. Either the torch fp8 cast is not vectorised (its bandwidth is
   below that of a plain copy), or the pool is larger than collect_mla.py:368-381 implies.
3. **vLLM 0.24.0 vs 0.25.0/0.30.0 modules.** The lowering is identical, but the ratios differ by about 1.5x
   (0.24 is slower). 0.24 is a `provenance: legacy` collection with no collector_ref. It probably predates
   `enable_engine_fused_ops` (native rms_norm chain), which is not modelled.
4. The FA3, fmha_v2, DeepGEMM and cuBLAS tile and split choices use upstream or guessed rules, not the
   engine-pinned forks.
5. The glm53 indexer and sparse kernels, and the TRT-LLM context preprocessing kernels, are structural guesses.

## Round 1

Every change below comes from source. No coefficient was touched. The medians are measured/predicted at PRIOR_MU, form "waves"; logMAD is the median |log ratio - median|.

1. **SGLang fp8-KV pool cast (`kv_pool_cast_fp8_bf16`, context_mla / generation_mla).** The cast is `get_key_buffer().to(bf16)` (sglang@v0.5.14 flashattention_backend.py:1525; 0.5.21 :2195). Its size is (B·Lk + page) × 576, from MLATokenToKVPool `(size+page_size, 1, 576)` (memory_pool.py:2163-2168). That size was already right.
   - **Kernel:** fp8→bf16 has no nocast specialisation (pytorch@v2.11.0 Copy.cu:203-241). It therefore runs `gpu_kernel_impl` → `launch_unrolled_kernel` with LoadWithCast/StoreWithCast (CUDALoops.cuh): scalar loads, 128 threads × 4 elements per CTA, and a software fp8 decode (torch/headeronly/util/Float8_e4m3fn.h:68).
   - **Pricing:** the launch is issue-bound. `torch_dyncast` prices it at about 128 FP32-op units per element, from the per-element instruction counts and the cc 9.0 throughput table (src-docs/bpg.txt:1833-1870).
   - **Matches the data:** the fp8-minus-bf16 differences in the data imply about 345 elements/ns at any size, which is about 1.0 TB/s on 3 B/element. That is consistent with an issue-bound kernel and not with a bandwidth-bound one.
   - **Also added:** the fp8 store path's two `.to(fp8)` casts (memory_pool.py:2273-2278).
   - **Result:** the fp8 large-B·Lk bias of about 1.9x is gone; it now reads about 0.75, the same as the bf16 rows.
2. **Wideep rows: collector recovered.** The collector had been absent. It is ai-dynamo/aiconfigurator@ced205af09:collector/sglang/collect_wideep_attn.py, the last version before its deletion in 57378df401.
   - **Timing protocol:**
     - Prefill is eager: CUDA events around one forward, 10 iterations, the first 2 dropped.
     - Decode is a CUDA graph.
     - `qkv_latent_func` is cached (communicator.py:169-180), so `fused_qkv_a_proj` is not timed.
   - **KV dtype:** the KV is bf16. The ServerArgs default is `auto`, and the DeepSeek-V3 config has no `kv_cache_quant_algo` (model_runner.py:1902-1921). The "fp8" label is hard-coded in the collector.
   - **BMMs:** w_kc/w_vc are block-dequantised to bf16 (deepseek_weight_loader.py:500-517), so the BMMs are bf16 `torch.bmm`.
   - **Host ops:** the prefill path has 18 view ops plus one CPU add per request (`_support_mha_one_shot` sums `seq_lens_cpu`). These are `host_ops`.
   - **Scoring:** `SEPARATE_SCORING` lists both tables. Score them separately (legacy collections, collector from upstream).
3. **vLLM 0.24.0 module rows.** These were collected by aiconfigurator@d5bad971c9, which predates `enable_engine_fused_ops` (added in c56db49fe2). The aisim refs cbaf51b/ee219cc both call it. The rows therefore run the native IR rms_norm, an 8-launch ATen chain (vllm@v0.24.0 vllm/ir/ops/layernorm.py:9-21).

| (table, source) | median old → new | logMAD old → new |
|---|---|---|
| generation_mla sglang | 0.94 → 0.74 | 0.220 → 0.175 |
| context_mla sglang | 0.90 → 0.81 | 0.165 → 0.130 |
| mla_generation_module FLASHMLA / FA_MLA | 0.89/0.87 → 0.84/0.81 | 0.19/0.14 → 0.12/0.10 |
| mla_context_module FLASHMLA / FA / FA_MLA | 0.89/0.70/0.82 → 0.83/0.69/0.79 | 0.19/0.14/0.12 → 0.12/0.11/0.08 |
| wideep_generation fa3 / flashinfer | 0.57/0.54 → 0.82/0.79 | 0.14/0.16 → 0.11/0.11 |
| wideep_context fa3 / flashinfer | 1.17/1.12 → 0.64/0.63 | 0.63/0.59 → 0.32/0.31 |

**Still unexplained.** The wideep context rows have a flat floor of about 600 µs up to B=16. Above that, latency grows about 5.7 µs per request, which reads as host work that scales with requests (ScheduleBatch/ForwardBatch state touched inside `attention_module`?). Only one CPU add per request is evidenced in code, so the prediction is now 0.3x at B=1024 and isl=1. I did not add host_ops that the code does not show.

## Round 2

Source: `audit/audit_dense.json` (MLA family), re-read at the commits the audit identified. Rows now cite the build of
their own collection: `lower_mla.resolve()` swaps `<TOKEN>` placeholders by collection. These tables are `_FA3`,
`_FMLA`, `_VLLM_COL`, `_TRT`, `_SGL`, `_WIDE`, `_BMM_S` and `_GLM` in `lower_mla.py`.

**Structural changes**
- **SGLang 0.5.21 FA3 split (context_mla, generation_mla).** sgl-attn@f89bc23066 (the build at
  `python/sglang/kernels/aot/CMakeLists.txt:85` @v0.5.21) changes `hopper/flash_api.cpp:426-460 get_num_splits`. In
  varlen it computes `total_mblocks = ceil(total_q*h/h_k/kBlockM)*h_k`, where every earlier pin pretended batch=1.
  `fa_splits_dynamic(total_q_mblocks=...)` now applies this to 0.5.21 rows, with total_q = B*Lq, h/h_k = H and h_k = 1.
  The dynamic prepare split (`flash_prepare_scheduler.cu:141-163`) already bounds splits by
  `ceil(nb / ceil(1.1*B*mt*nb/SMs))`, so only 12 of 5,068 generation rows change and no context rows do.
  Also added: for batches over 992 the prepare kernel runs multi-CTA and sets every split to 1 (`gridDim.x > 1`
  branch). This rule is present at every FA3 pin; no row in these tables reaches it.
- **SGLang 0.5.21 KV write (context_mla, generation_mla).** Re-reading 0.5.21 showed
  `MLATokenToKVPool._scatter_mla_rows` (`memory_pool.py:4520-4532`) -> `set_mla_kv_buffer_dcp_sharded_triton`. With
  dcp size 1 (collector 5c0f54a55b `collect_mla.py:240`) that becomes the SM90 JIT TMA-store kernel
  (`kernels/ops/kvcache/mla_buffer.py:120-200`, `set_mla_kv_buffer.py`). The kernel is one warp per token row; the
  CTA holds 1/2/4/8 warps for n <= SMs, 2*SMs, 4*SMs or more, and the grid is ceil(n/warps)
  (`kernels/jit/csrc/elementwise/set_mla_kv_buffer.cuh:32-52,129-138`). It replaces the guessed elementwise launch
  (guessed=0). PDL is on (`kernels/jit/utils/arch.py:178-181`); the schema has no PDL field. The 0.5.14 rows keep the
  guessed elementwise store.
- **TRT-LLM rc29 MLA (four tables).** I re-read `mlaKernels.cu` at v1.3.0rc29 (c76f4a8564). The +1042 lines are the
  DeepSeek-V4 fused kv-norm/rope/quant kernels (`mlaKvNormRopeQuant{Context,Generation}Kernel`) and the fused-FP8-Q
  variants. The DeepSeek-V3 calls do not reach them:
  - Context: `absorption_mode = useSparseMLA()` is false (`attentionOp.cpp:1925-1940`).
  - Generation: the collector passes no `quant_scale_qkv` and no `kv_norm_weight` (3c6b058f2f `collect_mla.py:583-650`;
    `thop/dsv3RopeOp.cpp:100-150`).
  - So the launches equal rc20's.

  The three preprocessing kernels are now priced from their source grids, cited per tag, instead of guessed
  elementwise:
  - `invokeMLARopeContext`: grid (ceil(L/32), B, H+8), 256 threads.
  - `invokeMLAContextFp8Quantize`, non-absorption: grid (ceil(T/64), 1, H), 384 threads.
  - `invokeMLARopeGeneration`: grid (ceil(T/32), H+1+8 [+8H with fp8 KV]), 256 threads.

  The rc29 modules moved to `_torch/attention/mla.py`. The SM90 paths are unchanged: `_use_kvbproj_strided_out` is
  SM100f-only (:1071-1093), and the fp8 bmm is quantize_1x128_permute102 + bmm + copy_ (:192-205). The rope/bmm overlap
  in `maybe_execute_in_parallel` runs serially because the collector never enables multi-stream
  (`multi_stream_utils.py:66`). So stream=0 is correct for rc20 and rc29.
- **glm53 SGLang 0.5.20.** `dsa_indexer_kpool.py:1455-1470` skips the logits only in extend when max kv len <=
  index_topk; decode always scores. SGLang decode rows therefore always get logits + top-k. For SGLang short-context
  rows I added the short-sequence path (`:613-632`: zeros, topk_transform, pad fill, cat). With group_topk = 2048/4 =
  512, `topk_from_pooled_history_logits` (`kpool_fp8_index.py:537-600`) uses the fused fast_kpool top-k + transform.
  That kernel writes the expanded token ids itself, so SGLang rows have no separate `topk_pool_expand`. The vLLM rule
  is unchanged.
- **glm53 vLLM 0.31.0 (UNVERIFIABLE).** Every launch is guessed=1. The reason: collector b7a0c078bb is not public, and
  the FlashInfer 0.7.0.post1 sparse-MLA tile and the indexer are not traced.

**Citation-only changes.** No launch fields change.
- FA3 pins: vllm-flash-attention 803020a8fa / 2c839c3374 / 506341a143 for vLLM 0.24 / 0.25 / 0.30; sgl-attn
  f20a523294 / bcf72ccc68 / 65c54cc5a6 / f89bc23066 for SGLang 0.5.6.post2 / 0.5.10 / 0.5.14 / 0.5.21. These replace
  upstream 0d03763, with line numbers read at each pin.
- FlashMLA 0eee43b12f for vLLM 0.30. The sources moved to `csrc/kernels/sm90/decode/dense/` and
  `api/dense_decode.cpp:79,110-122`; the logic is unchanged.
- vLLM module cites per tag. At v0.30.0: `layers/mla.py:163-255`, `mla_attention.py:1072-1081,1408,2856`,
  `flashmla.py:113`, `flashattn_mla.py:110`.
- vLLM collectors per collection: aic d5bad971c, aisim cbaf51b64f, aisim ee219cc60e.
- SGLang 0.5.21: engine lines at v0.5.21. MLA skips the scheduler_metadata precompute (:393-401), so the prepare
  kernel stays in-call. Collector: aisim 5c0f54a55b.
- wideep 0.5.10: collector aiconfigurator@35bb11267 `collect_mla_module.py` (:711-830 eager prefill, :892-1050 graph
  decode, :68-73/:513 bf16 KV, :310-349 bf16 run logged as fp8).
- wideep 0.5.6.post2: collector aiconfigurator@d2237d723 `collect_wideep_attn.py`; engine lines at v0.5.6.post2
  (`deepseek_v2.py:340-372, 1664-1810, 3455-3470`, `communicator.py:121-131`, `model_runner.py:1627-1640`).
- mla_bmm SGLang 0.5.21: collector aisim 5c0f54a55b (`collect_mla_bmm.py:19-32,83-85`); quant at
  `kernels/ops/quantization/fp8_kernel.py:956`; bmm `fp8_utils.py:246-273` -> flashinfer bmm_fp8 (cuBLAS backend). The
  assumed structure is confirmed.

**Self-check.** Run `scratch-r2/medians.py mla`: every row has at least one launch, and every field is finite. The
table gives median measured/predicted at PRIOR_MU, waves form:

| table / kernel_source | before | after |
|---|---|---|
| context_mla default (rc20 / rc29) | 0.980 / 0.984 | 1.017 / 1.024 |
| context_mla flash_attention 0.5.21 | 0.806 | 0.812 |
| generation_mla default (rc20 / rc29) | 0.899 / 0.906 | 0.901 / 0.909 |
| generation_mla flash_attention 0.5.21 | 0.744 | 0.745 |
| mla_context_module default (rc20 / rc29) | 0.838 / 0.800 | 0.843 / 0.804 |
| mla_generation_module default | 0.766 | 0.766 |
| glm53 SGLang 0.5.20 | 0.965 | 0.945 |
| all other (table, kernel_source) | unchanged | unchanged |

**Still open.**
- The SGLang 0.5.14 KV store is still guessed (the legacy Triton kernel's grid was not re-read).
- TRT fmha_v2 context tile: unchanged, guessed.
- PDL overlap: there is no schema field for it (SGLang 0.5.21 KV store, TRT rope generation).
- The rc29 attention runs 32-token pages, but the MLA collector forces 64 (`collect_mla.py:51-56`), so FlashMLA
  pages are unaffected.

## Round 3 (source fixes; medians measured/predicted at the r2-light theta, form `waves`, all rows)

Changes, each read at the build the collection ran (same structure at every pin checked):
1. **FA3 consumer-warpgroup overlap.** `attn_tiles` takes `ilp` and `chain_per_block` (u_chain per KV block).
   - d64/dv512 MLA (`fa3_mla_absorbed`; SGLang fa3, vLLM FLASH_ATTN_MLA, wideep fa3 decode): LargeHeadDimV path.
     vllm-fa@803020a8fa `hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp:89,99-103` (AtomLayoutPV = (1, dv/256), MmaPV_use_RS_WG1),
     `:1343-1395` (WG1: S = Q_rope K^T + Q_nope V^T, the 576-deep QK+QV gemms, waited before softmax; its dv/2 half of
     P V), `:1452-1530` (`mma_pv`: WG2 only the other dv/2 half), `:1120-1132` (P handed over smem, PEmpty sync / PFull
     arrive), `flash_fwd_kernel_sm90.h:437-450`. The QV gemm is in the S FLOPs (dqk = 576), no duplication.
     Encoded ilp = (576+512)/(576+256) = 1.31 (the serial WG carries 832/1088 of the tensor work plus all softmax) and
     u_chain 1 per block. Same files at 2c839c3 / 506341a and sgl-attn f20a523294, bcf72ccc68, 65c54cc5a6, f89bc23066.
   - d192/dv128 prefill (`fa3_mha_prefill`, vLLM FLASH_ATTN, wideep fa3): kBlockM 128 -> NWG 2 (`:92,127`),
     IntraWGOverlap on, no scheduler barrier at d > 128 (`:367-371`) -> ilp 2. TRT fmha_v2 and FlashInfer rows that only
     borrow the FA3 tile as a stand-in keep ilp 1 (their structure was not read).
   - No vllm-fa FP8 FA3 path occurs in this group (FLASH_ATTN prefill is bf16), so the two-level-accumulation
     serialisation does not apply here.
2. **FlashMLA dense decode** (vllm-project/FlashMLA@a6ec2ba7; df022eba/3e18517f/0eee43b1 same kernels):
   - bf16 `csrc/sm90/decode/dense/splitkv_mla.cuh:331-560,742-944`: WG0/WG1 each take one 64-token block of a pair, exchange
     row maxima, WG0 rescales P0 and O, each WG accumulates its dv/2 half from both P blocks; gemms waited before the
     softmax (ilp 1). u_cc 4 -> 13 per score (softmax 6, P rescale 1, O rescale 6), u_chain 2 per block (4 handoffs/pair).
   - fp8 `csrc/extension/sm90/dense_fp8/flash_fwd_mla_kernel.h:320-520`: __syncthreads per block, QK^T and PV waited,
     WG1 loads K (cp.async, one block ahead) and transposes fp8 V. u_cc 6 -> 16 per score (softmax 6, permute+cvt 2,
     O rescale 8; the V transpose overlaps WG0's QK^T and is left off the serial path), u_chain 2.
   - combine: `csrc/smxx/decode/combine/combine.cu:55-135,192-203` grid (b, s_q, ceil(h_q/8)) x 256 threads (was one CTA
     per head row), one dependent O-partial load per split (u_gdep = splits+1), early return when a row has 1 split (:38-40).
   - TRT-LLM's vendored FlashMLA (pin unresolved) is priced with the same per-dtype structure (guessed).

| (table, kernel_source) | before | after |
|---|---|---|
| context_mla / flash_attention (SGLang fa3) | 0.913 | 0.963 |
| generation_mla / flash_attention | 0.874 | 0.893 |
| generation_mla / default (TRT FlashMLA) | 1.107 | 0.958 |
| mla_context_module / FLASH_ATTN | 0.716 | 0.782 |
| mla_context_module / FLASHMLA | 0.974 | 0.986 |
| mla_generation_module / FLASHMLA (fp8) | 0.983 | 0.913 |
| mla_generation_module / FLASH_ATTN_MLA | 0.941 | 0.953 |
| mla_generation_module / default (TRT) | 0.877 | 0.836 |
| wideep_context_mla / fa3 | 0.902 | 0.956 |
| wideep_generation_mla / fa3 | 0.975 | 0.981 |

Self-check: every row has a launch, all fields finite (medians.py problems = []).
Unexplained: FLASHMLA fp8 decode now 0.91 (the per-score op counts are read from source but approximate;
partial overlap of WG0's local P V with WG1's softmax in the bf16 kernel is not expressible with one ilp);
mla_context_module FLASH_ATTN 0.78 is dominated by the non-attention launches of the module (unchanged here).

## Round 3b (CUDA-core work from source; measured/predicted at the r3b theta, form `waves`, no refit)

Frozen snapshot of the experiment directory; `lower_mla.py` is unchanged elsewhere.

- **`kv_pool_cast_fp8_bf16` (SGLang fa3 decode, `get_key_buffer().to(bf16)`), `DYNCAST_FP8_OPS` 128 -> 104.**
  Recounted per element from pytorch@v2.11.0:
  - The cast is scalar, vec width 1. `LoadWithCast`/`StoreWithCast` fetch one element each
    (`aten/src/ATen/native/cuda/MemoryAccess.cuh:126-147`).
  - The kernel is `unrolled_elementwise_kernel`, 128 threads x 4 elements (`CUDALoops.cuh:106,273-287,507-521`),
    chosen for a dynamic cast at `:1050-1063`.
  - Integer pipe, 26 ops:
    - index and bound work: 3
    - the source switch, `c10/core/DynamicCast.h:69-80`: about 3, guessed
    - `fp8e4m3fn_to_fp32_value`, `torch/headeronly/util/Float8_e4m3fn.h:68-140`: 17
    - the destination switch, `:92-103`: about 3, guessed
  - Conversion/clz unit: 2 ops, `__clz` and `__float2bfloat16` (`c10/util/BFloat16.h:127-129`). This unit runs
    at 16/SM/clk, a different pipe from the integer ALU's 64/clk, so it overlaps. The integer pipe binds, at
    26 x 4 = 104 FP32-op units. Issue (about 32 instructions) does not bind.
  - The old value added the cvt pipe instead of overlapping it, and guessed 8 index/switch ops.
  - u_cc is a pipe-occupancy count, so it is right only at eps_cc near 1. The r3b eps_cc is 1.03.
- **FlashMLA combine occupancy 8 -> 5, from the cubin.** `flash_fwd_mla_combine_kernel<bf16,512,8,MaxSplits,256>`
  uses 46-48 registers x 256 threads (cubin_facts vllm-0.30.0 `_flashmla_C.abi3.so`), so
  floor(65536/(48·256)) = 5 CTAs/SM.
  - The dense split-kv kernel uses 245 registers x 256 threads, giving 1 CTA/SM. This confirms occ=1, with 19
    mbarriers.
  - `get_mla_metadata_kernel` (FlashMLA@a6ec2ba7 `csrc/smxx/decode/get_decoding_sched_meta/get_decoding_sched_meta.cu`)
    is 1 CTA x 32 threads, 35 registers. Thread 0 runs a serial loop over num_sm_parts + B. No timed row calls
    it: TRT and vLLM precompute it outside the timed region (`sched_in_call=False` everywhere), so it is not priced.
  - FlashMLA split-kv, num_splits and combine structure were already lowered from a6ec2ba7 in Round 3; this
    re-read found no change.

| family | before med / spread / mare | after |
|---|---|---|
| generation_mla/flash_attention | 1.005 / 0.134 / 0.091 | 1.058 / 0.131 / 0.114 |
| generation_mla/default (TRT flashmla) | 1.011 / 0.185 / 0.123 | 1.010 / 0.183 / 0.122 |
| mla_generation_module/FLASHMLA | 0.952 / 0.106 / 0.079 | 0.951 / 0.106 / 0.078 |
| mla_generation_module/default | 0.861 / 0.143 / 0.162 | 0.859 / 0.142 / 0.164 |
| mla_context_module/FLASHMLA | 0.970 / 0.157 / 0.106 | 0.965 / 0.155 / 0.103 |
| context_mla/flash_attention | 0.900 / 0.352 / 0.240 | 0.904 / 0.352 / 0.239 |

Unexplained:
- Rows where the cast is 75-90% of the prediction measure 1.11x. At eps_cc 1.03 that implies about 115-118
  units per element, against the code count of 104, of which 6 are guessed switch-dispatch ops. Closing the
  gap needs the SASS of `unrolled_elementwise_kernel<direct_copy_kernel_cuda, ...>` from the torch wheel.
- The worst MLA families are context-phase: FLASH_ATTN module 0.76, wideep context 0.86/0.98 with spread
  0.4, and TRT fp8 block bmm 1.31. They are fa3/FlashInfer/fmha_v2 prefill tiles, not CUDA-core work, and were
  not changed here.

## Round 3c (context-phase prefill; measured/predicted at the r3b theta, form `waves`, no refit, frozen snapshot)

What runs:
- **vLLM `FLASH_ATTN` context module (0.24/0.25/0.30).** This is the MLA *prefill* backend
  (`collector .../collect_mla_module.py:362-376`).
  - It runs `vllm/v1/attention/backends/mla/prefill/flash_attn.py@v0.30.0:463-485`: FA3 varlen, causal, on
    the non-absorbed q/k (192) and v (128), with v a strided view of the kv_b_proj output.
  - There is no V padding: `requires_v_padding` is False for FA3 on sm90 (`:381-394`).
  - The tile is 128x128 (`vllm-fa@803020a8fa hopper/tile_size.h:49-50`).
  - step=0 rows have no context chunks. kv_b_proj and o_proj each run once over all tokens.
- **SGLang wideep context (0.5.6.post2/0.5.10).** These run MHA_ONE_SHOT: kv_b_proj, then concat, then a
  ragged prefill at d192/dv128.
  - The fa3 backend uses the same FA3 tile.
  - The flashinfer backend (flashinfer 0.6.7.post2 pin, `pyproject.toml:30`; backend "auto" on sm90 →
    `determine_attention_backend` = fa3, `flashinfer/utils.py:494-503`) is FlashInfer's FA3-derived sm90
    kernel:
    - 128x128 for d192/dv128 (`hopper/prefill_sm90.cuh:507-524,556`)
    - 2 MMA warpgroups + producer (`kernel_traits.cuh:62`)
    - intra-WG overlap (`mainloop_mma.cuh:197-289`)
  - The timed region is eager and synced per module call (`aiconfigurator@35bb11267 collect_mla_module.py:795-812`).
- **TRT `fp8_block_scaling_bmm_out` (rc20 = rc29).** The timed region is
  `fp8_batched_quantize_1x128_permute102` followed by `fp8_block_scaling_bmm_out`, with the output a
  transposed view.
  - The quant is one `scale_1x128_reshape_kernel<<<SMs·8, 256>>>`.
  - The bmm is JIT DeepGEMM StridedBatched with `get_best_gemm_config` tiles and a generic-store epilogue.
    Citations are in `C_TRT_Q1X128` and `C_TRT_DGB`.

Changes:
1. **Causal-tile skew under a dynamic scheduler.** The old pricing applied the busiest-tile skew (about 2 for
   causal) on every wave.
   - FA3's persistent schedulers take tiles from an atomic counter, longest first
     (`tile_scheduler.hpp:340,561-590,661`; `flash_fwd_launch_template.h:62-66`).
   - FlashInfer's `PrefillSM90Plan` assigns tiles on the host by LPT over a min-heap of CTA loads
     (`attention/scheduler.cuh:870-950`).
   - Under either, the busiest SM is max(longest tile, total/SMs), so the skew applies once:
     skew = max(nb_max, units·nb_mean/(SMs·occ)) / (waves·nb_mean), floored at 1.
   - This covers FA3 callers and FlashInfer wideep. TRT fmha_v2 is unread and keeps the old skew.
2. **FlashInfer wideep: ilp 1 → 2 and dynamic=1**, from the structure read above. It was an FA3 stand-in.
3. **TRT activation quant: elementwise → `trt_quant_1x128_permute102`.** Units are warps, 64 resident per SM.
   Each iteration costs one unpipelined round trip (no `__restrict__`) plus 6 shuffles. Registers are guessed.
4. **TRT fp8 bmm: generic `gemm()` → `trt_fp8_bmm`.** BM/BN come from `get_best_gemm_config`, with per tile
   1 scale round trip and 3 steps. This also applies to the TRT module's bmm_k/bmm_v.

| family | before med / spread / mare | after |
|---|---|---|
| mla_context_module/FLASH_ATTN | 0.764 / 0.163 / 0.308 | 0.908 / 0.112 / 0.102 |
| mla_context_module/FLASH_ATTN_MLA | 0.907 / 0.123 / 0.107 | 0.919 / 0.119 / 0.097 |
| wideep_context_mla/fa3 | 0.984 / 0.405 / 0.282 | 1.030 / 0.343 / 0.224 |
| wideep_context_mla/flashinfer | 0.860 / 0.444 / 0.291 | 0.998 / 0.320 / 0.221 |
| context_mla/flash_attention (SGLang absorbed) | 0.904 / 0.352 / 0.239 | 1.277 / 0.165 / 0.222 |
| mla_bmm/trtllm_fp8_block_scaling_bmm_out | 1.306 / 0.288 / 0.234 | 1.235 / 0.414 / 0.252 |
| mla_generation_module/default (TRT) | 0.859 / 0.142 / 0.164 | 0.855 / 0.149 / 0.170 |

Unexplained:
- **SGLang absorbed context** (FA3 64x64 LargeHeadDimV, `tile_size.h:17-19`) is now a flat 1.29 at long L.
  The per-wave skew had been hiding a tile that runs slower than its priced work. A likely cause is the
  wgmma rate at N = kBlockN = 64, which has no schema field; this needs a profile or the SASS.
- **Wideep, small T, 1.5x under.** This is the per-call eager host path: the Python ops of the module beyond
  `WIDE_CTX_VIEW_OPS`. Mid T (2-8k tokens) is about 0.75. Both regimes sit in the eager harness, so they
  belong with the timing-protocol work in launch.py.
- **TRT fp8 bmm, large T·H, 1.6-2.1x under (post > pre).** The pre and post rows do not separate the quant
  from the GEMM. Both are latency-bound chains priced with the unloaded `lat`. Settling it needs the
  per-kernel split of a kineto trace.
