# Round 4: result

Experiment-only. Branch `exp/r4-int`. The frozen code is b751f56c1. The held-out score was committed at
d5fb6c2aa, and the freeze record is `e2e/results/freeze-heldout-r4final.json` (c4af737a7, pushed before
scoring). The layered default θ is `coefficients/layered/h200-r12m.yaml` (sha256 025b4c1f…8c94); the prior
record `h200-r11a` is kept under `theta/r11a-record/`. Protocol: `e2e/PREREG3.md` (amendments 1–10 and
M). Plan: `PLAN_R4.md`.

## Verdict

The round fails its deciding gate. On held-out, the layered core does not beat today's BLIS (E2) and is
not within 10% (E1) on any gated InferenceX metric. Both SGLang held-out sources and the round-3 vLLM CI
held-out cells could not be scored like-for-like. The speed gates, the "no Python" gate and the
today's-BLIS guard (R10) pass. On dev, the layered core wins 11 of 18 source × metric pairs. Its losses
trace to two known over-prices in the layered core and to one missing host term; none comes from fitting.

## Gates

| Gate | Result |
|---|---|
| G1: no Python at run or build time | pass |
| G2: ≥2× faster than main, byte-identical outside approved drift | pass. Median CPU ×2.3 over the 12-case matrix against the upstream base e87bb7095 (`scripts/bench/cases.txt`, `cpurss.sh`, min of 3). 18 of 27 cases are byte-identical; the rest move only data hashes or listed approved drift. |
| G3: full dev rescore ≤15 min on the Mac | pass: 43 s for 168 cells × 2 cores |
| R10: today's BLIS unchanged except approved port-fidelity fixes | pass. `TestStandardCoreMatchesTheUpstreamBase` (BYTEGATE_PROVENANCE=1) passes. All 12 drifting byte-gate cases trace to #3175, #3179, #3180, #3184 and #3186 (`testdata/bytegate/approved_drift.yaml`). |
| Fast-path coverage | pass. `internal/fastpath`; the exemption list only shrank (vLLM PP now takes the delta path; vLLM PP+spec and SGLang PP are still listed with reasons). |
| E1/E2 held-out (decides the round) | fail (below) |

## Held-out (scored once, frozen model V0 = h200-r12m)

Median |err|, standard / layered. The floor is the F1 same-commit floor.

| Source | n | TTFT | ITL | TPOT | tput | floor | E1 | E2 |
|---|---|---|---|---|---|---|---|---|
| InferenceX | 54 of 67 | 9.3 / 15.6 | 6.5 / 15.6 | 9.4 / 16.2 | 9.2 / 15.6 | 0.2–0.4 | fail | fail |
| vLLM CI (r4 cells) | 1 of 4 | — / 35.7 | — / 13.6 | — / 9.1 | — / 21.4 | — | TPOT only | TPOT only |
| vLLM CI (r3 cells) | 0 of 17 | — | — | — | — | — | not scored | not scored |
| SGLang nightly / weekly | 0 of 15 | — | — | — | — | — | not scored | not scored |

- **Exclusions.** Amendment 10 excluded one invalid InferenceX run (14 requests answered ≥400). The 12 other
  unscored InferenceX cells, all 17 r3 CI cells (DeepGEMM warm-up, TRITON_PTXAS_PATH, unknown acceptance)
  and all 15 SGLang cells (server args not translated for the held-out roles) were refused by like-for-like.
- **V1 diagnostic (amendment 4.5; reported, does not decide).** V1 adds the `t_frame` overlay: its
  InferenceX mean of the four medians is 12.4% against V0's 15.75%. It is not adopted. Amendment 6 found
  t_frame unidentified from found data.
- **Deviation.** The held-out InferenceX server logs and one vLLM CI perf file were fetched at freeze time,
  not read from the dev cache. Their shas are in the freeze record.

## Dev (final, `e2e/results/score-dev-r4final-*.json.gz`)

| Source | n | TTFT | ITL / latency | TPOT | tput |
|---|---|---|---|---|---|
| InferenceX | 73 | 9.5 / **8.3** | 9.1 / 14.8 | 8.2 / 13.6 | 8.1 / 12.7 |
| vLLM CI (r3 cells) | 13 | 42.5 / **40.3** | 19.5 / **14.0** | 18.0 / **9.6** | 14.0 / 21.0 |
| vLLM CI (pin-window cells) | 2 | 20.2 / 23.9 | 20.3 / **6.0** | 15.4 / **5.2** | 12.5 / **4.2** |
| SGLang nightly | 6 | 29.5 / **17.0** | 14.2 / **1.7** | — | 7.9 / 8.0 |
| SGLang weekly | 6 | 0.7 / 4.6 | 15.8 / **3.6** | — | 18.3 / **8.1** |

