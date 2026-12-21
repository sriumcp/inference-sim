# Residual triage, round 4: lowering errors vs θ errors in the e2e dev residuals

Experiment-only. **Dev cells only**: the held-out models (PREREG3 §3) are dropped before any run, and the
fit-side guard `joint.dev_only` refuses them again. **No host fit was run.** PREREG3 amendment 6 was
committed (065d4acf8) before this report. Its precondition (rule 9) is evaluated below and **does not hold**.

- Tool: `r4fit/triage.py`; tests in `r4fit/test_triage.py`, synthetic recovery, mutation-checked.
- Branch `exp/r4-hostid`: base 37c904c21 (W4c lowering), plus merges of fork/exp/r4-host (which includes
  r4-fit) and fork/exp/r4-w5. The lowering is as of 37c904c21; the W5 merge changes only `cmd/score*`.
- θ of record: h200-r11a, with t_frame tied to t_pyop (V0). Overlays evaluate perturbations; nothing is
  rebuilt per term. A V0-equivalent overlay that states t_frame = t_pyop explicitly matches V0 exactly
  (max |Δlog| 0).
- Run:
  `R4FIT_WORK=/tmp/hostid/fit ~/.cache/blis-invariance/venv/bin/python -I r4fit/triage.py --hardware-map <e2e/hardware_map.json>`.
  It writes `r4fit/results/triage-r4.json`; `triage.py --summarize <json>` prints the tables below.
- Cost: 52 Go `blis score --sims-only` runs (±0.1 in log θ for 25 terms, plus 2 base runs), 18 workers,
  about 16 s per run on an idle Mac.

## 1. Verdict

**The precondition for the host fit does not hold today.** Five things block it, in this order:

1. **Only one family carries host time.**
   - Of 252 scoreable (cell, metric) rows, 27 are host-critical. 26 are DeepSeek-V4 and 1 is MiniMax-M2.5.
   - gpt-oss and MiniMax decode under full CUDA graphs, and their prefill is GPU-bound: host share 0.000
     in every gpt-oss row.
   - Rule 9(a) passes only because of the single MiniMax TTFT row, and that row is itself an open
     suspect (-54%, item 4).
   - So no host θ shift can be told apart from a DeepSeek-V4 L6 host-count error. DeepSeek-V4's eager
     counts are estimated from round 3's v0.21.0 recipe, not counted at the pin (PLAN_R4, W4c RESUME).
2. **DeepSeek-V4 v0.25.1 at high concurrency is open.**
   - TTFT +8.2% (2 rows).
   - c128 TPOT +17.4% and tput -17.8%, in host-critical rows.
   - The same cell's ITL is +31%, and that row is GPU-critical, so the error is not host time alone.
3. **The host CPU differs between clusters.**
   - DeepSeek-V4 host-critical rows on h200-cw (Xeon 8562Y+, 7 rows) sit at median +48% against
     +4.0% on h200-dgxc (Xeon 8468).
   - The dgxc cells at c16 and c128 bracket the cw c32 cell and are both within 5%, so the gap is not
     concurrency.
   - Rule 6 excludes the cw rows. This is a scope finding, not a lowering error.
4. **The MiniMax-M2.5 TP8-EP TTFT row is open:** c32 1k, host share 0.55, -54%.
5. **Public host rows are missing.** `e2e/host_rows/` (exp/r4-qwen) has not landed.

What passes: DeepSeek-V4 v0.21.0 host-critical rows on dgxc (TTFT +4.1%, n 8; TPOT +4.8%; tput -3.9%;
ITL at c128 +3.1%) are under X = 5%. Its eager-prefill vs graph-decode contrast implies a host shift of
-0.01 in log (§5a). At DeepSeek-V4's counts, then, the r11a host price is consistent on the 8468 host. One
family cannot make that a θ statement.

## 2. Coverage

