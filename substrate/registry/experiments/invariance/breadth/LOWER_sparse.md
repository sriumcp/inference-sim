# LOWER_sparse: sparse attention (DSA, DeepSeek-V4 CSA/HCA, MiniMax-M3 MSA, DSV4.1)

Breadth pass. Code: `lower_sparse.py`; `TABLES` holds every non-dev table under `sparse_attention/` and `msa/`.
`dsv41/` has only a `dev-*` collection, which `common.load` skips, so it is in `DEV_TABLES`.
It is checked with `load_dev()`. Coverage comes first. Every structural default carries
`guessed=1`, and a launch with `guessed=0` has its grid and tile read from code.

## Refs

| short | what |
|---|---|
| AIC | aisimulate collector @ `common.AISIM_SHA`, `python/aisimulate/collector/...` |
| FMLA | deepseek-ai/FlashMLA@15f13e5030374295491c5ce31b02d7e63a7772c6, the last commit that still has `csrc/sm90`. Clone: `scratchpad/src-flashmla`. sgl-kernel and vLLM vendor their own FlashMLA pins, which are not resolved here (guess: SM90 sparse kernels unchanged) |
| DG | sgl-project/DeepGEMM@v0.1.3 (sglang 0.5.14 pin), v0.2.0 (0.5.21). The vLLM DeepGEMM pin is assumed to have the same sm90 mqa-logits structure |
| SGL | sgl-project/sglang@v0.5.14 / v0.5.21 (`scratchpad/src-sglang`) |

## Shared building blocks (`lower_sparse.py` helpers)

| helper | kernel | structure (citation) | guessed |
|---|---|---|---|
| `gemm` | projections: cuBLAS bf16, DeepGEMM fp8_block, cutlass fp8 | bf16: 64x128 tile if M<=64, else 128x128; split-K fills the SMs when tiles < 132 and K >= 1 KiB, plus a reduce launch. fp8: persistent, grid min(tiles,132), plus block-scale promotion FMAs. The tile choices are not read from the selector; the proper GEMM lowering is in `lower_gemm.py` / `lowering/` | 1 |
| `_lin` | linear in the module's `gemm_type` | fp8 / fp8_block also launch a per-token(-group) activation quant | 1 |
| `ew` | norms, rope, hadamard, quant, cache stores | memory-bound, 2048 elements per CTA, occ 8 | 1 |
| `fmla_sparse_prefill` | `flash_mla_sparse_fwd` (SM90) | B_H=64, B_TOPK=64, 384 threads, 1 CTA/SM (FMLA `csrc/sm90/prefill/sparse/config.h:23-27`); grid = s_q·h_q/64 (`phase1.cuh:46-47`); loops over topk/64 blocks, all of topk when no topk_length (`phase1.cuh:81`); FLOPs 2·64·topk·(d_qk+512) per CTA; gathered KV = valid·d_qk·2 B per CTA | 0 (kernel-level) / 1 (module) |
| `fmla_sparse_decode` | `flash_mla_with_kvcache` + indices, fp8 sparse decode (SM90) + combine | BLOCK_M=64 heads, TOPK_BLOCK=64, 1 CTA/SM (`csrc/sm90/decode/sparse_fp8/config.h:20-34`); grid (h_q/64, s_q, num_sm_parts) (`splitkv_mla.cuh:770`); num_sm_parts = max(132/s_q/(h_q/64),1) (`api/sparse_decode.h:62`). Modelled as persistent over (b, s_q, head-block, 64-token block) units. Bytes/token: 656 (V32 layout) / 584 (MODEL1) / 1152 (bf16). Combine: one CTA per (b, s_q) | grid 0, combine 1 |
| `mqa_logits_ragged` | DeepGEMM `fp8_mqa_logits` | block_qh=128 → block_q=128/n_heads queries share one streamed KV range; block_kv=256; 512 math threads (DG `smxx_fp8_mqa_logits.hpp:93-98`); persistent grid 132 (guessed); fp8 2·nh·hd per (q,k) pair plus nh ReLU·weight FMAs on CUDA cores; fp32 logits are written | 1 |
| `mqa_logits_paged` | DeepGEMM `fp8_paged_mqa_logits` | split_kv = 4·block_kv = 256-token chunks per row; persistent over 132 SMs via schedule metadata (DG `smxx_fp8_paged_mqa_logits.hpp:57-62,177-181`). The metadata kernel is outside the timed call in the kernel-level benches and is omitted everywhere | 1 |
| `topk_radix` | sgl-kernel `fast_topk_*` / jit dsv4 `topk_transform_512` | one 1024-thread CTA per row, RADIX=256 histogram passes (SGL `sgl-kernel/csrc/elementwise/topk.cu:24,94-98`; `jit_kernel/csrc/deepseek_v4/topk_v1.cuh:107-220`). top_last rows: one global pass, refinement in smem. flat (all-tie) rows: 5 passes re-read, and the same-bin smem `atomicAdd` serialises 32x per warp (`topk_v1.cuh:110-112`) | 1 |
| `fa3_dense_causal` | FA3 varlen causal (dense MHA one-shot) | tile 128 q x 128 kv, grid bs·H·ceil(isl/128), skew = longest/mean causal extent | 1 |

## Tables lowered here directly

### `sparse_attention/glm5_mqa_logits_module` (sglang kernel-level, `deep_gemm.fp8_mqa_logits`)

- **Timed call:** one `fp8_mqa_logits` over M=bs·isl query rows, 32 index heads x 128 (AIC `sglang/glm5_dsa_sparse_modules.py:199-260`).
- **KV:** the cache is concatenated per request, and each token scans its causal span [r·seg, r·seg+past+p+1), so pairs = bs·(isl·past + isl(isl+1)/2).
- **Timing:** CUDA graph, warmup 5, 20 iterations x 4 replays (`deepseekv4_sparse_modules.py:283-330`).
- **Chunking:** Q-chunking for workspace above 8e6 elements (`_glm5_score_rows_per_chunk`) adds launches on huge shapes. It is not modelled (one launch).

### `sparse_attention/glm5_topk_module` (`fast_topk_transform_fused`)

- **Shape:** one launch per score chunk, rows = M, row length = causal KV length; the context mean is past + (isl+1)/2.
- **Score modes:** `flat` (all zeros) and `top_last` select the tie path above.
- **Excluded rows:** rows where the context is within the top-k are recorded as 0 ms and removed by `load`.

### `sparse_attention/glm5_dsa_attn_module` (`flash_mla_sparse_fwd`)

- **Shape:** q [M,64,576] bf16; indices [M,1,2048] padded with -1; no topk_length, so the kernel iterates over all 2048 (AIC `glm5_dsa_sparse_modules.py:475-505`).
- **Gather:** the gathered bytes count only valid positions (masked loads, guessed).
- **guessed:** 0.

### `sparse_attention/dsv4_paged_mqa_logits_module` (sglang `deep_gemm.fp8_paged_mqa_logits`, vLLM `fp8_fp4_paged_mqa_logits`)

- **Shape:** b = M = bs·isl rows, next_n = 1, 64 x 128 index heads.
- **Context length:** `ctx_c4 = causal // 4`.
  - sglang computes it per request (AIC `sglang/deepseekv4_sparse_modules.py:428-487`).
  - vLLM computes it causally over the packed M rows (AIC `vllm/collect_dsv4_attn.py:599-660`).
- **KV sharing:** the KV blocks are shared by every row, so unique HBM is one copy and L2 traffic carries the repeats.
- **Timing:** CUDA graph.

### `sparse_attention/dsv4_csa_topk_calib` (sglang jit `topk_transform_512` v1 / v2)

- **Variants:** v1 is the context variant (writes raw indices), v2 the decode variant (planned) (`deepseekv4_sparse_modules.py:1094-1215`).
- **Shape:** rows = bs·isl, length = causal/4, topk 512 (Flash) or 1024 (Pro). Rows with c4 <= topk are 0 and dropped.
- **Guessed:** v2's structure (it is planned and possibly cluster/streaming, see `include/sgl_kernel/deepseek_v4/topk/{cluster,streaming}.cuh`) is not read. Decode flat rows run up to about 10x the prediction.

### `sparse_attention/dsa_context_module`, `dsa_generation_module` (whole DSA attention layer)

The timed call is one attention-layer forward with dummy weights, covering projections, indexer, attention and o_proj.
- sglang: `DeepseekV2AttentionMLA` (AIC `sglang/collect_mla_module.py`).
- vLLM: `DeepseekV2MLAAttention.forward` (AIC `vllm/collect_mla_module.py:1133-1160`).
- TRT-LLM: the DSA attention module (AIC `trtllm/collect_mla_module.py`).

`num_heads` is the local head count. Context KV per request is step+isl. Decode KV is step+1.

**Timing protocol:**
- sglang context runs eager: every `use_module_*` flag is forced False at `collect_mla_module.py:1551-1558`, and timing is back-to-back iterations with one sync.
- sglang decode, vLLM and TRT-LLM replay CUDA graphs: vLLM `use_cuda_graph=True` (`:1151`), TRT-LLM the `benchmark_with_power` default.

**Launch list per row (graph flag per protocol):**
1. `fused_qkv_a_proj` [T, q_lora+kv_lora+rope] (+ act quant for fp8 types), then q_a/kv_a RMSNorm, then `q_b_proj` [T, H·(nope+rope)].
2. Indexer (SGL `layers/attention/dsa/dsa_indexer.py:470-580,590-975,1259`).
   - **Full** (op_name without `_skip_indexer`, absorbed path): `wk`, then k_norm+rope+hadamard, then index-K quant+store, then `wq_b` [T, idx_heads·128], then `weights_proj` (bf16 → fp32), then q rope+hadamard, then q quant+gate. Then:
     - context: ragged `fp8_mqa_logits` + top-k over the causal length;
     - decode: paged logits + top-k.
   - **Skip-indexer rows** omit the indexer.
   - **Dense one-shot rows** run only the K side (wk/norm/rope/quant/store), because MHA_ONE_SHOT never runs scoring (comment at AIC `collect_mla_module.py:1866-1873`).
3. Absorbed paths: `w_uk_bmm` (H-batched [T,512,nope]), then rope + KV-cache store.
4. Attention core, by `kernel_source`:
   - `*flashmla_sparse`, vLLM `FLASHMLA_SPARSE` (context, or decode with bf16 KV), TRT-LLM (context, or bf16 KV) → `flash_mla_sparse_fwd`. With fp8 KV, a gather/dequant-to-bf16 launch comes first (SGL `dsa/dequant_k_cache.py`; guessed for vLLM and TRT-LLM).
   - `*flashmla_kv`, vLLM `FLASHMLA_SPARSE` decode with fp8 KV → FlashMLA sparse fp8 decode kernel with b=T, s_q=1, + combine.
   - `*fa3` (sglang decode), vLLM `FLASH_ATTN_MLA_SPARSE` → FA3 over a page-size-1 top-k page table. This is modelled with the FlashMLA decode structure, KV bytes 656/1152, and **guessed**.
   - `sglang_dsa_dense_mha_fa3` → `kv_b_proj` over all bs·(prefix+isl) tokens, then K concat+rope, then FA3 causal (d_qk = nope+rope, d_v = v_head).
5. `w_uv_bmm` (absorbed), then `o_proj` [T, hidden] (+ act quant).

**What is guessed (guessed=1):**
- All GEMM tile, split and fusion choices.
- Every elementwise kernel's fusion boundary (the real engines fuse more, so the launch count is an upper bound).
- Whether sparse kernels iterate the padded 2048 top-k or only the valid prefix in modules (full 2048 is assumed for compute).
- TRT-LLM's Hopper DSA kernels: the same FlashMLA / DeepGEMM set is assumed, not read from the rc sources.
- FA3 sparse for `FLASH_ATTN_MLA_SPARSE` / sglang `fa3`.
- Dual-stream overlap of the indexer (`alt_stream`, `dsa_indexer.py:480-546`) is not modelled: launches add in series.

### `dsv41/dsv41_module` (sglang dev collection, `DEV_TABLES` only)

- **Components:** `linear` (fp8_block linear), `engram` (hash, embedding gather, projection, gate), `mhc` (hyper-connection mix projection, Sinkhorn, combine, post), and `attention` (MQALayer.forward per role swa/full/reindex/reuse: q/kv projections, compressor when compress_ratio > 0, CSA indexer when ratio == 4, FlashMLA sparse decode kernel over window + selected tokens, grouped o_lora + o_proj).
- **Timing:** eager (`used_cuda_graph=False`).
- **Guessed:** all structure, from the DSV4 analogy; the dev runner (`collect_dsv41_module.py`, `dsv41_attention_runner.py`) has not been audited.
- **Result:** every component is measured 3-11x above the prediction, including a single fp8 linear (about 160 us for a GEMM that should take about 20 us). The timed region therefore likely includes host-side Python work, or a different measurement scope (`measurement_scope=local_compute`, `sample_count` 5-20) that the launch model does not represent. This is a structural unknown, not a lowering of the kernels.

## Merged parts

These sections were written per subgroup and merged into lower_sparse.py under '# ==== merged part: MSA / DSV4'. Their private helpers are prefixed (_geom_msa, _geom_dsv4).

### DeepSeek-V4 CSA/HCA attention modules (part_dsv4.py)

Tables: `dsv4_{csa,hca}_{context,generation}_module` (sglang 0.5.14/0.5.21 `compressed_flashmla`,
vllm 0.24/0.25/0.30 `FLASHMLA_SPARSE_DSV4`, trtllm 1.3.0rc29 `DeepseekV4TrtllmAttention`) and
`dsv4_hca_attn_module` (vllm 0.24/0.25).

