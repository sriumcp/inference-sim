# Oracle composition: kernel pricing vs composition (FPM development cells only)

Script: `step/oracle.py` (fits nothing; reads only MiniMax-M2.7 / vLLM 0.25.1 FPM rows through
`run_step.load_dev`, GATES.md amendments 5-7). Log and tables: `step/results/oracle.log`,
`step/results/oracle-*.csv`. Fake giant-KV decode rows (196) are scored apart, as in run_step.

## Method
For each op of the compose.py step (same ops, shapes, host terms, overlap rule `max(H, G) + serial +
host_serial`), the GPU time of every unique op shape is replaced by

    G_oracle = G_step_model - G_table_model + t_measured

`t_measured` is the AISimulate H200 latency of the same kernel source, log-log interpolated between
bracketing grid shapes. `G_table_model` is the breadth lowering of that AISimulate row at the query shape
(the model's price for the collector's own call, same theta). So the kernel-pricing error is removed,
and every step-vs-collector difference stays model-priced: cold L2 vs the collector's copy protocol,
uniform-random vs AISimulate `balanced` routing, the run's FA3 split cap, the q-quant launch, eager
copies. Coverage is the share of oracle GPU time that is not model-priced.

Tiers:
- **strict**: exact or interpolated shapes only.
- **proxy**: strict, plus log-log extrapolation up to 2x past a grid edge on the token/size axis, plus
  prefill attention with a KV prefix. The context table has sq == sk only, so for prefix rows the
  ratio measured/model is taken at (b, isl=sq) and (b, isl=sk) and their geometric mean is applied to
  the step's prefix shape. The two ratios agree to within a median |ln| of 0.06-0.11. 94% of prefill
  rows have a prefix, so prefill attention is proxy-only.

### Counterparts
All sources are aisimulate@8ae6b658, systems/data/h200_sxm. Version gap: vLLM v0.25.0 -> v0.25.1 has
no diff under csrc, model_executor, v1/attention or distributed. The only diff is in
compilation/passes/fusion/allreduce_rms_fusion.py: an extra_check on the static-quant FP8/NVFP4
patterns, which this run does not use. Requirements are identical. custom_all_reduce.{cuh,cu,py} have
no diff from v0.24.0 to v0.25.1.

| op | table / kernel_source / collection | match (r2 run) | median meas/model of collector call |
|---|---|---|---|
| qkv_proj, o_proj | gemm_perf, DeepGemmFp8BlockScaledMMKernel (M>=32) / FlashInferFp8BlockScaledMMKernel (M<32), fp8_block, vllm/0.25.0 | 306/306 shapes; FlashInfer M=24 extrapolated (proxy) | 1.15 / 1.10 |
| attention decode | generation_attention_perf, vllm_flash_attn_fa3, kv fp8, hd128, vllm/0.25.0; axes batch, step | 5054 interp/exact (strict) | see log |
| attention prefill | context_attention_perf, same filters; axes batch, isl | strict only when the row has no prefix; 26538 ratio (proxy) | 1.48 (pooled) |
| moe | moe_perf, vllm_fp8moe_triton_tritonexperts (ep1) / vllm_fp8moe_flashinfer_cutlass_flashinferexperts (ep>1), fp8_block, H3072 I1536 E256 k8, `balanced`, vllm/0.25.0 | 444/444; dep4 tokens >16384 extrapolated | 1.11 (shape-dependent, below) |
| AR (non-fused, tp4 T>341) | custom_allreduce_perf, vLLM_custom_graph, vllm/0.24.0; nccl_perf all_reduce, nccl/2.26.2 | 62/306 | 1.16 |
| dp_comm | nccl_perf all_gather / reduce_scatter, half, nccl/2.26.2 (nccl-tests; the version column says 2.29.2; NCCL in the 0.25.1 image not verified) | 204/204 each | 1.45 / 1.39 |
| lm_head + head comm | gemm_perf torch.nn.functional.linear bf16 (n=VOCAB/tp; tp2 extrapolated, tp1 none); custom AR; nccl all_gather | 804/1204 | 0.96 / 1.14 / 1.28 |
| **unmeasured** | fused FlashInfer AR+add+RMSNorm (tp decode), MiniMax Lamport q/k-norm, rope, Inductor add+RMSNorm, fp32 router GEMM, embedding, final norm, sampler, block table, all host terms | - | - |

Coverage (proxy): decode 0.76-0.93, prefill 0.76-0.94.

## Composition bug found: compose.py head alts
`compose.lower_head` gives the lm_head GEMM's cuBLAS candidates alts 0..77 but every other head launch
alt 0 only. `price()`'s min over alts therefore usually picks a GEMM-only alt and drops the sampler,
embedding, final norm, logits all_gather and block-table upload. The effect is 0.3-3.6% of the step,
largest at decode B129-1024. `oracle.py` reports `compose_asis` (compose.price exactly, asserted to
1e-6) and `model` (head fixed). The oracle uses the fixed head. compose.py itself is not changed.

