# Round 3: leverage ledger

This ledger ranks the open accuracy and speed items. Each item names the error or wall time it should remove,
its owner, and the gate it serves (GATES.md amendment 7). A refit happens once per integration
step, from a frozen snapshot. Before that, an agent reports at fixed theta only.

## Accuracy, ranked by expected share of the gap to the noise floor

| # | Item | Removes | Gate | Owner | Status |
|---|---|---|---|---|---|
| A1 | Graph-replay pricing (t_drv per replay plus per-node dispatch) and an aggregate L2 cap, both in launch.py | The shared t_launch distortion: comm small AR, linear conv, TRT HCA, every small graph kernel | K1, K2 | comm agent | running |
| A2 | Unify compose.py with stepmodel recipes (step/shared.py) | e2e is missing every FPM fix (CPU floor, symm-mem AR, router, q quant); ratio 0.45-1.62 | S1, S2, E1 | FPM agent | running |
| A3 | Registers for JIT/Triton kernels, via CI compile | Triton MoE 1.1-1.3x, Triton hd256 2.6-3.3x, Triton linear, Inductor quant | K1, S2 | CI agent | running |
| A4 | FlashInfer CUTLASS and DeepGEMM grouped MoE at large M | 1.29x and 0.79x on the FPM tep and MiniMax backends, so prefill | S2, E1 TTFT | MoE agent | running |
| A5 | KV capacity: BLIS ports vLLM's formula exactly but charges 0 for post-snapshot growth (workspaces, NCCL lazy buffers) in 127/142 dev cells, so its budget is too high. Fix by measuring it from server logs (vLLM 'GPU KV cache size'); diagnostic variant pins the logged figure. Second-wave TTFT not found in code; per-request data and logs needed | KV capacity in every e2e cell; Qwen3.5 TTFT -98% | E1 | config-audit agent | running |
| A6 | Recipe bugs: M3 capture size, DSV4 v0.21 mixed steps, capture-size list in scenarios | M3 ITL +80-116%, DSV4 throughput +141% | E1 | FPM agent | running |
| A7 | Per-SM L2 rate (amendment-8 case) | CUTLASS block-scaled swap 1.4-1.6x | K1 | register agent | running |
| A8 | Sparse pass 2 (unreached families, TRT FlashMLA 2.3x) | sparse, 24% of budget | K1 | sparse agent | running |
| A9 | MLA group, KDA, Mamba2 token-major, _g_conv | mla, 10% of budget, and linear tails | K1 | linear agent | running |
| A10 | mhc TileLang, DeepEP, NCCL tuning | the comm_misc tail | K1 | comm agent (after A1) | queued |
| A11 | Host/admission TTFT (MiniMax TP8 20-35 ms) and the tep4 35 ms CPU gap | e2e TTFT, FPM prefill | S2, E1 | after A2 | queued |
| A12 | Stratified sampling (few-CTA rows, single-wave rows) in the combined refit | weak lat, bw_sm, t_drv | K3 | register agent | ready |
| A13 | Combined refit (waves+physical vs physical-safe), choose by S2, then rescore FPM and e2e dev | the integration step | all | main | r3u done (t_pyop unit fix); FPM pooled .103 |

**r3u (2026-12-18): t_pyop unit fix.** The harness counted 1 t_pyop per eager launch of a module forward, and the step
model counts 1 per binding call or frame, so r3x fitted t_pyop = 18.5 us. With 12 fine units per Python-issued launch
(COEFFICIENTS.md 5b), the refit gives t_pyop = 2.96 us. S2: .169 (physical-safe, chosen) and .169 (physical), against
.166 at r3x. Per-node constant t_launch + c_cta = 3.05 us; no coefficient at a bound.
FPM dev median |err|: decode .104, prefill .102, pooled .103 (bias -.088). BLIS today: .171 / .216 / .212. r3b: .101 /
.114 / .111.
Residual ranking at r3u: under-prediction across all modes, bias -0.09.
- Largest excess: prefill at 256-2048 tokens, in dep4 (-.17), pure-tp4 (-.12) and dep2 (-.11). MoE is 57-78% of
  the predicted step.
- The dep 1-token floor is 17-19 ms measured against 9.5-9.8 ms predicted, so about 8 ms of DP-only work is unpriced.
- The decode median is 9-12% in every mode, against the S1 gate of 5%.

## Speed, ranked by e2e wall time