**Row semantics** (the same in all three collectors, #1429). `num_heads` is the rank-LOCAL head count.
- Context rows: `isl` = new tokens per request, `step` = cached prefix.
- Generation rows: `isl=1`, `step` = past KV. The query sees step+1 tokens.

Sources: AIC `collector/sglang/collect_dsv4_attn.py:1237-1290,1515-1562`, `vllm/collect_dsv4_attn.py:454-560`,
`trtllm/collect_dsv4_attn.py:243-262,790-826`.

**Timing protocol.** Every timed call is `benchmark_with_power` with CUDA-graph replay, so every launch has graph=1.
- sglang: `allow_graph_fail=False` is asserted.
- vllm: `use_cuda_graph=True`. vLLM wraps `attention_impl` in `@eager_break_during_capture` (`attention.py:429`). Under the collector's plain `torch.cuda.graph` capture we assume it is captured anyway (unverified).
- trtllm: the helper default is graph.

Geometry comes from H.cfg(model):
- V4-Flash: D 4096, 64 heads, q_lora 1024, o_groups 8, index topk 512.
- V4-Pro: D 7168, 128 heads, q_lora 1536, o_groups 16, topk 1024.
- Shared: head_dim 512, o_lora 1024, index 64x128, SWA 128.

**Per-token attended lengths.** These are means over a request's query positions, using a 16-point midpoint rule over p = P+1..P+isl:
- SWA = min(128, p).
- CSA extra = min(topk, p//4).
- HCA extra = p//128.

### Common launch list (all engines, in order)
1. fp8 only: activation quant of x.
2. `wqkv_a` fused GEMM [T, q_lora+512, D]. Cited from SGLANG_OPT_FUSE_WQA_WKV=True (sglang environ.py:840) and vLLM `fused_wqa_wkv`.
3. q/kv rmsnorm.
4. fp8 only: quant.
5. `wq_b` [T, h*512, q_lora].
6. Fused q-norm+rope+SWA-cache insert (`deepseek_v4.py:489-526`, vLLM `_fused_qnorm_rope_kv_insert`).
7. Compressor: bf16 GEMM [T, 2*coff*512, D] with fp32 out, where coff=2 for ratio 4 and 1 for ratio 128 (`compressor.py:369-380`). Then one fused compress/norm/rope/quant/store launch.
8. CSA only, C4 indexer:
   - weights_proj [T, 64, D] (bf16).
   - Indexer compressor GEMM [T, 512, D] plus compress-store.
   - Indexer wq_b [T, 64*128, q_lora].
   - q rope+hadamard+fp8 quant.
   - Logits, which depend on engine and phase:
     - sglang (both phases) and all engines at decode: DeepGEMM `fp8_paged_mqa_logits`. Each token is a batch row, next_n=1, ctx = c4 length (`indexer.py:529-566`). The metadata launch is included.
     - vLLM/TRT prefill: `cp_gather_indexer_k_quant_cache` followed by ragged `fp8_mqa_logits`, with pairs = T x c4 length (`sparse_attn_indexer.py:192-241`).
   - Top-k radix per token row over the c4 length: `topk_transform_512[_v2]` and `top_k_per_row_{prefill,decode}`. The pass count is guessed.
9. Core sparse attention (see below).
10. Inverse rope on o.
11. fp8 only: group quant.
12. `wo_a` grouped einsum: batch = local groups, [T, 1024, h*512/g]. In fp8 this is `deep_gemm.fp8_einsum` (`deepseek_v4.py:1054-1075`).
13. fp8 only: quant.
14. `wo_b` [T, D, g*1024].

The GEMMs use the coarse `H.gemm` (guessed=1).

### Core attention, per (engine, phase)

**Decode, all engines; plus sglang 0.5.14 context** (SGLANG_OPT_FLASHMLA_SPARSE_PREFILL=False, environ.py:796).
- Kernel: FlashMLA SM90 sparse fp8 decode (MODEL1, 584 B/token), with the SWA main cache plus `extra_k_cache`. Each query token is a batch entry with s_q=1.
- Persistent: units = T x (h_q/64) x ceil(len/64). num_sm_parts = 132/(h_q/64) (FMLA `api/sparse_decode.h:62`, `splitkv_mla.cuh:770`).
- A combine launch follows.
- h_q is padded to 64 if local heads ≤ 64, else 128 (`deepseek_v4.py:957-961`; vLLM `flashmla.py:59-66`).

**sglang 0.5.21 context** (flag default True, environ.py:1578).
- Dequant-gather of the compressed and SWA tokens into a bf16 workspace.
- Combined indices.
- `flash_mla_sparse_fwd` with `topk_length`: iterates ceil(len/64) blocks (FMLA phase1.cuh:81). Grid = T x h_q/64.

**vLLM context** (`flashmla.py:237-347`).
- The same kernel set, chunked by PREFILL_CHUNK_SIZE = 4 requests (`attention.py:119`).
- Launches are replicated per chunk: ceil(bs/4) x 4 launches.

**TRT-LLM context** (`flash_mla.py:262-360`, Hopper `_forward_bf16`). Per 512-token chunk:
- `dequant_gather` builds a bf16 copy per query of all 128 SWA entries and of the padded compressed index width. The padded width is round128(topk) for CSA and round128(max c128) for HCA. Invalid indices are clamped and still gathered.
- Two `flash_mla_sparse_fwd` calls, without `topk_length`, so the full padded width is computed.
- A torch LSE merge of about 12 elementwise kernels, folded into one launch.
- An output copy.
- Chunks beyond 16 are folded into 16 equal launches (breadth cap, guessed).

**`dsv4_hca_attn_module` (vLLM).** `forward_mqa` only (AIC `vllm/collect_dsv4_attn.py:677-715`). `num_heads` is native here.
- isl>1 takes the vLLM chunked prefill path above.
- isl=1 takes the sparse fp8 decode plus combine.

### Guesses (guessed=1)
- All GEMM tiles and split-K.
- Elementwise grids.
- Top-k pass count.
- Combine grid.
- The FlashMLA D_QK=512 instantiation's work, taken equal to the 576 version's per-block structure.
- Multi-stream overlap is ignored, so launches are serial. sglang (bs ≤ 64 in capture mode) and vLLM overlap the indexer and compressor with wq_b on aux streams. This probably explains the decode ratios of about 0.5.
- Every TRT-LLM row is marked guessed: its GEMM/indexer kernels were not read.

### Self-check (prior theta, waves form): measured/predicted p10 / median / p90
| table | sglang 0.5.14 | sglang 0.5.21 | vllm 0.24/0.25/0.30 | trtllm rc29 |
|---|---|---|---|---|
| csa_context | 0.58/0.83/0.98 | 0.70/1.07/1.82 | 0.50/0.84/1.27 | 1.59/1.97/2.29 |
| hca_context | 0.56/0.83/1.04 | 0.72/1.20/2.33 | 0.51/0.85/0.99 | 1.33/1.80/2.79 |
| csa_generation | 0.46/0.64/0.89 | 0.52/0.70/1.18 | 0.43/0.51/0.83 | 1.01/1.19/1.74 |
| hca_generation | 0.46/0.64/0.83 | 0.59/0.87/1.57 | 0.45/0.56/0.86 | 1.67/1.97/3.85 |
| hca_attn (vllm) | | | 0.42/0.85/1.07 (0.24), 0.43/0.93/1.28 (0.25) | |

Every row has at least one launch and every numeric field is finite.

The first TRT context lowering (vLLM-like) came out at 4-5x. TRT is 5x slower than vLLM on identical shapes. The cause is the per-query gather, the unmasked full-width sparse_fwd and the 512-token chunk loop, which the lowering now models.

The residual TRT ratio of about 2x is unexplained. The TRT GEMM path and TRT indexer kernels were not read.

### MSA: MiniMax-M3 block-sparse attention (msa_context_module, msa_generation_module)

Geometry (model_configs/MiniMaxAI--MiniMax-M3_config.json): hidden 6144, 64 q / 4 kv heads, head_dim 128,
sparse_attention_config: block 128, 4 index heads x dim 128 (index value disabled on every sparse layer),
topk 16 blocks, init 0, local 1. So each query attends at most 16 x 128 = 2048 tokens.

Row semantics (AIC collect_msa_module.py, all three fws): `num_heads` = LOCAL q heads; kv heads = max(1, H/16)
(sglang:580, trtllm:448). Index heads: sglang max(1, 4//tp) (= kv heads), vLLM forces
sparse_num_index_heads = num_kv_heads (vllm:401-412), TRT-LLM keeps all 4 replicated (trtllm:430-436).
Context: isl = new tokens per request, step = prefix (kv length = step + isl). Generation: isl = 1,
step = kv length (L = step + 1 used). The timed call is the whole attention module: fused qkv+index projection,
fused per-head Gemma qk-norm + partial rope (+ cache insert), indexer, sparse attention, o_proj.

Timing protocol:
- sglang context: eager (AIC sglang:1037-1053 `use_cuda_graph=False`) -> graph=0.
- sglang generation: graph iff the batch is covered by the decode graph (AIC sglang:838-856). The data's
  kernel_source makes this exact: `_topk_radix` rows are bs 512-1024 (eager; graph capture pins
  max_seqlen_k = max_context_len -> > 4096 score blocks -> split variant, AIC sglang:859-897), `_topk_split`
  rows are bs <= 256 (graph).
- vLLM: CUDA graph mandatory (AIC vllm:800-817). TRT-LLM triton backend: graph (AIC trtllm:904).

### sglang (0.5.16, 0.5.21) and vLLM (0.24, 0.25, 0.30): Triton sparse path
Kernels per call (SGL = sglang@v0.5.16 python/sglang/kernels/ops/attention/minimax_sparse, VLLM =
vllm@v0.24.0 vllm/models/minimax_m3/common/ops):
1. [fp8_block gemm only] act quant; `qkv_index_proj` GEMM M=T, N=(H+2kvh)*128+(nidx+1)*128, K=6144
   (minimax_m3.py:523-560 / vLLM nvidia/model.py:176, fused [q|k|v|index_q|index_k]). Coarse H.gemm tiles (guessed).
2. fused qk-norm + rope (vLLM also inserts k/v/index-k into the paged caches, nvidia/model.py:210-230);
   sglang: separate `set_fused_kv_index_buffer` store (minimax_sparse_backend.py:283-291).
3. Context:
   - sglang only: 14 tiny eager metadata ops (cu_seqlens cat/cumsum/casts, get_cu_seqblocks,
     backend.py:299-366, utils.py:163-175; count guessed) + `torch.full` fills of the fp32 score
     [nidx, T, kv_blocks] and the topk index buffer (prefill/flash_with_topk_idx.py:480,535), + output contiguous copy.
   - index block score: grid (cdiv(isl,64), bs*nidx) (VLLM index_topk.py:678-680 BLOCK_SIZE_Q=64; SGL
     flash_with_topk_idx.py:487-491, BLOCK_SIZE_Q autotuned 64/128 -> 64 assumed). Per CTA: bf16 QK over its causal
     kv range (prefix + q-block end), block-max. FLOPs 2*128 per (q,k) pair per index head; skew = longest/mean range.
   - block top-k: grid (isl, bs, nidx) (SGL :542-543, VLLM :735-736), Triton bitonic over kv_blocks (ops guessed).
   - sparse GQA: grid (isl, kvh, bs) (SGL prefill/topk_sparse.py:305-312, VLLM sparse_attn.py:466-467), BLOCK_H =
     max(16, pow2(group)); per CTA attends min(16 blocks, causal blocks)*128 tokens; gathered K+V bytes
     (fp8 kv: 1 B/elem + dequant ops). Unique HBM capped by the per-request KV.
4. Generation:
   - decode index score split over kv chunks: grid (bs*NUM_KV_CHUNKS, 1), chunks = pow2floor(min(256, TG/bs)),
     TG = 4096 (SGL decode/flash_with_topk_idx.py:808-835), 512 (VLLM index_topk.py:812-824). 16-row padded MMA.
   - top-k: `_topk_split` = partial (bs, nidx, pow2floor(min(16, 64/(bs*nidx)))) + merge (bs, nidx)
     (SGL :967-1040; VLLM :862-890); `_topk_radix` = one JIT radix-select launch (SGL :959-962, grid guessed bs*nidx).
   - sparse GQA decode split-K over selected blocks: grid (bs*NTC, kvh), NTC = pow2floor(min(16, 256/(bs*kvh)))
     + merge grid (bs, H) (SGL decode/topk_sparse.py:335-406; VLLM sparse_attn.py:529-581).
5. [fp8] act quant; `o_proj` GEMM M=T, N=6144, K=H*128.
Guessed (guessed=1 on all): GEMM tiles/split-K, Triton autotune picks (num_warps -> occ 2-4), per-element op counts
of score/top-k kernels, 0.5.21 assumed structurally equal to 0.5.16 (its diff adds a Gluon prefill and fp8 attention
GEMM paths, 4k lines; not audited), vLLM 0.30 assumed equal to 0.24; index K cache taken as bf16 (vLLM may store it
fp8 when the KV cache is fp8, nvidia/model.py:204-208).

### TRT-LLM 1.3.0rc23 / rc29 "default": dense-masked torch reference
TRT = TensorRT-LLM@v1.3.0rc23 tensorrt_llm/_torch/attention_backend/sparse/minimax_m3/triton_backend.py (rc29 moved
to _torch/attention/backends/..., same function bodies). On SM90 the `default` kernel_source is the Python + Triton
reference (AIC trtllm:20-34, 765-776), which is NOT sparse in work: it gathers padded K/V/index-K
([bs, max_k, ...], :89-143, 3 gathers), then
- index attention chunked over q so the fp32 per-q K slab fits 512 MiB (:221, :266-292, :339-369): per chunk
  idx_k_padded.to(fp32) of the WHOLE padded cache, index_select per q, fp32 einsum (SGEMM, no TF32 assumed),
  scale, copy; then masked_fill, triton block-max, local/valid where's, torch.topk(16), scatter to block mask (:367-441);
- sparse GQA as dense masked attention over all max_k positions, chunked by the same 512 MiB budget (:235-264,
  :547-583): per chunk K and V .to(fp32) of the whole padded cache, index_select, fp32 einsum QK, scale, masked_fill,
  Triton masked softmax, fp32 einsum PV, keep-mul, copy; final cast.
Chunk counts (up to ~22k chunks for bs*isl = 64k) are represented by at most 16 launch frames per (row, kernel),
each carrying n/16 of the chunks' work (launch overhead of the remaining chunk launches is dropped; it is <1% where
chunks are many). Same projections as above (fp8_block -> fp8 GEMMs). Guessed: SGEMM vs TF32, op counts and fusion
of the torch mask ops. (Round 2: the earlier guess that rc29 decode may switch to triton_sparse_decode.py is dropped:
the audit found it unreachable from the triton backend.)

### Self-check (prior theta, form waves; measured/predicted p10 / median / p90)
| table | collection / kernel_source | n | p10 | p50 | p90 |
|---|---|---|---|---|---|
| context | sglang 0.5.16 prefill_triton_sparse | 26845 | 1.07 | 1.97 | 3.46 |
| context | sglang 0.5.21 prefill_triton_sparse | 33112 | 0.85 | 1.33 | 2.73 |
| context | trtllm rc23 default | 3388 | 0.66 | 0.89 | 1.53 |
| context | trtllm rc29 default | 2420 | 0.68 | 0.99 | 1.59 |
| context | vllm 0.24 / 0.25 / 0.30 | 7808/11268/4880 | 0.69-0.72 | 0.96-0.98 | 1.9-2.05 |
| generation | sglang 0.5.16 radix / split | 246 / 1231 | 0.90 / 0.76 | 1.34 / 0.96 | 2.54 / 1.16 |
| generation | sglang 0.5.21 radix / split | 304 / 1537 | 0.94 / 0.73 | 1.42 / 0.89 | 2.90 / 1.09 |
| generation | trtllm rc23 / rc29 | 2556 / 1820 | 0.92 / 0.95 | 1.15 / 1.20 | 1.65 / 2.01 |
| generation | vllm 0.24 / 0.30 | 5882 / 3680 | 0.51 / 0.52 | 0.73 / 0.75 | 1.01 / 1.03 |
Remaining structural gap: sglang 0.5.16 context at long prefix (step > 16k) runs ~3x the prediction; the index
score kernel there has only cdiv(isl,64)*bs*nidx CTAs scanning the full prefix through a paged (req_to_token)
indirect gather; per-CTA latency of that dependent gather is not modelled (dep=0). Not tuned.

## Self-check (no fit): measured/predicted at launch.PRIOR_MU, form waves

Every row of every table has at least one launch, and every numeric field is finite. Columns: table, then kernel_source|fw|op_name suffix, n, p10, p50, p90.

```
== dsa_context_module: rows=608784 launches=10984598 rows_without_launch=0 nonfinite=0 (6s)
FLASHMLA_SPARSE|vllm|                                         151212.0  0.56  1.27  2.06
FLASHMLA_SPARSE|vllm|_skip_indexer                             76488.0  0.50  1.30  2.08
FLASH_ATTN_MLA_SPARSE|vllm|                                   128988.0  0.46  0.86  1.11
FLASH_ATTN_MLA_SPARSE|vllm|_skip_indexer                       65376.0  0.41  0.76  0.92
default|trtllm|                                                19520.0  1.32  2.43  2.79
sglang_dsa_dense_mha_fa3|sglang|                               38736.0  0.64  1.56  3.12
sglang_dsa_dense_mha_fa3|sglang|_skip_indexer                  25774.0  0.71  1.90  5.29
sglang_dsa_indexer_flashmla_kv|sglang|                         29171.0  1.00  1.49  2.95
sglang_dsa_indexer_flashmla_sparse|sglang|                     29157.0  0.97  1.48  3.24
sglang_dsa_skip_indexer_flashmla_kv|sglang|_skip_indexer       22146.0  1.06  1.47  3.83
sglang_dsa_skip_indexer_flashmla_sparse|sglang|_skip_indexer   22216.0  0.87  1.46  4.23
== dsa_generation_module: rows=93726 launches=1856826 rows_without_launch=0 nonfinite=0 (1s)
FLASHMLA_SPARSE|vllm|                                     31227.0  0.36  0.54  1.06
FLASHMLA_SPARSE|vllm|_skip_indexer                        15771.0  0.36  0.56  1.23
FLASH_ATTN_MLA_SPARSE|vllm|                               13248.0  0.34  0.49  0.88
FLASH_ATTN_MLA_SPARSE|vllm|_skip_indexer                   6624.0  0.35  0.61  0.90
default|trtllm|                                           14720.0  1.04  1.29  2.05
sglang_dsa_indexer_fa3|sglang|                             3612.0  0.31  0.44  1.74
sglang_dsa_indexer_flashmla_kv|sglang|                     3612.0  0.30  0.40  1.08
sglang_dsa_skip_indexer_fa3|sglang|_skip_indexer           2456.0  0.29  0.51  0.86
sglang_dsa_skip_indexer_flashmla_kv|sglang|_skip_indexer   2456.0  0.29  0.42  1.01
== glm5_mqa_logits_module: rows=6051 launches=6051 rows_without_launch=0 nonfinite=0 (0s)
deep_gemm.fp8_mqa_logits|sglang  6051.0  0.87  0.99  1.26
== glm5_topk_module: rows=7214 launches=7214 rows_without_launch=0 nonfinite=0 (0s)
fast_topk_transform_fused|sglang  7214.0  0.72  1.41  2.32
== glm5_dsa_attn_module: rows=6051 launches=6051 rows_without_launch=0 nonfinite=0 (0s)
flash_mla_sparse_fwd|sglang  6051.0  1.34  1.42  1.52
== dsv4_paged_mqa_logits_module: rows=15960 launches=15960 rows_without_launch=0 nonfinite=0 (0s)
deep_gemm.fp8_paged_mqa_logits|sglang               6165.0  0.4  0.56  0.73
vllm.utils.deep_gemm.fp8_fp4_paged_mqa_logits|vllm  9795.0  0.4  0.56  0.97
== dsv4_csa_topk_calib: rows=6134 launches=6134 rows_without_launch=0 nonfinite=0 (0s)
topk_transform_v1|sglang  5750.0  0.61  1.30  2.75
topk_transform_v2|sglang   384.0  0.47  0.52  8.66
== msa_context_module: rows=89721 launches=2649380 rows_without_launch=0 nonfinite=0 (1s)
MiniMaxM3SparseTritonImpl|vllm               23956.0  0.71  0.97  2.00
default|trtllm                                5808.0  0.66  0.94  1.56
sglang_minimax_prefill_triton_sparse|sglang  59957.0  0.91  1.55  3.17
== msa_generation_module: rows=17256 launches=429661 rows_without_launch=0 nonfinite=0 (0s)
MiniMaxM3SparseTritonImpl|vllm                         9562.0  0.52  0.74  1.02
default|trtllm                                         4376.0  0.93  1.17  1.76
sglang_minimax_decode_triton_sparse_topk_radix|sglang   550.0  0.91  1.38  2.78
sglang_minimax_decode_triton_sparse_topk_split|sglang  2768.0  0.74  0.91  1.13
== dsv4_csa_context_module: rows=104326 launches=3957293 rows_without_launch=0 nonfinite=0 (1s)
DeepseekV4TrtllmAttention|trtllm   5840.0  1.59  1.97  2.29
FLASHMLA_SPARSE_DSV4|vllm         17510.0  0.49  0.83  1.28
compressed_flashmla|sglang        80976.0  0.61  0.88  1.53
== dsv4_csa_generation_module: rows=12576 launches=312900 rows_without_launch=0 nonfinite=0 (0s)
DeepseekV4TrtllmAttention|trtllm  1544.0  1.01  1.19  1.74
FLASHMLA_SPARSE_DSV4|vllm         4632.0  0.44  0.51  0.83
compressed_flashmla|sglang        6400.0  0.48  0.68  1.00
== dsv4_hca_context_module: rows=104736 launches=3045997 rows_without_launch=0 nonfinite=0 (1s)
DeepseekV4TrtllmAttention|trtllm   5840.0  1.33  1.80  2.79
FLASHMLA_SPARSE_DSV4|vllm         17520.0  0.49  0.85  0.99
compressed_flashmla|sglang        81376.0  0.64  0.89  1.87
== dsv4_hca_generation_module: rows=12576 launches=197732 rows_without_launch=0 nonfinite=0 (0s)
DeepseekV4TrtllmAttention|trtllm  1544.0  1.67  1.97  3.85
FLASHMLA_SPARSE_DSV4|vllm         4632.0  0.45  0.56  0.86
compressed_flashmla|sglang        6400.0  0.52  0.71  1.29
== dsv4_hca_attn_module: rows=5877 launches=251130 rows_without_launch=0 nonfinite=0 (0s)
FLASHMLA_SPARSE_DSV4|vllm  5877.0  0.43  0.89  1.2
```

dsv41 (DEV_TABLES, load_dev()): linear 4.05, engram 8.95, mhc 4.48, attention 2.9-11 (medians); see the dsv41 section.

## Round 1

There are no structural changes in this round, because time went to the MLA group (see LOWER_mla.md, Round 1). Leads, verified but not yet lowered:
- **SGLang 0.5.21 timing:** the 0.5.21 dsa/msa/dsv4 rows have collector_ref 5c0f54a (fetchable into aisim-src). Its `collect_mla_module.py` times the module eagerly: all `use_module_*` flags are False (:1481), timing is back-to-back with one sync, and prefix > 65536 is forced eager (:1517-1521). These rows are graph=0, as the breadth pass already has them. The legacy 0.5.14 collection has no ref.
- **Multi-stream overlap:** TRT-LLM's `maybe_execute_in_parallel` runs on aux streams only when `do_multi_stream()` is set (TensorRT-LLM@v1.3.0rc20 _torch/modules/multi_stream_utils.py:8-32,65-80). The DeepseekV3DecoderLayer collector never sets it, so serial launches are correct for TRT. sglang `alt_stream` overlap applies only under `get_is_capture_mode()`, which is graph capture (forward_mla.py:112,172). The DSV4/DSA decode rows that sglang times as graphs do overlap, and this is still unmodelled.

## Round 2 (audit FIX verdicts, audit/AUDIT_moe_sparse_comm.md; prior theta, form `waves`)

Source of every change: the audit entry's collector@commit and installed versions, re-read at those refs.
dsv41 rows are dropped by the runner (EXCLUDE). Nothing was fitted; no change was made to match the data.

### Structural changes

1. **SGLang DSA decode at bs 512/1024 is eager** (`dsa_module`): graph = bs <= 256. The collector mirrors
   sglang's decode graph coverage (`_generation_cuda_graph_enabled_for_tokens`,
   ai-dynamo/aiconfigurator@e23be5a79 collector/sglang/collect_mla_module.py:213-228, :2118-2120); max_bs is
   256 on H200 at tp_size < 4 (sglang@v0.5.14 server_args.py:3187-3196; v0.5.21
   arg_groups/memory_hook.py:140-158). Eager rows also get framework host ops for the module body
   (views/splits/rearrange, metadata getters, rope data_ptr guards, the torch.compile'd head-gate call:
   22 with the indexer, 8 skip-indexer), counted from forward_mla.py:150-300 and dsa_indexer.py:468-545,
   600-700, 1370-1560 at v0.5.14. The count is approximate, so these rows are guessed=1. The same body
   count is applied to the eager sglang context rows.
2. **SGLang DSA decode prefix = step** (was step-1). The collector decodes at position step
   (collect_mla_module.py:2096-2109).
3. **SGLang alt_stream overlap in graph-timed DSA decode.** This is the round-1 carry-over, and it uses the
   `stream` field. Under `model_capture_mode` two things go on stream 1:
   - q_b_proj (+ its act quant) runs on alt_stream (forward_mla.py:239-275);
   - inside the indexer, wk + k_norm + k hadamard + index-K store run on alt_stream
     (dsa_indexer.py:477-503, 519-528, 1383-1440; DUAL_STREAM_TOKEN_THRESHOLD 1024 at :99).

   Eager rows stay serial: the overlap requires capture mode.

   Limitation: the code joins the streams inside the module. The schema takes the max over whole-row stream
   sums, so the overlap is approximated.
4. **SGLang DSA context with prefix > 65536** runs `init_forward_metadata` inside every timed iteration
   (collect_mla_module.py@e23be5a79:1459-1469, 1828-1837; AISim@5c0f54a5:1517, 1888-1897). It is lowered as
   one tiny eager launch per GPU op of the extend branch, plus host ops, both counted from
   sglang@v0.5.14 dsa_backend.py:620-971:
   - GPU ops: 17 + 5*bs, plus get_mla_metadata for flashmla_kv;
   - host ops: 5 + bs (`.item()`, `tolist`, `sum`).

   See `_sgl_meta_launches` for the count. It applies to 26,214 context rows.
5. **vLLM 0.30 FLASH_ATTN_MLA_SPARSE is FA3**, lowered by the new `fa3_sparse_mla`. The kernel is FA3 varlen
   (vllm@v0.30.0 flashattn_mla_sparse.py:286-327, fa_version=3), lowered from
   vllm-project/flash-attention@506341a1 as follows:
   - **Call shape:** q = q_rope (d=64), q_v = q_nope (dv=512), one KV head, one query per "sequence", and a
     page table of top-k slots with page size 1.
   - **Tile:** 64x64 (hopper/tile_size.h:15-18).
   - **Paged KV:** page size 1 means paged-KV without TMA, so PackGQA is on (flash_api.cpp:464-480).
   - **Splits:** the static bound comes from num_splits_heuristic (heuristics.h:31-63) with
     total_mblocks = ceil(H/64), because varlen sets num_splits_dynamic_ptr (flash_api.cpp:1054-1060).
     The per-batch dynamic split comes from prepare_varlen_num_blocks (flash_prepare_scheduler.cu:143-163),
     and b > 992 forces one split.
   - **Extra launches:** the prepare kernel, plus the combine kernel when the row is split.

   The SGLang `*_fa3` decode impl uses the same kernel through sgl-kernel. That FA3 pin was not read, so
   those rows are guessed=1.
6. **vLLM top-k and index remap:**
   - Prefill uses `top_k_per_row_prefill`: one 512-thread CTA per row and a 2048-bin histogram
     (vllm csrc/libtorch_stable/sampler.cu; v0.24 :330-545, 728-750).
   - Decode uses `cooperative_topk` when rows <= 32 at v0.24 (sparse_attn_indexer.py:337-364) or rows <= 64
     at v0.30 (indexer_topk.py:208-236). On H200 the cluster is 8 CTAs when rows <= 8, otherwise 4
     (cooperative_topk.cu:94-100). Otherwise it uses persistent_topk -> FilteredTopK (topk.cu:36-44); that
     kernel's internals were not read, so those rows are guessed=1.
   - Added `triton_convert_req_index_to_global_index` (flashmla_sparse.py v0.24:610-672, v0.30:821-870).
   - Added `cp_gather_indexer_k_quant_cache` for prefill (sparse_attn_indexer.py v0.24:192-203,
     v0.30:523-531).
   - The fp8 KV gather+upconvert is un-guessed (flashmla_sparse.py v0.24:712-730, v0.30:1044).
7. **TRT-LLM DSA uses its own launches:**
   - Top-k is `indexer_topk_prefill/decode` (TensorRT-LLM@v1.3.0rc20 sparse/dsa.py:2073-2132, 2300-2345;
     rc23 :2539-2598, :2844). It is the same 512-thread, 2048-bin kernel (cpp/.../indexerTopK.cu:47, 707,
     1126-1140).
   - The attention kernel is flash_mla_sparse_fwd in both phases, and no fp8 dequant runs (all TRT rows are
     bf16 KV).
   - Added a q head-pad copy + output `.contiguous()` when H % 64 != 0 (modules/attention.py@rc20:2870-2917;
     rc29 sparse/dsa/module.py:545-573).
   - Added a `transform_local_topk_and_prepare_pool_view` launch. Its kernel body was not read, so it is
     guessed=1.
8. **DSV4 side streams:**
   - **vLLM (all phases):**
     - The compressor kv-score, indexer weights_proj and indexer compressor kv-score GEMMs go on aux streams
       1-3 when T <= 1024 (attention.py@v0.24.0:368-431; VLLM_MULTI_STREAM_GEMM_TOKEN_THRESHOLD = 1024).
     - The indexer goes on aux 0 and the compressor on aux 1 (:433-500).
     - At v0.25/v0.30 only the indexer input prep (wq_b + fused_indexer_q_rope_quant + compress) is on aux.
       Logits and top-k run on the default stream after the join (attention.py@v0.30.0:583-625).
   - **SGLang decode under capture with T <= 64:** the compressor goes on stream 2 and the indexer on
     stream 3 (deepseek_v4.py@v0.5.14:358-367, 555-610, 929-938).
   - **TRT-LLM:** serial (do_multi_stream unset).
9. **dsv4_csa_topk_calib, from the kernels:**
   - **v1:** CTA = SGL_TOPK threads at 0.5.14 (topk_v1.cuh:14-19) and 1024 at 0.5.21 (:26, 348). Occupancy
     is 3 at 512 threads and 2 at 1024.
   - **v2 at 0.5.14** (topk_v2.cuh:440-490, register.cuh:16-22) has three paths:
     - max_len <= 16384: short path, one 1024-thread CTA per row;
     - rows <= 15: fused cluster grid (rows, 8);
     - otherwise: plan, then a persistent 15x8-cluster stage 1, then a per-row stage 2.
   - **v2 at 0.5.21** was rewritten (cluster 16 for small batch, :764-790). It keeps the same three paths and
     is guessed=1.
10. **MSA projections per engine (`_projections`):**
    - sglang: qkv_proj + index_qkv_proj (minimax_m3.py@v0.5.16:523-565).
    - TRT rc23: qkv_proj + bf16 index_q_proj (4x128) + bf16 index_k_proj (128), plus separate q/k/index
      norms and two RoPE launches (modeling_minimaxm3.py@rc23:720-740).
    - TRT rc29: qkv_proj + bf16 index_qk_proj (5x128) and separate norm/rope (@rc29:1065-1090).
    - vLLM: unchanged (one fused GEMM).
11. **Citation-only fixes:** `_recite()` rewrites each launch's cite to the refs of its own collection:
    - FlashMLA: sgl df022eba / 3e18517f (`csrc/kernels/sm90`), vllm a6ec2ba7 / 0eee43b1, and "TRT-LLM
      vendored (pin not resolved)" for TRT.
    - DeepGEMM: sgl v0.1.3 / v0.2.0 (`sm90_*`, attention.hpp:150-151, 561-590); vLLM 891d57b4 / a6b593d2 /
      vllm-project e1f418c2.
    - sglang tag per collection, including the 0.5.21 moves (topk.cu -> kernels/aot, dequant_k_cache ->
      kernels/ops, jit_kernel -> kernels/jit).
    - vLLM and TRT tag per collection.
    - The producing collector commit per collection (COLLECTOR).
    - DSA launches on vLLM/TRT rows that cited sglang files now cite the engine's own files.
    - The malformed `SGL_BE+'@v0.5.21'` cite is fixed.
    - The rc29 triton_sparse_decode guess is dropped.

### Not done / unexplained

- **Line numbers carried from the first release.** These cites still use v0.24 or v0.5.14 line numbers for
  later releases, marked "lines not re-read" where they are known to differ:
  - vLLM 0.25/0.30 DSV4 attention.py and flashmla.py;
  - sglang 0.5.21 dsa_indexer.py and deepseek_v4.py;
  - TRT rc29 decode top-k call site (rc23 sparse MLA is in modules/mla.py:2980-3026, now cited).
- **TRT-LLM DSV4** (`DeepseekV4TrtllmAttention`) is not re-read: it is still sglang/vLLM structure,
  guessed=1, with ratios 1.2-2.0.
- **The MSA sglang eager host floor** is only partly modelled. The rows are graph=0, so there is a per-launch
  host cost, but there is no per-op Python count; ratios are 1.25-1.85.
- **Over-prediction with no source explanation yet:**
  - vLLM and SGLang flashmla_kv DSA decode, about 0.45-0.55;
  - dsv4_paged_mqa_logits, 0.56.
- **Under-prediction with no source explanation yet:**
  - TRT DSA context, 2.3x;
  - glm5_dsa_attn / glm5_topk, 1.4x.

### Before -> after, median measured/predicted per (table, kernel_source, collection)

| table / kernel_source / collection | n | before | after |
|---|---|---|---|
| dsa_context_module / FLASHMLA_SPARSE / vllm/0.24.0 | 33336 | 0.85 | 0.83 |
| dsa_context_module / FLASHMLA_SPARSE / vllm/0.30.0 | 194364 | 1.34 | 1.30 |
| dsa_context_module / FLASH_ATTN_MLA_SPARSE / vllm/0.30.0 | 194364 | 0.82 | 1.02 |
| dsa_context_module / default / trtllm/1.3.0rc20 | 7808 | 2.50 | 2.34 |
| dsa_context_module / default / trtllm/1.3.0rc23 | 3904 | 2.45 | 2.29 |
| dsa_context_module / default / trtllm/1.3.0rc29 | 7808 | 2.37 | 2.22 |
| dsa_context_module / sglang_dsa_dense_mha_fa3 / sglang/0.5.14 | 32280 | 1.91 | 1.13 |
| dsa_context_module / sglang_dsa_dense_mha_fa3 / sglang/0.5.21 | 32230 | 1.48 | 0.91 |
| dsa_context_module / sglang_dsa_indexer_flashmla_kv / sglang/0.5.14 | 13660 | 1.59 | 1.22 |
| dsa_context_module / sglang_dsa_indexer_flashmla_kv / sglang/0.5.21 | 15511 | 1.41 | 1.10 |
| dsa_context_module / sglang_dsa_indexer_flashmla_sparse / sglang/0.5.14 | 13660 | 1.58 | 1.18 |
| dsa_context_module / sglang_dsa_indexer_flashmla_sparse / sglang/0.5.21 | 15497 | 1.40 | 1.06 |
| dsa_context_module / sglang_dsa_skip_indexer_flashmla_kv / sglang/0.5.14 | 11125 | 1.78 | 1.33 |
| dsa_context_module / sglang_dsa_skip_indexer_flashmla_kv / sglang/0.5.21 | 11021 | 1.23 | 1.05 |
| dsa_context_module / sglang_dsa_skip_indexer_flashmla_sparse / sglang/0.5.14 | 11111 | 1.85 | 1.28 |
| dsa_context_module / sglang_dsa_skip_indexer_flashmla_sparse / sglang/0.5.21 | 11105 | 1.07 | 0.93 |
| dsa_generation_module / FLASHMLA_SPARSE / vllm/0.24.0 | 27126 | 0.58 | 0.57 |
| dsa_generation_module / FLASHMLA_SPARSE / vllm/0.30.0 | 19872 | 0.48 | 0.47 |
| dsa_generation_module / FLASH_ATTN_MLA_SPARSE / vllm/0.30.0 | 19872 | 0.51 | 0.60 |
| dsa_generation_module / default / trtllm/1.3.0rc20 | 5888 | 1.31 | 1.26 |
| dsa_generation_module / default / trtllm/1.3.0rc23 | 2944 | 1.31 | 1.25 |
| dsa_generation_module / default / trtllm/1.3.0rc29 | 5888 | 1.27 | 1.22 |
| dsa_generation_module / sglang_dsa_indexer_fa3 / sglang/0.5.14 | 1784 | 0.48 | 0.70 |
| dsa_generation_module / sglang_dsa_indexer_fa3 / sglang/0.5.21 | 1828 | 0.40 | 0.60 |
| dsa_generation_module / sglang_dsa_indexer_flashmla_kv / sglang/0.5.14 | 1784 | 0.43 | 0.51 |
| dsa_generation_module / sglang_dsa_indexer_flashmla_kv / sglang/0.5.21 | 1828 | 0.36 | 0.43 |
| dsa_generation_module / sglang_dsa_skip_indexer_fa3 / sglang/0.5.14 | 1224 | 0.52 | 0.67 |
| dsa_generation_module / sglang_dsa_skip_indexer_fa3 / sglang/0.5.21 | 1232 | 0.49 | 0.64 |
| dsa_generation_module / sglang_dsa_skip_indexer_flashmla_kv / sglang/0.5.14 | 1224 | 0.43 | 0.46 |
| dsa_generation_module / sglang_dsa_skip_indexer_flashmla_kv / sglang/0.5.21 | 1232 | 0.41 | 0.44 |
| dsv4_csa_context_module / DeepseekV4TrtllmAttention / trtllm/1.3.0rc29 | 5840 | 1.97 | 1.97 |
| dsv4_csa_context_module / FLASHMLA_SPARSE_DSV4 / vllm/0.24.0 | 5840 | 0.84 | 1.07 |
| dsv4_csa_context_module / FLASHMLA_SPARSE_DSV4 / vllm/0.25.0 | 5840 | 0.84 | 0.93 |
| dsv4_csa_context_module / FLASHMLA_SPARSE_DSV4 / vllm/0.30.0 | 5830 | 0.83 | 0.92 |
| dsv4_csa_context_module / compressed_flashmla / sglang/0.5.14 | 40592 | 0.83 | 0.83 |
| dsv4_csa_context_module / compressed_flashmla / sglang/0.5.21 | 40384 | 1.07 | 1.07 |
| dsv4_csa_generation_module / DeepseekV4TrtllmAttention / trtllm/1.3.0rc29 | 1544 | 1.19 | 1.19 |
| dsv4_csa_generation_module / FLASHMLA_SPARSE_DSV4 / vllm/0.24.0 | 1544 | 0.51 | 0.79 |
| dsv4_csa_generation_module / FLASHMLA_SPARSE_DSV4 / vllm/0.25.0 | 1544 | 0.51 | 0.73 |
| dsv4_csa_generation_module / FLASHMLA_SPARSE_DSV4 / vllm/0.30.0 | 1544 | 0.51 | 0.74 |
| dsv4_csa_generation_module / compressed_flashmla / sglang/0.5.14 | 3200 | 0.64 | 0.86 |
| dsv4_csa_generation_module / compressed_flashmla / sglang/0.5.21 | 3200 | 0.70 | 1.00 |
| dsv4_csa_topk_calib / topk_transform_v1 / sglang/0.5.14 | 3686 | 1.32 | 1.34 |
| dsv4_csa_topk_calib / topk_transform_v1 / sglang/0.5.21 | 2064 | 1.26 | 1.26 |
| dsv4_csa_topk_calib / topk_transform_v2 / sglang/0.5.14 | 244 | 0.66 | 1.26 |
| dsv4_csa_topk_calib / topk_transform_v2 / sglang/0.5.21 | 140 | 0.50 | 0.51 |
| dsv4_hca_attn_module / FLASHMLA_SPARSE_DSV4 / vllm/0.24.0 | 1959 | 0.85 | 0.85 |
| dsv4_hca_attn_module / FLASHMLA_SPARSE_DSV4 / vllm/0.25.0 | 3918 | 0.93 | 0.93 |
| dsv4_hca_context_module / DeepseekV4TrtllmAttention / trtllm/1.3.0rc29 | 5840 | 1.80 | 1.80 |
| dsv4_hca_context_module / FLASHMLA_SPARSE_DSV4 / vllm/0.24.0 | 5840 | 0.85 | 0.86 |
| dsv4_hca_context_module / FLASHMLA_SPARSE_DSV4 / vllm/0.25.0 | 5840 | 0.85 | 0.87 |
| dsv4_hca_context_module / FLASHMLA_SPARSE_DSV4 / vllm/0.30.0 | 5840 | 0.85 | 0.86 |
| dsv4_hca_context_module / compressed_flashmla / sglang/0.5.14 | 40592 | 0.83 | 0.83 |
| dsv4_hca_context_module / compressed_flashmla / sglang/0.5.21 | 40784 | 1.20 | 1.20 |
| dsv4_hca_generation_module / DeepseekV4TrtllmAttention / trtllm/1.3.0rc29 | 1544 | 1.97 | 1.97 |
| dsv4_hca_generation_module / FLASHMLA_SPARSE_DSV4 / vllm/0.24.0 | 1544 | 0.56 | 0.64 |
| dsv4_hca_generation_module / FLASHMLA_SPARSE_DSV4 / vllm/0.25.0 | 1544 | 0.56 | 0.64 |
| dsv4_hca_generation_module / FLASHMLA_SPARSE_DSV4 / vllm/0.30.0 | 1544 | 0.55 | 0.63 |
| dsv4_hca_generation_module / compressed_flashmla / sglang/0.5.14 | 3200 | 0.64 | 0.73 |
| dsv4_hca_generation_module / compressed_flashmla / sglang/0.5.21 | 3200 | 0.87 | 0.98 |
| dsv4_paged_mqa_logits_module / deep_gemm.fp8_paged_mqa_logits / sglang/0.5.14 | 2055 | 0.56 | 0.56 |
| dsv4_paged_mqa_logits_module / deep_gemm.fp8_paged_mqa_logits / sglang/0.5.21 | 4110 | 0.56 | 0.56 |
| dsv4_paged_mqa_logits_module / vllm.utils.deep_gemm.fp8_fp4_paged_mqa_logits / vllm/0.24.0 | 1959 | 0.54 | 0.54 |
| dsv4_paged_mqa_logits_module / vllm.utils.deep_gemm.fp8_fp4_paged_mqa_logits / vllm/0.25.0 | 3918 | 0.54 | 0.54 |
| dsv4_paged_mqa_logits_module / vllm.utils.deep_gemm.fp8_fp4_paged_mqa_logits / vllm/0.30.0 | 3918 | 0.57 | 0.57 |
| glm5_dsa_attn_module / flash_mla_sparse_fwd / sglang/0.5.14 | 3025 | 1.42 | 1.42 |
| glm5_dsa_attn_module / flash_mla_sparse_fwd / sglang/0.5.21 | 3026 | 1.42 | 1.42 |
| glm5_mqa_logits_module / deep_gemm.fp8_mqa_logits / sglang/0.5.14 | 3025 | 0.99 | 0.99 |
| glm5_mqa_logits_module / deep_gemm.fp8_mqa_logits / sglang/0.5.21 | 3026 | 0.98 | 0.98 |
| glm5_topk_module / fast_topk_transform_fused / sglang/0.5.14 | 3606 | 1.41 | 1.41 |
| glm5_topk_module / fast_topk_transform_fused / sglang/0.5.21 | 3608 | 1.41 | 1.41 |
| msa_context_module / MiniMaxM3SparseTritonImpl / vllm/0.24.0 | 7808 | 0.98 | 0.98 |
| msa_context_module / MiniMaxM3SparseTritonImpl / vllm/0.25.0 | 11268 | 0.96 | 0.96 |
| msa_context_module / MiniMaxM3SparseTritonImpl / vllm/0.30.0 | 4880 | 0.96 | 0.96 |
| msa_context_module / default / trtllm/1.3.0rc23 | 3388 | 0.89 | 0.80 |
| msa_context_module / default / trtllm/1.3.0rc29 | 2420 | 0.99 | 0.88 |
| msa_context_module / sglang_minimax_prefill_triton_sparse / sglang/0.5.16 | 26845 | 1.97 | 1.84 |
| msa_context_module / sglang_minimax_prefill_triton_sparse / sglang/0.5.21 | 33112 | 1.33 | 1.24 |
| msa_generation_module / MiniMaxM3SparseTritonImpl / vllm/0.24.0 | 5882 | 0.73 | 0.73 |
| msa_generation_module / MiniMaxM3SparseTritonImpl / vllm/0.30.0 | 3680 | 0.75 | 0.75 |
| msa_generation_module / default / trtllm/1.3.0rc23 | 2556 | 1.15 | 1.02 |
| msa_generation_module / default / trtllm/1.3.0rc29 | 1820 | 1.20 | 1.11 |
| msa_generation_module / sglang_minimax_decode_triton_sparse_topk_radix / sglang/0.5.16 | 246 | 1.34 | 1.25 |
| msa_generation_module / sglang_minimax_decode_triton_sparse_topk_radix / sglang/0.5.21 | 304 | 1.42 | 1.35 |
| msa_generation_module / sglang_minimax_decode_triton_sparse_topk_split / sglang/0.5.16 | 1231 | 0.96 | 0.84 |
| msa_generation_module / sglang_minimax_decode_triton_sparse_topk_split / sglang/0.5.21 | 1537 | 0.89 | 0.76 |

## Round 3 (source fixes; medians measured/predicted at the r2-light theta, form `waves`, all rows)

1. **FlashMLA sparse prefill** (`fmla_sparse_prefill`; vllm-project/FlashMLA@a6ec2ba7 `csrc/sm90/prefill/sparse/config.h:24-27`,
   `phase1.cuh:44-47,244-430`; identical up to namespace at @0eee43b1, sgl-project @df022eba, @3e18517f). What each CTA
   computes: 64 heads of one query token; per PAIR of 64-token top-k blocks WG0 computes S0 = Q K0^T over all 576 dims
   (9 k-tiles) and WG1 S1 = Q K1^T; each WG owns one dv/2 = 256 half of O and multiplies BOTH P blocks into it (local P
   from registers, remote P through sS0/sS1). So S is computed once per block, not twice: the FLOPs 2*64*k*(576+512) were
   right and stay. What was missing is the serial structure: the online softmax needs the peer's row max (wg0_bunch_0_ready
   / wg1_bunch_0_ready), WG0 then rescales its P and O (scale_rS, rescale_rO) and the P blocks are swapped (wg0_s0_ready /
   wg1_s1_ready); every gemm is waited before the softmax that consumes it. Encoded ilp 1 (explicit), u_cc 4 -> 13 per
   score (softmax 6, P rescale 1, O rescale 6), u_chain 2 per block (4 handoffs per pair). This answers item 3b: FA4
   (lower_attention, other fork) and FlashMLA sparse do not make opposite FLOP assumptions; FlashMLA's S is not duplicated.
