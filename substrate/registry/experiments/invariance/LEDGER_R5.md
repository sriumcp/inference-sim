# Round 5 loss ledger (report-only)

Experiment-only. Input: the frozen round-4 DEV scores `e2e/results/score-dev-r4final-{cells_dev,cells_r4_dev}.json.gz`
(code b751f56c1, layered θ h200-r12m). No held-out file or score was opened. Sign = log(sim/measured); L = layered,
S = standard. Triage: `r4fit/triage.py` run on a detached snapshot of b751f56c1 (94 scoreable dev cells, 48 Go
`blis score --sims-only` runs, `--skip-terms net_alpha,net_bw`, no hardware map, so no cluster contrasts). Triage
guards drop vLLM Gemma-4/Kimi (held-out families), so those CI cells are read from the score file only.
Margin target: median|L| <= 0.8 x median|S|, or both <= F1 floor (floors are 0.2-0.9%; no source is near it).

## 1. Gap table (gated metrics; ratio = median|L| / median|S|; FAIL = margin target missed, LOSS = ratio > 1)

| Source (n) | TTFT | ITL / latency | TPOT | tput |
|---|---|---|---|---|
| InferenceX (73) | 8.3/9.5 = 0.87 FAIL | 14.8/9.1 = 1.62 LOSS | 13.6/8.2 = 1.66 LOSS | 12.7/8.1 = 1.58 LOSS |
| vLLM CI r3 cells (13; 3 configs) | 40.3/42.5 = 0.95 FAIL | 14.0/19.5 = 0.72 ok | 9.6/18.0 = 0.53 ok | 21.0/14.0 = 1.50 LOSS |
| vLLM CI pin-window (2) | 23.9/34.6 = 0.69 ok | 6.0/21.2 = 0.28 ok | 5.2/18.2 = 0.28 ok | 4.2/13.3 = 0.32 ok |
| SGLang nightly (6) | 17.0/29.5 = 0.58 ok | 1.7/14.2 = 0.12 ok | n/a | 8.0/7.9 = 1.01 FAIL (tie) |
| SGLang weekly (6) | 4.6/1.4 = 3.31 LOSS | 3.6/6.0 = 0.60 ok | n/a | 8.1/7.0 = 1.15 LOSS |

Totals: 9 of 18 gated (source, metric) pairs fail the margin target; 7 of them are losses to standard (6 clear,
1 tie). Every InferenceX pair fails. Layered bias on InferenceX is +12.5% ITL, -11% tput (S: -2%, +3%).

## 2. Cells that drive each gap (signed err L / S, log)

**InferenceX = three families: gpt-oss-120b 37, DeepSeek-V4-pro 21, MiniMax-M2.5 15.** gpt-oss is half the cells,
so it sets the median.
- gpt-oss ITL L median +0.164, S -0.034 (tput -0.130 / +0.037). The error grows with per-GPU batch, not with
  context. By concurrency (ITL L/S): c<=8 +0.11/-0.07; c16-32 +0.30/+0.01; c64 +0.34/+0.05. By TP: tp1 +0.32/+0.09,
  tp2 +0.23/0.00, tp4 +0.15/-0.08, tp8 +0.07/-0.19. Worst: tp1 8192x1024 c32 +0.54/+0.26, c64 +0.42..+0.45/+0.21..+0.23;
  tp4 1024x1024 c32 +0.29/-0.05. TTFT is small (+0.07 L, |.| 0.076 vs 0.070): the TTFT margin miss is gpt-oss
  prefill +0.05..+0.24 at c4-c8 where S is -0.04.
- MiniMax-M2.5 TP4 low concurrency (v0.21/v0.22 measurements), ITL L/S: 8192x1024 c4 +2.04/+0.10, c8 +1.57/+0.11,
  c16 +1.19/+0.21; 1024x1024 c4 +2.18/+0.11, c64 +0.58/+0.17; 8192x1024 c2 +2.22/+0.04. Six cells at +1.2..+2.2; S is within 0.2.
  TTFT at TP4 1024x1024 c4/c64/c256 +0.74/+0.78/+0.65 (S -0.30/-0.14/-0.24). TP8EP cells are fine (ITL |.| <= 0.12) but
  TTFT is -0.14..-0.28 in both cores (S -0.19..-0.29).
- DeepSeek-V4-pro: L ITL |.| 0.096 vs S 0.113, TTFT 0.050 vs 0.093. A win, not a driver.

**vLLM CI r3 (13 cells = Gemma-4 tp1 x5, Kimi-K2.5 tp8 x4, gpt-oss tp4 x4; all 8192x1024 c128; 4-5 commits of one config).**
- tput L/S: Gemma +0.20/-0.16, Kimi +0.21/-0.04, gpt-oss -0.05/-0.14. The median is a Gemma/Kimi cell.
- ITL L/S: Gemma -0.18/+0.88, Kimi -0.14/+0.03, gpt-oss +0.07/+0.19 (L decode is 14-18% fast on Gemma/Kimi, opposite
  in sign to InferenceX gpt-oss).
