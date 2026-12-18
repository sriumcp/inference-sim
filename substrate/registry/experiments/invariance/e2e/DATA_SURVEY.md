# End-to-end data survey, round 2: H200 serving runs near the BLIS pins (metadata only)

Survey date: 2026-12-18. The BLIS pins are vLLM `3b3ffc977c2a` (v0.35.0rc0+438, 2026-12-07) and
SGLang `c4af57ff93f3` (2026-11-25), per `stack.json`.

How the data was read:
- Metadata only. API rows were filtered in memory: for InferenceX the `metrics` map was dropped, keeping only key names; for ci.vllm.ai an allowlist of model, device, image, date, isl, osl, conc, tp and precision was kept.
- Joins to BLIS's ledger used ids and hashes only.
- Downloads are in `~/.cache/blis-invariance/e2e/<source>/` and scripts in `~/.cache/blis-invariance/e2e/scripts/`. All Python ran with `-I`.

**Exposure log:**
- No metric value of any candidate below was read.
- One web-search summary (query about llm-d H200 results) quoted third-party blog throughput figures. They were for gpt-oss-20b on a Runpod H200, CloudRift, and similar. None of them is a source or cell considered here.

## Ranking

| Rank | Candidate | Version distance to pin | H200 | Workload | Sweep | Repeats (noise floor) | Catalog models | Licence / ledger |
|---|---|---|---|---|---|---|---|---|
| **1** | **vLLM CI perf, nightlies after the ledger cutoff** (ci.vllm.ai `/api/perf`, perf-eval recipes) | **commits within -148..+159 of the pin** (f8d351340508, 899943466f2d, f07ca06331e1, 2ef14f90f01f; c0e35334b8c4 for 2 models) | yes, 8×H200 | `vllm bench serve` random, fixed 8k/1k, ignore-eos, 512 prompts, 128 warm-ups | **none** (conc 128 only) | **GLM-5.3: 3 full re-runs per commit, every night**; MiniMax-M2.5 2 on some nights; DeepSeek-V4-Pro 1-3. Each row is the median of 3 within-run repetitions | 12, all in catalog: GLM-5.3 (bonus), MiniMax-M2.5 (M2.7 sibling), gpt-oss-120b, Qwen3.5-397B-FP8, Kimi-K2.5, DSV4-Pro, MiniMax-M3, Nemotron-3-Super-FP8, gemma-4-31B-FP8 (dense), GLM-5.1-FP8, Qwen3.8-Flash-Next-FP8, GLM-5.3-Flash | NOASSERTION (perf-eval has no LICENSE); never committed. Rows after 2026-11-19 are **not ledger units**. The ledger registers the source as "training only" (see PREREG_DRAFT2 §2) |
| 2 | SGLang nightly (sgl-project workflow `consolidated-metrics` artifacts), `8-gpu-h200` | commits 2026-08-23..11-19, ending 6 days before the SGLang pin | yes | static batch (`bench_one_batch_server`: batch size × input_len × output_len, all requests at t0) | batch-size and length sweep | one run per commit, 40-50 commits; a few re-run attempts | gpt-oss-120b, Qwen3.5-397B-FP8, Kimi-K2.5, GLM-5.2-FP8, Nemotron-3-Super-BF16, LongCat-Flash-Lite | NOASSERTION. Ledger units: fit 23-43 per test, the rest sealed, **no anchor**. Artifacts older than 90 days are gone |
| 3 | InferenceX newest repeated H200 epochs | vLLM v0.22.0 / v0.20.1 (13-15 releases); SGLang v0.5.22 (pre-1.0) | yes | random 1k/1k, 8k/1k, closed loop | conc 1-256 | **≤ 3** per configuration (MiniMax-M2.5 TP4 v0.22.0: 3; DSV4 v0.20.1 DEP8: 3; DSR1 SGLang v0.5.22: 3) | minimax-m2.5, deepseek-v4-pro, deepseek-r1-0528 | repo Apache-2.0, API terms none; ledger fit/anchor/sealed |
| 4 | InferenceX vLLM v0.10.2 epoch (round 1) | 25 releases | yes | random 1k/1k, 1k/8k, 8k/1k | conc 4-64, TP 1-8 | 23-27 nightlies | gpt-oss-120b, llama-3.3-70b-fp8 | as above. Rejected by the requester as too old |
| 5 | InferenceX H200 agentic traces at vLLM v0.35.0 / SGLang v1.0.0 | 0 releases | yes | AgentX trace replay (not ISL/OSL) | conc lists | ≤ 2 per configuration, often 1; MTP everywhere | dsv41flash, qwen3.8next, minimaxm3 | as above |

