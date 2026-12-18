# Round 3, open item 1: which families pull coefficients to their bounds

Diagnostic only: no lowering was edited. Script: `bounds_r3.py`. Outputs: `results/bounds-r3*.json`, `results/bounds-r3.log`.
The r2-light sample is rebuilt exactly as `run_breadth.py` builds it: the same tables and exclusions, seed 0, 300 per family,
34,964 rows and 179 families. The baseline refit (waves form, 1 start) reproduces the theta in
`breadth-h200_sxm-r2-light.json` exactly (max |d log| = 0).

Method. At the fitted theta, clamped to its bounds, the per-row Jacobian d log t / d log theta comes from forward-mode AD.
- Per-family gradient g_f of the Student-t loss.
- Exact Hessian H of the total loss (data + prior).
- Influence of family f on a free coordinate: -H^-1 g_f, restricted to the coordinates not at a bound (theta* - theta*_{-f}, first order).
- On a coordinate at a bound: the push -g_f (> 0 means it pushes up into the bound).
- Fisher share: the family's share of the Gauss-Newton information on a coefficient.
- `launches` mode splits a family's push by launch name.

## 1. Headline: the bound solution is partly an optimiser basin, not the data's optimum

| theta (all evaluated on the FULL sample) | full loss | eps_bf16 | eps_tf32 | eps_mma2 | p |
|---|---|---|---|---|---|
| r2-light fit (baseline, 1 start) | 311694.4 | 1.10 (bound) | 1.10 (bound) | 1.00 (bound) | 2.19 |
| refit without the 6-row mhc fused_post_gemm family | 311674.4 | 0.776 | 0.235 | 1.00 | 3.86 |
| **all data, warm-started from that theta** | **311619.8** | **0.773** | 0.242 | **1.00 (bound)** | **3.60** |

The theta fitted *without* the mhc family explains the full data better (its own 6 rows included) than the r2-light fit.
Warm-starting the full fit from it lowers the loss by a further 75. At that optimum:
- eps_bf16 and p are interior.
- eps_tf32 is interior but implausible (0.24 of the tf32 peak), because it is still set by a mis-lowered family (section 3).
- eps_mma2 stays at 1.0.

With 1 start from the prior mean, the optimiser lands in the bound basin. Use several starts, or this warm start, before
reading K3. Other leave-out refits (1 start) also leave the basin:

| refit without | eps_bf16 | eps_tf32 | eps_mma2 | p |
|---|---|---|---|---|
| encoder_attention/vllm_vit_flash_attn_fa3/bfloat16 | 0.826 | 1.10 | 1.00 | 2.84 |
| context_attention/triton/fp8 | 1.10 | 1.10 | 1.00 | 2.20 |
| triton/fp8 + triton/bfloat16 (context) | 0.772 | 1.10 | **0.245** | 3.43 |
| encoder FA3 + mhc fused_post_gemm | 0.726 | 0.214 | 1.00 | 20.8 |

Validation of the first-order influences:
- The signs agree, and so does the prediction for triton/fp8 alone (its push 120.8 exactly offsets the data total of 119.9, so eps_mma2 stays at the bound).
- Magnitudes are under-predicted 3-5x whenever a bound releases. For example, dropping encoder FA3 moves sfu_rate by -0.90 log against a predicted -0.17. Bound release is nonlinear.
- The mhc family's effect is invisible to first order, because it acts through the clamped eps_tf32 coordinate.

## 2. Push at the r2-light theta (`results/bounds-r3.json`)

**eps_bf16.** Data total push +2328 (H_kk 1.2e5). By group: mla +6948, attention +2969, moe -4375, sparse -2404.

| pushes up (over-predicted where bf16 binds) | push | pulls down | push |
|---|---|---|---|
| encoder FA3 ViT (`fa3_fwd`) | +1627 | glm5_dsa_attn FlashMLA sparse (`flash_mla_sparse_fwd`) | -2037 |
| context FA4 hd512 (`fa4_fwd_sm90_*`) | +1327 | dsa_context FLASHMLA_SPARSE | -1161 |
| mla_generation FLASH_ATTN_MLA (`fa3_mla_vllm`) | +1290 | gpt-oss mxfp4 Triton MoE (`matmul_ogs_w13`) | -683 |
| mla_generation default (`trt_flashmla`) | +1077 | GDN FlashInfer chunk (`fi_delta_rule_sm90_cutlass`) | -669 |
| mla_context FLASH_ATTN_MLA, FLASH_ATTN; context_mla FA3 | +1053/+820/+790 | Marlin int4/mxfp4 MoE (`marlin_moe_w13`) | -431/-414 |
| mla_bmm (cuBLAS bmm, 3 families) | +530/+474/+324 | | |