- TTFT L/S: Gemma -0.40/-0.45, Kimi -0.36/-0.12, gpt-oss -0.36..-0.51/-0.27..-0.43. Both cores under-price 40%.

**vLLM CI pin-window (n=2):** gpt-oss tp4 (ITL +0.07/+0.19, TTFT -0.43/-0.35), MiniMax-M2.5 tp4ep (ITL -0.05/+0.21). Passes; fragile.

**SGLang nightly (Nemotron-3-super bf16 TP8, bs1/8/16, +-MTP):** out tput L/S bs1 +0.04/+0.16, bs8 -0.06/+0.06,
bs16 -0.13/-0.01 (MTP bs8 -0.13/+0.03, bs16 -0.10/+0.10). L is bias-low at bs>=8 where S is near 0. TTFT is
-0.17 L at bs8/16 (S -0.30).

**SGLang weekly (Kimi-K2.5 TP8; the 6 GLM-4.6/LongCat cells are refused):**
- TTFT L/S: non-DP bs1/8/16 +0.07/+0.09, -0.02/+0.01, -0.02/0.00; TP8+DP8 bs1/8/16 0.00/+0.08, -0.13/-0.01, -0.12/+0.01.
  The loss is the two DP8 bs>=8 cells.
- Out tput L/S: non-DP -0.03/-0.07, -0.05/-0.04, -0.09/-0.06; DP8 -0.08/-0.46, -0.12/-0.34, -0.11/-0.30.
  Latency L wins by a wide margin on DP8 (S +0.24..+0.57), which is why latency passes.

## 3. Attributed mechanism

Triage regime/decomposition (b751f56c1, h 0.1; 488 kinks flagged, so shares are approximate):
- **gpt-oss InferenceX (37 cells x 4 metrics): GPU-critical in all 37, host share 0.00.** Time shares on ITL:
  compute 0.67, memory 0.07, latency/launch 0.42. The θ-consistent consensus shift is +0.003 compute, -0.035 memory,
  -0.020 latency: the best θ direction explains only +2.7..+3.2% (hint memory/latency) of a +15..+22% median residual, so it is not a θ error. It is the
  lowering (the Marlin/MoE decode step at larger tokens per GPU), consistent with ROUND4 cause 1 (amendment M
  exposed it). The new fact here is the dependence on per-GPU batch above, which a located fix must reproduce.
- **MiniMax TP4 low-c (v0.22: ITL +63%, TPOT +70%, tput -60%; v0.21: ITL +41%): host-critical (host share 0.89..1.00),
  hint direction t_frame (+55..+79%).** This matches ROUND4 cause 2 (frames priced at t_pyop 2.96 us vs about 0.8 us
  measured). The amendment-6 precondition still fails (only DeepSeek-V4 and MiniMax are host-critical, 17 sets OPEN
  above 5%), so t_frame is not identified from found data.
- **DeepSeek-V4 TTFT (v0.21/v0.25.1: +16..+19% residual, host-critical, hint t_pyop +16.6%):** a small positive host
  residual on the one family that wins; relevant only to anything that moves t_pyop.
- **vLLM CI gpt-oss TTFT -55% (GPU share 0.04, hint comm -2.8%, significant):** not a GPU or θ error; closed-loop c128
  amplification plus the API-server time (ROUND4 cause 3). Gemma/Kimi CI are out of the triage by its guard: unattributed.
- **SGLang Kimi weekly (6 cells, all GPU-critical):** residuals +2..+9% (InTput +9%, Lat +7%, OutTput -5%); hint comm
  (+1..+6%). **Nemotron nightly:** median resid InTput +19%, TTFT -19% (3 non-MTP cells), hint comm +11%. The comm direction has a
  consensus shift of -0.378 over 4 families, the largest in the table, so it is the first suspect for SGLang bs>=8.
  DP8 prefill (Kimi TP8+DP8 cells) is the second; triage has no DP-specific direction, so this is read from the score cells only.
- **Version mismatch (cause 4)** touches every InferenceX cell (v0.20-v0.25 vs pin 3b3ffc97); not separable here.

## 4. Mechanisms, flip value, effort

Flip value = gated margin failures plausibly removed. "Sure" = flips with the mechanism removed in the counterfactual
below; "maybe" = needs a second fix. Counterfactuals shift the layered signed err per metric by the family median
(M1) or replace the layered err with the standard's on the cells (M5), then recompute pooled medians.