2. **FlashMLA sparse fp8 decode** (`fmla_sparse_decode`; `csrc/sm90/decode/sparse_fp8/splitkv_mla.cuh:186-262` WG0,
   `:366-417` WG1, `:455-620` producer, `components/dequant.h`; same WG split at df022eba, 3e18517f, 0eee43b1):
   WG0 computes S over dqk, softmax, its dv/2 half of P V; WG1 only the other half (P via smem, sScale_and_sS_ready/_free),
   overlapping WG0's next QK^T -> ilp (dqk+512)/(dqk+256), u_chain 1 per block. The producer WG gathers each token with
   ld.global (index prefetched one block ahead; 2 K buffers hide the latency) and dequantises fp8 -> bf16 into smem
   (~2 ALU ops per element on the SM's shared pipes): u_cc += 2 * (64/(h_q/64 cluster CTAs)) * (dqk-64) per unit;
   softmax + O rescale 6 -> 8 per score.
3. **combine** (both decode paths): `csrc/smxx/decode/combine/combine.cu:55-135,192-203`, grid b x s_q x ceil(h_q/8),
   256 threads, one dependent O-partial load per split (u_gdep), early return for unsplit rows (:38-40).
4. **FA3 users**: `fa3_sparse_mla` (vLLM FLASH_ATTN_MLA_SPARSE, SGLang indexer_fa3; d64/dv512 LargeHeadDimV, vllm-fa@803020a8
   `mainloop_fwd_sm90_tma_gmma_ws.hpp:89,99-103,1120-1132,1343-1395,1452-1530`, `flash_fwd_kernel_sm90.h:437-450`): ilp
   1088/832, u_chain 1 per block. `fa3_dense_causal` (kBlockM 128 -> 2 consumer WGs, `:92,127,367-371`): ilp 2.
5. Not lowered, checked: split-KV scheduler metadata stays where round 2 put it; the top-k index gather is the producer
   stream's (hidden by double buffering), so no u_gdep is added to the consumer path.

| (table, kernel_source) | before | after |
|---|---|---|
| glm5_dsa_attn_module / flash_mla_sparse_fwd | 1.393 | 1.116 (p10/p90 1.06/1.20) |
| dsa_context_module / FLASHMLA_SPARSE | 1.275 | 1.168 |
| dsa_context_module / FLASH_ATTN_MLA_SPARSE | 1.047 | 1.092 |
| dsa_context_module / default (TRT, FlashMLA stand-in) | 2.300 | 2.037 |
| dsa_context_module / sglang_dsa_skip_indexer_flashmla_sparse | 0.955 | 0.867 |
| dsa_generation_module / FLASHMLA_SPARSE | 0.795 | 0.806 |
| dsa_generation_module / sglang_dsa_indexer_flashmla_kv | 0.852 | 0.916 |
| dsa_generation_module / sglang_dsa_skip_indexer_flashmla_kv | 0.864 | 0.935 |
| dsa_generation_module / default (TRT) | 1.576 | 1.473 |
| dsv4_hca_attn_module / FLASHMLA_SPARSE_DSV4 | 1.021 | 0.981 |
| other dsv4 families | | within 0.02 |

Self-check: every row has a launch, all fields finite (medians.py problems = []).
Unexplained: the glm5 sparse prefill residual (1.12, flat) remains after the serial structure; TRT DSA/DSV4 rows
(1.5-3x) are priced with FlashMLA as a stand-in for TRT's own kernels and stay unexplained; vLLM FLASHMLA_SPARSE decode
(0.81) is over-predicted at this theta.

## Round 3, continued (r3b theta, form `waves`, runner sample `--per-family 300 --only sparse`)

Worked in error-budget order (share = family `in` / sum over all 179 families in
`results/breadth-h200_sxm-r3b.json`; sparse = 28%). Every change below replaces a guessed structure with the one in
the source at the version that ran (repo@ref per item; the same strings are in the launch `cite` fields).

### Structural changes

1. **Paged MQA logits** (`mqa_logits_paged`, `dsv4_paged_mqa`; sglang `deep_gemm.fp8_paged_mqa_logits`, vLLM
   `fp8_fp4_paged_mqa_logits`). sgl-project/DeepGEMM@v0.1.3 `csrc/apis/attention.hpp` (split_kv 256),
   `csrc/jit_kernels/impls/smxx_fp8_fp4_paged_mqa_logits.hpp` (grid = num_sms, 4 math warpgroups),
   `deep_gemm/include/deep_gemm/impls/sm90_fp8_paged_mqa_logits.cuh:29,143-330`,
   `scheduler/paged_mqa_logits.cuh:42-118,215-233` (balanced task scheduler over (row, 256-token block)). The kernel
   is persistent: one unit per CTA (`persistent_per_cta`, units = min(tasks, 132), per-unit work = tasks/units,
   skew for the last round), not one unit per task (that charged c_cta per task). Tasks per row use the C4 compressed
   length (`paged_c4_tasks`: sum_j ceil(max(j//4,1)/256)). Per task: wgmma 2*nh*hd*256*next_n fp8, CUDA-core
   256*next_n*nh*3 (relu*weight reduce) + scale load, ilp 4 (4 WGs), u_chain 3 (TMA wait, MMA wait, reduce). KV
   block bytes are L2 traffic; unique KV, logits and Q are HBM. 891d57b4 is identical; a6b593d2 /
   vllm-project/DeepGEMM@e1f418c2 add multicast only for next_n = 4 (not in the sample).
2. **DSV4 top-k v1** (`topk_v1_dsv4`): sglang@v0.5.14 `python/sglang/jit_kernel/csrc/deepseek_v4/topk_v1.cuh:73-263,336`,
   sglang@v0.5.21 `python/sglang/kernels/jit/csrc/deepseek_v4/topk_v1.cuh:26,84-240,348`. One CTA per row (block
   512 Flash / 1024 Pro at 0.5.14, 1024 at 0.5.21). Rows of length <= K are a copy (u_gdep 1). Longer rows run the
   radix passes, each a dependent global read of the row plus a histogram/scan barrier chain: u_gdep 2*it + 4*refine
   + 1 and u_chain it + 4*refine + 40 (flat), with it = ceil(L/threads). Row lengths are the C4 lengths
   (`c4_row_stats`). The skew comes from the longest row.
3. **GLM-5 / DSA fast_topk** (`glm5_topk`): sglang@v0.5.14 `sgl-kernel/csrc/elementwise/topk.cu:23-24,38,65,90-252,300-350`
   (TopK 2048, 1024 threads, 4096-entry refine buffer). Same radix frame as item 2, with ratio 1 and K 2048.
4. **DSV4 top-k v2, rows <= 16384** (`register.cuh`): sglang@v0.5.14
   `sgl_kernel/deepseek_v4/topk/register.cuh:39-299`. One RegisterTopK CTA per row (occ 2, `topk_v2.cuh:61`
   launch_bounds(1024,2)). At 0.5.14 the flat-tie path (:156,276-293) is O(n^2) in the tied candidates: tie_cc =
   n^2*10, tie_chain = n/32*5, with n = min(L,1024). The measured ~82 us is flat in length and batch, as this predicts.
   0.5.21 v2 was not read (guessed=1).
5. **TRT-LLM DeepSeek-V4 attention** (`_trt_dsv4`, replaces the FlashMLA stand-in for all four TRT DSV4 tables):
   TensorRT-LLM@v1.3.0rc29 `_torch/attention/backends/sparse/deepseek_v4/{module,flash_mla,compressor,indexer}.py`.
   This is the full launch list: projections (fp8 1x128 quant + GEMM), compressor bf16 GEMM + reduction + the
   footer-scale torch postprocess (`compressor.py:365-427`; used because Hopper serves `use_fp8_ds_mla`,
   `backend.py:176-177`), the CSA indexer (`wq_b`, weights_proj, compressor N 512, paged/ragged logits, top-k), rope,
   and the Hopper bf16 path `_forward_bf16` (`flash_mla.py:173-235,313-348`; per 512-token chunk, a SWA pool and a
   compressed pool, each `dequant_gather` + `flash_mla_sparse_fwd`, then an fp32 merge). CSA decode uses
   `flash_mla_with_kvcache` sparse decode. The output is o_a bf16 bmm + o_b fp8. The collector captures a CUDA graph
   (aisim collector@3c6b058f `collector/trtllm/collect_dsv4_attn.py:911-917`, allow_graph_fail=False), so graph=1.
6. **TRT DSA** (`dsa_module`, TRT rows): TensorRT-LLM@v1.3.0rc20 `_torch/attention_backend/sparse/dsa.py`
   (rc29 `sparse/dsa/indexer.py`).
   - The indexer K side is an fp32 cast, one fused TF32 `wk|weights_proj` linear and a bf16 cast (`:2426-2484`).
   - Rows with max kv_len <= index_topk skip scoring and top-k (`:1040-1056`).
   - rc20/rc23 context adds `smxx_clean_logits`: fp8_mqa_logits keeps its pybind default clean_logits=True, while
     rc29 passes False (`indexer.py:1602,1641`).
   - Prefill top-k is `indexer_topk_prefill` (`:2073-2132`). Decode top-k is `indexer_topk_decode`
     (`indexerTopK.cu:775-980`): blocks per row from the column count, plus a merge launch when it uses more than one
     block.
   - New launches: latent_cache_concat and q concat.

### Before -> after, median measured/predicted (p10-p90) and median |err|, r3b theta

| family | before | after |
|---|---|---|
| dsv4_paged_mqa / sglang deep_gemm | 0.58 (0.42-0.90) 0.719 | 0.94 (0.81-1.15) 0.100 |
| dsv4_hca_gen / TRT | 3.03 (2.45-3.98) 0.670 | 0.64 (0.60-0.71) 0.557 |
| dsv4_paged_mqa / vLLM fp8_fp4 | 0.61 (0.38-1.20) 0.640 | 1.10 (0.86-1.21) 0.116 |
| dsv4_topk / v1 | 2.00 (0.90-3.89) 0.510 | 0.93 (0.63-1.53) 0.263 |
| dsv4_csa_ctx / TRT | 2.02 (1.78-2.29) 0.506 | 1.07 (0.81-1.31) 0.135 |
| dsa_ctx / TRT default | 1.91 (1.39-2.14) 0.476 | 1.74 (1.31-1.93) 0.427 |
| glm5_topk | 1.81 (1.11-3.17) 0.460 | 1.21 (0.75-1.72) 0.252 |
| dsv4_hca_ctx / TRT | 1.83 (1.57-2.47) 0.453 | 0.75 (0.56-1.15) 0.356 |
| dsv4_csa_gen / TRT | 1.80 (1.49-2.15) 0.446 | 0.79 (0.72-1.04) 0.263 |
| dsa_gen / TRT default | 1.41 (1.19-1.87) 0.294 | 1.39 (1.26-1.77) 0.280 |
| dsv4_topk / v2 | 1.00 (0.78-17.3) 0.280 | 1.28 (0.73-1.94) 0.352 |
| dsa_gen / FLASHMLA_SPARSE (vLLM) | 0.80 (0.58-1.16) 0.254 | 0.82 (0.59-1.17) 0.217 |
| dsa_gen / FLASH_ATTN_MLA_SPARSE | 0.84 (0.66-1.08) 0.206 | 0.87 (0.68-1.12) 0.177 |

The other 29 sparse families are unchanged (within 0.005). The sum of the per-family median |err| goes from 11.21
to 8.79 over 42 families, and the median across families from 0.201 to 0.176.

### Not done / unexplained

- **TRT DSV4 generation (0.64, flat).** About 110 launches, most of them tiny eager torch ops replayed in the graph
  (35 in the compressor footer postprocess, 25 + 10 in the merge). The op counts are a by-hand reading of the source
  (guessed=1; my count of the footer is about 50). At the r3b theta each launch costs t_launch + c_cta = 3.3 us,
  while the measured 231 us / 110 launches is <= 2.1 us per launch. This is a per-node cost for graph replay, which
  the theta has to carry, not a missing structure.
- **TRT DSA context 1.74, generation 1.39.** TRT's FlashMLA pins differ (1408756a for rc20/rc23, 15f13e50 for rc29).
  The sparse prefill per 64-head block per token is about 2.3x the vLLM rate on the same shape. Not explained.
- **dsv4_topk v2:** the spread shrank (p90 17.3 -> 1.94), but the median moved to 1.28. 0.5.21 v2 was not read.
- **Radix loops:** the lowering assumes one dependent load per loop iteration (no unrolling across iterations).
- **TRT chunk groups** are capped at 64 per row (`TRT_V4_CAP`).
- **Not yet examined:** msa sglang prefill (> 65536-token steps 3.8x under-predicted; index_block_score dominates),
  dense_mha_fa3 (eager; the bs=1 rows are 1.5x), vLLM FLASHMLA_SPARSE context spread, msa TRT context, and
  compressed_flashmla generation (1.37).

### Light joint refit r3s (`run_breadth.py --per-family 300 --forms waves --folds 3 --starts 3 --jobs 3 --init r3b`)

Median |err| per group, in-sample / S2 (summarize.py on `results/breadth-h200_sxm-r3b.json` and `-r3s.json`):

| group | r3b in / S2 | r3s in / S2 |
|---|---|---|
| sparse | 0.201 / 0.222 (28.0% of budget) | 0.174 / 0.184 (23.8%) |
| all families | 0.166 / 0.178 | 0.170 / 0.179 |

The r3s sample also contains concurrent edits by other agents to lower_moe/lower_linear/lower_comm_misc. comm_misc
went from 0.113 to 0.139 in-sample, and comm_bw_sm moved from 382 to 21.9 GB/s. That change is not from this file.
At r3s, lat rose to 235 ns, t_chain fell to 117 ns and c_cta fell to 0.97 us.

## Round 3, pass 2 (r3b theta, frozen snapshot, no refit)

All numbers come from one frozen copy of the evaluator, which includes the timing-protocol harness (`tm`/`rep_k`/`py_ops`). The copy is at
`~/.cache/blis-invariance/scratch-sparse-r4/snap`. Only this file's lowering changed between before and after.

### Structural changes (repo@ref cited in each launch's `cite`)

1. **sglang MHA_ONE_SHOT (dense_mha_fa3)**, `SGL@v0.5.14 .../attention_forward_methods/forward_mha.py`:
   - kv_a_layernorm (:232), q_pe write-back (:254-255) and set_mla_kv_buffer (:257) are separate launches.
   - prefix > 0 re-reads the whole latent cache (:258-279). fp8: `dequantize_k_cache_paged` (656 -> 1152 B/token)
     plus a `.contiguous()`. bf16: `fetch_mha_one_shot_kv_indices` (3 small ops + a Triton kernel) plus
     `get_mla_kv_buffer`.
   - `_concat_and_cast_mha_k` (:530-570) takes two slice copies when nope is not a power of 2 (GLM-5, nope 192).
2. **sglang DSA indexer** (`dsa/dsa_indexer.py`):
   - `_get_k_bf16` / `_get_q_k_bf16` run k_norm, rotary and rotate_activation as separate launches (:562-579).
   - Extend with max kv_len <= index_topk takes `_forward_cuda_k_only`, with dummy logits and topk_transform
     (:1393-1414, :1007-1020).
   - The full extend path adds: the fp8 x -> bf16 for the gate (:1490-1505), the compiled head-gate pointwise
     (:455-462), `topk_result` fill (:846), the GetKAndS index-K gather (`memory_pool.py:2624-2652`) and the
     result copy (:904).
3. **sglang DSA forward_extend MLA path** (`dsa_backend.py`):
   - `concat_mla_absorb_q_general` (:1661,1685).
   - Top-k transform (:1620-1640, :2488-2503): RAGGED = mask/add/where; PAGED = transform_index_page_table_prefill.
   - RAGGED with a prefix dequantizes every request's kv (:1666-1672).
   - Heads are padded to 64 (:1938-1949).
   - The generic sglang-extend dequant is removed: it was double-counted.
4. **TRT DSA**: `flash_mla_sparse_fwd` is called without `topk_length` (rc20 `modules/attention.py:2904`, rc29
   `sparse/dsa/module.py:561-563`), so every query loops topk/64 blocks.
5. **vLLM DSA**:
   - wk and weights_proj are one GEMM with N = 128 + 64 (`v0.24.0 deepseek_v2.py:636-642`).
   - fp8 with fewer than 32 heads runs the fp8 decode kernel as a mixed batch, with no upconvert
     (`flashmla_sparse.py:52-63,515-520`).
   - The prefill kernel loops ceil(topk_length/64), because vLLM passes valid counts (`:618-633,845-851`;
     FlashMLA@a6ec2ba7 `phase1.cuh:80-81`).
   - 0.30 with prefill_max_seq_len <= topk and query length > 1 runs dense MHA through MLA-common `forward_mha`,
     with context chunks and merge (`sparse_mla_attention.py:130-138,405-421`; `mla_attention.py:1186-1211,3141-3260`).
     The indexer still runs, because its early return needs a non-capturing stream (`sparse_attn_indexer.py:457-472`).
6. **FlashMLA sparse fp8 decode CUDA-core recount** (a6ec2ba7 `splitkv_mla.cuh:32-85,380-396`, `dequant.h`):
   - The per-score count is 6 plus an O rescale of 8, giving 14 (was 8).
   - Dequant is 2.5 per element (was 2).
   - Prefill (13 per score) re-checked: 13.75.
7. **MiniMax-M3 sglang prefill** (`v0.5.16 .../minimax_sparse/prefill/flash_with_topk_idx.py`, `topk_sparse.py`):
   - Score kernel: 2 dependent loads per 128-key trip (:186-201). BK = 64 configs fail the static_assert (:118).
   - Block top-k: a bitonic sort per BK trip, 27 barrier rounds at BK = 64 (:276-292,350-397). BK = 64 is assumed,
     because the autotune key fixes the config at the first, smallest shape (guessed).
   - Sparse GQA: 3 dependent loads per selected block (:181-230).
   - 0.5.16 metadata is 17 ops (`backend.py:299-311`, `common/utils.py:163-184`). 0.5.21 caches it per forward
     (`v0.5.21 backend.py:1439-1469`). The spurious output copy is removed.
8. **sglang DSV4 compressor** (`dsv4/compressor.py:147-196`): forward_compress is 3 launches, 4 for the indexer
   compressor (with rotate).

### Not changed (source contradicts the request, or not resolvable)

- **vLLM DSA context timing mode.** It stays graph. The collector commit that produced the data (AUDIT: aisimulate@fe0102c,
  @7716512) passes `use_cuda_graph=True`. An older aiconfigurator commit (d5bad971c:974) ran DSA context eagerly,
  but it did not produce these rows.
- **TRT FlashMLA gap (flat 1.75 context, 1.36 generation).**
  - The kernel is the same: `csrc/sm90` is identical between 15f13e50 and a6ec2ba7, and 1408756a differs only in its
    epilogue.
  - Build flags are equivalent: TRT uses -O3 --use_fast_math, vLLM omits fast-math.
  - The call differences (no topk_length, prefill kernel at generation, head padding) are lowered and do not move the
    residual. The rows already have kv >= topk.
  - The sglang standalone call of the same kernel is priced at 1.01, so the remaining factor is in the TRT call
    context. Candidates are the gather from the layer-interleaved whole pool (TLB reach) and the cubin
    (no TRT wheel locally).
- **MSA sglang at > 64k prefix (3.6x).** The score kernel's 2 CTAs walk 8192 trips at about 2.4 us each. Those are
  dependent HBM-miss gathers over a 256 MB pool. The single `lat` coefficient (124 ns, fit on L2-resident chains)
  cannot price this without a new coefficient (amendment 8).
- **DSV4 top-k v2 0.5.14 flat (1.84).** The tie path (`register.cuh:270-293`) is O(ties²) with ties = min(num_equal,
  kMaxTies). My count gives about 25 us against 82 us measured. The 0.5.21 rows are now floor-bound (see below).
- **compressed_flashmla generation (1.36).** No new launches exist at 0.5.21 for sm90 DSV4. The remaining gap
  probably lies in the pinned kernels (not read).

### Evaluator finding (not in this file)

The graph-replay floor in `launch._combine` is t_drv / rep_k, with t_drv = t_host - t_pyop = 21 us. The data refutes
it: a single-op graph replays every 4.1 us (vLLM fp8_fp4_paged_mqa_logits, 10% quantile), and a 4-op graph replays in
11 us (DSV4 v2 top_last). That floor puts vLLM paged at 0.52 and v2 top_last at 0.52.

### Before -> after (r3b theta, median measured/predicted (p10-p90), median |err|)

| family | before | after |
|---|---|---|
| dsa_ctx sglang dense_mha_fa3 | 1.84 (0.78-3.67) 0.479 | 1.31 (0.74-2.61) 0.331 |
| dsa_ctx vLLM FLASHMLA_SPARSE | 0.96 (0.49-1.57) 0.356 | 1.10 (0.74-1.38) 0.150 |
| dsa_ctx sglang indexer flashmla_kv | 1.50 (1.03-2.86) 0.350 | 1.25 (0.91-2.20) 0.253 |
| dsa_ctx sglang indexer flashmla_sparse | 1.42 (0.94-2.65) 0.339 | 1.17 (0.81-1.87) 0.244 |
| dsa_ctx sglang skip flashmla_kv | 1.24 (0.96-2.49) 0.254 | 1.11 (0.89-1.94) 0.180 |
| dsa_ctx sglang skip flashmla_sparse | 1.11 (0.78-2.27) 0.289 | 1.01 (0.71-1.77) 0.312 |
| dsa_gen vLLM FLASHMLA_SPARSE | 0.82 (0.59-1.17) 0.217 | 0.92 (0.70-1.17) 0.146 |
| dsa_gen vLLM FLASH_ATTN_MLA_SPARSE | 0.87 (0.68-1.12) 0.177 | 0.90 (0.73-1.15) 0.151 |
| msa_ctx sglang prefill | 1.27 (0.83-4.01) 0.266 | 1.62 (1.07-3.53) 0.384 |
| dsv4 csa_gen compressed_flashmla | 1.37 (0.91-2.35) 0.274 | 1.36 (0.87-2.35) 0.289 |
| dsv4 csa/hca ctx compressed_flashmla | 1.04 / 0.98, err 0.171 / 0.174 | 1.00 / 0.95, err 0.202 / 0.182 |
| dsa default TRT ctx / gen | 1.74 / 1.39 | 1.74 / 1.39 (unchanged) |

The sum of per-family median |err| over the 42 sparse families goes from 10.23 to 9.72. The MSA sglang regression
comes from removing host work that 0.5.21 provably does not do: the measured small-step time (465 us for 13
launches) is host time the model lacks, most likely the Triton launch path, which is not lowered.

## Round 3, pass 2 at r3g theta (fresh snapshot at f2100acf0, graph replay = t_drv per replay + t_launch per node)

Lowering "before" is lower_sparse.py at b651db9b0. "After" is the current file, which is unchanged since pass 2.
Values are median measured/predicted (p10-p90) and median |err|.

| family | before | after |
|---|---|---|
| dsa_ctx vLLM FLASHMLA_SPARSE | 0.96 (0.49-1.56) 0.353 | 1.09 (0.75-1.38) 0.152 |
| dsa_gen vLLM FLASHMLA_SPARSE | 0.82 (0.59-1.17) 0.220 | 0.92 (0.71-1.17) 0.143 |
| dsa_ctx sglang indexer flashmla_kv | 1.26 (0.99-2.26) 0.232 | 1.07 (0.88-2.00) 0.130 |
| dsa_ctx sglang indexer flashmla_sparse | 1.15 (0.88-1.75) 0.192 | 0.98 (0.76-1.38) 0.193 |
| dsa_ctx sglang skip flashmla_kv | 1.17 (0.81-1.89) 0.206 | 1.04 (0.78-1.64) 0.178 |
| dsa_ctx sglang skip flashmla_sparse | 0.94 (0.72-1.64) 0.248 | 0.80 (0.66-1.49) 0.290 |
| dsa_ctx sglang dense_mha_fa3 | 1.09 (0.72-2.68) 0.270 | 0.91 (0.65-1.99) 0.268 |
| msa_ctx sglang prefill | 1.24 (0.83-3.80) 0.268 | 1.57 (1.04-3.14) 0.364 |
| dsv4 csa_gen compressed_flashmla | 1.37 (0.90-2.37) 0.280 | 1.37 (0.86-2.36) 0.293 |
| dsv4_paged_mqa vLLM / sglang | 1.04 (0.84-1.16) / 0.92 (0.83-1.10) | unchanged |
| dsv4_topk v2 (top_last / flat) | 0.75 / 1.77 | unchanged |
| dsa default TRT ctx / gen | 1.75 / 1.41 | 1.75 / 1.41 |

The sum of per-family median |err| over the 42 sparse families goes from 8.53 to 8.33.

### TLB-reach hypothesis for MSA beyond a 64k prefix: tested, not supported -> no amendment-8 case

The test bins the residual by KV tokens gathered (bs * kv_len) at r3g theta, the same binning for every family.
- **FlashMLA sparse gathers show no knee.**
  - glm5 standalone `flash_mla_sparse_fwd`: 1.00-1.03 from 2^12 to more than 2^24 tokens (656/1152 B per token,
    which is over 10 GB of footprint).
  - vLLM DSA generation: 0.87-1.09 over the same range.
  - sglang flashmla_kv generation: 0.91-1.01.
- **The paged MQA logits gather shows no knee:** 1.05 -> 0.89 over 2^12-2^21.
- **DSV4 FlashMLA decode** drifts mildly (CSA 1.15 -> 1.40, HCA 1.14 -> 0.76). The drifts run in opposite
  directions, which is not a footprint knee.
- **MSA prefill rises with footprint** (1.27 at 2^12-14 tokens to 2.1 above 2^24) **and more steeply as the score
  kernel's CTA count falls**:

| footprint (tokens) | 8 CTAs or fewer | 9 to 64 CTAs | more than 64 CTAs |
|---|---|---|---|
| 2^16 or fewer | 1.58 | 1.43 | 1.22 |
| 2^16 to 2^20 | 2.81 | 1.76 | 1.45 |
| above 2^20 | 3.35 | 3.16 | 1.65 |

  That pattern belongs to a per-CTA serial chain: each trip loads the slot ids and then makes a dependent `tl.load`
  K gather (`flash_with_topk_idx.py:186-201`). It is not a chip-wide TLB effect. Whether Triton's pipeliner overlaps
  the indirect load across `num_stages` is the open question; the compiler is at triton v3.7.1.
- **The TLB-reach figure itself could not be sourced.** arXiv 2402.13499 (v1) and 2501.12084 (v2) report no Hopper
  TLB measurements; 2402.13499 only mentions warming the TLB.
- **Verdict:** a footprint-only page-walk term fails the two-family criterion. MSA stays unexplained, as the serial
  gather chain in a Triton loop.

### TRT FlashMLA gap: the all-layer-pool hypothesis, lowered from source

- **Pool layout** (TensorRT-LLM@v1.3.0rc29):
  - The pool is [num_blocks, num_layers, 1, tokens_per_block, head_dim], viewed as rows of head_dim
    (`sparse/dsa/metadata.py:1195-1225`).
  - `convert_req_index_to_global` maps an index to (block * num_layers + layer) * tpb + pos, using
    `get_primary_pool_page_index_params` = (num_local_layers, layer) (`dsa/cache_manager.py:223-225`;
    `dsa/indexer.py:225-260`).
  - In serving, consecutive 64-token blocks of one layer would therefore sit num_layers * 72 KB apart.
- **The collector removes the effect.** It builds the cache manager with `num_layers=1`, `tokens_per_block=64` and
  `max_tokens = bs * roundup(max_seq, 64)` (aisimulate@3c6b058f `collector/trtllm/collect_mla_module.py:570,679,696,713`).
  The pool is then exactly the batch's KV and contiguous per block, the same footprint as vLLM's.
- **No extra gather or copy kernel** in the timed region beyond those already lowered: convert_req_index_to_global,
  the head-pad copy and the output `.contiguous()`.
- **Verdict:** the source settles it against the hypothesis for this data.
  - The remaining factor of 1.75 is flat across isl 1-32k and heads 1-128.
  - The same kernel source (15f13e50 = a6ec2ba7 `csrc/sm90`) is priced at 1.01 through sglang and 1.09 through vLLM.
  - It needs the rc29 cubin and per-kernel times; the module-level split is not observable from these rows.

## Round 3, pass 2 follow-up (r3g theta, fresh snapshot at f2100acf0)

### MSA score kernel as a per-CTA dependent-load chain

Source: sglang@v0.5.21 `python/sglang/kernels/ops/attention/minimax_sparse/prefill/flash_with_topk_idx.py:75-301`.

- **Grid:** (cdiv(isl, BQ), bs * nidx_local).
- **Autotune:** BQ is 64 or 128. The BK = 64 configs fail `static_assert(BLOCK_SIZE_K >= block_size=128)` (:135), and
  the autotune key (:63-72) holds no shape, so one config is used per process.
- **Per CTA:** 4 scalar metadata loads (:143-148), then trips = cdiv(min(L, prefix + (pid_q+1)*BQ), 128) (:202-203).
  The mean over pid_q is (prefix + (cdiv(isl,BQ)*BQ + BQ)/2)/128; the skew is the last CTA's count over that mean.
- **Per trip, 2 dependent global loads** (u_gdep 2, as lowered in pass 2):
  1. `req_to_token[pos]`, 128 slot ids (:207-211);
  2. the K gather `k_cache[slots]`, 128 x 128 bf16 = 32 KB, which needs those slot ids (:214-221).
- **Then:** one dot, masks, a per-128-block max, and one score store (:227-260). With DISABLE_INDEX_VALUE there are
  no V loads.
- **Implied time per dependent load at r3g:** (measured minus the rest of the row) / (u_gdep * skew), over the rows
  whose time is mostly this kernel.

| score-kernel CTAs | 0.5.16 | 0.5.21 |
|---|---|---|
| 8 or fewer | 1.34 us | 1.38 us |
| 9 to 64 | 1.42 us | 1.40 us |
| more than 64 | 1.8 to 6.7 us (n = 4) | 3.9 us (n = 3) |

  Up to 64 CTAs the figure is a stable ~1.4 us, against lat = 187 ns at r3g, which is fit on chains that mostly hit
  in L2. The chain structure is right; the per-load latency is not.
- **Open:** whether triton (pin not read) software-pipelines the indirect load across `num_stages`. The TTGIR for
  this kernel would settle it. If it is not pipelined, the gap is a dependent HBM latency term (an amendment-8
  candidate distinct from `lat`). Above 64 CTAs the rows are few and also throughput-bound.

### The two pass-2 regressions

- **MSA sglang prefill (1.24 -> 1.57) is fixed: now 1.32 (0.95-3.14), median |err| 0.244 (was 0.268).**
  - Cause: removing the 0.5.21 metadata ops (cached per forward_batch, `v0.5.21 backend.py:1439-1469`) and the
    no-op `contiguous` was correct, but it exposed missing host work.
  - Each sglang prefill Triton kernel is issued through @triton.heuristics -> @triton.autotune -> @triton.jit
    (v0.5.16 `flash_with_topk_idx.py:12,19,61`, `:276,277,293`, `topk_sparse.py:12,27,43`; v0.5.21 `:25,32,74`,
    `:304,305,321`, `topk_sparse.py:25,41,75`).
  - That adds 2 Python dispatch layers per launch: host_ops 2 on index_block_score, block_topk and sparse_gqa_fwd.
  - What remains is the long-prefix chain above: step > 2^15 sits at 2.7.
- **skip-indexer flashmla_sparse context (0.94 -> 0.80) is kept: right per code, and the score is worse.**
  - These rows are all bf16, so they take the PAGED top-k transform. 469 of 600 rows have heads % 64 != 0.
  - The added launches come from `dsa_backend.py@v0.5.14`: concat_mla_absorb_q (:1661), the PAGED
    transform_index_page_table_prefill (:1635) and the head pad (:1947).
  - The rows were already over-predicted before pass 2: 0.90 without padding, 0.92 with.
  - The missing structure is the eager host cost. At r3g each eager launch is priced at t_drv + t_pyop = 22.6 us,
    and the skip path adds a guessed body allowance of 8 host ops (`SGL_BODY_HOSTOPS_SKIP`, guessed=1).
  - The sglang module's real per-launch host cost is below that, so every source-correct launch added to these eager
    rows over-predicts. It needs a host profile of one eager forward, not a lowering change.

The sum of per-family median |err| at r3g goes from 8.53 (b651db9b0) to 8.21.

### Memory-level parallelism check for the MSA score gather (before any amendment-8 case)

Source: sglang@v0.5.21 `.../minimax_sparse/prefill/flash_with_topk_idx.py`.

- **Which configs:** the K gather tile is [KD 128, K 128] bf16 = 32 KB (:214-221). Every config that survives the
  static_assert uses 8 warps (:45-62), so 256 threads.
- **Vector width:** the contiguous dim is KD (`stride_k_d` = 1), and the strides are specialized to divisibility 16,
  so the gather should lower to 16 B vector `ld.global`. That gives 8 independent loads per thread, 4 KB per round.
  - Nothing in the code serialises them: there is no dependence between them, and they take 32 registers per thread.
  - Expected: 1 latency round for the K gather, and 1 for the 512 B slot-id load before it.
  - If the gather instead lowered to per-element 2 B loads, that is 64 independent loads per thread. That still
    fits in one round unless the scoreboard limit binds. The TTGIR/PTX dump settles which happens.
- **Cited HBM latency:** arXiv 2501.12084 (v2, Table 3, H800 PCIe) measures global memory at 656 cycles, about
  0.33-0.37 us at 1.98/1.755 GHz. Its Table 4 puts an L2 far miss at 744 cycles.
- **Comparison:** 2 rounds x ~0.35 us + the dot and store gives about 0.8 us per trip, against the measured
  ~2.8 us per trip (2 x 1.4 us).
  - The MLP count plus DRAM latency explains about 1/3.5 of the gap.
  - Not an amendment-8 case yet: whether the loop is pipelined, and how the gather vectorizes, wait on the TTGIR/PTX.

## Round 3: top-k v1 radix loop unroll check, and the per-node floor of a graph (r3x-physical theta)

**top-k v1.** Source read: sglang@v0.5.14 `python/sglang/jit_kernel/csrc/deepseek_v4/topk_v1.cuh` and sglang@v0.5.21 `python/sglang/kernels/jit/csrc/deepseek_v4/topk_v1.cuh`, which has the same structure shifted about 9 lines.
- The element loops are `for (idx = tx; idx < length; idx += BLOCK_SIZE)` (:110, :126, :142; refine :182, :199).
  - Each has a runtime bound (`length` / `num_input`) and no `#pragma unroll`.
  - The only pragmas are `#pragma unroll 8` on the constant 8-step cumsum (:91) and `#pragma unroll 4` on the 4 refine rounds (:162).
- `input[idx]` depends only on `idx`, or in the refine loops on an LDS of `s_input_idx`. No load waits on an earlier iteration's load. The only stores are st.shared and smem atomics, so hoisting loads across iterations is legal.
- Overlap therefore depends on the nvcc partial-unroll factor, which the source does not fix. U=4 below was a one-off test; no knob is kept (structure comes from code).
- Before/after on a fresh snapshot, sparse sample, mp = median measured/predicted:

| | v1 mp (p10-p90), err | glm5_topk mp, err |
|---|---|---|
| U=1 (previous lowering) | 0.82 (0.56-1.22), 0.297 | 1.00, 0.138 |
| U=4 | 0.94 (0.62-1.90), 0.305 | 1.35, 0.266 |

- By measured-time sextile, U=1 gives mp 0.57, 0.67, 0.75, 0.90, 0.99, 1.10 and U=4 gives 0.66 … 1.44.
  - Cutting the chain removes time where rows are already under-predicted.
  - The over-prediction sits in the shortest rows (≤6 µs), which are fixed cost, not chain.
- Kept U=1, so the lowering is unchanged: no source fixes the unroll, and the data does not support one.
- A refine-loop "idx then input" double count was also rejected: the idx read is LDS, not a global round trip.
- Pending: SASS from CI.

**Graph-node floor (TRT HCA, 110 nodes).**
- launch.py `_launch` charges each kernel `body + dep*lat + waves*c_cta`, and `_harness` adds `t_launch` (less the PDL hide). A one-wave node costs at least t_launch 2.07 µs + c_cta 1.12 µs = 3.19 µs.
- The measured figure is ≤ 2.1 µs per node.
- Physically, the dependent-kernel gap inside a graph (grid launch, first-wave CTA dispatch, completion flush) already contains the first wave's rasterisation. CTA dispatch is a per-wave cost: all CTAs of a wave are issued in parallel across the SMs.
- So for one-wave nodes, c_cta is charged twice. The physically consistent rule is `max(waves - 1, 0) * c_cta` on top of t_launch, or t_launch defined to exclude dispatch. launch.py not edited.

## Round 3: compressed_flashmla and TRT DSA from source (r3x-physical theta, fresh snapshot, no refit)

The `TOPK_V1_UNROLL` knob is removed; the v1 chain stays one load per iteration until the SASS says otherwise.

### compressed_flashmla (sglang DSV4 modules)

1. **0.5.21 runs every row at native heads.**
   - The collector's TP simulation patches `ps._TP.world_size` and `dp_attention._ATTN_TP_SIZE` (AISimulate@5c0f54a5 `collector/sglang/collect_dsv4_attn.py:564-627`).
   - sglang@v0.5.21 DeepseekV4 attention instead takes `get_parallel().attn_tp_size` (`models/deepseek_v4.py:766-782`). That resolves from the published config or the process-group stamp (`runtime_context.py:375-405`), and ServerArgs carry tp_size=1 (`collect_dsv4_attn.py:890`).
   - So `n_local_heads = n_heads`, and wq_b, wo_a and wo_b are built unsharded (`:863-913`). The persisted `num_heads` is native // tp (`:1257-1276`). Its cross-check reads `n_heads` and cannot see the mismatch.
   - At v0.5.14 the same accessor is live: `get_attn_tp_group().world_size` (`runtime_context.py@v0.5.14:85-87,152-153`; `parallel_state.py:2277-2279`).
   - Data agrees. Bf16, bs <= 8, step <= 1024: 0.5.21 Flash takes 113 us and Pro 205 us at every num_heads. 0.5.14 scales with heads.
   - Lowered as h = native, tp = 1 for sglang/0.5.21 rows.
2. **Decode top-k is v2 with tied scores.**
   - Which v2 kernel runs:
     - At 0.5.14 it is `topk_transform_512_v2`. That needs `SGLANG_OPT_USE_TOPK_V2` (default True, `environ.py:827`) and raw_indices None (`indexer.py:576-603`). Raw indices exist only for prefill (`deepseek_v4_backend.py:360-361`).
     - At 0.5.21 it is `topk_transform_paged_v2` under the default backend `sgl-kernel` (`indexer.py:913-955`, `dsa_topk_backend.py:55-56`, `arg_groups/fields/exec_.py:279-286`).
   - Why the scores tie: the collector loads dummy weights (AIC@e23be5a79 `collect_dsv4_attn.py:837`). Its own note (`:951-957`) says these collapse the C4 logits into a few fp16 bins. The re-init is env-gated (`:958-960`).
   - The tie-break runs only when `num_equal + num_above > K` (`register.cuh:19,156`); length <= K takes the trivial path (`topk_v2.cuh:238`). That gate was missing in the shared helper, which is now `topk_v2_dsv4`.
   - Data agrees. At 0.5.14 the residual jumps by about 80 us (Flash, K=512) and about 105 us (Pro, K=1024) exactly where c4 first exceeds K. It drops at c4 > 16384, where the short path ends.
   - The tie cost is still under-priced, at about 49 us against about 80-105 us. This is the calibration v2 count, and I left it unchanged.

| family | before mp (p10-p90), err | after |
|---|---|---|
| dsv4_csa_generation / compressed_flashmla | 1.35 (0.88-2.34), 0.287 | 1.17 (0.83-1.77), 0.187 |
| dsv4_csa_context / compressed_flashmla | 1.00 (0.81-1.81), 0.196 | 0.91 (0.77-1.17), 0.149 |
| dsv4_hca_context / compressed_flashmla | 0.94 (0.78-2.14), 0.185 | 0.88 (0.75-1.02), 0.139 |
| dsv4_hca_generation / compressed_flashmla | 1.04 (0.85-1.76), 0.139 | 0.98 (0.81-1.07), 0.051 |

The summed sparse err goes from 8.141 to 7.860, and no other family moved by more than 0.005. Still open: the 0.5.14 tie plateau (about +30 us), a fixed +12-25 us at small step, and the sglang context top-k (topk_radix; 0.5.14 prefill is v1 with raw_indices, 0.5.21 is v2).

### TRT DSA default (context 1.78, generation 1.43): no change

- **Call path.** Re-read at TensorRT-LLM@v1.3.0rc20 (`modules/attention.py:1822-2160,2803-2944`, `sparse/dsa.py:930-988,1908-2080`). It matches the lowered launch list. Short-seq MHA is off: `TRTLLM_MLA_SHORT_SEQ_MHA_THRESHOLD` defaults to 0 (`attention.py:1505-1512`). Skip rows use causal -1 padding (`dsa.py:930-946`). There is no topk_length.
- **Same-shape cross-framework comparison** (bs 1, 128 heads, V3.2):
  - TRT DSA module is 3.2x vLLM FLASHMLA_SPARSE at isl 1024 and 2.3x at isl 8192.
  - The TRT dense MLA module is within 10% of vLLM at the same shapes. That rules out the machine and the harness.
- **Generation.** The residual is a flat 50-70 us at every heads/bs/step. That is consistent with the one-CTA, 32-block `flash_mla_sparse_fwd` chain running at about 2x the priced per-block time, the same rate gap as context.
- **Build.** TRT builds FlashMLA with upstream's setup.py flags: -O3, --use_fast_math, `--register-usage-level=10` (`cpp/tensorrt_llm/flash_mla/CMakeLists.txt`). `set_cuda_architectures` maps 90 to `90a-real` (`cpp/cmake/modules/cuda_configuration.cmake:517-553`).
- **Verdict.** Still unexplained by source. It needs per-kernel times (nsys) of the TRT rc20 DSA module.

### sglang context top-k from the dispatch (r3x-physical, fresh snapshot)

- **0.5.14 prefill runs v1.** `c4_sparse_raw_indices` is allocated for prefill (`deepseek_v4_backend.py:360-361`), so `raw_indices` is set and `indexer.py:594-611` falls to `topk_transform_512`. That is `topk_v1_dsv4`, with block = SGL_TOPK = K, per-request c4 row stats, and tied scores (dummy weights).
- **0.5.21 prefill runs v2.** It uses `topk_transform_paged_v2`, raw indices passed through (`indexer.py:913-955`), lowered as `topk_v2_dsv4`. The row chunking at `:1015-1070` is lowered as one launch.
- **Effect.** Top-k is 2-3% of predicted context time (median). dsv4_csa_context / compressed_flashmla goes from 0.91 (0.77-1.17), err 0.149, to 0.89 (0.77-1.10), err 0.160; nothing else moved. The rest of the context over-prediction lies elsewhere: mp is 0.86 at step <= 16.

### Per-kernel evidence for the TRT DSA module

- **No per-kernel timings exist.**
  - Every TRT DSA timing protocol entry is `mode: graph` (rc20, rc23, rc29); there is no tm = 3.
  - The h200_sxm parquets carry only module `latency` (16 columns), with no trace file beside them.
  - None of the local datasets name a DSA kernel.
- **The pathdiff gates hold kernel identities only.**
  - `collector/opharness/results/pathdiff/sm90/trtllm-1.3.0rc{23,29}/dsa_{ctx,gen}_bf16_DeepSeek-V3.2.json` (AISimulate@3c6b058f) give verdict "aligned". Attention 2/2 and dsa_indexer 2/2 are matched against a serving capture at isl 4096.
  - They hold no times. The full kernel lists sit in an uncommitted probe workspace (`archive/evidence/pathdiff/...`, capture `facts/pathdiff/opcov_trt_dsa_ctx.json`).
- **What this settles.** The collector runs the serving kernel set. The 2.3-3.2x gap cannot be assigned to a kernel from committed data; it needs an nsys or kineto capture of the rc20/rc23 module.

### Top-k v2 tie cost, counted from source (sglang@v0.5.14 `jit_kernel/include/sgl_kernel/deepseek_v4/topk/register.cuh`)

- **Structure.**
  - All-tied rows overflow K (`:156`). The scatter appends up to kMaxTies = 1024 ties (`common.cuh:14`).
  - num_ties > 64 takes the block path (`:276-293`): warp w ranks targets i = w, w+32, ..., and each lane scans j = lane, lane+32, ... over all ties.
  - That makes num_ties² lane-iterations: 1,048,576 at 1024, i.e. 32,768 warp-iterations per CTA, plus num_ties warp reduce_sums (5 shuffles each).
  - Per iteration: LDS.64, is_greater (2 FSETP + ISETP + combine), predicated add, loop IADD/ISETP/BRA, about 10 issued instructions.
- **Unit error in the calibration lowering.** The count was right, but it was entered as u_cc = 10 per iteration. u_cc is FP32 ops with FMA = 2, priced against the 67 TF FMA peak (SCHEMA.md; `launch.py:137`). So one issued lane-instruction is 2 ops, and the tie loop was priced at half its issue cost.
- **Fix.** tie_cc = num_ties² x 10 x 2.
- **Measured law** (calibration v2_flat, 0.5.14, decode):
  - The time is flat at 82 us for row lengths 1024-16384. The quadratic term alone is consistent with this.
  - At length 768 it is 48.6 - 3 = 45.6 us, against 79 us at 1024. The ratio is 0.58; (768/1024)² = 0.56.
- **Prediction.** It is now 73 us on the plateau (was 49), with 46.6 against 48.6 at length 768.
- **Row-length fix.** The longest row length is now floor((pre + isl) / 4) (causal // 4). Step 65536 decode rows have length 16384 = kMax1PassLength and take the short path: measured 85 us, predicted 4.1 before this fix.
- **Effect.** dsv4_csa_topk_calib / topk_transform_v2 goes from 1.24 (0.71-1.83), err 0.374, to 1.13 (0.71-1.48), err 0.236. dsv4_csa_generation / compressed_flashmla p90 goes from 1.77 to 1.47.
- **Still open.** The remaining 1.13x on the plateau, about 9 us (about 0.6 extra issue slot per lane-iteration), needs the SASS. v2_top_last is over-predicted at 0.74.

### compressed_flashmla at small steps: what runs, and the graph-node rule

- **What runs.** Timed region: one `attention_module(...)` call captured by benchmark_with_power, under model_capture_mode at decode (AIC@e23be5a79 `collect_dsv4_attn.py:1480-1513`). Forward metadata is built by `_build_forward_batch` (`:1099-1119`) outside the graph, and there are no host ops inside the replay.
  - Decode at step <= 16, bs 1 (sglang@v0.5.14 `models/deepseek_v4.py:554-617,916-1089`; `deepseek_v4_backend.py:1309-1453`; `dsv4/compressor.py:71-236,425-469`; `dsv4/indexer.py:356-405`), 30 launches:
    - Main stream: wqkv_a (+ split-k), q_norm, wq_b + fused q norm/rope, then after the join flash_mla_with_kvcache + combine, inverse rope, wo_a einsum (+ split-k) and wo_b (+ split-k). With t = 1 the einsum output flattens as a view, so there is no copy.
    - kv stream: the fused kv norm/rope cache insert.
    - Compressor stream: wkv_gate GEMM, compress_forward, fused norm/rope, fused store.
    - Indexer stream: the indexer compressor (4 + rotate), on two sub-streams the weights_proj and then the q path (wq_b, rope/hadamard/quant), and after their join paged mqa logits and top-k.
  - The FlashMLA tile-scheduler metadata is created at metadata build and filled on the eager warm-up call, so no metadata kernel is replayed.
  - The lowered launch list matches this.
  - The source fork/join critical path, computed by hand for this row, is 93.7 us, the same as the harness's max-over-streams (94). There is no missing launch.
- **Residual against node counts** (step <= 16, bs <= 2, median):

| table / collection / model | measured | predicted | residual | stream-0 nodes | side-stream nodes |
|---|---|---|---|---|---|
| decode 0.5.14 Flash / Pro | 77 / 125 | 63 / 94 | +15 / +23 | 13 | 17-18 |
| decode 0.5.21 Flash / Pro | 95 / 198 | 82 / 184 | +12 / +15 | 11-13 | 17-18 |
| context 0.5.14 Flash / Pro | 98 / 129 | 130 / 156 | -34 / -27 | 30 | 0 |
| context 0.5.21 Flash / Pro | 121 / 184 | 157 / 216 | -37 / -32 | 32 | 0 |

- **Reading, a harness question; launch.py not edited.**
  - The single-stream context rows are over-predicted by c_cta (1.12 us) per one-wave node, to within 2-6 us: 130 - 30 x 1.12 = 96 vs 98; 156 -> 122 vs 129; 157 -> 121 vs 121; 216 -> 180 vs 184. This supports the waves - 1 rule.
  - With that rule, decode is under-predicted by roughly the side-stream node count x t_launch, to within about 8 us: 63 - 14.6 + 17.5 x 2.07 = 85 vs 77; 94 -> 116 vs 125.
  - That fits graph-node dispatch being serial across streams, with only kernel bodies overlapping.
  - The current rule (row = max over stream sums) hides side-stream dispatch entirely.

### TRT DSA: closed as unexplained for this round (see above)
