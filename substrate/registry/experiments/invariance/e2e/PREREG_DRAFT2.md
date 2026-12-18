# E2E pre-registration DRAFT 2 (amendment 7, E1/E2): near-pin vLLM CI perf on H200

Status: draft. It supersedes PREREG_DRAFT.md (InferenceX v0.10.2, rejected as too old).
- `e2e/PREREG.md` is not edited.
- Declared before any value is read: only metadata has been read (DATA_SURVEY.md).

## 1. Source and window

The source is ci.vllm.ai `/api/perf` rows for device `h200`, produced by vllm-project/perf-eval.
- H200 recipes are identical from `2c47d1a1` to `a685abb5`.
- Rows dated after the ledger cutoff (2026-11-19) are not BLIS ledger units, so BLIS has never been fit on them.

**Primary window W0**: nightlies whose vLLM commit is within ±160 commits of the BLIS pin `3b3ffc977c2a`.

| Commit | Date | Distance to pin |
|---|---|---|
| f8d351340508 | 12-05 | -148 |
| c0e35334b8c4 | 12-06 | -96 (DeepSeek-V4-Pro and gemma only) |
| 899943466f2d | 12-07 | -62 |
| f07ca06331e1 | 12-08 | +61 |
| 2ef14f90f01f | 12-09 | +159 |

- The image is `public.ecr.aws/q9t5s3a7/vllm-release-repo:<commit>-x86_64`.
- The engine source for each row is that commit. Lowering follows that commit; differences from the pin are listed per row from `git diff 3b3ffc977c2a..<commit>`.

**Sensitivity window W1**: all nightlies from 2026-11-20 to 2026-12-18 on the pin's line. W1 is reported, not gated.
- Excluded: f3ce2115, 76491c69 and c1652017, which are off the pin's line.

A cell is (model, commit). Every cell is 8k/1k, conc 128, one recipe per model.

## 2. Split (declared now, by model)

There is no ledger split for these rows. The ledger records vllm-ci-perf as a **training-only source** ("fit, select and validate, never held, anchor or report"). Using its post-cutoff rows as an experiment-local hold-out needs the ledger owner's sign-off. This is recorded as an open item, not assumed.

**Development models (7)**: gpt-oss-120b, Qwen3.5-397B-A17B-FP8, Kimi-K2.5, Nemotron-3-Super-120B-A12B-FP8 (MTP5), gemma-4-31B-it-FP8-dynamic (dense, TP1), GLM-5.1-FP8 (MTP3), Qwen3.8-Flash-Next-FP8 (MTP2).

**Held-out models (4)**:
- GLM-5.3 (MTP5; FPM overlap; 3 same-commit re-runs per night)
- MiniMax-M2.5 (TP4+EP; sibling of the FPM's M2.7)
- MiniMax-M3
- DeepSeek-V4-Pro (DP8+EP)

GLM-5.3-Flash is excluded: it has 3 rows in W1 and none is certain in W0.

Reasons:
- The held-out set holds both FPM-overlap models and the models with same-commit repeats, so a floor sits next to held-out errors.
- Development keeps a dense model, MoE models, MTP and non-MTP.

## 3. Metrics and aggregation

Per row: `median_ttft`, `median_itl` (primary), `median_tpot` (reported) and `output_tput_per_gpu`. Each row is already the median of 3 within-server repetitions (perf-eval `aggregate_perf.py`).

Per cell:
- measured value = median over the cell's rows (same-commit re-runs);
- error = |sim − measured| / measured.

E1: the median error over held-out W0 cells is at most 10%, for each metric.

Also reported:
- p90 error;
- per-model results;
- strata: non-MTP and MTP;
- development error.

## 4. Noise floor

**F1, same-code floor:**
- For each model with re-runs at the same commit (GLM-5.3 at every nightly; MiniMax-M2.5 and DeepSeek-V4-Pro where present), take σ = 1.4826·MAD of log(row / commit median) pooled over W1.
- A perfect model's median |rel err| is about 0.674σ.

**F2, drift floor:**
- For each model, the robust spread of log values over W0 commits.
- This is an upper bound, because it includes code drift.

Reporting:
- F1 and F2 are reported next to every error.
- Models without re-runs use the pooled F1 and are marked as doing so.
- Before scoring, confirm from row timestamps that same-commit rows are distinct runs (Buildkite retries roughly 2 h apart), not re-ingests of one run. A pair with identical values is dropped as a duplicate.

## 5. BLIS-today baseline (E2)

1. Run `blis run` at the worktree base commit, with the embedded catalog and registry and the pinned engine, on every W0 cell.
2. Score it identically to section 3.
3. Repeat at the candidate commit.

Notes:
- BLIS-today was fit on pre-cutoff rows of the same source and recipes (ledger fit units). That is noted, not corrected.
- MTP acceptance comes from BLIS's existing defaults or catalog. It is never fit to these rows; the rows carry no acceptance length.

## 6. Settings to replicate (perf-eval `a685abb5`, `lib/run_vllm_bench.sh`; vLLM bench code at each row's commit)

**Client:** `vllm bench serve` from the same image.
- `--backend openai` (`/v1/completions`);
- `--dataset-name random`, `--random-input-len 8192`, `--random-output-len 1024`, `--ignore-eos`;
- `--random-range-ratio` defaults to 0.0 at the pin (`vllm/benchmarks/datasets/datasets.py:1922`), so lengths are exact;
- `--num-prompts 512` (256 for Qwen3.5 and Qwen3.8);
- `--max-concurrency 128` (closed loop), request rate inf;
- `--num-warmups 128` before each repetition. Warm-ups carry a unique `cache_salt`, so they never hit the prefix cache (`serve.py:992`);
- 3 repetitions on one server; every numeric scalar is median-aggregated.

**Server:** `vllm serve <model>` with the recipe's `serve_args` (DATA_SURVEY table). Everything else stays at the commit's defaults:
- prefix caching is **on** (`cache.py:271`); no recipe disables it;
- chunked prefill and async scheduling at their V1 defaults;
- max-num-seqs and max-num-batched-tokens are recipe values where stated, else the commit's defaults;
- environment `VLLM_DEEP_GEMM_WARMUP=skip`;
- one 8×H200 node; the recipe sets TP/DP.

**Critical to check before scoring (from code, not data):**
- Whether repetitions 2 and 3 resend repetition 1's seed-identical prompts. With no per-repetition seed in `run_vllm_bench.sh`, they hit the prefix cache, which would shape every median. The simulator must replicate this.
- The tokenizer re-alignment of random prompts (`serve.py` `_align_prompts_to_server_tokenizer`).
