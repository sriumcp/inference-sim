# E2E pre-registration 3 (round 4): H200 cells at the BLIS pins

Frozen 2026-12-19, before any round-4 validation measurement was opened.
- Base HEAD at freeze: `ca02b6b523c99408182ef6620b90b2351d387fa9` (exp/invariant-coefficients); the freeze is the commit that adds this file.
- Builds on PLAN_R4.md, DESIGN_R4.md (§2.3), DATA_SURVEY_R4.md, GATES.md amendments 7 and 8. The format follows PREREG2.md, and anything not restated here is as in PREREG2.
- **Exposure at freeze.** No round-4 metric value has been read, except the Kimi-K2.5 SGLang weekly TP8 values at 291fbfcc, which DATA_SURVEY_R4 logs as exposed. The cell lists were made by `make_cells_r4.py`, which reads metadata fields only.

## 1. Scope

- **Pins only.**
  - vLLM: the pin `3b3ffc977c2a` (v0.35.0rc0+438), with rows within ±300 commits of it.
  - SGLang: the pin `c4af57ff93f3` (v1.0.0 line), with rows within ±1 release (after v0.5.23 and up to v1.0.1). For each cell, the measured value uses the commits within ±300 when at least 2 of them exist; otherwise it uses every commit within ±1 release.
- **Hardware:** H200 only. H100 is covered by §10.
- **Models:** already in `substrate/catalog/models/`.
- **Round-3 cells at other engine versions are not in round 4.** This covers InferenceX v0.20–v0.25 and the round-3 per-commit cells. They may still be used as training data for θ (§7).
- **Workloads:** simple serving runs only. The gated cells are fixed-length random ISL/OSL serving runs (vLLM CI) and SGLang's static-batch CI runs. Agentic replay is a supplementary diagnostic (§2.3).

## 2. Sources and cells

Cell counts:

| Source | Engine | Workload | Dev cells | Held-out cells (gated) | Supplementary held-out (not gated) |
|---|---|---|---|---|---|
| vLLM CI perf (`ci.vllm.ai/api/perf`, perf-eval `a685abb5`) | vLLM | random 8192/1024, concurrency 128, 512 prompts, ignore-eos, prefix cache on | 8 | 3 | 1 (GLM-5.3-Flash) |
| SGLang nightly `consolidated-metrics`, `8-gpu-h200` | SGLang | static batch, bs 1/8/16 × 8192/512 | 6 | 9 | — |
| SGLang weekly `weekly-test-nvidia.yml`, `8-gpu-h200` (logs only) | SGLang | static batch, bs 1/8/16 × 8192/512 | 12 | 6 | — |
| **Total** | | | **26** | **18** | 1 |

### 2.1 vLLM CI

- **Unit:** one cell per model, using that model's only H200 config.
- **Rows:** one per commit in the window, plus same-commit re-executions where they exist. Every row is already the median of 3 within-job repetitions.
- **Commits:** 9bf39207 (−230), f8d35134 (−148), c0e35334 (−96), 89994346 (−62), f07ca063 (+61), 2ef14f90 (+159), b6ca270c (+187) and a7969e71 (+276). gemma-4-31B and DSV4-Pro have all 8 of them; the other models have 6.
- **Settings:** each model's settings, environment and unexpressed items are taken from its round-3 Source-B cell, which used the same perf-eval recipe and was verified in round 3.
- **Measured value:** the median over the cell's rows, after same-commit executions are first collapsed to their median.

### 2.2 SGLang static batch

- **Unit:** one cell per (model, variant, batch size).
- **Nightly window:** af80e8ce (−233), 0ebfaa35 (−18), c17042d2 (+148), 7716b0de (+291), and 31694664 on `release/v1.0.0` (7 commits before the tag; 2 uploads). That gives 6 rows per cell.
- **Weekly runs:** 291fbfcc (+917) and f157ba0e (+1561). Both fall between v1.0.0 and v1.0.1, so there are 2 rows per cell. No weekly run lies within ±300 commits of the pin.
- **Server arguments:** taken from the test file at each run's commit:
  - `test_glm52_fp8.py`;
  - `test_nvidia_nemotron_3_super_nightly.py`;
  - the weekly suite.

  W5 resolves them to BLIS fields before dev scoring, from source code only.
- **Measured value:** the median over the cell's rows.

**How BLIS models a static-batch cell** (`sglang.benchmark.one_batch_server` at the pin, L1050–1140):
- **Arrivals:** `bs` requests at t = 0, each with exactly `isl` prompt tokens and `osl` output tokens (ignore_eos).
- **Warm-up:** the tool's untimed warm-up run is reproduced on the same simulated server, so that the cache state matches.
- **Metrics,** as the tool defines them:
  - `last_ttft` = the time until every request has its first token;
  - `latency` = the time until the last request finishes;
  - `output_throughput` = bs·osl / (latency − last_ttft);
  - `input_throughput` = bs·isl / last_ttft.