| source | family | cells | layered-scoreable | why not |
|---|---|---|---|---|
| InferenceX | gpt-oss-120b | 43 | 40 | 3 not like-for-like (run.in_flight) |
| InferenceX | deepseek-v4-pro | 21 | 12 | 9 DP8-EP refused at L6 (MXFP4 experts + all-to-all) |
| InferenceX | minimax-m2.5 | 18 | 6 (TP8-EP) | 12 TP4 not like-for-like (fuse_minimax_qk_norm, DeepGEMM/FI env) |
| InferenceX | minimax-m3-mxfp8 | 24 | 0 | derived_note (not lowered) |
| vLLM CI | gpt-oss-120b | 5 (4 round-3 + 1 r4) | 5 | — |
| vLLM CI | glm-5.1, nemotron-3, qwen3.8 | 12 + 3 | 0 | acceptance unknown (MTP) |
| vLLM CI | dsv4, mm2.5, mm3, glm-5.3 (r4) | 4 | 0 | VLLM_DEEP_GEMM_WARMUP or acceptance not expressible |
| SGLang nightly + weekly | nemotron-3, kimi-k2.5, glm-4.6, longcat | 18 | **0** | The layered core has no L2 for SGLang. GLM-4.6 and LongCat are not lowered on either core |

Totals: 63 cells, 252 rows, 25 L1 terms. **SGLang cannot be triaged against θ** until W5 lowers SGLang
onto the layered core. Its standard-core residuals are in the JSON (`coverage`) for context only.

## 3. Sensitivities and regimes

**Method.**
- The time share of term k is s_k = sign_k · ∂log pred/∂log θ_k, where sign is +1 for a time per unit
  and -1 for a rate or efficiency, and throughput flips it.
- The host prices are linear in t_host, t_pyop and t_frame, and the composer is a max-plus over streams.
  By Euler's identity, Σ_host s_k is therefore the share of the metric that the critical host stream
  carries. This is the composer's critical-stream report, read through the sensitivities.
- Regimes: host-critical ≥ 0.5, GPU-critical ≤ 0.1, mixed otherwise.
- "Total" is Σ_k s_k. It is about 1 when the metric is pure θ-priced step time, and above 1 when
  queueing amplifies step time.
- Rows with h > 0.1 show a median far below their maximum: within a family the regime changes with
  concurrency. DeepSeek-V4 ITL, for example, is host-critical only at c128 and c256.

| family / source / metric | rows | median host share | max | host-crit | mixed | GPU-crit | total | median log resid |
|---|---|---|---|---|---|---|---|---|
| deepseek-v4-pro / IX / TTFT | 12 | 0.993 | 1.000 | 12 | 0 | 0 | 1.00 | +5.5% |
| deepseek-v4-pro / IX / ITL | 12 | 0.000 | 1.000 | 2 | 0 | 10 | 1.16 | +5.1% |
| deepseek-v4-pro / IX / TPOT | 12 | 0.517 | 1.000 | 6 | 2 | 4 | 1.08 | +5.7% |
| deepseek-v4-pro / IX / tput | 12 | 0.531 | 0.993 | 6 | 5 | 1 | 1.06 | -5.0% |
| gpt-oss-120b / IX / all four | 160 | 0.000 | 0.001 | 0 | 0 | 160 | 1.08-1.24 | ITL +15.7%, TPOT +13.6%, TTFT +0.9%, tput -12.7% |
| gpt-oss-120b / CI / TTFT | 5 | 0.101 | 0.101 | 0 | 5 | 0 | **1.94** | -64.5% |
| gpt-oss-120b / CI / ITL, TPOT, tput | 15 | 0.00-0.01 | | 0 | 0 | 15 | 1.21 | +6.0 / +5.0 / -3.5% |
| minimax-m2.5 / IX / TTFT | 6 | 0.000 | 0.550 | 1 | 0 | 5 | 0.79 | -35.0% |
| minimax-m2.5 / IX / ITL, TPOT, tput | 18 | 0.000 | ≤ 0.07 | 0 | 0 | 18 | 1.00 | -12.0 / -17.0 / +17.2% |

Median time share by direction:

| family / source / metric | t_host | t_pyop | t_frame | compute | memory | latency | comm |
|---|---|---|---|---|---|---|---|
| deepseek-v4-pro / IX / TTFT | .089 | .884 | .018 | .009 | .001 | .007 | .000 |
| deepseek-v4-pro / IX / ITL | 0 | 0 | 0 | .542 | .072 | .436 | .020 |
| gpt-oss-120b / IX / ITL | 0 | 0 | 0 | .752 | .099 | .347 | .009 |
| gpt-oss-120b / CI / TTFT | .071 | .064 | .061 | 1.241 | .371 | .198 | -.065 |
| minimax-m2.5 / IX / ITL | 0 | 0 | 0 | .026 | .405 | .520 | .036 |
| minimax-m2.5 / IX / TTFT | 0 | 0 | 0 | .197 | .162 | .207 | .150 |

