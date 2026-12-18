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

## Round 3: raw files for the chosen cells (PREREG2.md)

The files were saved byte for byte and never parsed for values. Metadata was taken through scripts that drop every metric-like key in memory. All paths are under `~/.cache/blis-invariance/e2e/`. Fetched 2026-12-18 UTC.

### InferenceX (Apache-2.0; repo `SemiAnalysisAI/InferenceX`)

**History responses**, saved in `inferencex/raw/history/`. The manifest is `inferencex/raw/MANIFEST_history.jsonl` (sha256 `b091145d…edc99`). Each URL is `https://inferencex.semianalysis.com/api/v1/benchmarks/history?<query>`.

| query | sha256 | bytes |
|---|---|---|
| model=gpt-oss-120b&isl=1024&osl=1024 | 25000d22f2512ebd8ce48bf5e6d6aeb1e7c14b8e327b031cbc9790b98b61fcd0 | 12349788 |
| model=gpt-oss-120b&isl=8192&osl=1024 | d56c26c4c5909900d6e1afaf927fa9cde2fb610a9cb052bbcf12323d745c4107 | 12219045 |
| model=Kimi-K2.5&isl=1024&osl=1024 | 8321ceb29f89aa006fea3689c479bd4d50782ee8f2071c77e5239b84b7383fda | 632634 |
| model=Kimi-K2.5&isl=8192&osl=1024 | dd708006f7b2fcc39d2efb74fbe82eca7ecd73e7e735467eba7aad7ed294c8ba | 878736 |
| model=MiniMax-M2.5&isl=1024&osl=1024 | 48ef64fa7dff5d41e34f58574b156432ebf82c39f0dde77eda73358749753435 | 1430053 |
| model=MiniMax-M2.5&isl=8192&osl=1024 | a74637879ca9216b7d243153efa9fb7326fac39a994a9e381b3100b471fd0348 | 1315496 |
| model=MiniMax-M3&isl=1024&osl=1024 | 0502dce7af7a1c19d7d70063359c58eff17607de92ec1ebfa4f3c0f38f31685c | 2827278 |
| model=MiniMax-M3&isl=8192&osl=1024 | 911f4b5c0c7e197d2d7a7997b8c1893f68cc53896e55965134d92f351cb3d14b | 3295756 |
| model=DeepSeek-V4-Pro&isl=1024&osl=1024 | 382c5ec4e1af4b3756c46224fd6ac39668fb57afa5e6072ce4a1a8a2735669c3 | 1606706 |
| model=DeepSeek-V4-Pro&isl=8192&osl=1024 | 2c87e67827699c8cf381b0145ba6bfcb2840f39d3694947eb22b4749eeef227f | 2140889 |

The 1k/8k responses (gpt-oss-120b, Kimi-K2.5, MiniMax-M2.5) are saved as well, but none of their cells is chosen. The other 1k/8k responses are empty (`[]`).

**Reproduce records**: 315 records, one per fit or anchor row of the candidate epochs, from `https://inferencex.semianalysis.com/api/v1/reproduce?id=<id>`.
- They are saved as `inferencex/raw/reproduce/reproduce_<id>.json`.
- Each record's URL, sha256 and size are in `inferencex/raw/MANIFEST_reproduce.jsonl` (sha256 `2e33fb25…edcc`).
- Sealed rows were not fetched.
- The scrubbed metadata extracted from them (config, run, server.log non-default engine args) is in `inferencex/api/newest_repro_meta.json` (sha256 `50a84806…96aa`).
- The ledger join is in `inferencex/api/newest_cells_meta.json` (sha256 `86910a1e…3b15`).

**Code**, from the InferenceX repo at each run's `head_sha`:

| Item | Blob or detail |
|---|---|
| `utils/bench_serving/benchmark_serving.py` | 68887c59 (05-13), 13449160 (05-16/17), 011b413a (05-20/26), 741e4423 (05-30..06-05), 7cc806ec (06-12..14), df6bddb1 (07-14) |
| `sample_random_requests`, the warm-up block and `--seed` default 0 | byte-identical in all six (sampler sha256-10 `0c8ef0e6ca`) |
| `benchmark_lib.sh` `run_benchmark_serving` command | identical in all (`858e88f2ae`): `--dataset-name random --random-range-ratio $RANDOM_RANGE_RATIO(0.8, benchmark-tmpl.yml:91) --num-prompts 10*conc --max-concurrency conc --request-rate inf --ignore-eos --num-warmups 2*conc --backend vllm` |

### vLLM CI perf (ci.vllm.ai; produced by vllm-project/perf-eval, which has no LICENSE file)

The responses are saved in `vllm-perf-eval/raw/`. The manifest is `vllm-perf-eval/raw/MANIFEST.jsonl` (sha256 `9fd7161b…2c8e`). Each URL is `https://ci.vllm.ai/api/perf?model=<hf id>`.

