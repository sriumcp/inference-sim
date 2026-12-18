# Lowering-source audit: moe, sparse_attention, msa, dsv41, comm, quantize, mlp, mhc (H200 SXM)

Procedure: `../AUDIT.md`. Data: AISimulate @8ae6b658 `systems/data/h200_sxm`. Lowerings audited (not edited): `breadth/lower_moe.py`, `breadth/lower_sparse.py`, `breadth/lower_comm_misc.py`. One entry per (table, kernel_source, collection) in `audit_moe_sparse_comm.json` (fields: dir, table, kernel_source, collection, collector, versions, path, lowering_cites, verdict, fix). Coverage: all 218 combinations present in the data, including dev-* collections and tables not registered in TABLES.

## Verdict counts

| dir | PASS | FIX | EXCLUDE | UNVERIFIABLE | total |
|---|---|---|---|---|---|
| comm | 12 | 5 | 13 | 2 | 32 |
| dsv41 | 0 | 0 | 5 | 0 | 5 |
| mhc | 4 | 24 | 0 | 0 | 28 |
| mlp | 0 | 2 | 0 | 0 | 2 |
| moe | 0 | 47 | 2 | 4 | 53 |
| msa | 0 | 15 | 0 | 0 | 15 |
| quantize | 2 | 4 | 6 | 0 | 12 |
| sparse_attention | 3 | 68 | 0 | 0 | 71 |
| **all** | 21 | 165 | 26 | 6 | 218 |

## EXCLUDE (value is not a kernel-sequence duration, or duplicate data)

| dir/table | kernel_source | collection | reason |
|---|---|---|---|
| moe/moe | `sglang_flashinfer_cutlass_moe` | sglang/dev-1aa0e962b206102b7c439a4a0c4981cfec6e87bc | Coverage gap: dev single-shape smoke collection, eager timing (host-inclusive), unmodelled W4A16 cutlass family. |
| moe/moe | `sglang_mxfp4_humming_moe` | sglang/dev-1aa0e962b206102b7c439a4a0c4981cfec6e87bc | Coverage gap: dev collection, eager timing, no humming family. |
| dsv41/dsv41_module | `sglang.srt.models.deepseek_v4.MQALayer.forward` | sglang/dev-1aa0e962b206102b7c439a4a0c4981cfec6e87bc | Value is a host-inclusive eager interval (launch-bound), not a kernel-sequence duration; keep out of fitting (already DEV_TABLES only; common.load skips dev-*, common.py:61). Usable only after re-collection with graph replay or a GPU-bound back-to-back loop; if kept for diagnostics, cite AISim 9706d |
| dsv41/dsv41_module | `sglang.srt.layers.linear.MergedColumnParallelLinear.forward/sglang.srt` | sglang/dev-1aa0e962b206102b7c439a4a0c4981cfec6e87bc | Host-inclusive single-call eager timing on an idle stream; not a kernel duration. Exclude; if salvaged, only x>=1024 rows look GPU-bound and still carry launch overhead. |
| dsv41/dsv41_module | `sglang.srt.layers.linear.RowParallelLinear.forward/sglang.srt.layers.q` | sglang/dev-1aa0e962b206102b7c439a4a0c4981cfec6e87bc | As MergedColumnParallelLinear entry. |
| dsv41/dsv41_module | `sglang.srt.layers.engram.Engram.apply_gate+sglang.srt.layers.engram.En` | sglang/dev-1aa0e962b206102b7c439a4a0c4981cfec6e87bc | Per-component sum of host-inclusive sub-call intervals, partial module coverage; exclude. |
| dsv41/dsv41_module | `sglang.srt.models.deepseek_v4.DeepseekV4DecoderLayer._hc_mix_and_combi` | sglang/dev-1aa0e962b206102b7c439a4a0c4981cfec6e87bc | Host-inclusive sum of sub-call intervals; exclude. |
| comm/custom_allreduce | `vLLM_custom_eager` | vllm/0.14.0 | eager loop is host-bound: flat 20-80 us floor at small sizes vs 2.4-7 us graph (e.g. vllm/0.31 n=8 128 elems 51.2 vs 3.0 us; sglang/0.5.20 80.6 vs 2.4 us), floor varies 2.5x across releases with Python dispatch cost -> event span = host issue time, not a kernel sequence; to re-include, emit host_ops |
| comm/custom_allreduce | `vLLM_custom_eager` | vllm/0.18.0 | eager loop is host-bound: flat 20-80 us floor at small sizes vs 2.4-7 us graph (e.g. vllm/0.31 n=8 128 elems 51.2 vs 3.0 us; sglang/0.5.20 80.6 vs 2.4 us), floor varies 2.5x across releases with Python dispatch cost -> event span = host issue time, not a kernel sequence; to re-include, emit host_ops |
| comm/custom_allreduce | `vLLM_custom_eager` | vllm/0.19.0 | eager loop is host-bound: flat 20-80 us floor at small sizes vs 2.4-7 us graph (e.g. vllm/0.31 n=8 128 elems 51.2 vs 3.0 us; sglang/0.5.20 80.6 vs 2.4 us), floor varies 2.5x across releases with Python dispatch cost -> event span = host issue time, not a kernel sequence; to re-include, emit host_ops |
| comm/custom_allreduce | `vLLM_custom_eager` | vllm/0.24.0 | eager loop is host-bound: flat 20-80 us floor at small sizes vs 2.4-7 us graph (e.g. vllm/0.31 n=8 128 elems 51.2 vs 3.0 us; sglang/0.5.20 80.6 vs 2.4 us), floor varies 2.5x across releases with Python dispatch cost -> event span = host issue time, not a kernel sequence; to re-include, emit host_ops |
| comm/custom_allreduce | `vLLM_custom_eager` | vllm/0.31.0 | eager loop is host-bound: flat 20-80 us floor at small sizes vs 2.4-7 us graph (e.g. vllm/0.31 n=8 128 elems 51.2 vs 3.0 us; sglang/0.5.20 80.6 vs 2.4 us), floor varies 2.5x across releases with Python dispatch cost -> event span = host issue time, not a kernel sequence; to re-include, emit host_ops |
| comm/custom_allreduce | `SGLang_CustomAllReduce_eager` | sglang/0.5.9 | eager loop is host-bound: flat 20-80 us floor at small sizes vs 2.4-7 us graph (e.g. vllm/0.31 n=8 128 elems 51.2 vs 3.0 us; sglang/0.5.20 80.6 vs 2.4 us), floor varies 2.5x across releases with Python dispatch cost -> event span = host issue time, not a kernel sequence |
| comm/custom_allreduce | `SGLang_CustomAllReduce_eager` | sglang/0.5.10 | eager loop is host-bound: flat 20-80 us floor at small sizes vs 2.4-7 us graph (e.g. vllm/0.31 n=8 128 elems 51.2 vs 3.0 us; sglang/0.5.20 80.6 vs 2.4 us), floor varies 2.5x across releases with Python dispatch cost -> event span = host issue time, not a kernel sequence |
| comm/custom_allreduce | `SGLang_CustomAllReduce_eager` | sglang/0.5.14 | eager loop is host-bound: flat 20-80 us floor at small sizes vs 2.4-7 us graph (e.g. vllm/0.31 n=8 128 elems 51.2 vs 3.0 us; sglang/0.5.20 80.6 vs 2.4 us), floor varies 2.5x across releases with Python dispatch cost -> event span = host issue time, not a kernel sequence |
| comm/custom_allreduce | `SGLang_CustomAllReduce_eager` | sglang/0.5.20 | eager loop is host-bound: flat 20-80 us floor at small sizes vs 2.4-7 us graph (e.g. vllm/0.31 n=8 128 elems 51.2 vs 3.0 us; sglang/0.5.20 80.6 vs 2.4 us), floor varies 2.5x across releases with Python dispatch cost -> event span = host issue time, not a kernel sequence |
| comm/custom_allreduce | `TRTLLM` | sglang/0.5.6.post2 | duplicate data mislabelled as an SGLang collection; fitting it double-weights trtllm/1.2.0rc5. Drop sglang/0.5.6.post2 custom_allreduce in LOADERS/common.load. |
| comm/nccl | `torch.distributed.nccl.all_reduce` | nccl/2.30.7 | single eager call timed from an idle GPU: host-inclusive (c10d dispatch + rank skew), not a kernel-sequence duration. |
| comm/moe_a2a | `deepep` | vllm/0.24.0 | single eager call timed from an idle GPU (sync each round) and HT dispatch contains a CPU busy-wait + host allocation: host-inclusive, not a kernel-sequence duration (explains LL 1.5-3.2x under-prediction). If ever re-included, cite deep_ep@73b6ea4a. |
| comm/moe_a2a | `deepep` | trtllm/1.3.0rc11 | same as vllm/0.24.0: host-inclusive single eager calls; 42 classified failures (partial). |
| quantize/computescale | `dynamic_per_token_scaled_fp8_quant_minus_static_scaled_fp8_quant` | vllm/0.24.0 | value is a difference of two graph timings, clamped at 0 (max(0, dyn-static)); not a kernel-sequence duration. Drop computescale from fitting; if needed, refit the dynamic kernel from dynamic = computescale + scale_matrix rows instead. |
| quantize/computescale | `dynamic_per_token_scaled_fp8_quant_minus_static_scaled_fp8_quant` | vllm/0.30.0 | value is a difference of two graph timings, clamped at 0 (max(0, dyn-static)); not a kernel-sequence duration. Drop computescale from fitting; if needed, refit the dynamic kernel from dynamic = computescale + scale_matrix rows instead. |
| quantize/computescale | `sglang` | sglang/0.5.14 | value is a difference of two graph timings, clamped at 0 (max(0, dyn-static)); not a kernel-sequence duration. Drop computescale from fitting; if needed, refit the dynamic kernel from dynamic = computescale + scale_matrix rows instead. |
| quantize/computescale | `sglang` | sglang/0.5.21 | value is a difference of two graph timings, clamped at 0 (max(0, dyn-static)); not a kernel-sequence duration. Drop computescale from fitting; if needed, refit the dynamic kernel from dynamic = computescale + scale_matrix rows instead. |
| quantize/computescale | `torch_ops` | trtllm/1.3.0rc20 | value is a difference of two graph timings, clamped at 0 (max(0, dyn-static)); not a kernel-sequence duration. Drop computescale from fitting; if needed, refit the dynamic kernel from dynamic = computescale + scale_matrix rows instead. |
| quantize/computescale | `torch_ops` | trtllm/1.3.0rc29 | value is a difference of two graph timings, clamped at 0 (max(0, dyn-static)); not a kernel-sequence duration. Drop computescale from fitting; if needed, refit the dynamic kernel from dynamic = computescale + scale_matrix rows instead. |

