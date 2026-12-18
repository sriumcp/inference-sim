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
