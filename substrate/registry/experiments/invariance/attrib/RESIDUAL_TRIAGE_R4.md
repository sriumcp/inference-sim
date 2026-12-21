# Residual triage, round 4: lowering errors vs θ errors in the e2e dev residuals

Experiment-only. **Dev cells only.** The held-out models (PREREG3 §3: vLLM Gemma-4, Kimi-K2.5 and
Qwen3.5; SGLang GLM-5.2 and MiniMax-M2.5) are dropped before any run, and `joint.dev_only` refuses them
again. **No host fit was run.** PREREG3 amendment 6 was frozen in 065d4acf8, before this report. Its
precondition (rule 9) is evaluated in §7 and **does not hold**.

- Lowering: fork/exp/r4-int ec17844a2. It merges w4c, w4d (MiniMax busiest expert rank, the CUTLASS
  blockwise FP8 linear, DeepSeek-V4 DP8-EP) and gptoss (`MarlinStripes`, off by default).
- Branch: exp/r4-hostid at fee2d6a41. It also merges exp/r4-host, exp/r4-fit and exp/r4-w5; the w5 merge
  touches only `cmd/score*`.
- Two variants:
  - **off**: the default build, blis sha256 `becc3a50…`;
  - **on**: `-ldflags "-X …/substrate/kernel/layered/motif/moe.marlinStripesBuild=1"`, sha256 `0d1cc1de…`.
- θ: h200-r11a, with t_frame tied to t_pyop (V0). An overlay that states t_frame = t_pyop matches V0
  exactly (max |Δlog| 0).
- Commands:
  - `R4FIT_WORK=/tmp/hostid/fit-{off,on} venv/bin/python -I r4fit/triage.py --hardware-map <e2e/hardware_map.json> --skip-terms net_alpha,net_bw [--ldflags …]`;
  - `triage.py --summarize <json>` prints every table below.
  - Results: `r4fit/results/triage-r4-{off,on}.json`.
- Cost per variant: 48 Go `blis score --sims-only` runs (±0.1 in log θ for 23 terms, plus the base). The
  two network terms were skipped: no row reaches them (J = 0 in an earlier full run).

## 1. Verdict

**The precondition for the host fit does not hold, in either variant.**