## Why the layered core loses where it loses

1. **gpt-oss decode is over-priced by about +16% at batch ≤64 per GPU. Not yet located.** Amendment M
   moved eps_mma2 from 0.383 to 0.348: the Marlin lockstep form plus a kernel-only refit, with its kernel
   gates passed. That brought the Marlin kernels closer to measured rows, but it exposed a compensating
   over-price elsewhere in the gpt-oss step, and InferenceX decode error doubled. The FA3 sliding-window
   fix (exact-token window start) removed a real over-price at batch ≥128 but moves these cells by under 1%.
   This is the largest single loss, on both dev and held-out.
2. **Host frames are priced at t_pyop.** Exact L6 counts at the pin (XQA bindings, 63 graph pieces) made the
   MiniMax low-concurrency cells host-bound at +200% ITL. Measured, a host unit costs about 0.8 µs, against
   t_pyop's 2.96 µs. Found data cannot separate t_frame from t_pyop (amendment 6; rule 9 is not met). The
   cells are also v0.21/v0.22 measurements, whose decode Python is not counted.
3. **Closed-loop TTFT amplifies throughput error.** At c128, TTFT is the cycle minus decode time, so a few
   percent of throughput error becomes 3–8× that in TTFT. gpt-oss CI TTFT also lacks about 70 ms per
   request of API-server time (HOSTLOW mechanism 2), which no found data prices.
4. **Version mismatch.** The lowering follows the pins (vLLM 3b3ffc97, SGLang 1.0.0), while most scored data
   is vLLM v0.20–v0.25. No newer public data exists in the pin windows.

## What round 4 delivered

- **Lowering at the pins.** Among others: DSV4 streams and SM overlap; MXFP4 selection (#3184); Humming
  int4; MarlinStripes; the Marlin lockstep form with SGLang classic stripes (#3189); SGLang Kimi, Nemotron
  and GLM forwards; NVLS off; Nemotron relu2 (#3186) and latent projections (#3179); FA4 d512 whole-S
  duplication (Gemma); FlashInfer XQA for fp8 KV on SM90; the FA3 exact-token window; exact host counts.
- **Scoring.** The like-for-like classifier covers 73 InferenceX dev cells (up from 46); amendment 10
  (invalid runs); renderer workers per version; DeepGEMM warm-up coverage; the hw cells schema.
- **Speed.** vLLM PP on the delta path; the fast-path coverage gate (§2.9); allocation-free totals pricing
  (`internal/layeredfast`).
- **Guards.** A byte-gate provenance check against the upstream base with `approved_drift.yaml`; new
  byte-gate cases for MXFP4, GDN, Nemotron-3 and SGLang DP attention; the committed bench cases.
- **Size.** The layered θ for H200 has 24 terms (21 fitted, 3 at prior), against today's 255 H200-scoped
  coefficients (102 fitted).

## Round 5 handoff (in leverage order)

1. **Build a loss ledger first.** For each source × metric lost, the cells driving it and their attributed
   layer (`r4fit/triage.py`). Top entry: the gpt-oss decode over-price at batch ≤64.
2. **Measure what we price.**
   - Refresh ConfigIQ to 9a3f3cc (runtime_args/env_vars now recorded; 3896 rows).
   - Use the SGLang nightly/weekly and vLLM CI data inside the pin windows.
   - Mimic old versions' settings at the pin where the code path still exists, with a stated error bound.
   - Translate SGLang server args for every role, held-out included.
3. **Make host cost identifiable.**
   - Derive host counts per measured version.
   - Find host-bound rows with varying frame/op mix on one host CPU key, plus SGLang bs1 nightlies.
   - Then run a pre-registered residual fit with t_frame.
4. **Fix throughput before TTFT**, because of the closed-loop amplification above.
5. **Declare round 5's gate before any data:** "better than today's BLIS, or both within the noise floor",
   per source × metric.
6. **Deferred.**
   - B200: the data is found, but sm100 L3 motifs, eps_fp4 and cc-10 facts are missing.
   - SGLang PP; vLLM PP+spec on the delta path.
   - Nemotron FlashInfer CUTLASS prefill; GLM/LongCat layered; Marlin at TP16-32; Kimi c128 ITL.
   - Trim the module zip (121 MB against 105 MB) before any upstream PR.