## UNVERIFIABLE

| dir/table | kernel_source | collection | reason |
|---|---|---|---|
| moe/moe | `vllm_mxfp4_moe` | vllm/0.19.0 | Backend (OAI Triton vs FlashInfer-cutlass vs Marlin) depends on the unrecorded contributor environment and graph capture may have fallen back to eager; keep guessed=1 and score separately. If retained: cite collect_moe_v2.py@5ca6469e8:551-571 and VLLM@v0.19.1 fused_moe/oracle/mxfp4.py select_mxfp4_m |
| moe/moe | `vllm_fp8moe_triton_tritonexperts` | vllm/0.31.0 | Producing collector 572c7ba3 not recoverable (collector_hash cannot be matched). If accepted on HEAD-equivalence: grouped-topk router, re-cite at v0.31.0. |
| moe/moe | `vllm_fp8moe_flashinfer_cutlass_flashinferexperts` | vllm/0.31.0 | Collector 572c7ba3 not recoverable. Otherwise same fix as the 0.24-0.30 fp8_block FlashInfer entries (single block-scale grouped-GEMM alt) + grouped-topk router. |
| moe/moe | `sglang_fused_moe_triton` | sglang/0.5.20 | Recover collector 572c7ba3 (or match collector_hash). Shared fixes meanwhile: num_stages default 3, biased grouped TopK router, EP local_expert_mapping gather. |
| comm/custom_allreduce | `TRTLLM` | trtllm/1.3.0rc10 | strategy chosen through tunable_allreduce is not recorded; data within ~3% of rc20 rows suggests the same lookup result. Keep guessed=1 and score separately, or re-collect with TLLM_DISABLE_ALLREDUCE_AUTOTUNE=1. |
| comm/wideep_deepep_ll | `deepep` | sglang/0.5.6.post2 | protocol is kernel time (ok) but DeepEP commit not recoverable; keep guessed=1 and score separately. |

## Per-group findings and provenance tables

## Group `moe`: moe, wideep_moe, wideep_context_moe, wideep_generation_moe (lowering: breadth/lower_moe.py)

There are 53 entries, one per (table, kernel_source, collection): **47 FIX, 4 UNVERIFIABLE, 2 EXCLUDE, 0 PASS**. Per-entry detail is in `audit_moe_sparse_comm.json`.

**The timing protocol holds in every lowered collection.** Each latency is the duration of a kernel sequence, timed with CUDA events and recorded in ms. The `latency*1e-3` in `common.load` is correct.
- Graph-timed tables (`moe`, `wideep_moe`, `wideep_generation_moe`) replay a CUDA graph. There is no L2 flush. Power-law rows run 5 forwards per graph and divide by 5.
- `wideep_context_moe` is timed eagerly, and its value includes host gaps.
- **Graph fallback is unknown for some collections.** vLLM 0.19, SGLang 0.5.10 and TRT rc10/rc20/rc29 allow a silent eager fallback (`allow_graph_fail=True`), and `used_cuda_graph` is not persisted.
- **What the timed region contains:**

  | Table | Collector timed region |
  |---|---|
  | `wideep_*` | expert compute only (no DeepEP dispatch/combine, no all-to-all) |
  | vLLM ≥0.24, SGLang framework path, TRT | includes routing/top-k |
  | vLLM 0.19 `fused_experts` | excludes routing/top-k |
  | SGLang direct path, EP>1 | excludes routing; the topk-id clamp replaces it |

**Cross-cutting cite failure.** Every family's cites are untagged or point at one release only:
- the VLLM cites are v0.24.0 line numbers;
- the TRT cites are v1.3.0rc20 line numbers, and the files moved at rc29;
- the SGL Triton cites name `moe_runner/triton_utils`, which does not exist at v0.5.10;
- COL cites point at AISimulate HEAD 8ae6b658, not at the collector that produced each collection.

The timed regions are content-identical across the vLLM collector revisions (ed15900c excepted), but the cites must name the producing commit.

### Provenance table