**Kinks.** 297 of 6,300 (row, term) pairs have one-sided differences that disagree by more than 25%. The
median ITL and TPOT of a discrete step distribution, the max-plus switches and the closed-loop batch
composition cause them. 257 are gpt-oss, 30 MiniMax and 10 DeepSeek-V4. The most frequent terms are
eta_hbm and t_launch (39 each), then c_cta (32); 15 involve a host term. The central difference is used
for all of them. Every row's elasticities are in the JSON (`rows_detail[].J`).

## 4. Decomposition

**Method.**
1. The 25 elasticities collapse onto seven directions: t_host, t_pyop, t_frame, compute (eps_*, sfu),
   memory (eta_hbm, bw_sm, l2bw), latency (lat, t_chain, c_cta, t_launch) and comm (link, nvls, comm_bw_sm,
   pcie, net).
2. Each family is fitted alone, with Huber 0.5 on the log residual, weights 1/(σ_F² + 0.05²), and a ridge
   prior τ: host 0.5, compute, memory and latency 0.05, comm 0.2. A family fits only the directions it
   reaches, where its median |share| ≥ 0.02.
3. The **θ-consistent shift** of a direction is the median over the families that reach it. With two
   families it is the smaller common shift, and only if they agree in sign. With fewer than two, the shift
   is 0: the direction cannot be attributed to θ.
4. What remains is lowering. It is ranked by cell set (family, source, version, metric). The "hint" is the
   direction in which that family's own fit departs from the consensus.
5. In synthetic data the method separates a planted θ error (+0.3 on t_pyop, recovered within 0.05) from a
   planted family/metric lowering error (+0.25, recovered within 0.05). It also separates a family-specific
   host-count error, which looks exactly like a host θ error inside one family (`test_triage.py`).

| direction | θ-consistent shift (log) | families that reach it | deepseek-v4-pro | gpt-oss-120b | minimax-m2.5 |
|---|---|---|---|---|---|
| t_host | 0 (not attributable) | 1 | -0.303 | — | — |
| t_pyop | 0 (not attributable) | 1 | +0.130 | — | — |
| t_frame | 0 (not attributable) | 0 | — | — | — |
| compute | +0.027 | 3 | +0.135 | +0.027 | -0.057 |
| memory | -0.063 | 3 | -0.063 | -0.325 | +0.048 |
| latency | -0.045 | 3 | -0.119 | +0.133 | -0.045 |
| comm | 0 (signs disagree) | 2 | — | +0.140 | **-1.066** |

**Reading.**
- No host shift is attributable to θ, because one family reaches the host directions.
- The GPU consensus shifts lie within the kernel prior (τ 0.05). Each is the middle family's value, so
  they are not evidence of a GPU θ error: compute, memory and latency are kernel-tight (100+ families).
- The per-family departures are large and of opposite sign: gpt-oss memory -0.33 and latency +0.13, and
  MiniMax comm -1.07. That is the lowering signature. No single θ can produce opposite-sign shifts across
  families.

### Ranked lowering suspects (for the lowering agents)

Size is the Huber-mean log residual of the cell set after the θ-consistent shift. Every set listed is
significant: above twice the floor, and above twice its standard error where n > 2.