**eps_tf32.** One family carries 97.9% of the information: `mhc_module/vllm.mhc_fused_post_pre_tilelang[fused_post_gemm,norm=fused]`,
which has **6 rows** (push +390). The other mhc families pull down. Family-normalised weights give these 6 rows 50x the per-row weight of a 300-row family.

**eps_mma2.** Data push +122 against H_kk 243.
- Up: context_attention/triton/fp8 (+121, 63% of the information) and triton/bfloat16 (+114). Both come through `extend_attention_fwd`.
- Down: generation vllm_triton_attn (-102), triton decode (-22).

**p (interior).** Influences of each family are small (at most 0.06 log). By group: mla +0.10 (mla_bmm x3, mla_generation FA3/default push up), moe -0.07, attention -0.06 (encoder FA3 -0.057), FLASHMLA decode -0.038.
At the better optimum (p = 3.6) the same pattern is stronger:
- Up: mla_bmm +0.17 / +0.17 / +0.09, mhc dg_nosplit +0.14, FLASH_ATTN_MLA +0.11.
- Down: FLASHMLA fp8 decode -0.19, FlashMLA sparse -0.10, DSV4 sparse -0.08, flashkda -0.07.

**Coefficients that shifted most from r1-nocomm to r2-light** (largest single-family influence, log):

| coefficient | shift | main families |
|---|---|---|
| eps_cc | -0.74 | diffuse: no family above 0.025 (glm5 topk -0.024, Marlin -0.022, FLASHMLA gen +0.023) |
| net_alpha, nvls_bw, link_alpha | +0.72, +0.70, -0.36 | new comm data, not drift: DeepEP normal dispatch +0.05, custom_allreduce vLLM -0.06 (nvls), NCCL half +0.04 |
| t_pyop | +0.68 | msa_context prefill +0.06, DeepEP normal combine +0.06, wideep_context_mla flashinfer -0.06 |
| sfu_rate | +0.66 | encoder FA3 +0.17 (refit: -0.90 when removed), GDN causal_conv1d +0.08 |
| bw_sm | +0.48 | dsa_generation skip_indexer_flashmla_kv +0.22, encoder FA3 +0.13 |
| t_host, lat | -0.45, -0.41 | wideep_context_moe -0.11, msa_context -0.08; triton fp8_block GEMM +0.04 |

## 3. Likely missing structure (check against the source named; nothing edited)

1. **mhc fused_post_gemm: per-unit field holds the whole GEMM (bug).** `lower_comm_misc.py:1152-1158` sets
   `u_tc_tf32 = 2*Tn*(2+hc)*hc*hc*H` (the total FLOPs) on a launch with `grid = Tn*sp` units. The schema says u_tc is
   *per unit*, so tf32 work is over-counted by 8-128x on these rows. The fit pins eps_tf32 to 1.1 to shrink it, and
   moves bw_sm, p and eps_bf16 with it. Check the per-CTA tile (block_m padding for T <= 32, split) at
   vllm@v0.31.0 `vllm/model_executor/kernels/mhc/tilelang.py:814-983`, `tilelang_kernels.py:67-97`.
   After the fix, eps_tf32 is identified only by about 100 mhc rows (DeepGEMM `tf32_hc_prenorm_gemm`), so expect a weak identification.
2. **FA3 softmax priced in series with the MMAs.** `fa3_main_and_tail` (`lower_attention.py:422-447`) calls `fa_core`
   with ilp=1, so per tile time = tc + cc + sfu. FA3 overlaps softmax with the GEMMs: inter-warpgroup ping-pong and intra-warpgroup
   overlap (vllm-flash-attn at the `VFA` pins: `hopper/flash_fwd_kernel_sm90.h`, `hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp`).
   Residual: encoder FA3 is -0.15 at isl < 64 and +0.27 at isl >= 2k (compute-bound side over-predicted). The same applies to
   context_mla FA3 and the mla_* FA3 paths. This is the main upward push on eps_bf16 and sfu_rate.