| model | sha256 | bytes |
|---|---|---|
| openai/gpt-oss-120b | 5c6059e7aef5c5c487e21fce58bde26a54cf64d9dac1705a1f476213b80c2f73 | 849900 |
| Qwen/Qwen3.5-397B-A17B-FP8 | 996b2c995ee72a9d46968b02581085008502612b61fc8815335c552079c255c5 | 1183157 |
| moonshotai/Kimi-K2.5 | 422ba0e15cbfd56f050d93de3fa0e747f74e9d22c8d7bad388beb25712f81a62 | 729418 |
| nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-FP8 | 37916f58771991a22727752dad8c053c26aacb4c8da72f8c57d8bf3524e15f29 | 132888 |
| RedHatAI/gemma-4-31B-it-FP8-dynamic | 5471531d5532dba6f1a319d5c47e5d93459eb7cbfde1505d17423c6f382dec1e | 136358 |
| zai-org/GLM-5.1-FP8 | d38569b99f8c06283f74ce383048474c9a4c056e36c0136c3101daffcb16484f | 133120 |
| Qwen/Qwen3.8-Flash-Next-FP8 | 3d6d464d22c0e0d2c429199fe56c9ad57077645d11133de48b718f46fdad3c3c | 169465 |
| zai-org/GLM-5.3 | f0e62d94db144a1f8d82cbc514fd7a4b733b486ca3b80c67d2dec25f4d58d29f | 207155 |
| MiniMaxAI/MiniMax-M2.5 | c558a540d47451a94af703cdd911fa49439663d731db70a382aa5cbf6588d661 | 801115 |
| MiniMaxAI/MiniMax-M3 | dabd7033fd14a9b4e00e79a045975aff6c2379c4283e84ae36b37da754de9ef7 | 83875 |
| deepseek-ai/DeepSeek-V4-Pro | 724bcd3392ae2dd6f0aca5f0a4646297cce1e1154dba524ae1e4890e021088aa | 482484 |

- Ten of the hashes equal the round-2 fetch.
- DeepSeek-V4-Pro grew (a 12-18 nightly was added). The W0 rows are selected by commit, so this does not change them.

### Scripts

The scripts are kept outside the repo, in `scripts/`:

| Script | sha256 |
|---|---|
| `infx_newcells.py` | `cd218c9d…14c5` |
| `infx_rawfetch.py` | `39d11823…78b5` |
| `infx_repro_extract.py` | `8a4b0482…a5` |
| `make_cells.py` | `dbb074e3…3693` |

`make_cells.py` writes `e2e/cells_dev.yaml` and `e2e/cells_heldout.yaml`.

### Facts established from metadata and code (round 3)

**vLLM CI rows**

- A same-commit row is a separate execution. `ingest_perf.py:60` stamps `date` with UTC now at ingest, and `run.sh` starts a fresh server, runs the 3 repetitions and ingests within one job.
- The second and third rows at a commit come about 2 h after the first: for example GLM-5.3 at f8d35134 was ingested at 14:28, 16:22 and 18:22. That timing matches a full job re-run under Buildkite `retry: automatic limit 2`, not a re-ingest. Re-ingesting a saved file is not a code path.
- `aggregate_perf.py` takes the median of every numeric key over the 3 repetitions, metric by metric.

**`vllm bench serve` at every W0 commit and at the pin**

- `--seed` defaults to 0 (`datasets.py:1602`). `RandomDataset` uses `np.random.default_rng(seed)`, and `--random-range-ratio` defaults to 0.0.
- The prefix-cache default is on (`cache.py`), and no H200 recipe turns it off.
- Repetitions 2 and 3 therefore resend repetition 1's 512 prompts token for token, on a server whose prefix cache holds whatever survived LRU eviction.
- Warm-ups and the ready check carry a unique `cache_salt`. That change is vLLM `ed40b63ee9`, 2026-11-23 (#66701), and every W0 commit has it. The warm-ups never hit the cache, but they write KV blocks.

**InferenceX epochs**

- Identical engine args (server.log non-default args, `port` removed) per (isl, osl, conc) across releases:
  - gpt-oss-120b TP1/2/4/8 and Kimi-K2.5 TP8: v0.20.2 = v0.21.0 = v0.22.0.
  - MiniMax-M2.5 TP4: v0.21.0 = v0.22.0 ×3, except the 06-05 run's 8k/1k (FLASH_ATTN, no autotune).
  - MiniMax-M2.5 TP8 (EP): v0.20.2 = v0.21.0.
  - DSV4-Pro: v0.21.0 = v0.25.1. v0.20.1 and `deepseekv4-cu129` differ (no `quantization`, MTP k=1 on 05-04).
- MiniMax-M3 runs on the custom tag `vllm/vllm-openai:minimax-m3` with no digest and `MiniMax-M3-MXFP8` weights. Its 06-13 and 06-15 runs have identical args per cell.
- Every scored row has prefix caching off.
- MTP scripts add `--use-chat-template` (and `--dsv4`), so their prompts are not raw random tokens.