| # | family / source / version | metric (n) | size | regime | hint | layer and mechanism | owner |
|---|---|---|---|---|---|---|---|
| 1 | gpt-oss-120b / IX / v0.20.2, v0.21.0, v0.22.0 | ITL (40) | **+16.5 / +17.2 / +17.7%** | GPU-critical | latency, eps_mma2 | L3/L4 experts role (A9: Marlin MXFP4 at E128/K2880). The residual is identical across 3 versions (±1%) and 3 host clusters, rises with batch (c4: TP8 +0.5, TP4 +4, TP2 +13, TP1 +15%; c64: +14..+35%) and falls with TP. That is per-rank expert work, not version-specific L6 | exp/r4-gptoss |
| 1b | same | TPOT (40) / tput (40) | +12.9..13.4% / -4.8..-13.3% | GPU-critical | latency | same mechanism | exp/r4-gptoss |
| 2 | gpt-oss-120b / vLLM CI / window | TTFT (5) | **-67.1%** | mixed (0.10), total 1.94 | memory | Not step pricing. The c128 admission queue (A10): queueing amplifies step time ×1.94, and ITL is right (+6.6%). Capacity or scheduling at c128 (L6 memory accounting or the run's warm-up overlap, A6) | coordinator (W6, engines/vllm scheduler/capacity); not a lowering agent |
| 2b | same | ITL (5) / TPOT (5) | +6.6% / +5.4% | GPU-critical | memory | FA3 decode at B = 128 with 9k context (memory direction; ATTRIBUTION §2 #2 note) | exp/r4-gptoss |
| 3 | minimax-m2.5 / IX / v0.20.2, v0.21.0 (TP8-EP) | TTFT (6) | **-36.8% / -28.8%** | GPU-critical (one row host 0.55: -54%) | comm (-1.07) | L4/L5 EP path: FlashInfer CUTLASS MoE plus all-to-all and ExpertRankTokens (W4c open item). Prefill is under-priced; A8 (low in both pricers) | exp/r4-w4d |
| 3b | same | tput (6) / TPOT (6) / ITL (6) | +21.7% / -12.6% / -7.6% | GPU-critical | comm | decode under-priced in the EP path | exp/r4-w4d |
| 4 | deepseek-v4-pro / IX / v0.25.1 | ITL (3) / TPOT (3) / tput (3) / TTFT (3) | +29.3% / +24.5% / -23.0% / +21.4% | ITL GPU-critical; the rest host-critical | t_pyop (TTFT, TPOT), compute (ITL) | At c128: ITL +31% GPU-critical, so the large-batch decode (csa/MLA, Marlin MXFP4 experts) is over-priced. In host-critical rows at dgxc: TTFT +6.9..+9.3%, TPOT +17%. The eager counts are estimated, not counted at the pin (PLAN W4c), and v0.25.1's breakable-graph mode adds `VLLM_USE_BREAKABLE_CUDAGRAPH` (#2611, not modelled) | exp/r4-w4d |
| 5 | deepseek-v4-pro / IX / v0.21.0 | ITL (9, GPU-critical) | +1.5% (set); c1 -17..-21%, c64 +24% | GPU-critical | compute | The decode slope in batch is too steep: under-priced at B = 1, over-priced at B = 64 (csa/MLA decode lowering) | exp/r4-w4d |
| 6 | deepseek-v4-pro / IX / both | host-critical rows on h200-cw (7) | +38..+49% vs dgxc +4% | host-critical | — | **Not lowering: HostCPU scope** (§6). Excluded by amendment 6 rule 6 | host-fit design (this branch) |

Below X (passes): DeepSeek-V4 v0.21.0 host-critical TTFT +4.1% (n 8), TPOT +4.8%, tput -3.9%, ITL at c128 +3.1%.

### 4b. MiniMax-M2.5 TP4 at low concurrency (diagnostic rows, coordinator lead)

**Status of these rows.** The 12 TP4 cells are not like-for-like (fuse_minimax_qk_norm, DeepGEMM and FI
env), so they are kept out of the decomposition and the precondition (amendment 6 rule 4(a)). They are run
and differentiated as diagnostic rows (`triage.py` DIAG, `diag_rows` in the JSON) on the merged lowering,
which includes fork/exp/r4-w4d's CUTLASS blockwise FP8 linear. A targeted Jacobian over the 12 cells
(12 terms, ±0.1 log) gives:

| cell (IX) | measured ITL ms | sim ITL ms | err | ITL host share (t_host / t_pyop / t_frame) | GPU share | cluster |
|---|---|---|---|---|---|---|
| v0.22.0 8k c1 | 12.38 | 14.46 | +17% | 1.03 (.16 / .28 / .59) | 0 | cw + dgxc |
| v0.22.0 1k c2 | 7.90 | 14.52 | +84% | 1.02 (.16 / .29 / .58) | 0 | dgxc, cw |
| v0.22.0 8k c2 | 8.17 | 14.52 | +78% | 1.02 | 0 | nb |
| v0.21.0 8k c4 | 8.70 | 14.64 | +68% | 1.03 | 0 | nb |
| v0.22.0 1k c4 | 8.31 | 14.64 | +76% | 1.03 | 0 | dgxc |
| v0.21.0 8k c8 | 10.36 | 14.88 | +44% | 1.03 | 0 | dgxc |
| v0.21.0 8k c16 | 12.39 | 15.35 | +24% | 1.03 (.15 / .33 / .55) | 0 | cw |
| v0.22.0 1k / 8k c64 | 18.9 / 20.9 | 20.6 / 26.7 | +9 / +28% | 0.00 | eta_hbm .61-.69 | dgxc / mixed |
| c128, c256 | 33-53 | 31-56 | -4..+12% | 0.00 | eta_hbm .40-.64 | dgxc |

**Classification:** an over-priced host stream, concentrated in the frames class. It is not GPU lowering
at small M. A uniform host θ change is refuted. A t_frame error and a frames over-count cannot be told apart
on today's data.

1. **GPU lowering at small M (tile or wave at M ≤ 4): ruled out as the cause.**
   - At c ≤ 16 the simulated ITL is host-bound: host share ≈ 1.0 and every GPU direction's share is 0.
     The step is flat at 14.5–15.4 ms, so the GPU stream is cheaper than the host stream there.
   - A GPU price error at small M cannot raise a host-bound step. A GPU over-price large enough to
     matter would have to exceed the host stream, and then the share would move to the GPU.
   - The measured ITL rises steadily with concurrency (7.9, 8.3–8.7, 10.4, 12.4, 19–21 ms at
     c2/4/8/16/64). That is GPU-like scaling, which says the real step is already near GPU-bound at c2.
     The real host is therefore at most 7.9 ms.
   - The cross-over to GPU-critical at c ≥ 64 (+5..+28%) is where the CUTLASS linear and the rest of the
     GPU stream are scored. It is outside this item.
2. **Uniform host θ (t_host, t_pyop, t_frame scaled together): refuted.**
   - Removing the c ≤ 4 excess needs every host term × ≤ 0.54 (7.9 / 14.5).
   - DeepSeek-V4's host-critical rows on the same Xeon 8468 hosts (dgxc, nb) sit at +4% at r11a, and its
     eager-prefill vs graph-decode contrast implies a host shift of -0.01 (§5a).
   - The same scale would push those rows to about -40%. A coefficient that two families need at 0.54 and
     1.0 is not a θ error (rule: same coefficient across families).
3. **Frames class: θ and count are indistinguishable today.**
   - Frames carry 57% of MiniMax's host price (about 2,850 frames per step: 125 PIECEWISE pieces × 12 glue
     frames + 62 layers × 21 FA-pair frames, `forward.go` hostPieceGlue and hostEagerAttention). They carry
     2% of DeepSeek-V4's.
   - With operations and launches unchanged (about 6.5 ms), a real host ≤ 7.9 ms needs t_frame ≤ ~0.5 µs.
     That is inside the registry band [0.05, 2] and near amendment 4's V1 value (0.75 µs), and it leaves
     DeepSeek-V4 untouched.
   - So a t_frame of about 0.5 µs is the one θ explanation consistent with both families.
   - Only MiniMax reaches t_frame (attributable families = 1). The same residual is equally a frames
     over-count in MiniMax's PIECEWISE L6: glue frames per piece, the FA-pair frames, or pieces the
     fuse_minimax_qk_norm pass changes.
   - What decides it: a second frames-heavy host-critical family, or the public host rows (H2/H3 decode and
     prefill, which carry frames in other proportions), or a count of MiniMax's PIECEWISE frames at the pin
     (`attrib/host_counts_l6.json` lists piece glue at 10–12 frames, so the count itself has a ±17% range).
   - Owner: exp/r4-w4d (MiniMax L6 counts). The t_frame value waits for amendment 6's precondition.
4. **Data anomaly.**
   - Measured c1 8k (12.4 ms) is slower than c2 8k (8.2 ms) at the same simulated host-bound step.
   - Its two records split across cw (shared CPU, 40 torch threads) and dgxc.
   - No single host price fits both. The c1 cell is not used to price frames (A6-class run artifact until
     explained).

## 5. Host-isolating contrasts

| contrast | what the dev data has | result |
|---|---|---|
| (a) eager prefill (TTFT) vs CUDA-graph decode (ITL), same cell | DeepSeek-V4 only: Δhost share +0.97 | Δresidual -0.9% (median over 12 pairs). Implied host shift -0.01 in log (10 pairs with Δh ≥ 0.1). **At DeepSeek-V4's eager counts the r11a host price is consistent on the 8468 host.** gpt-oss and MiniMax: Δh = 0, so no information. gpt-oss CI's 5 pairs (Δh 0.10) imply -7.05, a queue artifact (item 2), not a host price |
| (b) ITL plateau below the knee vs above, along concurrency | Host share of ITL is 0 at every concurrency for gpt-oss and MiniMax | **No host-bound plateau exists in the dev data.** gpt-oss's ITL residual grows with concurrency (+6% at c4 to +20..+41% at c32-64) with h = 0, so it is GPU-side (item 1) |
| (c) same model and config across vLLM versions | gpt-oss v0.20.2 / v0.21.0 / v0.22.0 on 13 configs; DeepSeek-V4 v0.21.0 / v0.25.1 at 1k c4 | gpt-oss ITL residuals agree within about 1% across versions (for example TP1 8k c64: +32.7 / +31.1 / +32.3%), so item 1 is not a version-specific L6 error. DeepSeek-V4 1k c4 ITL: -2.7% (v0.21.0) vs +8.1% (v0.25.1), both GPU-critical |
| (d) vLLM vs SGLang (same kernels, different host counts) | none | unavailable: SGLang has no layered L2 |
| (e) per-request host terms as an ITL slope in concurrency | Host-critical ITL only in DeepSeek-V4 at c128 (dgxc, +3.1%) and c256 (cw, +49%) | not separable from the host-CPU cluster |
| (f) host CPU, same family and metric on different clusters | gpt-oss on 3 clusters, MiniMax on 3, DeepSeek-V4 on 2 | gpt-oss ITL dgxc +16.5 / nb +20.7 / cw +16.0% (h 0): a GPU-critical negative control, with no cluster effect. **DeepSeek-V4 host-critical rows: cw +48%, dgxc +4%** |

## 6. Identifiability and host-CPU scope

**Host class matrix** (time shares of t_host, t_pyop, t_frame, column-normalized):

| row set | n | κ | corr(t_host, t_frame) | corr(t_host, t_pyop) | corr(t_pyop, t_frame) | VIF (t_host / t_pyop / t_frame) |
|---|---|---|---|---|---|---|
| host-critical (all) | 27 | **129** | **0.953** | -0.47 | -0.71 | 352 / 65 / 555 |
| host-critical, cw excluded | 20 | **157** | 0.956 | -0.49 | -0.72 | 648 / 116 / 1028 |
| after tie (a) t_frame := t_pyop | 27 / 20 | 4.8 / 4.2 | — | -0.39 / -0.41 | — | — |
| all rows (reference) | 252 | 19.6 | 0.81 | 0.85 | 0.40 | 80 / 32 / 27 |

- The three classes are **not separable**. In DeepSeek-V4's eager steps, frames and launches scale
  together, layer by layer.
- Amendment 6 rule 5 ties frames to operations: t_frame := t_pyop. That leaves t_host and t_pyop with
  κ 4.8, which is within the bound of 30.
- That separation still comes from the row types of one family: prefill-heavy rows have
  t_host / (t_pyop + t_frame) ≈ 0.10, and the MiniMax row ≈ 0.96.
- The public host rows have not landed (`e2e/host_rows/` is absent). The Qwen3.5 rows H2 (decode,
  B = 1 and 32, Xeon 8481C) and H3 (H200 prefill) would add a second family. The H4 Zen 5 clock sweep is a
  band check only (rule 6).

**Host CPU per source:**

| source | host CPU | basis |
|---|---|---|
| InferenceX, h200-dgxc-slurm and h200-nb | Xeon Platinum 8468 (Sapphire Rapids), 128-vCPU VM | recorded per record (`e2e/HARDWARE.md`, `hardware_map.json` pairs) |
| InferenceX, h200-cw | Xeon Platinum 8562Y+ (Emerald Rapids), 128 vCPU; shared-CPU at TP2/TP4 from 2026-04-27 | recorded runner; CPU from the provider spec |
| vLLM CI | Nebius gpu-h200-sxm, Xeon 8468 | inferred (ci-infra k8s plugin) |
| SGLang nightly and weekly | **unknown** | not recorded; scoped out of the host fit |

**Is the cycles × 1/clock law supported?**
- Within one microarchitecture at several clocks, yes. HOST_SURVEY_R4 §3b: 150–160 M cycles per eager
  1k prefill at 1.2, 2.0 and 3.0 GHz, on one Zen 5 CPU.
- Across the serving hosts it cannot be applied, because no effective clock is recorded (VMs, unknown
  turbo state).
- The cw / dgxc host-critical gap is a factor of about 1.6 (e^0.48 at host share ≈ 1). The spec-sheet
  clock ratios of the 8562Y+ and the 8468 (Intel product specifications: base 2.8 vs 2.1 GHz, max turbo
  4.1 vs 3.8 GHz) are 1.33 and 1.08, so the clock alone does not explain it.
- **Decision (amendment 6 rule 6):** host θ is scoped per host-CPU key in µs, the cw rows are excluded,
  and cycles/clock serves only as a band.
- A per-key θ for the 8562Y+ would need host-critical cw rows from at least two families.

## 7. Precondition (PREREG3 amendment 6, rule 9; X = 5%)

| family | version | metric | host-critical rows (cw excluded) | size | status |
|---|---|---|---|---|---|
| deepseek-v4-pro | v0.21.0 | TTFT | 8 | +4.1% | ok |
| deepseek-v4-pro | v0.21.0 | TPOT | 3 | +4.8% | ok |
| deepseek-v4-pro | v0.21.0 | tput | 3 | -3.9% | ok |
| deepseek-v4-pro | v0.21.0 | ITL | 1 | +3.1% | ok |
| deepseek-v4-pro | v0.25.1 | TTFT | 2 | +8.2% | **open** |
| deepseek-v4-pro | v0.25.1 | TPOT | 1 | +17.4% | **open** |
| deepseek-v4-pro | v0.25.1 | tput | 1 | -17.8% | **open** |
| minimax-m2.5 | v0.20.2 | TTFT | 1 | -54.3% | **open** |

- **Rule 6, excluded:** deepseek-v4-pro on h200-cw, 7 rows, median residual +48% against +4.0% on dgxc
  (tolerance 1.1%).
- **Rule 9(a):** two families, but only through the one open MiniMax row. Substantively it is one family.
- **Rule 9(b):** fails, with 4 open cell sets.
- **Status: the precondition does not hold. The host fit stays blocked.**

**What unblocks it**, cheapest first:
1. exp/r4-w4d: DeepSeek-V4 v0.25.1 large-batch decode (ITL +31% at c128, GPU-critical). Also replace the
   estimated eager counts with counts at the pin (`host_counts_l6.json`, `eager_prefill.module_forward`,
   status open) and the breakable-graph mode (#2611).
2. exp/r4-w4d: the MiniMax-M2.5 TP8-EP prefill (-29..-37% TTFT; the comm direction).
3. exp/r4-qwen: land `e2e/host_rows/` with counts by the layered core. That is the second host-critical
   family rule 9(a) needs.
4. A second host-critical e2e family. MiniMax TP4 PIECEWISE at low concurrency (A2) is host-sensitive but
   not like-for-like today (DeepGEMM and FlashInfer block-scale env, fuse_minimax_qk_norm).
5. Not blocking the host fit, but the largest e2e residuals: gpt-oss Marlin experts (exp/r4-gptoss) and
   the CI c128 queue (A10).

After each lowering change, `triage.py` is re-run at the new commit. Amendment 6 is not edited.

## 8. Files

- `r4fit/triage.py`: the tool. `--summarize` prints these tables.
- `r4fit/test_triage.py`: synthetic recovery (θ vs lowering vs family-specific host count), regime,
  identifiability and precondition laws. Each is mutation-checked: median → mean, insensitive families in
  the consensus, no θ removal, no throughput sign flip, one-family precondition, no cluster exclusion,
  GPU rows entering, X ignored.
- `r4fit/results/triage-r4.json`: every row's residual, elasticities, regime and cluster; the
  decomposition, identifiability, precondition and coverage; the blis binary sha256.
- `e2e/PREREG3.md` amendment 6.