| family / kernel_source | collection(s) | collector@commit (producing) | key versions | lowering vs path | verdict |
|---|---|---|---|---|---|
| vllm_fused_moe (bf16/fp8/fp8_block) | vllm/0.19.0 | src-aic@ed15900c6 collect_moe_v2.py:554-607 (fused_experts direct, topk outside) | torch 2.10.0, Triton 3.6.0, CUDA 12.9.1 (tag pins; image unrecorded) | structure matches v0.19.0 `fused_experts_impl`; cites are v0.24 lines/paths | FIX (cites) |
| vllm_marlin_int4_moe | vllm/0.19.0 | src-aic@ed15900c6 collect_moe_v2.py:223-262, 571-593 | as above | **prior finding confirmed**: moe_wna16 CUDA (pairs/E_local≤6) or Triton gptq_awq, never Marlin; lower_wna16_v19 matches; align cites wrong path | FIX (cites) |
| vllm_mxfp4_moe (version 0.19.1) | vllm/0.19.0 | src-aic@5ca6469e8 (contributor run, FusedMoE.forward incl. routing) | vLLM 0.19.1; env/image unknown | backend depends on has_triton_kernels/env (OAI likely); all guessed | UNVERIFIABLE |
| vllm unquantized / fp8 Triton (TritonExperts) | vllm/0.24, 0.25, 0.30 | src-aic@d5bad971c (+04036a56c, dbb322e6f, 1982d8d4b); AISim@cbaf51b6; AISim@ee219cc6 | torch 2.11/2.11/2.13, Triton 3.6/3.6/3.7.1, FI 0.6.12/0.6.13/0.6.18.post1 | EP remote-block zero writers missing; spurious zero_cache3; Nemotron relu2 lowered gated; router per model | FIX |
| vllm FlashInfer cutlass fp8 (modelopt) / fp8_block | vllm/0.24, 0.25, 0.30 | as above | as above | fp8: default tactic OK, but Nemotron relu2 lowered gated; fp8_block: block-scale DeepGEMM-JIT runner lowered as 3 CUTLASS alts | FIX |
| vllm Marlin (wna16, K3 situ_as_silu) | vllm/0.24, 0.25, 0.30 | as above | as above | 0.24/0.25: EP `output.zero_()` missing; 0.30: block_size_m uses M·E_local/E_global; cites are v0.24 | FIX |
| vllm gpt-oss OAI monolithic | vllm/0.24, 0.25, 0.30 | as above | + vendored triton_kernels | all guessed; spurious topk_softmax | FIX |
| vllm fp8_block Triton / FI cutlass | vllm/0.31.0 | collector 572c7ba3 not in any clone (HEAD timed region identical) | image v0.31.0 = db9527a4 (verified), torch 2.13, Triton 3.7.1, FI 0.7.0.post1 | n/a | UNVERIFIABLE |
| sglang_fused_moe_triton / marlin | sglang/0.5.10 | src-aic@af05a670a (no framework path; direct + clamp for every row) | torch 2.9.1, Triton 3.5.1, sgl-kernel 0.4.1 | 52,488 Triton rows mis-lowered as framework EP rows; Marlin EP rows use local stats; 8,505 duplicated K2 keys | FIX |
| sglang Triton / FI cutlass / Marlin | sglang/0.5.14 | src-aic@e23be5a79 (same blob at a77804e36/dbb322e6f/1982d8d4b) | torch 2.11, Triton 3.6.0, FI 0.6.12 | w4a16_mxfp4 is upcast to bf16 Triton, not OAI; FI cutlass rows all relu2 non-gated; Marlin cites are vLLM; num_stages default should be 3 | FIX |
| sglang_fused_moe_triton | sglang/0.5.20 | collector 572c7ba3 missing | image v0.5.20 digest; torch 2.13, Triton 3.7.1 | n/a | UNVERIFIABLE |
| sglang Triton / FI cutlass / Marlin | sglang/0.5.21 | AISim@5c0f54a5 | torch 2.13, Triton 3.7.1, FI 0.6.18 | framework rows use separate `_down.json` w2 config (some USE_TMA); new memsets in Marlin | FIX |
| sglang FI cutlass mxfp4 / humming | sglang/dev-1aa0e962 | AISim@f9973d7e dsv41_isolated_runner (eager) | torch 2.13.0+cu130 | not lowered (dev skipped; humming not in FAMILY) | EXCLUDE |
| moe_torch_flow_cutlass / _nongated / moe_torch_flow | trtllm/rc10 | src-aic@512d2d362 collect_moe_v3.py (pipeline 48436666) | torch 2.10, FI 0.6.6, cutlass 4.4.1 | router threshold at rc10 is E>128/k>8 (46k rows); fused prologue needs k∈{1,2,4,6,8}; fp8_block = DeepGEMM-JIT; OAI router wrong | FIX |
| same | trtllm/rc20 | src-aic@dec5f4cd2 / dbb322e6f collect_moe.py | torch 2.10, FI 0.6.12 | prologue topk condition (11k rows); fp8_block GEMM family | FIX |
| moe_torch_flow_nongated | trtllm/rc23 | src-aic@1982d8d4b (present) | image rc23 digest, torch 2.11 | prologue condition (5.5k rows); lines shifted | FIX |
| cutlass / nongated / moe_torch_flow | trtllm/rc29 | AISim@3c6b058f | image rc29 digest, torch 2.14, Triton 3.8.0 | **nongated rows actually ran gated SwiGLU** (create_moe dropped activation_type); DSV3 noaux_tc routing (~42.6k rows); gpt-oss unfused swiglu; files moved | FIX |
| wideep_compute_cutlass | trtllm/rc10 (wideep_moe) | src-aic@297f15061 collect_wideep_moe_compute.py (compute only, no all-to-all) | TRT rc10 pins | rc10 torch router; fp8_block DeepGEMM-JIT; one draw replicated 5x | FIX |
| deepepmoe context | sglang/0.5.6.post2, 0.5.10 | src-aic@9bfd8e68c / feebdae3d collect_wideep_deepep_moe.py (eager, fake dispatch, compute only) | torch 2.9.1; DeepGEMM sgl fork ffe2b6b9 | uniform rows padded to 128 per expert but the collector feeds unpadded counts (55 rows over-sized 2-128x); "0.5.6.post2 == 0.5.10" claim false (lines shift) | FIX |
| deepepmoe generation | sglang/0.5.6.post2, 0.5.10 | same collectors (graph) | same | 2 DeepGEMM transpose_fp32 launches missing; silu_and_mul_masked_post_quant grid/threads wrong; BM/BN not from the heuristic | FIX |

### Findings (most consequential first)

1. **TRT-LLM rc29 `moe_torch_flow_nongated` rows ran gated SwiGLU.**
   - AISim@3c6b058f:589-590 passes `activation_type` only if `create_moe` accepts it. At v1.3.0rc29 it does not (`_torch/moe/fused_moe/create_moe.py:268-285`), so relu2 was silently dropped and the default SwigluActivation ran (`activation.py:260`).
   - The data shows it: the rc29/rc20 latency ratio is 1.29-1.31, against 1.00 for the cutlass rows.
   - The lowering models these rows as non-gated (N1=I). Lower them as gated, or EXCLUDE them until they are re-collected. AISimulate HEAD still carries the bug.
2. **Gated vs non-gated mismatches.**
   - **vLLM ≥0.24:** the collector builds FusedMoE with the model's real activation (`_resolve_moe_runtime_config`, collect_moe.py@d5bad971c:50-146). The Nemotron shapes therefore run `relu2_no_mul`, non-gated. That covers 2,187 Triton and 2,268 FlashInfer rows per collection.
   - **SGLang 0.5.14/0.5.21:** every `sglang_flashinfer_cutlass_moe` row, and the Nemotron-3-Super Triton rows, are relu2.
   - `lower_triton` and `lower_cutlass` default to `gated=ones`, so w13 and the activation are doubled for all of these.