| rule 9 | stripes off | stripes on |
|---|---|---|
| (a) at least two families with host-critical rows | **fails**: only DeepSeek-V4 (MiniMax's one host row is gone on r4-int) | **fails**: only DeepSeek-V4 |
| (b) no open host-critical cell set above X = 5% | **fails**: DeepSeek-V4 v0.21.0 TPOT +5.1% (n 3) | passes: every DeepSeek-V4 set within ±4.9% |
| rule 6 cluster exclusion | DeepSeek-V4 on h200-cw (Xeon 8562Y+), 11 rows, median +38% vs +3.3% on dgxc | 13 rows, +34% vs +3.2% |

**Blockers, in order:**
1. **One host-critical family.** gpt-oss (full CUDA graph decode, GPU-bound prefill) and MiniMax TP8-EP
   have host share 0 in every like-for-like row. With one family, a host θ shift cannot be told apart from a
   DeepSeek-V4 L6 host-count error, and DeepSeek-V4's eager counts are estimated (round-3 recipe).
2. **The public host rows** (`e2e/host_rows/`, exp/r4-qwen) have not landed.
3. **The family with the most host signal, MiniMax TP4** (§4b), is not like-for-like.
4. **A compensating pair in DeepSeek-V4** (§4a): stripes-off Marlin over-price × side-stream over-credit.
   Its host-critical rows are clean only because the errors cancel in decode. They must be fixed together
   before DeepSeek-V4 can carry a host fit.

## 2. Coverage

| source | family | cells | layered-scoreable | why not |
|---|---|---|---|---|
| InferenceX | gpt-oss-120b | 43 | 40 | 3 run.in_flight |
| InferenceX | deepseek-v4-pro | 21 | **21** (TP8 12 + DP8-EP 9, new on r4-int) | — |
| InferenceX | minimax-m2.5 | 18 | 6 (TP8-EP) + 12 TP4 as diagnostic rows | TP4: fuse_minimax_qk_norm, SAFETENSORS_FAST_GPU env |
| InferenceX | minimax-m3-mxfp8 | 24 | 0 | not lowered |
| vLLM CI | gpt-oss-120b | 5 | 5 | — |
| vLLM CI | glm-5.1, nemotron-3, qwen3.8, glm-5.3, dsv4, mm2.5, mm3 (r4) | 19 | 0 | MTP acceptance or DEEP_GEMM_WARMUP not expressible |
| SGLang nightly + weekly | nemotron-3, kimi-k2.5, glm-4.6, longcat | 18 | **0** | no layered L2 for SGLang |

Totals: 72 gated cells (288 rows) plus 12 diagnostic cells, 25 L1 terms. **SGLang cannot be triaged
against θ** until W5 lowers SGLang onto the layered core.

## 3. Sensitivities and regimes

**Method.**
- The time share of term k is s_k = sign_k · ∂log pred/∂log θ_k: +1 for a time per unit, -1 for a rate or
  efficiency, and the sign flips for throughput. It is a central difference at ±0.1 in log θ.
- The composer is a max-plus over streams with host prices linear in t_host, t_pyop and t_frame. By
  Euler's identity, Σ_host s_k is the share of the metric carried by the critical host stream. This is
  the composer's critical-stream report, read through the Jacobian.
- Regimes: host-critical ≥ 0.5, GPU-critical ≤ 0.1, mixed otherwise.

**Stripes off** (on differs only in DeepSeek-V4 and gpt-oss values, §4a):

| family / source / metric | rows | median host share | host-crit / mixed / GPU-crit | Σs | median log resid |
|---|---|---|---|---|---|
| deepseek-v4-pro / IX / TTFT | 21 | 0.980 | 21 / 0 / 0 | 1.01 | +5.3% |
| deepseek-v4-pro / IX / ITL | 21 | 0.000 | 3 / 0 / 18 | 1.17 | -2.7% |
| deepseek-v4-pro / IX / TPOT, tput | 21 each | 0.420 | 9 / 6-10 / 2-6 | 1.1 | -0.6 / -1.6% |
| gpt-oss-120b / IX / all four | 160 | 0.000 | 0 / 0 / 160 | 1.08-1.24 | ITL +15.7, TPOT +13.6, TTFT +0.9, tput -12.7% |
| gpt-oss-120b / CI / TTFT | 5 | 0.101 | 0 / 5 / 0 | **1.94** | -64.5% |
| gpt-oss-120b / CI / ITL, TPOT, tput | 15 | ≤ 0.01 | GPU | 1.21 | +6.0 / +5.0 / -3.5% |
| minimax-m2.5 TP8-EP / IX / TTFT | 6 | 0.000 (max .65) | 1 / 0 / 5 | 0.60 | -34.8% |
| minimax-m2.5 TP8-EP / IX / ITL, TPOT, tput | 18 | 0.000 | GPU | 1.00 | -7.0 / -11.4 / +11.5% |

- Median direction shares, as (t_host, t_pyop, t_frame | compute, memory, latency, comm):
  - DeepSeek-V4 TTFT: (.087, .887, .018 | .007, .003, .010, 0);
  - DeepSeek-V4 ITL: (0, 0, 0 | .56, .08, .35, .02);
  - gpt-oss ITL: (0, 0, 0 | .75, .10, .35, .01);
  - MiniMax TP8-EP ITL: (0, 0, 0 | .03, .43, .50, .03).
- **Kinks:** 555 (off) and 595 (on) of about 6,600 (row, term) pairs, mostly gpt-oss GPU terms. They come
  from medians of discrete step distributions and max-plus switches. The central difference is used.

## 4. Decomposition

**Method.**
1. The terms collapse onto seven directions. Each family is fitted alone: Huber 0.5, weights
   1/(σ_F² + 0.05²), ridge τ (host 0.5; compute, memory, latency 0.05; comm 0.2), over the directions it
   reaches (median |share| ≥ 0.02).
2. The **θ-consistent shift** is the median over the families that reach a direction. Two families must
   agree in sign; with fewer than two, the shift is 0 and the direction is not attributable to θ.
3. The rest is lowering, ranked by cell set.
4. The synthetic tests show the method separates a planted θ error, a planted lowering offset and a
   family-specific host-count error (`test_triage.py`, mutation-checked).

| direction | shift off / on (log) | families | DeepSeek-V4 off / on | gpt-oss off / on | MiniMax TP8-EP |
|---|---|---|---|---|---|
| t_host, t_pyop | 0 / 0 (not attributable) | 1 | -0.40 / -0.17, +0.14 / +0.13 | — | — |
| t_frame | 0 | 0 | — | — | — |
| compute | +0.001 / -0.069 | 3 | +0.00 / -0.14 | +0.03 / -0.02 | -0.07 |
| memory | -0.132 / +0.071 | 3 | -0.13 / +0.07 | -0.33 / -0.21 | +0.07 |
| latency | -0.024 / -0.024 | 3 | -0.04 / -0.06 | +0.13 / +0.07 | -0.02 |
| comm | 0 / 0 (signs disagree) | 2 | — | +0.14 / +0.42 | **-1.02** |

**Reading.**
- No host shift is attributable to θ.
- The GPU consensus shifts flip sign between the variants (memory -0.13 → +0.07). A real GPU θ error does
  not depend on a Marlin lowering switch, so these consensus values track the lowering, not θ.
- GPU θ stays at the kernel fit. The per-family departures are lowering signatures.

### 4a. The two named DeepSeek-V4 suspects, and MarlinStripes

The change in each family and metric when MarlinStripes is switched on (median log residual, and median
|resid|):

| family / metric | off | on | median abs off → on |
|---|---|---|---|
| gpt-oss IX ITL | +15.7% | **+5.1%** | 15.7 → 8.2% |
| gpt-oss IX TPOT / tput | +13.6 / -12.7% | +3.7 / -2.7% | 13.6 → 5.9 / 13.5 → 6.2% |
| gpt-oss IX TTFT | +0.9% | -2.5% | 7.4 → 7.2% |
| deepseek-v4-pro IX ITL | -2.7% | **-16.9%** | 11.9 → 17.8% |
| deepseek-v4-pro IX TPOT / tput | -0.6 / -1.6% | -10.0 / +10.4% | 7.6 → 12.3 / 8.8 → 12.3% |
| deepseek-v4-pro IX TTFT | +5.3% | +4.3% | 6.2 → 5.3% |
| gpt-oss CI, MiniMax | — | unchanged | — |

DeepSeek-V4 ITL at low concurrency (GPU-critical in every row: host share 0, latency direction 0.38–0.74):

| cell | off | on |
|---|---|---|
| v0.21.0 TP8 1k c1 / 8k c1 | -17.5 / -20.6% | -22.5 / -25.5% |
| v0.21.0 TP8 1k c4 | -4.5% | -17.4% |
| v0.21.0 TP8 1k c8 / 8k c8 | +9.6 / +7.7% | -11.4 / -13.1% |
| v0.25.1 TP8 1k c4 | +6.3% | -6.6% |
| v0.25.1 DP8-EP 1k c1 / 8k c1 | -0.6 / -1.0% | -17.8 / -18.2% |
| v0.25.1 DP8-EP 1k c8 (cw) | -17.6% | -34.8% |

**Suspect 1: DeepSeek-V4 side-stream overlap over-credited** (`forward_dsv4.go`: the input GEMMs on lanes
1–3 with `f.lane(…, dsv4GemmStreamMax)` and the joins around them; :118-123, :174-178, :263-278 at the
coordinator's line numbers).
- **Class: lowering (L6 stream structure, scored by the composer's Σ-of-max-over-lanes), not θ.**
- **Size:** the step is 17–25% too fast at c1 with stripes on (about 2.0–2.6 ms on a measured
  12.5–13 ms). The TP8 c1 rows are already -17.5 / -20.6% with stripes off. That matches the reported
  1.8–2.6 ms.
- **Why not θ:**
  - The rows are GPU-critical and latency-dominated. The θ that would close them is latency +25..+35% (or
    compute), and the same θ moves gpt-oss and MiniMax TP8-EP, whose latency shares are 0.35 and 0.50.
    gpt-oss is already over-predicted. The per-family fits disagree in sign, so the consensus cannot take
    the shift.
  - The error falls with concurrency (c1 -22% → c8 -12%, stripes on), which is the over-credit's shape:
    side lanes hide small latency-bound GEMMs at small M, and less at large M.
- **The compensating pair.** With stripes off, the Marlin MXFP4 experts are over-priced in both Marlin
  families. gpt-oss shows it (+15.7% ITL). In DeepSeek-V4 the over-price cancels the side-stream
  over-credit: DP8-EP c1 at -1% and TP8 c4–c8 within ±10%.
  - Switching stripes on removes the over-price in both families, which is the same lowering change in
    both, as a single θ error would not be family-split. gpt-oss improves, and DeepSeek-V4's hidden
    under-price shows across both layouts (DP8-EP c1 -1% → -18%).
  - Neither change is kept alone: stripes-on without the overlap fix worsens DeepSeek-V4, and the overlap
    fix without stripes worsens DeepSeek-V4 too (it is near zero today only through the cancellation).
  - DESIGN §2.3.3: fix both at their layers together. Owners: exp/r4-w4d (overlap) and exp/r4-gptoss
    (stripes).

**Suspect 2: Kimi-K2.5 Humming priced through the Marlin stand-in** (`engines/vllm/kernels/moe/facts.go`
`Facts`: the Humming row answers with Marlin's configuration and `marlinRegsEstimated` 201).
- **Class: lowering (L2 facts plus an L3/L4 stand-in), by construction.** No θ is involved: the kernel's
  own facts and tile rule are missing.
- **Not triaged on e2e data:** Kimi-K2.5 is held out on vLLM, and its SGLang dev cells have no layered
  core. Its size cannot be measured on dev without opening held-out values, and it was not.
- **What settles it:** Humming kernel rows (kernel level), or the compiled Humming cubin's facts (L2,
  DESIGN §2.6). It cannot contaminate the host fit, because it reaches no dev e2e row.

### 4b. MiniMax-M2.5 TP4 at low concurrency (diagnostic rows; identical with stripes off and on)

| cell (IX) | ITL err | ITL host share (t_host / t_pyop / t_frame) | GPU share | host scale needed |
|---|---|---|---|---|
| v0.22.0 1k c2 / 8k c2 | +83.9 / +77.7% | 1.00 (.15 / .28 / .57) | 0 | 0.54 / 0.56 |
| v0.21.0 8k c4 / v0.22.0 1k c4 | +68.2 / +76.2% | 1.00 | 0 | 0.59 / 0.57 |
| v0.21.0 8k c8 / c16 | +43.6 / +23.9% | 1.00 (.15 / .32 / .54) | 0 | 0.70 / 0.81 |
| v0.22.0 8k c1 | +16.8% | 1.00 | 0 | 0.86 |
| c64, c128, c256 | -4.3..+28% | 0.00 | eta_hbm .40-.70 | — |

**Classification: an over-priced host stream in the frames class. Not GPU lowering at small M; a uniform
host θ is refuted; t_frame vs a frames over-count is undecided.**
1. **GPU tile or wave at M ≤ 4: ruled out.** The simulated ITL at c ≤ 16 is host-bound: host share 1.00
   and every GPU direction 0, with a flat 14.5–15.4 ms step. A GPU error at small M cannot raise a
   host-bound step. The measured ITL rises with concurrency (about 7.9, 8.3–8.7, 10.4 and 12.4 ms at
   c2/4/8/16), the scaling of a GPU-bound step, so the real host is ≤ about 7.9 ms.
2. **Uniform host θ: refuted.**
   - Closing c2–c4 needs all host terms × 0.54–0.59.
   - DeepSeek-V4's host-critical rows on the same Xeon 8468 hosts sit at +3.3% at r11a. Its eager-prefill
     vs graph-decode contrast gives a host shift of +0.16 to +0.20 in log, not -0.6.
   - The same coefficient would have to be 0.55 in one family and about 1.0 in the other.
3. **Frames: θ and count indistinguishable.**
   - Frames carry 57% of MiniMax's host price (about 2,850 frames per step: 125 PIECEWISE pieces × 12 glue
     frames + 62 layers × 21 FA-pair frames). They carry 1.8% of DeepSeek-V4's.
   - With operations and launches unchanged, the c2–c4 cells need **t_frame ≈ 0.6–1.1 µs** (V0 ties it
     to t_pyop):
     - the tool's log-linear estimate, t_pyop · exp(-e / s_frame), gives 1.02–1.18 µs;
     - removing the excess from the linear frames part of a 14.5 ms step (0.57 of it), provided the host
       stays critical, gives ≈ 0.6 µs.
   - Either value is inside the band [0.05, 2] and near amendment 4's V1 (0.75 µs), and it leaves
     DeepSeek-V4 untouched. c8 / c16 need 1.5 / 2.0 µs: the GPU stream approaches the host stream there.
   - It is the one θ consistent with both families. But only one family reaches t_frame, so the same
     residual is equally a frames over-count in MiniMax's PIECEWISE L6: glue frames are 10–12 per piece in
     `host_counts_l6.json`, plus the FA-pair frames and the pieces fuse_minimax_qk_norm changes.
   - What decides it: a second frames-heavy host-critical family, the Qwen3.5 host rows, or a count of the
     PIECEWISE frames at the pin. Owner of the counts: exp/r4-w4d.
4. **Anomaly.** Measured c1 8k (≈12.4 ms) is slower than c2 8k (≈8.2 ms), with the same simulated
   host-bound step; its records split over cw (shared CPU) and dgxc. c1 is not used to price frames.

### Ranked lowering suspects (stripes off unless stated; significant at 2× floor and 2× SE)

| # | family / source / cell set | size | regime | layer and mechanism | owner |
|---|---|---|---|---|---|
| 1 | gpt-oss IX ITL / TPOT / tput, v0.20.2–v0.22.0 (40 cells) | ITL +18.3..19.7%, TPOT +14.9..15.5% (set means); **on: +11.4..12.2 / +8.7..9.8%** | GPU-critical | L3/L4 Marlin MXFP4 experts (A9). Identical across versions and clusters; rises with batch, falls with TP. MarlinStripes removes about two-thirds | exp/r4-gptoss |
| 2 | DeepSeek-V4 IX low-c ITL (TP8 c1–c8, DP8-EP c1–c8) | off -17..-21% at c1; **on -18..-35%** | GPU-critical | L6 side-stream overlap over-credit (§4a), compensated by #1 when stripes are off | exp/r4-w4d |
| 3 | gpt-oss CI TTFT (5) | -61.7% (on -60.6%) | mixed, Σs 1.94 | not step pricing: the c128 admission queue (A10); ITL +9.7% | coordinator (A10) |
| 4 | MiniMax TP8-EP TTFT (6) | -36.7% (v0.20.2), -27.8% (v0.21.0) | GPU-critical | EP prefill (comm direction -1.02): FlashInfer CUTLASS MoE, all-to-all | exp/r4-w4d |
| 4b | MiniMax TP8-EP tput / TPOT | +17.6..20.1% / -5..-7% | GPU-critical | EP decode, memory direction | exp/r4-w4d |
| 5 | DeepSeek-V4 IX TTFT v0.25.1 (12) and v0.21.0 (9) | +14.7% / +9.1% (all clusters); dgxc host-critical +2.1..4.2% | host-critical | Mostly the cw host-CPU scope (#7). On dgxc it is within X | — |
| 6 | MiniMax TP4 low-c ITL (diagnostic) | +68..84% | host-critical | frames class: t_frame ≈ 0.6–1.1 µs, or a frames over-count (§4b) | exp/r4-w4d (counts) |
| 7 | DeepSeek-V4 host-critical rows on h200-cw | +34..38% vs +3.2..3.3% on dgxc | host-critical | **HostCPU scope, not lowering** (§6); rule 6 excludes them | host-fit design |
| — | Kimi-K2.5 Humming via the Marlin stand-in | not measurable on dev | — | L2/L4 stand-in (§4a) | kernel rows |

## 5. Host-isolating contrasts

| contrast | result |
|---|---|
| (a) eager prefill (TTFT) vs CUDA-graph decode (ITL), same cell | DeepSeek-V4: Δhost share +0.96, Δresidual +7.6% (off) and +17.0% (on), implied host shift +0.16 / +0.20 in log (19 pairs). The decode side carries the GPU errors of §4a, so the contrast is not clean until #1 and #2 are fixed. gpt-oss and MiniMax: Δh = 0, no information |
| (b) plateau vs knee along concurrency | No like-for-like family has a host-bound ITL plateau: host share 0 at every concurrency for gpt-oss and MiniMax TP8-EP. MiniMax TP4 (diagnostic) has one: host-bound to c16, GPU-bound from c64 (§4b) |
| (c) versions | gpt-oss ITL agrees within about 1% across v0.20.2 / v0.21.0 / v0.22.0 on 13 configs, so #1 is not version-specific L6 |
| (d) vLLM vs SGLang | unavailable: no layered SGLang |
| (e) per-request host slope in ITL | Only DeepSeek-V4 reaches host-critical ITL, at c128–c256, so it is not separable from the cluster |
| (f) host CPU cluster | gpt-oss is a GPU-critical negative control (no cluster effect). DeepSeek-V4 host-critical TTFT: cw +37% vs dgxc +3.4%. MiniMax TP4: the over-predicted c2–c4 cells ran on dgxc and nb (8468), so the cluster does not explain §4b |

## 6. Identifiability and host-CPU scope

| row set | n | κ (column-normalized) | corr t_host/t_pyop, t_host/t_frame, t_pyop/t_frame | VIF |
|---|---|---|---|---|
| host-critical, off | 43 | 5.3 | -0.12, 0.54, -0.52 | 1.5 / 1.4 / 2.0 |
| host-critical, on | 44 | 4.1 | -0.01, 0.14, -0.39 | 1.0 / 1.2 / 1.2 |
| all rows, off | 288 | 3.2 | 0.75, 0.41, 0.22 | 2.7 / 2.3 / 1.2 |
| all rows, on | 288 | 3.8 | 0.45, -0.68, 0.11 | 3.7 / 2.1 / 3.0 |
| (37c904c21, before DP8-EP was lowered) host-critical | 27 | 129 | -0.47, 0.95, -0.71 | 352 / 65 / 555 |

- With DP8-EP lowered, DeepSeek-V4's host-critical rows span two layouts. The three classes become
  numerically separable (κ ≤ 30, VIF ≤ 10, so no rule-5 tie is needed).
- **But every column comes from one family**, and t_frame carries only 1.8% of it. Numerical
  separability inside one family is not θ identification (rule 9(a)).
- The public host rows have not landed (`e2e/host_rows/` absent).

**Host CPU per source:**
- InferenceX dgxc and nb: Xeon 8468, 128-vCPU VM (recorded per record).
- InferenceX cw: Xeon 8562Y+ (recorded runner, spec CPU; shared CPU at TP2/TP4 after 2026-04-27).
- vLLM CI: Nebius Xeon 8468 (inferred).
- SGLang: **unknown**, out of scope.

**Clock law.** The 1/clock law holds within one microarchitecture (HOST_SURVEY §3b, Zen 5). The serving
hosts' effective clocks are unrecorded. The cw / dgxc host-critical gap is about e^0.34–0.38 ≈ 1.4–1.5×,
larger than the spec-sheet clock ratios (base 2.8/2.1 = 1.33; turbo 4.1/3.8 = 1.08). So host θ is scoped
per key in µs (rule 6), and cycles/clock is a band only.

## 7. Precondition (amendment 6 rule 9, X = 5%)

| set (DeepSeek-V4, IX, dgxc host-critical rows) | n off / on | size off | size on |
|---|---|---|---|
| v0.21.0 TTFT | 8 / 8 | +4.2% | +3.8% |
| v0.21.0 TPOT | 3 / 3 | **+5.1% (open)** | +2.3% |
| v0.21.0 tput / ITL | 3 / 1 | -3.6 / +3.1% | -0.5 / +3.1% |
| v0.25.1 TTFT | 7 / 6 | +0.2% | +2.1% |
| v0.25.1 TPOT / tput / ITL | 3 / 3 / 1 (on: 4 / 3 / 1) | +0.1 / +2.0 / -2.7% | -2.5 / +4.9 / -2.7% |

**Status:** off fails (a) and (b); on fails (a). **The host fit stays blocked.**

The TPOT and tput rows are mixed prefill/decode, so the decode-side errors of §4a leak into them. Passing
(b) with stripes on is therefore not evidence that host θ is right.

**What unblocks it:**
1. Fix §4a's pair together: the DeepSeek-V4 overlap credit (exp/r4-w4d) and MarlinStripes as default
   (exp/r4-gptoss).
2. A second host-critical family:
   - the Qwen3.5 public host rows (exp/r4-qwen), counted by the layered core; or
   - MiniMax TP4 made like-for-like (state fuse_minimax_qk_norm and SAFETENSORS_FAST_GPU), which would also
     test t_frame against a frames count at the pin.
3. Re-run `triage.py` at the new commit. Amendment 6 is not edited.

## 8. Files

- `r4fit/triage.py`: the tool. Options: `--ldflags`, `--skip-terms`, `--summarize`.
- `r4fit/test_triage.py`: synthetic recovery, regime, identifiability, precondition and diagnostic laws.
  Each is mutation-checked.
- `r4fit/results/triage-r4-off.json` and `triage-r4-on.json`: per-row residual, elasticities, regime and
  cluster; diagnostic rows; decomposition; identifiability; precondition; coverage; binary sha256.
- `e2e/PREREG3.md` amendment 6.