| # | Mechanism | Pairs it touches | Flip (sure / maybe) | Size estimate | Effort |
|---|---|---|---|---|---|
| M1 | gpt-oss decode over-price scaling with per-GPU batch | IX TTFT, ITL, TPOT, tput | 1 / 3 | IX ratios 0.87/1.62/1.66/1.58 -> 0.78/1.15/1.08/0.98; TTFT passes | L |
| M2 | SGLang bs>=8 comm/decode over-price (Kimi + Nemotron) | nightly tput, weekly tput | 0 / 2 | ratios 1.01, 1.15 (tput -6..-13% at bs>=8); n=6, one model per source | M |
| M3 | Kimi TP8+DP8 prefill under-price at bs>=8 | weekly TTFT (+ weekly tput) | 1 / 1 | TTFT -12..-13% on 2 of 6 cells; zeroing them gives median ~1%, ratio ~0.7 | M |
| M4 | Gemma/Kimi vLLM c128 tput over-speed (+20%) | CI r3 tput (+ TTFT amplification) | 1 / 1 | zeroing the 9 Gemma/Kimi tput errors gives median 0.05 vs 0.14; TTFT -0.40 should shrink with it, unproven | M |
| M5 | MiniMax TP4 host frames (t_frame) | IX ITL, TPOT, tput (second fix after M1) | 0 / 2 | IX with M5 alone 1.50/1.40/1.39; with M1+M5 1.08/1.05/0.87 (TTFT 0.78). 6 cells at +1.2..+2.2 in ITL, p90 L 0.52 vs 0.22 | M-L (t_frame not identified) |
| M6 | Closed-loop TTFT amplification and API-server time | CI r3 TTFT | 0 / 1 | both cores -40% at c128; ~70 ms/request is too small to explain it, so it depends on M4 | L (no data prices it) |

Not flippable now: version mismatch (no newer public data in the pin windows). After M1+M5 the layered IX medians are
7-10% against S 8-9%, so ITL, TPOT and tput stay near ratio 1.0 until a global residual of about 2 points goes too;
"better than standard by 20%" on InferenceX needs more than the gpt-oss fix.

## 5. Ranking (flip value per effort)

1. M3 Kimi DP8 prefill: 1 sure (+1 maybe), M. Cheapest, one family, two cells; check it is not a replication of M2.
2. M2 SGLang bs>=8 comm/decode: 2 maybe, M. One mechanism feeds two sources; the comm direction is already the largest consensus shift.
3. M4 Gemma/Kimi CI tput: 1 sure (+1 maybe), M. Weak evidence: 2 configs, 4-5 commits each, n_eff 2.
4. M1 gpt-oss decode: 1 sure + 3 maybe, L. Largest value but two rounds have failed to locate it. Start with the batch-scaling diagnostic (ITL error vs tokens per GPU on tp1/2/4/8, c4..c64) and the Marlin lockstep form.
5. M5 MiniMax host: 2 maybe, M-L. Only pays after M1; also needs the amendment-6 precondition (a second host-critical family).
6. M6 closed-loop TTFT: 1 maybe, L. Do after M4 (round-4 handoff item 4: fix throughput before TTFT).

## 6. Coverage gaps (dev cells unscored, by reason) and fragile medians

| Source | Cells | Scored | Unscored, by reason |
|---|---|---|---|
| InferenceX | 113 | 73 | 24 MiniMax-M3 mxfp8 (derived_note[1]); 7 Kimi-K2.5 (backend.attention, derived_note[0], engine.attention_backend); 5 invalid runs, amendment 10 (4 gpt-oss, 1 MiniMax); 4 run.in_flight (2 gpt-oss, 2 MiniMax) |
| vLLM CI r3 cells | 29 | 13 | 12 acceptance unknown (Qwen3.8, Nemotron-3, GLM-5.1, all MTP); 4 not like-for-like (Qwen3.5: max_model_len, VLLM_DEEP_GEMM_WARMUP) |
| vLLM CI pin-window | 8 | 2 | 4 speculative_acceptance (GLM-5.1, GLM-5.3, Nemotron, Qwen3.8); 1 TRITON_PTXAS_PATH (DeepSeek-V4); 1 layered refused (MiniMax-M3: no layer 2 facts) |
| SGLang nightly | 6 | 6 | none |
| SGLang weekly | 12 | 6 | 3 GLM-4.6 (forward not lowered, #2344); 3 LongCat-Flash-Lite (not lowered, #3178) |

Fragile medians (n < 6, or fewer independent configs than cells):
- vLLM CI pin-window: n=2 on every gated metric. All four pass the margin; none can be trusted.
- vLLM CI r3: n=13 but 3 configs (Gemma-4, Kimi-K2.5, gpt-oss), 4-5 commits each (errors repeat to 0.01). n_eff is 3, and the
  median is decided by which config sits in the middle; one config swing changes the tput verdict.
- SGLang nightly and weekly: n=6 each, one model per source (Nemotron; Kimi), 3 batch sizes x 2 variants. A single cell
  moves the median (nightly tput ratio 1.01 is a tie at this n).
- InferenceX: n=73 is sound, but 37 of 73 are gpt-oss, so the pooled median is a gpt-oss median.
- The 24 unscored MiniMax-M3 cells are the largest coverage gap; scoring them adds a fourth family and could move every InferenceX median.