3. **SGLang 0.5.10 is lowered with the wrong collector model.**
   - `src-aic@af05a670a` has no framework path. Every EP>1 row is the rank-0 clamp path, and every EP=1 row includes `select_experts` plus 3 copies.
   - `_sgl_framework_shapes` reads the HEAD case YAMLs, which this collector ignores. As a result 52,488 of 69,984 Triton rows and 16,119 Marlin rows are mis-lowered.
4. **`sglang_fused_moe_triton` w4a16_mxfp4 (11,502 rows) is bf16 Triton, not OAI `matmul_ogs`.** On the TRITON runner the MXFP4 weights are upcast to bf16 when weights are loaded (SGL@v0.5.14 `mxfp4.py:861-880`, spot-checked).
5. **fp8_block on the CUTLASS-family paths is the block-scale DeepGEMM-JIT grouped GEMM.** This covers TRT `moe_torch_flow_cutlass`, `wideep_moe`, and the vLLM FlashInfer cutlass fp8_block rows. They run `grouped_gemm_dispatch` with a fixed heuristic and swapAB for small M, not autotuned CUTLASS tiles. LOWER_moe.md already says the block-scale runner ignores the tactic, but the code still emits the 3 CUTLASS alts.
6. **vLLM 0.24-0.30 TritonExperts under EP aligns over global E with `ignore_invalid_experts=False`.**
   - Remote pairs get expert -1 tiles, and their CTAs write BM×BN zeros (`write_zeros_to_output`). There is also an `expert_map[expert_ids]` gather.
   - There is no `cache3.zero_()`; that launch exists only in legacy `fused_experts_impl` (0.19) and in Marlin at 0.24/0.25.
   - Affected EP rows: 8,505 (0.24), 9,558 (0.25), 10,125 (0.30). At 0.31 the code switches to skip-invalid.
7. **Routing kernels.** The lowering emits vLLM `topk_softmax` (or TRT renorm) everywhere. The actual routers are:
   - **TRT rc10:** the torch path when E>128 or k>8, which is 46k rows plus all of `wideep_moe`.
   - **TRT rc29:** DeepseekV3 noaux_tc for DSV3-declared shapes.
   - **vLLM ≥0.24, SGLang framework path:** grouped/biased sigmoid top-k for DeepSeek, Kimi, GLM, MiMo and Nemotron; custom routing for Llama4 and Gemma4.
   - **TRT TritonFusedMoE:** `TritonEPRouter`.
8. **DeepEP context, uniform rows.** The collector feeds unpadded `num_recv`, but the lowering pads every expert to 128. That over-sizes 55 rows by 2-128x. The generation phase is missing two `transpose_fp32` launches.
9. **TRT fused prologue.** The fused prologue also requires k∈{1,2,4,6,8}. Roughly 2.3k (rc10), 11k (rc20), 5.5k (rc23) and 14k (rc29) rows with k=10 or 22 are wrongly given the fused prologue.
10. **vLLM 0.19 `vllm_marlin_int4_moe`: the prior finding is confirmed and extended.**
    - The `marlin` label is a misnomer from the legacy collector: the code comment at collect_moe_v2.py@ed15900c6:223 says Marlin, but the call is `fused_experts`.
    - The dispatch is moe_wna16 CUDA when (T·k)/E_local ≤ 6, otherwise Triton `fused_moe_kernel_gptq_awq` (VLLM@v0.19.0 fused_moe.py:866-900, 1141-1220). `lower_wna16_v19` reproduces it.
    - Only its align and flow cites (v0.24 `libtorch_stable` paths) are wrong.
11. **Smaller items:**
    - **vLLM 0.30 Marlin:** block_size_m is chosen from M·E_local/E_global (marlin_moe.py@v0.30.0:305-316).
    - **SGLang 0.5.21:** framework rows load `_down.json` configs, some with `USE_TMA`.
    - **SGLang Marlin:** has memsets the lowering misses, and its rows cite vLLM source.
    - **SGLang `num_stages`:** the default should be 3.
    - **TRT `wideep_moe`:** one power-law draw is replicated 5x, so lower it with `draws=1`.
    - **SGLang 0.5.10 data:** it contains 8,505 duplicated K2 keys whose latencies differ by up to 2x.

### Coverage gaps and unverifiable

- **UNVERIFIABLE:**
  - **vllm/0.31.0 and sglang/0.5.20:** collector `572c7ba3` is absent from both clones. The HEAD-equivalent timed regions are identical, so the rows can be re-admitted if the collector_hash is matched.
  - **vllm/0.19.0 `vllm_mxfp4_moe`:** the backend depends on an unrecorded contributor environment.
- **EXCLUDE:** both sglang `dev-1aa0e962` kernel_sources. They are skipped by `common.load`, timed eagerly by the isolated runner, and `sglang_mxfp4_humming_moe` is not in FAMILY.
- **Not checked here:** whether the parquet values equal the LFS txt payloads (the clones are blobless), and the images of the legacy collections (unrecorded).

## Sparse attention (`sparse_attention/`): lowering-source audit (part "sparse")

Scope: the tables lowered by `lower_sparse.py` `TABLES` and `TABLES_DSV4` for every collection that has data on h200_sxm. That is 71 (table, kernel_source, collection) entries. Result: **3 PASS, 68 FIX, 0 EXCLUDE, 0 UNVERIFIABLE**. Per-entry detail is in `audit_moe_sparse_comm.json`.

### Timing semantics (the question that decides EXCLUDE)

- **The measured value is a kernel-sequence duration in every table.** Each value is a CUDA-event elapsed time over back-to-back graph replays (or, for eager rows, back-to-back forwards), divided by the iteration count, in ms. The source is `collector/helper.py` `benchmark_with_power` (`latency_ms = elapsed / runs / repeat_n`), which is unchanged from AIC@e23be5a79 through AISimulate@244b61f.
- **No difference tables.** `dsv4_csa_topk_calib` is *not* stored as a difference. Each row is the absolute latency of one `topk_transform` kernel under one synthetic score distribution (`score_mode` flat or top_last). The SDK forms flat minus top_last downstream (AIC@e23be5a79 `deepseekv4_sparse_modules.py:227-234,1076-1201`).
- **Placeholder zeros.** Rows recorded as 0.0 where ctx ≤ topk (in `glm5_topk_module` and `topk_calib`) are placeholders, and `common.load` drops them.
- **Summed rows.** `glm5_topk_module` context rows are a *sum* of independently graph-timed per-chunk kernels (`glm5_dsa_sparse_modules.py:363-441`). That is still a kernel-sequence duration.
- **Units.** Every table is in ms, which matches `common.load`.
- **L2.** No table flushes L2; inputs stay warm across replays.
- **Host-inclusive rows (FIX, not EXCLUDE):** SGLang `dsa_context_module` is timed eagerly (graph=0), which is correct in the lowering. But the rows with prefix > 65536 (11,276 rows in 0.5.14, 14,938 in 0.5.21) take `use_module_eager_dsa_context`. That path calls `attn_backend.init_forward_metadata` inside every timed iteration (AIC@e23be5a79 `collect_mla_module.py:1828-1837`). The lowering must model that metadata work or exclude those rows.

### Provenance by family