Rejected or found empty:
- **PyTorch x vLLM HUD** (pytorch-integration-testing `c3f199b8`): runners are H100 and B200 only.
- **vLLM `.buildkite/performance-benchmarks`** at the pin: the README lists B200, A100, H100, CPU, HPU and Arm. No H200.
- **perf-eval per-repetition JSON**: written as Buildkite artifacts (`results/**/*`). `buildkite.com/vllm/*` returns 403 without authentication. The API serves only the median of the 3 repetitions. No public S3 copy was found.
- **aiconfigurator** (`6cd6f968`): H200 data is operator-level only (per-op collections for vLLM 0.24, SGLang 0.5.x, TRT-LLM). It has no end-to-end serving sweeps.
- **llm-d Prism / llm-d-benchmark**: `sources.yaml` still lists it as unverified (no terms). No H200 sweep with an engine version and repeats was found in this pass.
- **MLPerf v6.0**: unverified (the messaging guidelines forbid comparison with non-MLPerf results). It has a single submission per system, no repeats, and is mostly TRT-LLM.
- **NVIDIA Dynamo**: the H200 InferenceX disagg sweeps are TRT-LLM / Dynamo 0.8.1, with ≤ 3 runs.

Not available anywhere at or near the pin:
- MiniMax-M2.7 as a public H200 e2e cell.
- A concurrency sweep near the pin. The only vLLM CI sweep is gpt-oss-120b conc 4-128 at commit `dee37d89`, on 2026-09-18: a single run, before the ledger cutoff, and in the ledger.

## Coverage detail, candidate 1 (vLLM CI perf, H200, after the cutoff, 2026-11-20..12-18)

- 445 rows in this window. Every model is 8k/1k at conc 128.
- TP and recipe per model (H200 recipe files are unchanged from perf-eval `2c47d1a1` (2026-12-04) to `a685abb5`):

| Model | Recipe |
|---|---|
| gpt-oss-120b | TP4 |
| MiniMax-M2.5 | TP4 + EP |
| Qwen3.5-397B-FP8 | TP8 + EP, max-num-seqs 256 |
| Kimi-K2.5 | TP8 |
| DeepSeek-V4-Pro | DP8 + EP, max-num-batched-tokens 512, block 256, fp8 KV |
| MiniMax-M3 | TP8, block 128 |
| Nemotron-3-Super-FP8 | TP8 + EP, MTP5 |
| gemma-4-31B-FP8 | TP1 |
| GLM-5.1-FP8 | TP8, MTP3 |
| GLM-5.3 | TP8, fp8 KV, MTP5, max-model-len 65536 |
| Qwen3.8-Flash-Next-FP8 | TP8 + EP, MTP2 |

- Same-commit re-runs (the multiple rows per commit) are consistent with Buildkite automatic retry (`retry: automatic limit 2`, `generate_pipeline.py:356`). Ingest is best-effort, so each attempt posts a row. This is to be confirmed from the row timestamps before scoring; they are about 2 h apart.
- Commit distance to the pin (`git rev-list` in the vLLM clone):

| Commit | Date | Distance |
|---|---|---|
| f8d351340508 | 12-05 | -148 |
| c0e35334b8c4 | 12-06 | -96 (DSV4-Pro and gemma only) |
| 899943466f2d | 12-07 | -62 |
| f07ca06331e1 | 12-08 | +61 |
| 2ef14f90f01f | 12-09 | +159 |

  The other nightlies are 230-1250 commits away. Three (f3ce2115, 76491c69, c1652017) are off the pin's line (+10..+20 / -438).

## Provenance

- ci.vllm.ai: `/api/perf/filters` and `/api/perf?model=<m>` for 20 models. The sha256 of each raw response is in `vllm-perf-eval/api/perf_meta_all.json` → `provenance`. Pinned at fetch time, 2026-12-18. The API has no revision.
- vllm-project/perf-eval: `a685abb587da83c01640e06256ac1c67a8054cc7` (H200 recipes identical at `2c47d1a161be7640496306135c569511f6eeb1f7`).
- InferenceX:
  - repo `f64d8a1c40e7fedfe9fb18b009fea724ca787a86`
  - `openapi.json` `9d3020a4…fa99`
  - `availability.json` `6b97e050…72fd`
  - per-URL sha256 in `history_meta_all.json` and `history_agentic_meta.json`
- BLIS ledger at this worktree:
  - `catalog/ledger/sources.yaml`: vllm-ci-perf ref `2236a2f6…`, cutoff 2026-11-19; sglang-nightly ref `9667988e`.
  - `published/{fit,anchor}.yaml`, seed sha `0c741364…`.
- vLLM clone `~/.cache/blis-invariance/src-vllm/repo`, fetched 2026-12-18.