| # | Item | Target | Owner | Status |
|---|---|---|---|---|
| S1 | Pure-Go step IR: tables over T, attention as aggregates times precomputed matrices, flags not env | hook e2e at most baseline, <1 us/step | step-model agent | running |
| S2 | BLIS engine speed: profile, exact hot-path fixes, decode macro-stepping (affine regimes) | >=10x baseline e2e, byte-identical | sim-speed agent (own branch) | running |
| S3 | Prefix-consistent MoE draws (approved; ITERATIONS.md entry before scoring) | MoE table build from hours to seconds | step-model agent | running |
| S4 | Lowering cache and loop.py | theta-only refit loop in seconds | done | done |

## Rules for every item

- Structure comes from code at the version that ran; prices come only from theta.
- A new coefficient needs amendment 8.
- Held-out e2e and sealed FPM data stay closed until development converges.
- Speed changes must stay exact.
- Commit and push to the fork after each integration step, after the name scan.


## Per-node constant drivers (under-predicted families, bias < -0.15)

Computed at the r3ab0 light refit (physical-safe, init r3x-physical-safe, frozen snapshot of the tree), where
t_launch = 2.141 us. Gradient share = the family's share of the total d loss / d log t_launch over families that
pull it up. "t_launch if removed" = one Gauss-Newton step with that family's rows taken out. No single family moves
t_launch by more than 1.6%: the constant is a collective average, so only fixing several of these together brings
it down (waves-1 c_cta and serial multi-stream dispatch were tested and not kept; LOWER_comm_misc.md Round 3 (e)).
Owner = the lowering file of the family's group.