| family | collection | collector@commit (timed region) | runtime versions | lowering cites | verdict |
|---|---|---|---|---|---|
| glm5 kernels (mqa / topk / dsa_attn) | sglang 0.5.14 | AIC@e23be5a79 `glm5_dsa_sparse_modules.py`, graph replay x4 | torch 2.11.0, FI 0.6.12, sgl-deep-gemm 0.1.3, sglang-kernel 0.4.4, FlashMLA sgl-project@df022eba | DG v0.1.3 and topk.cu are right; FMLA is deepseek-ai@15f13e50 instead of df022eba | mqa PASS, topk PASS, dsa_attn FIX (cite only) |
| glm5 kernels | sglang 0.5.21 | AISim@5c0f54a, same body | image v0.5.21 (sha b1259f3e), torch 2.13.0, FI 0.6.18, DG **0.2.0**, sglang-kernel 0.4.7, FlashMLA **3e18517f** | cites are still v0.5.14 / DG v0.1.3 / 15f13e50; files have moved | FIX (cite only, structure unchanged) |
| dsv4_paged_mqa_logits | sglang 0.5.14 / 0.5.21 | e23be5a79 / 5c0f54a, graph; metadata outside the timed region | as above | 0.5.14 OK; 0.5.21 cites DG v0.1.3 | PASS / FIX |
| dsv4_paged_mqa_logits | vllm 0.24 / 0.25 / 0.30 | AIC@d5bad971c (legacy) / AISim@cbaf51b / @ee219cc, graph | DeepGEMM 891d57b4 / a6b593d2 / vllm-project@e1f418c2 | cites the SGLang DeepGEMM pin | FIX (cite) |
| dsv4_csa_topk_calib v1/v2 | sglang 0.5.14 / 0.5.21 | e23be5a79 (Pro rows: AIC@dc4cacade) / 5c0f54a, graph, single kernel | as above | "structure as sgl-kernel radix topk, guessed"; 0.5.14 v1 block = SGL_TOPK (512/1024); 0.5.21 v1 block is fixed at 1024 and `topk_v2.cuh` was rewritten (+829/-346 lines) | FIX |
| dsa_context / dsa_generation | sglang 0.5.14 / 0.5.21 | e23be5a79 + 08165d078 (skip rows) / 5c0f54a. Context: eager. Decode: graph only when bs ≤ 256 | as above | gen rows at bs 512/1024 are eager but lowered with graph=1; the indexer runs on `alt_stream` under capture (`dsa_indexer.py:480-526`) but is lowered serially; FA3 is lowered with FlashMLA structure; 0.5.21 cites v0.5.14 paths | FIX |
| dsa_context / dsa_generation | trtllm rc20 / rc23 / rc29 | AIC@dec5f4cd2 (legacy) / **AIC@1982d8d4 (upstream only)** / AISim@244b61f, graph | rc23 / rc29 images pinned; vendored kernels not resolved | cites SGLang files. TRT SM90 runs `flash_mla_sparse_fwd` in both phases plus a q head-pad copy and `convert_req_index_to_global`; top-k is `trtllm.indexer_topk_{prefill,decode}` | FIX |
| dsa_context / dsa_generation | vllm 0.24 FLASHMLA_SPARSE | AISim@fe0102c, graph mandatory | vLLM ee0da84a (= v0.24.0), torch 2.11+cu130, CUDA 13.0, FI 0.6.12, FlashMLA vllm-project@a6ec2ba7 | cites SGLang. The fp8 gather is marked "guessed" although it is in vLLM source (`flashmla_sparse.py:635-721`). Top-k is vLLM's `top_k_per_row_*` | FIX |
| dsa_context / dsa_generation | vllm 0.30 FLASHMLA_SPARSE (fp8) and FLASH_ATTN_MLA_SPARSE (bf16) | AISim@7716512 / @743d178 / @244b61f, graph | torch 2.13.0, FI 0.6.18.post1, FlashMLA 0eee43b1, DeepGEMM vllm-project@e1f418c2, vllm-flash-attn 506341a1 | FLASH_ATTN_MLA_SPARSE is lowered with FlashMLA-decode structure, but the actual kernel is FA3 varlen (`flashattn_mla_sparse.py:315-327`, `fa_version=3`) | FIX |
| dsv4_{csa,hca}_{context,generation} | sglang 0.5.14 | AIC@e23be5a79 (relabelled by 93dfd1fd2), graph mandatory; decode under `model_capture_mode` (multi-stream) | as above | v0.5.14 cites OK; FMLA pin wrong; decode overlap not modelled | FIX |
| same | sglang 0.5.21 | AISim@5c0f54a, graph | as above | every SGLang cite is hard-coded to v0.5.14; malformed cite `...deepseek_v4_backend.py@v0.5.21:...` (`lower_sparse.py:924`) | FIX |
| same | vllm 0.24 / 0.25 / 0.30 | d5bad971c / cbaf51b / ee219cc, graph | see JSON | v0.24 line numbers are reused for 0.25 / 0.30 (the indexer moved to `:422-475` / `:523-617`; 0.25 adds `fused_indexer_q_rope_quant`); FMLA and DG pins wrong; `aux_stream_list` overlap not modelled | FIX |
| same | trtllm rc29 | AISim@3c6b058, graph; `do_multi_stream` unset, so serial is correct | rc29 image | `flash_mla.py` cites match; GEMM and indexer not read; all rows guessed | FIX |
| dsv4_hca_attn_module | vllm 0.24 / 0.25 | d5bad971c / cbaf51b, `forward_mqa` only, graph | | FMLA pin wrong; 0.25 line numbers | FIX |

### Findings, most consequential first

1. **SGLang DSA decode graph flag (`dsa_module`, `lower_sparse.py:278`).** The collector times bs 512 and 1024 eagerly: decode `max_bs` is 256 on H200 at tp_size=1 (v0.5.14 `server_args.py:3187-3196`; v0.5.21 `arg_groups/memory_hook.py:150-158`). That is 680 rows per collection lowered with graph=1. Rows that are graph-timed run the indexer on `alt_stream`, which the lowering adds in series.
2. **TRT-LLM DSA is priced with SGLang kernels.** Top-k should be `torch.ops.trtllm.indexer_topk_{prefill,decode}` (TRT `sparse/dsa.py:2073-2332`). The lowering is also missing the q head-pad copy and `convert_req_index_to_global` (`modules/attention.py:2870-2909`). This is consistent with the 2.4x context residual.
3. **vLLM 0.30 FLASH_ATTN_MLA_SPARSE** (194k context rows) is an FA3 varlen kernel, not FlashMLA decode. It should be lowered from vllm-flash-attn@506341a1.
4. **Host work inside the timed region:** SGLang DSA context rows with prefix > 65536 include `init_forward_metadata` (see Timing semantics).
5. **Version-pinned cites are fixed to the first collection** across the whole file:
   - FlashMLA is deepseek-ai@15f13e50 everywhere. The real pins are df022eba (sglang 0.5.14), 3e18517f (sglang 0.5.21, files moved to `csrc/kernels/sm90/`), a6ec2ba7 (vllm 0.24/0.25) and 0eee43b1 (vllm 0.30). The sm90 sparse kernels are structurally the same in all of them (diffs are renames plus V32_NO_ROPE), so the launch fields survive and only the cites change.
   - DeepGEMM is `sgl-project/DeepGEMM@v0.1.3` everywhere. sglang 0.5.21 uses v0.2.0, where `smxx_*` was renamed to `sm90_*` with the same constants. vLLM uses its own pins.
   - SGLang cites are v0.5.14 for 0.5.21 rows.
   - vLLM cites are v0.24 line numbers for 0.25 and 0.30.