## Error: model vs oracle, r2 theta (median |rel err| / median bias, %)
| mode, kind | compose as-is | model (head fixed) | oracle strict | oracle proxy | coverage strict / proxy |
|---|---|---|---|---|---|
| pure-tp2 decode | 13.1 / +13 | 15.0 / +15 | 17.6 / +17 | 17.4 / +17 | 0.90 / 0.91 |
| pure-tp4 decode | 12.8 / +12 | 14.9 / +14 | 21.2 / +21 | 21.2 / +21 | 0.85 / 0.85 |
| tep2 decode | 6.1 / +1 | 6.2 / +3 | 7.2 / +7 | 7.3 / +7 | 0.90 / 0.91 |
| tep4 decode | 10.4 / +9 | 12.2 / +11 | 15.3 / +15 | 15.3 / +15 | 0.82 / 0.83 |
| dep2 decode | 7.0 / 0 | 7.0 / +1 | 7.0 / +7 | 7.0 / +7 | 0.91 / 0.91 |
| dep4 decode | 4.2 / +2 | 5.6 / +3 | 9.8 / +10 | 9.7 / +10 | 0.87 / 0.88 |
| pure-tp4 prefill | 13.8 / -14 | 13.6 / -14 | 7.0 / -6 | 4.7 / -1 | 0.77 / 0.87 |
| tep2 prefill | 14.7 / -12 | 14.6 / -12 | 9.5 / -7 | 7.4 / 0 | 0.79 / 0.90 |
| tep4 prefill | 14.0 / -14 | 13.8 / -14 | 7.6 / -7 | 4.7 / -3 | 0.76 / 0.86 |
| dep2 prefill | 21.4 / -21 | 21.3 / -21 | 14.2 / -14 | 11.6 / -9 | 0.84 / 0.92 |
| dep4 prefill | 29.2 / -29 | 29.1 / -29 | 19.2 / -19 | 15.6 / -14 | 0.81 / 0.91 |
| pooled (excl. fake giant) | 15.7 / -15 | 15.8 / -15 | 12.0 / -8 | 8.4 / -3 | |

Per-bin tables (decode by batch B, prefill by total new tokens P): `oracle-errors_r2.csv`, and the r1
equivalents in `oracle-errors_r1.csv`.

## Decomposition: (modelled - oracle) GPU time per class / measured latency, mean per bin (proxy)
Negative values mean the model under-prices that class's kernels.

**Large prefill (P 2049-8192).** The model under-prices both big classes, and the measured kernels
account for most of the 13-29% gap:

| mode | P bin | attention | MoE | dense GEMM | comm | model bias | oracle bias |
|---|---|---|---|---|---|---|---|
| pure-tp4 | 4097-8192 | -8.4 | -11.7 | -1.2 | +0.6 | -14.6 | +6.1 |
| tep2 | 4097-8192 | -8.3 | -12.3 | -1.1 | 0 | -24.8 | -3.1 |
| tep4 | 4097-8192 | -8.5 | -10.0 | -1.2 | +0.6 | -17.2 | +1.9 |
| dep2 | 4097-8192 | -7.1 | -16.7 | -1.1 | -0.9 | -25.9 | -0.1 |
| dep4 | 2049-4096 | -12.7 | -13.3 | -1.3 | -0.6 | -28.5 | -0.6 |
| pure-tp4 | 1025-2048 | -8.4 | -4.3 | -1.0 | -1.1 | -15.5 | -0.6 |

(Mean biases, %.)

- **Attention.** vLLM FA3 with fp8 KV is under-priced at every context shape: measured/model is
  1.1-2.0, peaking at 1.7-2.0 for b=4, isl 256-1024, and 1.15 at isl 16k. This holds for both theta
  sets, so it is a lowering problem, not a coefficient problem.
- **MoE.** Measured/model is about 0.9 up to 2048 tokens, then drops to 0.65-0.78 from 3072 tokens in
  both backends (Triton tp and FlashInfer-CUTLASS ep). The measured time jumps about 1.5x between 2048
  and 3072 tokens, and the lowering has no such step. That is a missing structure at large M: the
  candidate named earlier is the swap-AB / large-M path; not yet read from code.
- **Still unexplained after the oracle.**
  - dep prefill at small and mid P: -11 to -18% (dep4). nccl all_gather / reduce_scatter are measured
    1.4x the model; the rest is composition (DP sync, max over ranks, fp32 router SGEMM unmeasured).
  - tep4 P2049-4096: -25%, 96 rows.

**Pure-tp decode over-prediction (+12-13% with r2 theta, ~3% with r1 theta).** It is not a kernel.

- The oracle makes decode worse: pure-tp4 goes +14% -> +21%, and B129-512 goes +21% -> +29%.
- The model under-prices MoE at decode (-2 to -6%, measured/model 0.90-0.98 at 80-512 tokens) and
  attention (-1 to -4%).
- With measured kernels, GPU time alone is about 0.97 of the measured step at pure-tp4 B129-512.
- The over-prediction is the per-request host term `host_serial` = (107 + 24 B) x t_pyop. It is 33% of
  the measured step at B129-512.
- r2 minus r1, as a share of the measured step at pure-tp4 B129-512:

| class | r2 - r1 |
|---|---|
| host | +15.8 |
| MoE | +2.4 |
| dense GEMM | +1.9 |
| comm | -1.5 |
| attention | 0.0 |

  t_pyop went from 0.83 us (r1) to 1.68 us (r2), refit on eager kernel-level families. r1's ~3%
  happened to come out right because under-priced GPU kernels cancelled half of the host term.
- So step composition counts the per-request host work in series with the forward. The measured steps
  say most of it is either hidden or much cheaper than t_pyop.
- Other decode bins:
  - The +14-16% at B9-32 (tp2, tep2, dep2) is MoE over-pricing at 16-64 tokens (measured/model 1.07-1.11).
  - B513-1024 rows stay at -19 to -36% even with the oracle. They are few, with large real KV; unexplained.

## Caveats
- The proxy attention ratio transfer and the MoE uniform-vs-balanced adjustment are model-priced.
- AISimulate GEMM rows are L2-warm (one weight copy). The step is cold, and that difference is
  model-priced (about +2% on the GEMM).
- The fake giant-KV rows are -55% with the model and -54% with the oracle: not a kernel-pricing issue.
- Nothing is committed.