| rank | family | group | owner | bias (log) | t_launch if removed (us) | gradient share | suspected missing work |
|---|---|---|---|---|---|---|---|
| 1 | kda/fused_sigmoid_gating_delta_rule_update | linear | lower_linear.py | -0.20 | 2.106 | 0.064 |  |
| 2 | moe/moe_torch_flow/w4a16_mxfp4 | moe | lower_moe.py | -0.62 | 2.107 | 0.062 | fallback CUTLASS tile shared-memory traffic (smem_bytes, MoE agent) |
| 3 | kda/kda_fused_decode | linear | lower_linear.py | -0.22 | 2.119 | 0.040 |  |
| 4 | mamba2/causal_conv1d_fn_token_major | linear | lower_linear.py | -0.36 | 2.120 | 0.039 | routed to linear agent (token-major conv) |
| 5 | nccl/NCCL/half | comm_misc | lower_comm_misc.py | -0.35 | 2.121 | 0.037 | host: 4 event/stream API calls + plan build (~2.2 us, no coefficient); ~0.3 us/hop unexplained |
| 6 | gemm/trtllm.fp8 | gemm | lower_gemm.py | -0.22 | 2.122 | 0.034 |  |
| 7 | msa_generation_module/default/bfloat16 | sparse | lower_sparse.py | -0.25 | 2.123 | 0.034 |  |
| 8 | nccl/NCCL/int8 | comm_misc | lower_comm_misc.py | -0.37 | 2.123 | 0.032 | as NCCL half |
| 9 | moe/sglang_fused_moe_triton/w4a16_mxfp4 | moe | lower_moe.py | -0.31 | 2.125 | 0.030 |  |
| 10 | moe/vllm_gptossmxfp4moe_triton_oaitritonmxfp4expertsmonolithic/w4a1... | moe | lower_moe.py | -0.27 | 2.125 | 0.029 |  |
| 11 | moe/vllm_marlin_int4_moe/int4_wo | moe | lower_moe.py | -0.72 | 2.126 | 0.027 |  |
| 12 | dsa_generation_module/default/bfloat16 | sparse | lower_sparse.py | -0.35 | 2.127 | 0.026 |  |
| 13 | mla_bmm/trtllm_fp8_block_scaling_bmm_out/fp8 | mla | lower_mla.py | -0.20 | 2.129 | 0.021 |  |
| 14 | context_attention/torch_flow/bfloat16 | attention | lower_attention.py | -0.19 | 2.130 | 0.021 |  |
| 15 | moe/vllm_mxfp4_moe/w4a16_mxfp4 | moe | lower_moe.py | -0.41 | 2.132 | 0.017 | routed to MoE agent (mxfp4 path) |
| 16 | context_attention/torch_flow/fp8 | attention | lower_attention.py | -0.18 | 2.132 | 0.016 |  |
| 17 | dsv4_csa_generation_module/FLASHMLA_SPARSE_DSV4/bfloat16 | sparse | lower_sparse.py | -0.19 | 2.132 | 0.016 |  |
| 18 | generation_attention/vllm_flash_attn_fa4/bfloat16 | attention | lower_attention.py | -0.46 | 2.133 | 0.014 |  |
| 19 | moe/sglang_fused_moe_triton/bfloat16 | moe | lower_moe.py | -0.18 | 2.134 | 0.013 |  |
| 20 | dsv4_csa_generation_module/compressed_flashmla/bfloat16 | sparse | lower_sparse.py | -0.17 | 2.134 | 0.013 | side-stream nodes dispatched serially (test (b): 0.200 -> 0.162) |
| 21 | dsa_context_module/default/bfloat16 | sparse | lower_sparse.py | -0.56 | 2.135 | 0.012 |  |
| 22 | gdn/chunk_gated_delta_rule_flashinfer | linear | lower_linear.py | -0.22 | 2.135 | 0.011 |  |
| 23 | context_attention/vllm_flash_attn_fa4/bfloat16 | attention | lower_attention.py | -0.25 | 2.136 | 0.009 |  |
| 24 | context_attention/vllm_flash_attn_fa3/bfloat16 | attention | lower_attention.py | -0.18 | 2.136 | 0.008 |  |
| 25 | generation_attention/torch_flow/bfloat16 | attention | lower_attention.py | -0.27 | 2.136 | 0.008 |  |
| 26 | context_mla/flash_attention/bfloat16 | mla | lower_mla.py | -0.20 | 2.137 | 0.008 |  |
| 27 | mhc_module/vllm.model_executor.layers.mhc.hc_expand | comm_misc | lower_comm_misc.py | -0.26 | 2.137 | 0.007 |  |
| 28 | context_attention/triton/bfloat16 | attention | lower_attention.py | -0.26 | 2.137 | 0.007 |  |
| 29 | mhc_module/vllm.model_executor.layers.mhc.hc_contract | comm_misc | lower_comm_misc.py | -0.18 | 2.138 | 0.006 |  |
| 30 | mhc_module/sglang.kernels.ops.layernorm.mhc.hc_expand | comm_misc | lower_comm_misc.py | -0.27 | 2.138 | 0.005 |  |
| 31 | moe/vllm_modeloptfp8moe_flashinfer_cutlass_flashinferexperts/fp8 | moe | lower_moe.py | -0.18 | 2.139 | 0.003 |  |
| 32 | wideep_deepep_normal/deepep/dispatch | comm_misc | lower_comm_misc.py | -0.35 | 2.139 | 0.003 | as combine (smaller) |
| 33 | kda/chunk_kda | linear | lower_linear.py | -0.20 | 2.139 | 0.003 |  |
| 34 | wideep_deepep_normal/deepep/combine | comm_misc | lower_comm_misc.py | -0.46 | 2.139 | 0.003 | 13-35 us gap not in the handshake count; unexplained |
| 35 | moe/sglang_flashinfer_cutlass_moe/bfloat16 | moe | lower_moe.py | -0.39 | 2.140 | 0.002 |  |
| 36 | msa_generation_module/sglang_minimax_decode_triton_sparse_topk_radi... | sparse | lower_sparse.py | -0.44 | 2.140 | 0.002 |  |
| 37 | mhc_module/sglang.kernels.ops.layernorm.mhc.hc_contract | comm_misc | lower_comm_misc.py | -0.16 | 2.140 | 0.002 |  |
| 38 | msa_context_module/sglang_minimax_prefill_triton_sparse/bfloat16 | sparse | lower_sparse.py | -0.28 | 2.140 | 0.001 |  |
| 39 | kda/causal_conv1d_fn_qkv3 | linear | lower_linear.py | -0.16 | 2.141 | 0.000 |  |
| 40 | glm53_attention_module/vllm0.31.0\|Glm5NextMLAAttention\|SparseAttnIn... | mla | lower_mla.py | -0.27 | 2.141 | -0.000 |  |
| 41 | glm53_attention_module/sglang0.5.20\|DeepseekV2AttentionMLA\|IndexerK... | mla | lower_mla.py | -0.21 | 2.141 | -0.000 |  |
| 42 | wideep_deepep_ll/deepep/combine | comm_misc | lower_comm_misc.py | -0.54 | 2.141 | -0.000 | kineto time includes peer issue skew (tm 3: no t_launch leverage) |
| 43 | wideep_deepep_ll/deepep/dispatch | comm_misc | lower_comm_misc.py | -0.47 | 2.141 | -0.000 | as LL combine |