- **Before W5 lands:** BLIS cannot run these cells today. Their dev and held-out scoring waits for W5's static-batch driver (PLAN W5), and E1s and E2s are pending until then. Neither the SGLang dev set nor the held-out set is opened before that driver exists.

### 2.3 Supplementary (not gated)

- **GLM-5.3-Flash on vLLM CI.**
  - Its only rows are at +613..+1008 commits (v0.36.0rc0..rc1). That is outside the ±300 pin rule, so the cell is not gated.
  - The model has never been used on vLLM by BLIS. It is held out and scored once with the vLLM held-out set, then reported beside E1v.
- **InferenceX AgentX: DeepSeek-V4.1-Flash, vLLM v0.35.0 tag.**
  - 16 cells: TP4 and TP8 × concurrency 1, 2, 4, 8, 16, 32, 64 and 128, with 2 runs per config.
  - Acceptance is fixed by each run (`synthetic_acceptance_length` 3.51).
  - These are a diagnostic only: they are not gated, not split, kept out of the θ fit, and scored once after the vLLM freeze.
  - They are not in the cell files. Provenance is in DATA_SURVEY_R4 V3.

## 3. Split: whole models per engine

| Engine | Held-out models | Dev models |
|---|---|---|
| vLLM (gated) | **gemma-4-31B-it-FP8** (dense, GQA), **Kimi-K2.5** (MoE, MLA), **Qwen3.5-397B-A17B-FP8** (MoE, hybrid GDN+GQA). 3 of 11 gated cells (27%); 4 of 12 (33%) with GLM-5.3-Flash | gpt-oss-120b, GLM-5.1-FP8, Nemotron-3-Super-FP8, Qwen3.8-Flash-Next-FP8, plus the round-3-opened GLM-5.3, MiniMax-M2.5, MiniMax-M3 and DSV4-Pro |
| SGLang | **GLM-5.2-FP8** (sparse MLA, 3 variants), **MiniMax-M2.5** (MoE, GQA, 2 variants). 15 of 33 cells | Nemotron-3-Super-BF16, Kimi-K2.5 (both variants; TP8 was exposed in the survey), GLM-4.6, LongCat-Flash-Lite-FP8 |

Rules:
1. Every config, batch size and commit of a held-out model is held out together.
2. A model is eligible for held-out on an engine only if none of its values on that engine has been read. The four models opened in round 3 on vLLM, and Kimi-K2.5 on SGLang, are therefore dev only.
3. Split is per engine:
   - MiniMax-M2.5 is held out on SGLang although it is dev on vLLM.
   - Kimi-K2.5 is held out on vLLM although it is dev on SGLang.
   - The engine layers (L6) differ between the engines, but θ and Layers 1–5 are shared. A shared-layer error can therefore pass between the two engines, and this is reported.
4. The vLLM held-out set covers each architecture class: dense, MLA and non-MLA MoE.
5. **Caveat.** gemma-4-31B is the only dense model in the vLLM set, so dev has no dense e2e cell. The model's dense GEMM and GQA attention are constrained only by kernel data and by the dense parts of the MoE models.

## 4. Metrics, error, inputs

### 4.1 Metrics

- **vLLM CI:** median TTFT, median ITL, median TPOT and output throughput per GPU, as defined in PREREG2 §3. All four are gated.
- **SGLang static batch:** `last_ttft` (TTFT), `latency` and `output_throughput` are gated. `input_throughput` is reported, because it is a function of `last_ttft`.

### 4.2 Error

- Error = |sim − measured| / measured, per (cell, metric).
- Per-source aggregate = the median over cells.
- p90, per-model and per-batch-size breakdowns are also reported.

### 4.3 Prefix-cache repetitions (vLLM CI)

As in PREREG2 §2 and §7, BLIS simulates the 3 repetitions on one server (reps 2–3 hit the prefix cache) and takes the median per metric. Without that procedure, vLLM CI cells are reported but not gated.

### 4.4 MTP acceptance

- **vLLM CI MTP cells** (GLM-5.3, GLM-5.1, Nemotron-FP8 and Qwen3.8, all dev; GLM-5.3-Flash supplementary):
  - Acceptance is not logged, so BLIS uses its existing default for the model.
  - These cells are reported as a separate stratum.
  - They enter the θ fit with weight 0, so θ cannot absorb an acceptance error.