6. **dsv4_csa_topk_calib structure is unread.** In 0.5.14 the v1 CTA size equals `SGL_TOPK` (512 Flash / 1024 Pro); in 0.5.21 it is fixed at 1024. v2 was rewritten in 0.5.21. The 0.5.14 v2 structure was never read (decode-flat rows are up to about 10x the prediction).
7. **Verified, can be un-guessed:**
   - vLLM `@eager_break_during_capture` is inert under plain `torch.cuda.graph` (vllm@v0.24.0 `breakable_cudagraph.py:90-97`), so the vLLM DSV4 graph=1 assumption holds.
   - The vLLM fp8 KV gather + upconvert is in vLLM source (`flashmla_sparse.py:635-721`); it does not need to be guessed.
8. **Provenance gaps:**
   - The trtllm rc23 collector exists only in upstream AIC (1982d8d4).
   - These legacy collections have no image digest, so their versions come from the tag's pins: sglang 0.5.14, trtllm rc20, and the vllm 0.24 DSV4 rows.
   - vllm 0.30 DSA rows were collected by three collector commits. 7716512 and 743d178 carry a rope key=None shim that is fixed at 244b61f. The shimmed branch is on the SM100 fp8-query path, so it is believed inert on H200; this is unverified.

### Coverage

Every table and kernel_source present under `sparse_attention/` for h200 is in `TABLES`. No dev-* collections exist in this directory. No tables are present but unlowered.

## MSA (MiniMax-M3 sparse attention) and DSV4.1 (dev) — lowering-source audit

Lowering: `breadth/lower_sparse.py` (`msa_context`, `msa_generation`, `DEV_TABLES`/`dsv41`), doc `LOWER_sparse.md`.
Data: `h200_sxm/{msa,dsv41}` at AISimulate 8ae6b658. 20 entries: 15 FIX, 5 EXCLUDE, 0 PASS.

### Findings, most consequential first

1. **dsv41: exclude all five kernel_sources.** The timed values are host-inclusive eager intervals, not kernel-sequence durations.
   - *Collectors.* Two collectors produced the rows. Both `collector_hash` values were recomputed with `provenance.collector_hash` and match.
     - `AISim f9973d7e:collector/sglang/dsv41_isolated_runner.py` produced the linear, engram and mhc rows (135).
     - `AISim 9706d22c:collector/sglang/dsv41_attention_runner.py` produced the attention rows (2260).
   - *Isolated runner (linear, engram, mhc).* The sequence is `synchronize(); call(); synchronize()`, with `cuda.Event` pairs around each Python method (`LocalIntervals.measure`, :324-364). The stream is idle when the start event is recorded, so each interval is at least the host time to enqueue the launches.
   - *Attention runner.* It times `MQALayer.forward` inside an eager whole 40-layer forward (CUDA graphs disabled, :629-630) and leaves out the wo_b all-reduce.
   - *Engram and mhc are sums of sub-call intervals.* Engram adds 3 calls (`_owned_rows`, `wkv.forward`, `apply_gate`); its all-reduce and the rest of `Engram.forward` are untimed. mHC adds 4 calls.
   - *Reduction.* Each row is the median over samples of the max over TP ranks (`collect_dsv41_module.py:46-92`).
   - *Data signature.* At small shapes latency does not grow with work, which marks a host-time floor:
     - linear: 0.10-0.19 ms flat and non-monotonic for x=1..512;
     - mhc: 0.29-0.39 ms flat;
     - engram: x=2 (0.84 ms) is slower than x=1 (0.26 ms);
     - attention decode: 0.8-2.0 ms flat over bs 1-3.

     This explains the 3-11x under-prediction recorded in LOWER_sparse.md.
   - *Versions.* From collection_meta: torch 2.13.0+cu130 and NCCL 2.30.7. sglang is commit 1aa0e962 (sglang-kernel 0.4.6.post1, flashinfer 0.6.18). DeepGEMM and FlashMLA versions are unknown.
   - *Cites.* The lowering cites DeepGEMM@v0.1.3 (the sglang 0.5.14 pin), and its AIC cite has no commit. Both are mismatches.
   - *Fitting impact.* None today: `common.load` skips `dev-*` (common.py:61), so these rows never reach a fit.
2. **sglang eager rows are host-bound at small shapes, both in context and in generation `topk_radix`.**
   - The collector times 10 back-to-back eager calls between two events (`benchmark_with_power(use_cuda_graph=False)`). The module has no host sync: `extend_seq_lens_cpu` avoids the `.item()` (utils.py:174-181@v0.5.16).
   - Context has a floor of about 0.66-0.70 ms in 0.5.16 and about 0.42 ms in 0.5.21. That covers 39% of 0.5.16 rows and 44% of 0.5.21 rows (rows under 1 ms).
   - On the same shapes, sglang is 15-20x the vLLM graph-timed rows where vLLM is under 50 µs. The ratio falls to about 1.1-1.4x where vLLM is over 0.5 ms.
   - Radix decode at bs 512 and bs 1024 has the same minimum (about 0.40 ms) although bs 1024 does twice the work.
   - Fix: label the floor rows as host-bound and score them separately, or add a host term for graph=0 launches.
3. **The projections are wrong for sglang and TRT-LLM.** `_projections` emits one fused `qkv_index_proj` GEMM, which is the vLLM layout. The other engines differ:
   - sglang (v0.5.16 and v0.5.21) uses two GEMMs, `qkv_proj` and `index_qkv_proj` (minimax_m3.py:523-565). The lowering's own cite shows both.
   - TRT rc23 runs `qkv_proj` plus separate replicated **bf16** `index_q_proj` and `index_k_proj` (`quant_config=None`, modeling_minimaxm3.py:720-740), followed by separate RMSNorms and RoPE.
   - TRT rc29 on SM90 runs `qkv_proj` plus one bf16 `index_qk_proj` (modeling_minimaxm3.py:1065-1090). The fused path needs msa and is off by default (llm_args.py:922-971).
4. **Several collections are cited at another version.**
   - sglang 0.5.21 rows are cited at v0.5.16 ("same structure assumed"). The SM90 dispatch is verified equal at v0.5.21: fa3 with page 128, and fp8_attn_gemm, index cache, Gluon and the score-only kernel all off on SM90. The kernel bodies changed, though: fp8 scale arguments, `_sort_ids_ascending`, and decode autotune pruning.
   - vLLM 0.25 and 0.30 rows are cited at v0.24.0. The grids are unchanged, but the line numbers moved (sparse_attn.py grid: :466 at 0.24, :438 at 0.25, :556 at 0.30). 0.30 also adds fp8 KV scale arguments and block-table metadata (+259 lines in common/sparse_attention.py, unaudited).
5. **The collector cites point at the wrong blob.** `C_AIC` cites `collect_msa_module.py@AISIM_SHA` (HEAD). HEAD matches the 0.5.16 sglang collector and the 0.25 vLLM collector only.
   - The legacy collections (sglang 0.5.16, trtllm rc23, vllm 0.24) are byte-identical to ai-dynamo/aiconfigurator@dbb322e6f. That commit's vLLM and TRT collectors are different blobs from HEAD.
   - Each newer collection was made by its own `collector_ref`: 5c0f54a5, 3c6b058f, cbaf51b6 or ee219cc6. All four hashes were recomputed and match.
   - ee219cc6 is now in aisim-src, so the open note "FA4 v0.30 collector not in clone" is resolved.