## Kernel-family round 3k: missing launches (lowering only, combined refits)

Refits: run_breadth.py --per-family 300 --folds 3 --starts 3 --stratify regimes --init r3b, waves form, on a copy of
the tree (kf0 = HEAD lowerings, the baseline; r3k = this round). Results: breadth/results/breadth-h200_sxm-r3k-*.json.

| refit | theta map | in | S1 | S2 | K2 (in <= 2x floor) | t_launch | c_cta | t_launch + c_cta | at bound |
|---|---|---|---|---|---|---|---|---|---|
| kf0 (baseline) | physical-safe | 0.1528 | 0.1618 | 0.1657 | 15 | 1.959 us | 1.123 us | 3.082 us | none |
| kf0 (baseline) | physical | 0.1606 | 0.1614 | 0.1665 | 14 | 2.100 us | 0.965 us | 3.065 us | none |
| r3k | physical-safe | 0.1519 | 0.1609 | 0.1653 | 15 | 1.939 us | 1.122 us | 3.062 us | none |
| r3k | physical | 0.1615 | 0.1614 | 0.1662 | 13 | 2.087 us | 0.966 us | 3.053 us | none |

Selected map (lower S2): physical-safe.

| family | change | bias before -> after | error before -> after |
|---|---|---|---|
| gemm/trtllm.fp8 | + memset node, amax kernel (rc20: 1024 x 1024 grid), scale cast; quant_pass n_kernels was dropped (LOWER_gemm.md) | -0.210 -> +0.299 | 0.194 -> 0.348 |
| moe/moe_torch_flow/w4a16_mxfp4 | + F.pad (fill + copy), rc29 router ne / div and unpad copy (LOWER_moe.md Round 3k) | -0.646 -> -0.543 | 0.476 -> 0.419 |

Read and left as they are (no code-derived gap found this round): vllm_marlin_int4_moe (the wna16 CUDA kernel's
per-thread strided 16 B weight loads and its local-memory accumulator; no coefficient for strided-sector DRAM
efficiency), NCCL (needs a t_api coefficient in launch.py, amendment 8 candidate, see LOWER_comm_misc.md Round 3 (d)),
mamba2 token-major conv (needs the rc29 SASS), the sglang Triton MoE families (mid-T throughput, registers from CI).
gemm/trtllm.fp8 now over-predicts because its five graph nodes measure about 2.4 us each against the fitted
3.06 us: it is the clearest single-family evidence that the per-node constant is too high.

## Round-4 MoE drivers (Round 11, 2026-12-18)

| # | Item | Evidence | Status |
|---|---|---|---|
| M1 | In-step EP decode deficit at B > 64 (tep2 bias -.10): not the MoE kernel | Round 11: M2.7 FI kernel rows within .02 at every T with C_PERSIST + C_DG_SLOTS, FPM EP decode unchanged or worse | open |
| M2 | c_cta per tile round in persistent launches and per wave in multi-CTA memory-bound launches (launch form, launch.py owner) | FI fp8_block T 16-64 +.08 is 24 x c_cta; Triton BM16 T 32 +.08 is 18 x c_cta; measured both ~HBM. Packing every persistent MoE GEMM pushes CUTLASS ptr-array families further under (modelopt fp8 -.16 -> -.46), so c_cta stands in for unstated per-tile work there | open |
| M3 | vLLM 0.19 wna16 Triton (vllm_marlin_int4_moe, -.80) | compiled (cubin_facts.yaml jit moe_triton_wna16, run 50440551681): 35 issue slots per weight element per CTA (12 priced), plain LDG of B and scales (1 round trip per k-step), 168 regs at BM64. Prototype at r10a theta: Triton-path rows -.88 -> +.06..+.11 at T >= 32 | ready, not applied (round closed) |
| M4 | vLLM 0.19 moe_wna16 CUDA path (T k / E_local <= 6), -.7..-.95 | needs the v0.19 wheel SASS (PROVENANCE entry in cubin_facts.py) | open |
| M5 | mamba2 token-major conv (-.54) | TRT wheel SASS run pushed ([sass-trt], exp/kernel-compile 2e2671133); not ingested | open |
| M6 | mxfp4 matmul_ogs throughput (registers), DSA generation module (-.34) | not started | open |
