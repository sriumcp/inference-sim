# Invariant coefficients: round 2 (H200), summary for review

Branch exp/invariant-coefficients. Status: PAUSED after round 2 (2026-12-18), for round-3 planning.
Rebased on origin/main f80adb969 before scoring the BLIS baseline.

## What round 2 did
1. Lowering-source audit (AUDIT.md) of every (table, kernel_source, collection): audit/AUDIT_dense.md,
   audit/AUDIT_moe_sparse_comm.md (+ .json). 385 entries: 71 PASS, 250 FIX, 26 EXCLUDE, 38 UNVERIFIABLE.
   Main finding: the October 2026 collections were timed by collectors on an unmerged AISimulate
   branch (pr/228 commits), not the HEAD the lowerings cited; several engine images were rc builds.
2. EXCLUDE applied in the runner per collection (values that are not kernel-sequence durations:
   clamped dynamic-minus-static quant timings, eager host-bound all-reduce, idle-GPU single eager
   a2a/NCCL calls, a byte-identical duplicate collection, host-inclusive dev module rows).
3. FIX applied in all seven lowerings, re-read at the collector/engine commits that produced the data
   (logged under "Round 2" in each LOWER_*.md and lowering/*.md). Largest: gated vs non-gated MoE in
   both directions; SGLang 0.5.10 MoE has no EP path; vLLM 0.30 sparse MLA is FA3 varlen; eager DSA
   decode; NCCL 2.30 symmetric all-reduce and SGLang 0.5.20 CustomAllReduceV2; DeepEP from v1.2.1;
   Inductor fp8-block quant; FA4 non-TMA 16-token pages; launch-set corrections in GDN/KDA.
4. Step level (GATES amendment 6, FPM development = MiniMax-M2.7 vLLM 0.25.1, all 6 modes, 53k rows):
   step/compose.py + run_step.py. One row = Dynamo scheduler wall_time (host prep + forward + sampler
   + copy-back; max over DP ranks). Per-request host work lowered from vLLM/Dynamo code; forward =
   max(host issue, GPU) for eager/piecewise prefill; MoE routing real -> pre-declared uniform random,
   busiest EP rank priced, EPLB off. Kernel theta frozen; nothing fitted at step level.

## Kernel level (median |rel err| per family; S2 = unseen family, no refit)
| fit | in | S2 | gemm | attn | mla | linear | moe | sparse | comm/quant | tau | at bound |
|---|---|---|---|---|---|---|---|---|---|---|---|
| round 1 (r1-light) | 21.7 | 23.8 | 19.7 | 31.4 | 16.7 | 17.8 | 22.8 | 27.1 | 20.6 | 0.54 | eps_fp8, eps_mma2 |
| round 2 (r2-light) | 18.5 | 20.7 | 14.7 | 23.5 | 17.8 | 15.6 | 17.6 | 22.9 | 13.1 | 0.31 | eps_bf16, eps_tf32, eps_mma2 (p 2.19 near its floor 2) |
Floor ~1-2%; 12/179 families within 2x of it. Invariance holds (S2/in 1.05); tau fell 0.54 -> 0.31.

## Step level, FPM development (median |rel err| / signed bias, %, giant fake-KV rows apart)
| mode | decode: ours (r2 theta) | decode: BLIS | prefill: ours | prefill: BLIS |
|---|---|---|---|---|
| pure-tp2 | 13.1 / +13 | 9.5 / -6 | - | - |
| pure-tp4 | 12.8 / +12 | 16.4 / -16 | 13.8 / -14 | 11.0 / -10 |
| tep2 | 6.1 / +1 | 18.1 / -18 | 14.7 / -12 | 12.5 / -10 |
| tep4 | 10.4 / +9 | 16.5 / -17 | 14.0 / -14 | 12.8 / -13 |
| dep2 | 7.0 / 0 | 22.9 / -23 | 21.4 / -21 | 21.9 / -22 |
| dep4 | 4.2 / +2 | 23.4 / -23 | 29.2 / -29 | 28.2 / -28 |
| pooled | 15.7 (ours) vs 16.9 (BLIS) | | | |
Step floor 0.2-1.1% (pure-tp4 decode 5.3%). With r1 theta pure-tp decode was 3%; the r2 refit
moved it to +12-13% while fixing dep/tep decode: the shared coefficients shifted (see open item 1).
196 giant fake-KV decode rows: -56% both models, ~35 ns per KV token unexplained, scored apart.

## Open items for round 3, priority order
1. Coefficients at bounds after the clean refit: eps_bf16 and eps_tf32 at 1.1, eps_mma2 at 1.0, and
   the overlap sharpness p at 2.19 (bound 2). A soft max at p~2 inflates memory-bound launches whose
   HBM and L2 terms are similar (decode); the bf16 bound means some bf16 family needs more work per
   time than lowered. Find the families that pull them (per-family refit diagnostics), fix structure.
2. Prefill under-prediction 13-29% in every mode, shared with BLIS: GPU side at large token counts
   (attention + MoE at large M; vLLM swap-AB MoE path not lowered; dep all-gather/reduce-scatter).
3. Remaining worst kernel families: scale_matrix quant, GDN conv update, DeepGEMM paged MQA logits,
   vLLM mxfp4 MoE, FlashInfer CUTLASS MoE default tactic, Triton fp8 context attention, small-message
   all-reduce (~0.5x in every engine), DSA/MQA decode (~0.5x).
4. Fit the step-level hardware terms (host per-op cost) on development rows only, as amendment 6 allows.
5. Then the sealed GLM-5.3-Flash / SGLang check; more FPM cells as development by dated amendment.
Caveats: the FPM collector commit is internal (public code stands in); BLIS dep baseline passed the
per-rank batch (not verified that BLIS reads DP batches that way); 38 audit entries unverifiable
(mostly cuBLAS heuristics, unrecoverable collectors); per-row prediction files are not committed.

Reproduce: breadth/run_breadth.py --per-family 300 --forms waves --folds 3 --starts 1 --tag r2-light;
step/run_step.py --theta ../breadth/results/breadth-h200_sxm-r2-light.json --dists uniform_random --baseline