6. **Timing is a valid kernel-sequence duration for every graph-timed row.** The graph-timed rows are:
   - vLLM (`allow_graph_fail=False`), warmup 10, 6 runs;
   - TRT triton reference (graph unless msa context);
   - sglang decode at bs ≤256 (`topk_split` rows exactly).

   None of the timed regions flush L2. The ms units match `common.load`.

   TRT rc29 `triton_backend.py` and `triton_kernels.py` are byte-identical to rc23. `triton_sparse_decode.py` cannot be reached from the triton backend, which settles the LOWER_sparse.md open question. `triton_metadata.py` and `common.py` changed and are not audited.
7. **Coverage.** There is no vLLM 0.25.0 `msa_generation_module` table. All MSA rows are lowered, and there are no dev collections under `msa/`.

### Provenance table — MSA

| table | collection / kernel_source | collector@commit (timed region) | versions | lowering cite | verdict |
|---|---|---|---|---|---|
| context | sglang 0.5.16 / prefill_triton_sparse | AIC dbb322e6f (= HEAD blob); eager loop of 10, host floor 0.66 ms | v0.5.16 image @7b6a35df; torch 2.11.0; sgl-kernel 0.4.5; Triton 3.6.0 (torch pin) | v0.5.16 ✓; projections ✗ | FIX |
| context | sglang 0.5.21 / prefill_triton_sparse | AISim 5c0f54a5 (hash ✓); eager, floor 0.42 ms | image @b1259f3e; torch 2.13.0; sgl-kernel 0.4.7; Triton 3.7.1 (pin) | cites v0.5.16 ✗; projections ✗ | FIX |
| context | trtllm rc23 / default | AIC dbb322e6f (blob 9689b70); graph replay | rc23 image @316b840a; torch 2.11-2.13a; triton 3.6.0; FI 0.6.15 | attention ✓; projections ✗; collector blob ✗ | FIX |
| context | trtllm rc29 / default | AISim 3c6b058f (hash ✓); graph replay | rc29 image @124da3f1; torch 2.14.0; triton 3.8.0; NCCL 2.30.7 | attention ✓ (identical file); projections ✗ | FIX |
| context | vllm 0.24.0 / MiniMaxM3SparseTritonImpl | AIC dbb322e6f (blob dafbb52); graph | image @251eba5c; torch 2.11.0; FI 0.6.12 | kernels ✓; collector blob ✗ (cite-only) | FIX |
| context | vllm 0.25.0 / same | AISim cbaf51b6 (hash ✓); graph | image @e1c1ff1a; torch 2.11.0; FI 0.6.13 | cites v0.24.0 ✗ (grids equal) | FIX |
| context | vllm 0.30.0 / same | AISim ee219cc6 (hash ✓); graph | image @8a69ffad; torch 2.13.0; FI 0.6.18.post1 | cites v0.24.0 ✗ | FIX |
| generation | sglang 0.5.16 / topk_split | AIC dbb322e6f; graph (bs ≤256) | as context | kernels ✓; projections ✗ | FIX |
| generation | sglang 0.5.16 / topk_radix | AIC dbb322e6f; eager (bs 512/1024), floor 0.40 ms | as context | graph=0 ✓; projections ✗ | FIX |
| generation | sglang 0.5.21 / topk_split | AISim 5c0f54a5; graph | as context | v0.5.16 ✗ | FIX |
| generation | sglang 0.5.21 / topk_radix | AISim 5c0f54a5; eager | as context | v0.5.16 ✗ | FIX |
| generation | trtllm rc23 / default | AIC dbb322e6f; graph; re-keyed step−1 (L=step+1 consistent) | as context | projections ✗ | FIX |
| generation | trtllm rc29 / default | AISim 3c6b058f; graph | as context | projections ✗ | FIX |
| generation | vllm 0.24.0 | AIC dbb322e6f; graph | as context | collector blob ✗ (cite-only) | FIX |
| generation | vllm 0.30.0 | AISim ee219cc6; graph | as context | v0.24.0 ✗ | FIX |

### Provenance table — dsv41 (`dev-1aa0e962`, DEV_TABLES only)

| kernel_source | rows | collector@commit (timed region) | verdict |
|---|---|---|---|
| deepseek_v4.MQALayer.forward | 2260 | AISim 9706d22c dsv41_attention_runner (hash ✓); per-layer events in eager full forward; all-reduce excluded; flat 0.8-2 ms (decode) | EXCLUDE |
| MergedColumnParallelLinear.forward / Fp8LinearMethod | 30 | AISim f9973d7e dsv41_isolated_runner (hash ✓); single call on idle stream; flat 0.10-0.19 ms for x ≤512 | EXCLUDE |
| RowParallelLinear.forward / Fp8LinearMethod | 30 | same; flat about 0.16-0.20 ms | EXCLUDE |
| Engram apply_gate + _owned_rows + wkv | 60 | same; sum of 3 sub-calls, partial module, non-monotonic | EXCLUDE |
| DecoderLayer _hc_mix_and_combine + hc_post | 15 | same; sum of 4 sub-calls, flat 0.29-0.39 ms | EXCLUDE |

dsv41 versions: torch 2.13.0+cu130 and NCCL 2.30.7 (collection_meta abi), image sha256:c4ca6511, sglang@1aa0e962 (sglang-kernel 0.4.6.post1, flashinfer 0.6.18). DeepGEMM, FlashMLA and Triton are unknown.

## comm_misc (comm/*, quantize/*, mlp/*, mhc/*), H200 SXM

74 entries, one per (table, kernel_source, collection): 18 PASS, 35 FIX, 19 EXCLUDE, 2 UNVERIFIABLE. Per-entry detail: `audit_moe_sparse_comm.json`. There are no `dev-*` collections in these tables.

### Findings, most consequential first

1. **quantize/computescale is never a kernel duration. EXCLUDE all 6 collections.** In every framework the collector records `max(0, T_dynamic − T_static)`, and each term is a CUDA graph of 5 calls divided by 5.
   - Sources: aic@d5bad971c `collector/vllm/collect_computescale.py`, aic@dec5f4cd2 trtllm, aic@e23be5a79 sglang, and aisim@ee219cc / 3c6b058 / 5c0f54a.
   - SGLang subtracts 4 unrelated torch elementwise ops from a fused per-token kernel.
   - The vLLM kernel_source `dynamic_per_token_scaled_fp8_quant_minus_static_scaled_fp8_quant` is exactly this difference.
2. **Eager custom_allreduce rows are host-bound. EXCLUDE all 9 `*_eager` sources.** The timed region is CUDA events around a host loop of `all_reduce(input.clone())` (collect_all_reduce.py, aisim@71650b7c8:531-785).
   - Small messages sit on a flat floor of 20-80 µs, against 2.4-7 µs for graph rows. Example: vllm/0.31 at n=8, 128 elements: eager 51 µs, graph 3.0 µs.
   - The floor varies 2.5× across releases, which reflects Python dispatch cost, not hardware.
3. **moe_a2a: EXCLUDE both collections.** Collector aic@65aab00d1 (`wideep/{vllm,trtllm}/collect_moe_a2a.py`).
   - Each phase is a single eager call, CUDA-event timed after a sync, so the GPU is idle when timing starts.
   - HT dispatch also contains the CPU spin on `moe_recv_counter` plus a host allocation.
   - Units: µs (`latency = transmit_us + notify_us`, with notify 0). The loader's ×1e-6 is correct.
   - The installed DeepEP is 73b6ea4a (vLLM) / 5be51b22 (TRT), not the v1.2.1 the lowering cites.