- **SGLang MTP variants** (Nemotron TP8+MTP dev; GLM-5.2 TP8+DP8+MTP held-out):
  - Each cell logs `acc_length`. The scorer reads it as a BLIS input, never as a gated metric, and does not display it.
  - For held-out cells it is read only at held-out scoring.

## 5. Gates

| Gate | Definition |
|---|---|
| **G1** | No Python at BLIS run time or build time. |
| **G2** | BLIS core is at least 2× faster than main at the median over the 12-scenario matrix, and byte-identical to main for today's kernel. |
| **G3** | A full dev rescore (every vLLM and SGLang dev cell, for both the new model and today's BLIS) runs on the Mac in ≤ 15 min. |
| **E1v** | On held-out vLLM CI cells, the median error is ≤ 10% for each of TTFT, ITL, TPOT and throughput. GLM-5.3-Flash is reported beside the gate but is not part of it. |
| **E2v** | On dev vLLM CI cells, the new model's median error is below today's BLIS on every metric. |
| **E1s** | ≤ 10% median held-out error per metric (`last_ttft`, `latency`, `output_throughput`), **separately** for SGLang nightly and SGLang weekly. Both must pass. |
| **E2s** | The new model beats today's BLIS on every metric on dev, per SGLang source. Today's BLIS is run through the same W5 static-batch driver, with today's kernel and registry. |
| **K1–K3** | As in amendment 7: AISimulate H200 joint fit with the same splits and floor. K1: median ≤ 8% on code-readable families. K2: at least 40 families within 2× their floor. K3: no coefficient at a bound. Scored by `blis score`. |
| **S1/S2** | **Diagnostic, not gated** (amendment 2026-12-19, made before any round-4 value was opened). The FPM rows ran vLLM 0.25.1, not the pin, so under "pins only" they cannot gate the engine layer. They are still reported (decode ≤ 5%, prefill ≤ 8% per mode), lowered at the library versions that ran them, scored by `blis score`, and they remain training data for θ (DESIGN §2.3). |
| **P1** | A CI test shows that no time constant and no duration conversion exist in Layers 2–7 (DESIGN §2.3.2). |
| **P2** | ROUND4.md gives every (cell, metric) residual above 2σ_F1 of its source (§6) a written cause and layer, or lists it as unexplained. The same applies to kernel and step residuals above their floors. |

Rules for every gate:
- The F1 and F2 floors (as 0.674σ) are reported next to every error.
- A gate is decided only on its own source's cells. Small held-out sets are reported as they are; the vLLM CI held-out set has 3 cells.

## 6. Noise floors (from repeats; round-3 definition)

**Definition:** σ = 1.4826·MAD of log(row / group median), pooled per metric. A perfect model's median |rel err| is about 0.674σ.
- F1 groups rows by the same commit and the same config.
- F2 groups rows by cell across commits; it is an upper bound, because it includes code drift.

| Source | F1 (same code) | F2 (adjacent commits) |
|---|---|---|
| vLLM CI | Same-commit re-executions, all dev: GLM-5.3 (3 per commit at 6 commits), DSV4-Pro (3 at f8d35134), MiniMax-M2.5 (2 at a7969e71). Each row is itself a median of 3 | Spread over the 6–8 window commits per dev cell |
| SGLang nightly | The same-commit pair at 31694664 (release/v1.0.0) for each dev cell, plus the pair at b2cc023f (within ±1 release; used for the floor only) | Spread over the window commits per dev cell |
| SGLang weekly | **None.** The proxy is nightly F1 for the same metric and batch size (stated) | The 2-commit spread per dev cell |

Floors are computed from dev cells before any held-out value is opened. Held-out floors (for example GLM-5.2's pairs) are computed only at held-out scoring and are labelled post-hoc.

## 7. Fitting θ (DESIGN §2.3)

**Scope:**
- Only θ (Layer 1) is fitted.
- Every fitted coefficient must pass amendment 8.
- Fitting uses training splits only and never touches held-out data.

**Data sources:**
- Kernel: AISimulate H200 training split.
- Step: FPM dev cells.
- E2E: round-4 dev cells. Round-3 e2e cells at other versions may also be used, priced at the version that ran them.

**Objective,** declared now:

L(θ) = Σ_s w_s · mean_{g∈s} mean_{u∈g} ρ( (log pred_u − log meas_u) / σ_g )

- ρ is the Huber loss with k = 3.
- σ_g is the floor of group g:
  - kernel family floor (amendment 4);
  - step floor (amendment 6);
  - e2e: the source's F1 per metric, or F2 when F1 is not available.

**Groups and weights:**

| Source s | Group g | w_s |
|---|---|---|
| Kernel (AISimulate H200 train) | family | 1.0 |
| Step (FPM dev) | (cell, workload_kind) | 1.0 |
| E2E vLLM CI dev | cell (all metrics) | 0.5 |
| E2E SGLang dev (nightly + weekly) | cell | 0.5 |
| Round-3 e2e at other versions | cell | 0.25 |

**Exclusions:** weight 0 for vLLM MTP cells with unknown acceptance (§4.4), for the supplementary cells (§2.3) and for any held-out cell.

**Changes:** a change of weights or likelihood needs a dated amendment before the fit that uses it.


## Amendment 2 (2026-12-19, before any round-4 measured value was opened)

It follows the independent design review and DESIGN_R4 revision 2. Where it conflicts with the
text above, this amendment wins.

1. **Primary θ is kernel-only.** The primary fit uses the kernel source alone (AISimulate H200
   training split, weight 1.0). All E-gates are scored with this primary θ.
2. **Secondary joint fit, declared and optional.** It adds vLLM CI dev (0.5) and SGLang dev (0.5)
   cells. It is reported beside the primary fit and never replaces it unless every `HostCPU` θ term
   passes the invariance test (DESIGN §2.3: fit on library or engine version *a*, score on *b*, and
   on both engines, with no degradation).
3. **Removed from fitting:** FPM step rows (vLLM 0.25.1; no 0.25 engine lowering exists, D1) and
   round-3 e2e cells at other versions. They are also not scored in round 4 (DESIGN §9). S1/S2 are
   therefore not reported in round 4; round 3's values stand as the record.
4. **E2v and E2s are scored on held-out cells,** not dev cells. On held-out cells, the new model's
   median error must be below today's BLIS on every metric, per source. Dev comparisons are
   reported as diagnostics.
5. **Small samples:** E1v and E2v rest on 3 vLLM held-out cells. Each gated number is reported with
   its noise floor and its cell count. A gate passed within the floor is reported as "passed
   within noise".
6. **Today's BLIS** (the comparison baseline) runs with its own kernel and coefficients, untouched
   (DESIGN R10).

## 8. Scoring order

1. **Dev,** any number of iterations, each logged in ITERATIONS.md. Floors (§6) are computed first.
2. **Freeze per engine.** The freeze records the commit, the θ sha256 and the driver (`blis score` / the e2e driver):
   - vLLM: after W4 and W6.
   - SGLang: after W5 and W6.
3. **Held-out, once per engine.** No re-run after values are read:
   - vLLM: the gated held-out set, then GLM-5.3-Flash and the agentic diagnostic.
   - SGLang: nightly, then weekly.
4. **Report.** ROUND4.md reports every number whatever it shows (PLAN W7).

## 9. Named deviations

- **vLLM.**
  - The rows are at −230..+276 commits from the pin. None is at the `v0.35.0` tag, which is on the release branch 438 commits behind the pin.
  - The agentic set runs the tag image.
- **SGLang.**
  - The nightly rows run from −233 to +291 and include a `release/v1.0.0` commit.
  - The weekly rows are at +917 and +1561, which is within ±1 release but outside ±300.
- **Repetitions, warm-ups and prompt tokenization** for vLLM CI are as in PREREG2 §8 and in each cell's `unexpressed` list.
- **Static batch:**
  - BLIS reproduces the tool's warm-up from its code; nothing about it is measured.
  - SGLang's own run-to-run state (CUDA graphs, autotune caches) is not modelled.
- **MTP:** acceptance is unknown on the vLLM CI MTP cells (§4.4).
- **Hardware:** one H200 node per CI runner. Power and clock state are unknown.

## 10. H100 (addendum to come)

The maintainer allows H100 onboarding, which means a θ fit on H100 kernel data and H100 cells at the pins. A separate survey is checking what H100 data exists.
- H100 cells and gates will be added by a **dated addendum to this file**. It will be frozen before any H100 measured value is opened.
- The addendum follows the same rules:
  - pins only (vLLM ±300 commits, SGLang ±1 release);
  - whole-model held-out per engine;
  - floors from same-commit and same-config repeats, with the §6 definition;
  - θ fitted only on H100 training splits, with declared likelihoods;
  - gates per source.
- If the H100 survey finds **InferenceX random ISL/OSL cells at the pins**, the addendum adds InferenceX as its own gated source, with its own E1 and E2 gates.
- Nothing in the H100 addendum changes an H200 cell, split or gate frozen here.

## 11. Files

- `cells_r4_dev.yaml`, `cells_r4_heldout.yaml`: metadata only. Each cell carries `measured.rows` (commit, distance to pin, date and image or run/artifact) and `split` (role, whether gated, architecture).
- `make_cells_r4.py`: generates both files. It reads `perf_meta_h200.json`, which holds metadata rows only, and from the nightly zips only commit, branch, model, variant and shape keys.