3. **Two-warpgroup S computation, lowered in opposite directions.**
   - FA4 hd512 (`lower_attention.py:798-823`) assumes both MMA warpgroups compute QK^T (`qk_mult=2`, guessed). That is 1.5x the tensor work at d=dv=512. Residual: -0.34 at short isl, +0.23 at long isl.
   - FlashMLA sparse prefill (`lower_sparse.py:250-268`) assumes no duplication (`2*64*k*(576+512)`). Residual: a flat -0.33 at every isl, batch and step, with elasticity -0.65.

   Resolve both from source: vllm-flash-attn `flash_attn/cute/flash_fwd_sm90.py` at the `C_FA4` pins, and
   FlashMLA `csrc/sm90/prefill/sparse/phase1.cuh` / `config.h` at the pin cited in lower_sparse.
4. **Marlin MoE priced as wgmma.** `lower_moe.py:1046-1053` leaves mma_v2 = 0. Marlin issues `mma.sync` m16n8k16 (check vLLM
   `csrc/moe/marlin_moe_wna16/marlin_template.h` at each collection's tag). Its families are under-predicted (-0.18 to -0.49).
   They pull eps_bf16 down today; with mma_v2 = 1 they would also supply the missing downward pull on eps_mma2.
5. **Triton extend attention (eps_mma2).** The residual splits by head dim:

   | | lowered as | residual |
   |---|---|---|
   | hd256 | MMAv3, BM 64, QK x2 | -0.80 to -1.15 (2.2-3.2x under) |
   | hd512 | MMAv2, BM 32 | +0.04 short, +0.37 (bf16) to +0.59 (fp8) at isl >= 2k |

   The tile/MMA-version rule is wrong per head dim, not the coefficient. Check `lower_attention.py:645-680` against sglang
   `python/sglang/srt/layers/attention/triton_ops/extend_attention.py` (BLOCK_M/N, num_warps, num_stages per Lq at v0.5.14 and v0.5.21),
   Triton `AccelerateMatmul.cpp` (MMAv3 eligibility, warpsPerTile), and the fp8 -> fp16 promote cost. hd256 with a 64x256 fp32
   accumulator over 8 warps may also spill (check the ptxas report).
6. **mla_bmm and low p.** cuBLAS bf16 bmm with K=128 or N=128 (`lower_mla.py:347-370, 866-880`). It is over-predicted by +0.15 to +0.3 at
   large heads and tokens, where compute ≈ HBM, because the smooth max at p ≈ 2 adds up to √2. These families push p and eps_bf16 up.
   The opposite pull on p comes from kernels under-predicted where two terms are comparable (FLASHMLA fp8 decode, FlashMLA sparse, flashkda):
   that points to an unlowered serial phase (e.g. fp8 KV dequant before the MMA), which a low global p is standing in for.
   The cuBLAS tile is a closed heuristic: label it as such (K1).

## 4. bf16 / tf32 identification

At r2-light, eps_bf16 information comes mostly from:

| family | Fisher share |
|---|---|
| context FA4 | 18% |
| glm5 FlashMLA sparse | 11% |
| dsa_context default (FlashMLA sparse) | 11% |
| generation FA4 | 5% |
| dsa_generation | 4% |
| GDN FlashInfer, Marlin MoE x2 | 3-4% each |

The top three are exactly the kernels whose S-computation structure is guessed or contradictory (item 3). FA4's `qk_mult=2` is a
plausible 1.5x over-count, and FlashMLA sparse is a plausible under-count of the same size. The other over-count risks found:
- FA3 softmax serialisation (time over-count, not FLOPs);
- mhc per-unit FLOPs (tf32);
- Triton hd512 MMAv2 pricing.

Head-dim padding (`round_hd`) and causal tile pruning look right, and the encoder rows are non-causal as they should be.
eps_tf32 is identified by 6 mis-lowered rows (item 1).

Reproduce (OMP_NUM_THREADS=4; each refit is about 50 s):

```bash
python bounds_r3.py analyze
python bounds_r3.py launches --coef eps_bf16,eps_mma2,p
python bounds_r3.py refit ALL <family> ["A+B"]
python bounds_r3.py warm <key>
python bounds_r3.py analyze --refit-key "warm:<key>"
python bounds_r3.py losses
```