4. **nccl/2.30.7 (`torch.distributed.nccl.all_reduce`): EXCLUDE.** It comes from the DSV4.1 native runner (aisim@f9973d7:`collector/sglang/dsv41_native_runner.py:296-330`): one eager `dist.all_reduce` timed from an idle GPU with no barrier. It reads a flat 26-28 µs, against ~9 µs in nccl-tests.
5. **custom_allreduce sglang/0.5.6.post2 (`TRTLLM`): EXCLUDE as a duplicate.** The parquet says framework=TRTLLM, version=1.2.0rc5, and its latencies are byte-identical to trtllm/1.2.0rc5.
6. **The SGLang 0.5.20 graph path is wrong (FIX).** CustomAllReduceV2 was rewritten at 0.5.20:
   - per-mode heuristics in `configs/custom_all_reduce_v2.py:231-279`;
   - multicast 2-shot for n≥4;
   - graph n=8 at 128K/128K, 2-shot up to 32M, MC 512K-128M.

   The lowering applies the 0.5.14 table while citing v0.5.20.
7. **vLLM 0.31 graph path is missing NCCL symmetric memory (FIX).** The collection ran with `VLLM_USE_NCCL_SYMM_MEM=1`, so for n≥4 `should_nccl_symm_mem_allreduce` (`all_reduce_utils.py:109-156` @v0.31.0) routes S≤16K and S≥128K/512K to NCCL symmetric memory ahead of custom AR. The lowering never takes this branch.
8. **deepep_normal (FIX).**
   - 0.5.12 is timed with `utils.bench` (CUDA events per call in an eager loop), not bench_kineto. Each timed call also runs `cached_notify_dispatch` / `cached_notify_combine` (`deep_ep.cpp:417,596` @v1.2.1).
   - Both collections record the best over tuned chunk sizes (nvl 4..32 for intranode; nvl×rdma for internode), but the lowering uses the default `DEEPEP_CHUNK` table.
   - The DeepEP commit for 0.5.6.post2 is unpinned: Dockerfile.deepep clones main at build time.
9. **mlp (FIX).** A collector does exist: aic@85bee563e `collector/sglang/collect_wideep_mlp.py`.
   - It is graph-timed through `helper.benchmark_with_power`, which raises if capture fails. The lowering assumes eager.
   - The DeepGEMM configs come from sglang 0.5.14, but this collection pins sgl-kernel 0.3.19 and torch 2.9.1.
10. **mhc (FIX for everything except vLLM 0.24/0.25).**
    - SGLang and TRT-LLM rows are lowered with vLLM's tilelang structure and cites. TRT-LLM rows actually run `mhc_cuda.py` mhc_gemm_rms_{dg,fma} plus `mhc_post_mapping`.
    - vLLM 0.30/0.31 cite v0.24.0 line ranges, although `kernels/mhc` changed by about 2.4k lines.
    - The 0.31 `norm=fused` rows include RMSNorm work that is not modelled.
    - The collector_ref 572c7ba (vLLM 0.31, SGLang 0.5.20) is absent from both clones. Only the all-reduce collector_hash matched a file (aisim@71650b7c8).
11. **TRT-LLM custom AR.**
    - rc5: FIX, the rc5 strategy table differs from the rc20 table the lowering uses.
    - rc10: UNVERIFIABLE, because the collector did not set `TLLM_DISABLE_ALLREDUCE_AUTOTUNE`, so the call went through `tunable_allreduce`.
    - rc20: PASS.
12. **Cite-only FIXes (code identical across the two refs):** scale_matrix vllm/0.30 (cites v0.24), trtllm rc29 (cites rc20), and the sglang torch cites, which carry no ref.

### Provenance tables

| family | collection | collector@commit | versions | timing | lowering cite | verdict |
|---|---|---|---|---|---|---|
| custom_allreduce graph | vllm 0.14/0.18/0.19/0.24 | aic collect_all_reduce.py (5 ARs per graph, events) | torch 2.9.1 / 2.10 / 2.10 / 2.11 (req pins); legacy meta | graph replay | V@v<ver> | PASS (0.14 n=8 1 MiB row anomalous) |
| custom_allreduce graph | vllm 0.31 | aisim@71650b7c8 (hash match) | image digest, torch 2.13, FI 0.7.0.post1 | graph | V@v0.31.0, misses NCCL-symm | FIX |
| custom_allreduce graph | sglang 0.5.9/0.5.10/0.5.14 | aic collect_all_reduce.py | sgl-kernel 0.3.21 / 0.4.1 / 0.4.4 | graph | G@v<ver> | PASS |
| custom_allreduce graph | sglang 0.5.20 | aisim@71650b7c8 | image digest, torch 2.13 | graph | 0.5.14 thresholds | FIX |
| custom_allreduce eager | all 9 | same | - | host-bound loop | - | EXCLUDE |
| custom_allreduce TRT | 1.2.0rc5 / rc10 / rc20 | aic@13669a1 / 297f150 / dec5f4c | legacy | graph | T@rc20 table | FIX / UNVERIF / PASS |
| custom_allreduce TRT | sglang 0.5.6.post2 | duplicate of rc5 | - | - | - | EXCLUDE |
| nccl | 2.23, 2.26.2, 2.29.2 | aic collect_NCCL.py / network/collect_nccl.py (nccl-tests -c 0, time column µs→ms) | version labels only | back-to-back GPU-bound | N@v<ver> | PASS |
| nccl | 2.30.7 torch | aisim@f9973d7 dsv41_native_runner | torch 2.13.0+cu130, NCCL 2.30.7 | single eager call | - | EXCLUDE |
| moe_a2a | vllm 0.24, trtllm rc11 | aic@65aab00 | DeepEP 73b6ea4a / 5be51b22 | single eager call + host spin, µs | DE@v1.2.1 | EXCLUDE |
| deepep_normal | 0.5.12 | aic@0c746cb test_intranode + bench (events) | DeepEP 9af0e0d=v1.2.1 | eager event loop, tuned chunk | bench_kineto / default chunk | FIX |
| deepep_normal | 0.5.6.post2 (H200 = 2-8 nodes) | aic@85bee56 deep_collector test_internode (bench_kineto) | DeepEP unpinned | kernel time, tuned chunk | default chunk | FIX |
| deepep_ll | 0.5.12 | aic@0c746cb test_low_latency bench_kineto | v1.2.1 | kernel time | DE@v1.2.1 | PASS |
| deepep_ll | 0.5.6.post2 | aic@85bee56 | DeepEP unpinned | kernel time | v1.2.1 | UNVERIFIABLE |
| computescale | all 6 | per-fw collect_computescale.py | - | difference of graphs | - | EXCLUDE |
| scale_matrix | vllm 0.24, trtllm rc20 | same | - | graph x5 /5 | matching | PASS |
| scale_matrix | vllm 0.30, trtllm rc29, sglang 0.5.14/0.5.21 | same | - | graph | wrong/no ref | FIX (cite) |
| mlp | sglang 0.5.6.post2 (x2) | aic@85bee56 collect_wideep_mlp.py | torch 2.9.1, sgl-kernel 0.3.19 | graph | "no collector", eager, 0.5.14 DeepGEMM | FIX |
| mhc | vllm 0.24 / 0.25 | aic@d5bad97 / aisim@cbaf51b | torch 2.11 | graph, num_sites 2 | V@v0.24.0 (identical at 0.25) | PASS |
| mhc | vllm 0.30 / 0.31 | aisim@7716512 / ~71650b7c8 | torch 2.13 | graph | V@v0.24.0 | FIX |
| mhc | sglang 0.5.14 / 0.5.20 / 0.5.21, trtllm rc20 / rc29 | aic@e23be5a, ~71650b7c8, aisim@5c0f54a, aic@8cb6658, aisim@3c6b058 | images | graph | vLLM cites | FIX |

