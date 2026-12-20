# End-to-end data survey, round 4: H200 runs at the BLIS pins (metadata only)

Survey date: 2026-12-19. This round extends `DATA_SURVEY.md` (rounds 2-3, 2026-12-18); read that first.

**Pins (`stack.json`):**
- vLLM `3b3ffc977c2a`, which is v0.35.0rc0+438 on main (2026-12-07). The `v0.35.0` tag is on the release branch: it is 438 commits behind the pin and 23 commits off its line.
- SGLang `c4af57ff93f3`, on main (2026-11-25). The `v1.0.0` tag (2026-11-30) is on `release/v1.0.0`: it is 489 commits behind the pin and 37 off its line.
- Neighbouring releases: vLLM v0.34.0 (11-15), v0.35.0 (12-07), v0.36.0rc0/rc1 (12-15/12-18); SGLang v0.5.23 (10-29), v1.0.0 (11-30), v1.0.1 (12-18).

**Scope:**
- H200 only.
- Models in `substrate/catalog/models/`. Models outside the catalog were searched as well (see "Models that need onboarding").
- Distances below are `git rev-list` counts against the pin: negative means behind, positive means ahead.

**How the data was read:**
- Downloads went into new directories under `~/.cache/blis-invariance/r4data/<source>/`; the scripts are in `~/.cache/blis-invariance/r4scripts/`. All Python ran with `python3 -I`.
- API rows were reduced in memory to an allowlist of metadata columns.
- Artifacts and logs were read only for their labels: model, variant, batch size and lengths.

**Exposure log:**
- **Kimi-K2.5 SGLang weekly, run 47586346680 (commit `291fbfcc`, 2026-12-06), variant TP8:** an unfiltered grep printed the metric values for batch sizes 1, 8 and 16 (latency, throughput, TTFT, acc_length). That configuration is therefore *seen* and is not eligible for held-out.
- **W5 (2026-12-20), SGLang nightly run 46071158415 artifact 15242221972 (`31694664`, release/v1.0.0):** while
  inspecting the artifact layout, an unfiltered print showed the **batch-size-1** row (latency, input/output
  throughput, TTFT, acc_length) of every result in it, including the held-out **GLM-5.2-FP8 H200 TP8, TP8+DP8 and
  TP8+DP8+MTP** bs1 cells (and B200/GB300 rows of other models). Only bs1 of that one artifact was shown; bs8/bs16
  and the other commits were not. These three held-out cells are logged as *seen* at bs1; the held-out scoring
  reports them with this flag. Since then the extraction reads only dev cells' rows.
- No other metric value was read.

## Summary

- **InferenceX has no H200 random ISL/OSL run at or near either pin.**
  - The newest H200 single-turn runs are DeepSeek-R1 on SGLang v0.5.22 (2 releases before v1.0.0, 3297 commits behind the pin) and vLLM v0.25.1 (07-14).
  - At the pins, InferenceX has only AgentX (agentic trace) runs.
- **vLLM's own CI** has 11 catalog models on H200 within ±300 commits of the pin. Each has one fixed shape: 8k/1k at concurrency 128.
- **SGLang's own CI** has two H200 perf streams near the pin. Both are static batch (`bench_one_batch_server`): batch size 1, 8 or 16, at 8192 in / 512 out.
  - **Nightly** (`consolidated-metrics` artifacts):
    - Commits continue past the pin. Round 2 stopped at 11-19 because the query was wrong; the artifacts exist.
    - One run is on `release/v1.0.0` itself, uploaded twice, which gives a same-commit pair.
  - **Weekly** (`weekly-test-nvidia.yml`):
    - There is no artifact; the values exist only in job logs.
    - It covers 4 more catalog models and runs between v1.0.0 and v1.0.1.
- **The agentic traces at the pins can be replayed by BLIS.** `blis replay` has AgentX support (`cmd/replay_agentx.go`), and the per-request timelines are public.
  - vLLM v0.35.0 runs use **synthetic rejection sampling** with a stated `synthetic_acceptance_length`. BLIS accepts that setting (#2632), so acceptance is known by construction.
  - SGLang v1.0.0 runs use real EAGLE. Per-request acceptance is **not** logged: the request timeline has no acceptance field, and the API's metric list has none except `decode_synthetic_acceptance_length`.

## Ranked candidate cell sets

### vLLM

| Rank | Set | Version distance | Workload | Configs × cells | Repeats (noise floor) | Spec | Status |
|---|---|---|---|---|---|---|---|
| **V1** | vLLM CI perf (ci.vllm.ai `/api/perf`, perf-eval recipes, unchanged at `a685abb5`), commits within ±300 | 9bf39207 (−230, gemma and DSV4-Pro only), f8d35134 (−148), c0e35334 (−96, gemma and DSV4-Pro only), 89994346 (−62), f07ca063 (+61), 2ef14f90 (+159), **b6ca270c (+187), a7969e71 (+276)** | `vllm bench serve` random 8192/1024, ignore-eos, 512 prompts, concurrency 128, prefix cache on | **11 models × 1 shape = 11 cells, 85 rows** | **6 commits per model** (8 for gemma and DSV4-Pro). GLM-5.3 has **3 executions per commit** (Buildkite retry; see round 3). Each row is the median of 3 within-job repetitions | MTP on GLM-5.3 (5), GLM-5.1 (3), Nemotron-3-Super (5), Qwen3.8-Flash-Next (2); acceptance **not** in the API | All 11 in catalog. b6ca270c and a7969e71 were not in the round-3 W0 commits, so they are new rows |
| V2 | vLLM CI perf, GLM-5.3-Flash | 5a6706eb (+696), 89a179d9 (+613), 12454414 (+816), bbeefbde (+954), 9192bb29 (+1008), all 12-16..12-19, i.e. v0.36.0rc0..rc1, one release after the pin | as V1, TP8, MTP 5 | 1 model × 1 cell, 5 rows | 1 per commit | MTP 5 | `glm-5.3-flash` is in the catalog; **no BLIS round has used this model on vLLM** |
| V3 | InferenceX AgentX, DeepSeek-V4.1-Flash, image `vllm/vllm-openai:v0.35.0` (digests `626d4b15…` 12-12 and `d1fdd7c6…` 12-09) | v0.35.0 tag (−438, 23 off the pin's line) | agentic trace replay (aiperf), conc 1, 2, 4, 8, 16, 32, 64, 128; `max-num-seqs 16`, `max-num-batched-tokens 4096`, engram CPU offload | 2 configs (TP4, TP8) × 8 conc = **16 cells** | **2 runs per config** (two image digests of the same tag) | dspark k=5, `rejection_sample_method: synthetic`, `synthetic_acceptance_length: 3.51`, so acceptance is fixed by the run | `deepseek-v4.1-flash` is in the catalog; BLIS has a matching test scenario (`engines/vllm/vllmengine/testdata/deepseek-v41-flash-h200-tp8-dspark5-synthetic-rust.yaml`) |
| V4 | InferenceX AgentX, MiniMax-M3.1-Flash (nightly `8ca76632`, −1475) and MiniMax-M3 (nightly `83c078d9`, 10-23) | > 1 release behind | agentic | 1 config each × 8 conc | 1 run | MTP | outside ±1 release |
| — | InferenceX random ISL/OSL | nearest is v0.25.1 (10 releases behind) | — | 0 at the pin | — | — | **none available** |

### SGLang

| Rank | Set | Version distance | Workload | Configs × cells | Repeats | Spec | Status |
|---|---|---|---|---|---|---|---|
| **S1** | SGLang nightly `consolidated-metrics`, `8-gpu-h200`, commits within ±300 | af80e8ce (−233, 11-21), 0ebfaa35 (−18, 11-26), c17042d2 (+148, 11-27), 7716b0de (+291, 11-29), **31694664 on `release/v1.0.0`** (7 commits before the tag; 2 artifacts) | static batch `bench_one_batch_server`, bs 1/8/16 × 8192/512 | GLM-5.2-FP8 {TP8, TP8+DP8, TP8+DP8+MTP} + Nemotron-3-Super-BF16 {TP8, TP8+MTP} = **5 configs × 3 = 15 cells** | **6 measurements per cell** across 5 commits, including one **same-commit pair** (release/v1.0.0, two uploads) | EAGLE 3/1/4 on the MTP variants; **`acc_length` logged per cell** | Both in catalog (`glm-5.2-fp8`, `nemotron-3-super-120b-a12b-bf16`). Rows after the ledger ref `9667988e` (11-19) are **not ledger units** and their values have not been read |
| S1+ | same stream, widened to ±1 release (v0.5.23..v1.0.1) | 11-09..12-16: 21 artifacts at 19 commits, from ≤ −762 (e4c3f001; the three earlier commits not counted) to +1792 | as S1 | same 15 cells | 21 per cell; same-commit pairs at b2cc023f (11-17) and 31694664 | as S1 | the same two models; adds commits for drift analysis |
| **S2** | SGLang **weekly** (`weekly-test-nvidia.yml`), `8-gpu-h200`, job logs only | 291fbfcc (+917, 12-06), f157ba0e (+1561, 12-12); both after v1.0.0 and before v1.0.1 | static batch, bs 1/8/16 × 8192/512 | Kimi-K2.5 {TP8, TP8+DP8}, MiniMax-M2.5 {TP8+EP8, TP8+DP8+EP8+DPAttn}, GLM-4.6 TP8, LongCat-Flash-Lite-FP8 TP8+EP8 = **6 configs × 3 = 18 cells** | **2 per cell** (2 commits) | none named in the variants. `avg_spec_accept_length` appears 3 times per run; which test logs it is not identified | All in catalog. **Kimi-K2.5 TP8 at 291fbfcc is exposed** (see the exposure log). The weekly runs of 11-01, 11-08, 11-15, 11-22, 11-29 and the release run produced MMLU only, no perf |
| S3 | InferenceX AgentX, image `lmsysorg/sglang:v1.0.0-cu130@sha256:02dea624…` | v1.0.0 tag | agentic trace replay | Qwen3.8-Flash-Next: TP2+EP2 MTP (conc 1, 7, 8, 10, 12, 14, 16, 19, 22, 28, offload off; 16, 20, 24, 40 with HiCache on), TP4+EP4 MTP (1, 5, 8), TP8+EP8 MTP (1), TP2+EP2 no-spec HiCache (64). GLM-5.3-Flash: TP8+EP8 MTP (2..16 off, 20..32 on). **About 38 cells** | **2 runs** (12-08, 12-10) for Qwen3.8 TP2/TP4; 1 run for the rest | real EAGLE (Qwen3.8: 3/1/4; GLM-5.3-Flash: 5/1/6); **acceptance not logged per request** | in catalog (`qwen3.8-flash-next-fp8`, `glm-5.3-flash`). Needs the hybrid-Mamba radix cache and HiCache, both of which the SGLang engine has (`engines/sglang/core/cache/mamba*`, `hicache`) |
| S4 | InferenceX single-turn, DeepSeek-R1-0528 FP8, `lmsysorg/sglang:v0.5.22-cu130@sha256:e3a4f060…` | v0.5.22 (−3297; 2 releases before v1.0.0) | `benchmark_serving` random 8192/1024, closed loop | TP8 no-spec (conc 4..64) and TP8 MTP (conc 4..64) = 2 configs × 5 = 10 cells | no-spec **2 runs** (10-22, 12-11); MTP 1 | MTP | outside ±1 release; fallback only |

### Models that need onboarding

None needed. Every H200 perf cell found near either pin is for a model already in `substrate/catalog/models/`.

The only H200 models near the pins that are not in the catalog are Ring-2.5-1T and Ling-2.6-flash. They appear in the SGLang weekly `8-gpu-h200` job, but that job runs only MMLU accuracy for them, so they have no perf cells and nothing worth onboarding.

The value lies instead in extending BLIS's coverage of features that the at-pin runs use:

| Extension | Unlocks | Rough cost |
|---|---|---|
| A static-batch (`bench_one_batch_server`) harness in `run_e2e.py`: N requests at t=0, fixed lengths, the warm-up as the tool does it, and its `last_ttft` and latency definitions | S1, S2 (33 cells) | harness only; no new operator. Round 2 already registered these units in the ledger |
| AgentX replay of the vLLM v0.35.0 DSV4.1-Flash runs | V3 (16 cells) | engine features exist (engram is priced in `substrate/kernel`, synthetic acceptance in #2632, replay in `cmd/replay_agentx.go`); needs the run-specific settings, mainly the corpus and the engram CPU offload, checked against `blis schema` |
| AgentX replay of SGLang v1.0.0 runs with real EAGLE | S3 | needs an acceptance profile. None is logged per request; the aggregate accept length (if any) is only in the server log (`/api/v1/server-log`) |

## Recommended cell sets

**vLLM:**
- *Development:* V1 on 7 models: gpt-oss-120b, Qwen3.5-397B-FP8, Kimi-K2.5, Nemotron-3-Super-FP8, gemma-4-31B-FP8, GLM-5.1-FP8, Qwen3.8-Flash-Next-FP8. That is 7 cells, about 6 commits each.
- *Post-hoc only:* V1 on the 4 models whose round-3 held-out rows were opened in `results/baseline-heldout-r11a`: GLM-5.3, MiniMax-M2.5, MiniMax-M3, DeepSeek-V4-Pro.
  - They are 4 cells. They remain the source of Source-B F1 (GLM-5.3's 3 executions per commit).
- *Held-out (fresh):*
  - **GLM-5.3-Flash (V2):** a whole model never used on vLLM by BLIS; 1 cell × 5 commits, one release after the pin.
  - **DeepSeek-V4.1-Flash agentic (V3):** a whole model, at the v0.35.0 tag; 16 cells × 2 runs.
  - Together: 2 held-out models and 17 cells.

**SGLang:**
- *Development:*
  - S1 Nemotron-3-Super-BF16: 2 configs, 6 cells.
  - S2 Kimi-K2.5 (exposed), GLM-4.6 and LongCat-Flash-Lite-FP8: 4 configs, 12 cells.
  - Total: 18 cells.
- *Held-out (fresh):*
  - S1 **GLM-5.2-FP8**: 3 configs, 9 cells, 6 measurements each, including the release/v1.0.0 pair.
  - S2 **MiniMax-M2.5**: 2 configs, 6 cells, 2 measurements each.
  - Total: 2 held-out models and 15 cells.
- *Optional, agentic:* S3 Qwen3.8-Flash-Next TP2/TP4 (2 runs each). Use it only with an acceptance profile stated before scoring.

**Noise floors:**
- vLLM F1 (same code): GLM-5.3's 3 executions per commit, plus each row's internal median-of-3.
- SGLang F1: the same-commit pairs at 31694664 (release/v1.0.0) and b2cc023f, for all 15 S1 cells.
- F2 (adjacent commits): the 4-6 commits per cell in V1 and S1.
- S2 has only 2 measurements per cell. Use its spread as F2, not F1.

### Split principle (as PREREG2: whole models per engine)

1. Hold out **whole models per engine**: every config, shape and commit of a held-out model is held out together.
2. A model is eligible for held-out on an engine only if **no metric value for that model on that engine, near the pin, has been read** in any round. Round-3 opened held-out (GLM-5.3, MiniMax-M2.5, MiniMax-M3, DSV4-Pro on vLLM) and the exposed Kimi-K2.5 SGLang weekly row are therefore excluded.
3. The same model may be held out on one engine and dev on the other, because the values are per engine. MiniMax-M2.5 is held out on SGLang although it was opened on vLLM. State this in the PREREG.
4. Each engine's held-out set must cover at least one dense-attention MoE and one sparse or MLA-class model. Here those are MiniMax-M2.5 and GLM-5.2-FP8 (DSA) on SGLang, and GLM-5.3-Flash and DSV4.1-Flash on vLLM.
5. Freeze the commit window (±300 commits for the primary score; ±1 release for drift analysis) and the cell list in `make_cells.py` before any held-out value is fetched or parsed.

## Expiry: fetch soon

The listed items are already saved locally.

- **Nightly `consolidated-metrics`** (90-day retention). All 23 artifacts from 11-09 to 12-18 are saved; the expiry dates are in the manifest below. The earliest pin-window artifact (af80e8ce) expires 2027-02-19.
- **Nightly per-shard `metrics-8-gpu-h200-partition-*`:** these expire after 7 days. They are empty (≈300 B) when the shard fails, and are not needed.
- **Weekly job logs:** GitHub's default 90-day log retention puts the expiry around 2027-03-06 (291fbfcc) and 2027-03-12 (f157ba0e). Both are saved. The weekly job **uploads no artifact**, so the logs are the only copy.
- **InferenceX:** the API is live. The request timelines are served from a content-addressed blob (`…/request-timeline-gz/<sha256>.json.gz`); one is saved as a sample.
- **ci.vllm.ai:** the API is live, has no revision, and rows only accumulate. The H200 metadata is snapshotted.

## Provenance (fetched 2026-12-19 UTC)

### InferenceX (`https://inferencex.semianalysis.com/api/v1/…`), in `r4data/inferencex/`

| URL (suffix) | sha256 |
|---|---|
| `availability` | `4ded0889bc3375aaaf6f31e4208a1dc40ca26ec290c3033638645fc705c1d4c7` |
| `framework-releases` | `344b33680b682d70ca67c0b936e4b1de9e536d26e7dbf88982832f1d421c49c5` |
| `latest-images` | `9f8a7976051737c5edf593fa6eed2b17ecf0d869d1a6781c6562453898000da0` |
| `openapi.json` | `7a54da5c9ccd736b5f0c7bbf5f8ac35bbe7fe1feebd17a60cecb39e1452a3195` |
| `benchmarks/history?model=DeepSeek-R1-0528&isl=1024&osl=1024` | `8fc6a977f45332d83baa08ebbc46a7b161c920b552d131185aa4fde54b053a4e` (hashed in memory, not kept) |
| `benchmarks/history?model=DeepSeek-R1-0528&isl=8192&osl=1024` | `f8c3871ce7825c5c2150713ab807f2c2174ed76bc7d0044567693ee22d404225` (hashed in memory, not kept) |
| `benchmarks/history?model=DeepSeek-V4.1-Flash&benchmarkType=agentic_traces` | `24a879619c617f91f6fdc0f269df32cdd5b19890d90f397cf2f8a014e5ebcbee` |
| `…model=MiniMax-M3.1-Flash&benchmarkType=agentic_traces` | `ad00d3cf7922ee17a214bbd75ee9aa3e4e75da77ac01eba6faa51726c3dcbdd3` |
| `…model=GLM-5.3-Flash&benchmarkType=agentic_traces` | `abf1087378ba3682170965e6c0a9a9e573b597bed7fe68514f176388155783b1` |
| `…model=Qwen3.8-Flash-Next&benchmarkType=agentic_traces` | `6bce1b822db3dfd047022ac797f5bc846d8162e5309d070a0567fbfc63c005c6` |
| `…model=Ergo&benchmarkType=agentic_traces` | `214c9923ffc7e735c0d0381c5ecc78ecaa7ae936dfdb7beb12efd990d3e3ed93` |
| `…model=MiniMax-M3&benchmarkType=agentic_traces` | `c8f0d98ac29b0e62a7ded7013112e7f7f134e73a2cff80036225306b19f20c09` |
| `…model=Qwen-3.5-397B-A17B&benchmarkType=agentic_traces` | `743d12dfb05b3cb1b1df23febe7c779b658b5cdfe8ee8c441aa93be57e00290b` |
| `…model=Muse-Spark-Open&benchmarkType=agentic_traces` | `5d9dbfbe3851ffbc2b1b1feef86953173a149508fe1dc79f2304200add72f807` |
| `reproduce?id=449412` (DSV4.1-Flash vLLM v0.35.0 TP4) | `512705074106d8a1823437a916b353e9602b23d7ddbf16361053fb7a7cf62dba` |
| `reproduce?id=449420` (DSV4.1-Flash vLLM v0.35.0 TP8) | `22d3d1c58757d1c091027b6e4f17ffb09c38709b788fad3cf1433d2199821a7e` |
| `reproduce?id=449118` (Qwen3.8-Flash-Next SGLang v1.0.0 TP2 MTP) | `5983feb062b0523369c45fcf2b04147e2d653b7ed69e5fdd6d7741324eb7867d` |
| `reproduce?id=449298` (Qwen3.8-Flash-Next SGLang v1.0.0 TP2 no-spec HiCache) | `5b21de81ebede913c49873a9595afd8c721a24ef4ad9fd9f86e56faea00d9b3e` |
| `reproduce?id=449102` (GLM-5.3-Flash SGLang v1.0.0 TP8) | `bb6d3831748e9bdd09b2c99aa36ad77e09d719e76e0005ffc7529a44256e58b5` |
| `reproduce?id=449354` (Ergo, custom image) | `09b527551e45a8eca846280d3aaecd2f52debff646ad7561eeae2ea2c15af26a` |
| `server-log-files?id=449412` | `0e75ddb848bf1be4a963bcf26e2d4ea00b6dbf7312e4ddc7eae0cd5424d64bb3` |
| `trace-availability?ids=449412,449118` | `1c76a760bd88256b2c989c90773077deb4ef36dc6356b63ca8a88bd7b2bba805` |
| `request-timeline?id=449412`, which redirects to `…/request-timeline-gz/16268f03….json.gz` | `16268f034874cedeb43a9d7c7d8e8879e6f71c61847dfa2977563e0caf9b11a0`. Only its structure was read: per request it has `cid, ri, ti, srcTrace, wid, phase, start, ack, end, ttftMs, tpotMs, isl, osl, cancelled`, and no acceptance field |

### vLLM CI (`https://ci.vllm.ai/api/perf…`), in `r4data/vllm-ci/`

- `perf/filters`: `5c8a35f06c2b98cc3c3643c69c1b7d97d0444fdf62ab4529cd4d8316e1b1218f`.
- The H200 rows are kept as metadata only in `perf_meta_h200.json` (2191 rows). The raw responses were hashed in memory and not kept:

| `?model=` | sha256 |
|---|---|
| Qwen/Qwen3.5-397B-A17B-FP8 | `af1aa18b4312b8460376549feb2b7b96a48b49b361808b002f2e6492bdb2c4fc` |
| openai/gpt-oss-120b | `d00601e01568de5d2f5bc415bd4f3d9ef8bfef26520a9b16f766ff50b09fd964` |
| MiniMaxAI/MiniMax-M2.5 | `a7ae3dbee9c36d9d8a5b0ede71777f8af27ae648459421a3e2967525645da237` |
| moonshotai/Kimi-K2.5 | `bb42c811ac39481a889904369de48292b6d09ce8d70e32fc867969b240817014` |
| deepseek-ai/DeepSeek-V4-Pro | `1f06bef1eb25f0fec949d456d827c106fc94ea379b50d64ccdc8074dea3d8148` |
| zai-org/GLM-5.3 | `3e247623b510b9889740764c343bf7b1a6e9ce3adf0a5a8ef236d3a672de9d47` |
| zai-org/GLM-5.3-Flash | `7d6a6c0823ed439974dac909933561f05f768a8dbff850c501b7cc762afbc2cb` |
| Qwen/Qwen3.8-Flash-Next-FP8 | `436b6608505aa8b667e91c76e30be306e8c99b81fcf1fb2eb6e261739bff30cf` |
| RedHatAI/gemma-4-31B-it-FP8-dynamic | `f440d2d08f2c0396f308c57740396451e5b7a36c4991fbe1c6d6e64be8d960c8` |
| zai-org/GLM-5.1-FP8 | `0515db211117c93a37d27136b02b3d58f0604bb29aa5e388d1379a1faed64349` |
| nvidia/NVIDIA-Nemotron-3-Super-120B-A12B-FP8 | `18949d4b2116434e38c08bfb5a2977d3bd3ceb02b8515cdff30fb132b7579e8c` |
| MiniMaxAI/MiniMax-M3 | `a849a4b158a7ec382cecb19166015debc3d4dc70c7001b02fbe249d267eed246` |
| zai-org/GLM-5.2-FP8 | `0d8d1a85433f21a871de66ef3e60a84735683b7cdef72036254ee7bf34887d41` |

- 9 other models were fetched (Kimi-K3, Kimi-K3.1-Pro, DSV4.1-Flash, DeepSeek-R1-0528, MiniMax-M3.1-Flash, gpt-oss-20b, DeepSeek-V3.2, Llama-3.1-70B-FP8-KV, Qwen2.5-0.5B). None has an H200 row since 2026-10-15.
- Recipes: vllm-project/perf-eval `a685abb587da83c01640e06256ac1c67a8054cc7`. It has had no new commit since round 3, so the H200 recipes are unchanged.

### SGLang nightly `consolidated-metrics`, in `r4data/sglang-nightly/<run>/<artifact>/a.zip`

`https://api.github.com/repos/sgl-project/sglang/actions/artifacts/<id>/zip`:

| run | artifact | head sha | expires | sha256 (zip) |
|---|---|---|---|---|
| 50071175805 | 17192799881 | 0353a669 (12-18, no H200 entry) | 2027-03-17 | `1224f825119b4cf3c19be1e17c6229e0bfb47be362d9a2424af51b07e9ed5de4` |
| 49558878812 | 16966837303 | 5cd87a12 | 2027-03-15 | `b281c1ace09634fcbd940c1a9ea2a43280442dc87c7cd2b2c28c44962f1993d4` |
| 49119266302 | 16696074679 | ab05fea2 | 2027-03-13 | `6e1ef4041a67d21d8e2c7eb50105706e84f365e753fd4e2b9e9feaef2785d45f` |
| 48799079738 | 16553900959 | a9e45487 | 2027-03-11 | `aac60e0fd1eeeb43d4be88f285758fb26a421926ce3f21be9460aee8013b977c` |
| 48320101366 | 16323029902 | f0707d2d | 2027-03-09 | `b30bd3e4d6837f607d39dc038a8a07277d597ac3b8eaebff8abbd209c341c115` |
| 47837992059 | 16095095533 | bdb329b6 | 2027-03-07 | `d2a7c97aa282b456bc72b5d8242cc3a93dd3cdc1a10fcdc7125f96be18c3575f` |
| 47528535706 | 15945922201 | 4d2b0aea | 2027-03-05 | `dbf1df999e75099d3cd06f2c02a030b5bc41f7763ca5f4583394a394b3b0ec5d` |
| 47123185604 | 15771385641 | 9fdae428 | 2027-03-03 | `249f6b732d144895f535b0d8693963b9fb80519361306e4eee048a24fbc69af0` |
| 46663796074 | 15532324847 | cb4d34b2 | 2027-03-01 | `b35466ef450c37e2d6232b0825aeb6dd68e35daf2591d3da53b712798c147f95` |
| 46270899440 | 15320581022 | 7716b0de | 2027-02-27 | `2e906d4de5e42a596bf5dc273ff85eed162e83650404cca3a401a92ad71bcee8` |
| 46071158415 | 15259387801 | 31694664 (release/v1.0.0) | 2027-02-26 | `994c5f2beef8cae21adea9c125070596afbc21b98185e29c783332792dc3e496` |
| 46071158415 | 15242221972 | 31694664 (release/v1.0.0) | 2027-02-25 | `90de6bedf333ee32b192092891d81eda8d2cd14d30b1fe1173f2245e54cb7f94` |
| 46012916159 | 15238363190 | c17042d2 | 2027-02-25 | `7d519a24a19aa67a1a59f8ef315438acbc5d94244ef3e3cf0eaad94f597a6b1e` |
| 45630467458 | 15086274214 | 0ebfaa35 | 2027-02-23 | `ef7f2ca3d491ee58e805f2b12199aba518d4fc90f79ef8f5e7e0acb67983c73a` |
| 45190684429 | 14826525381 | ac0380c7 (no H200 entry) | 2027-02-21 | `3960a13d866b042cd389286fdad8052f15bccec25831e97a0cebdaeb5b45c645` |
| 44912105706 | 14722105009 | af80e8ce | 2027-02-19 | `74f87fe948b20be6b90ffa70e44e6576827649d992dd082cbf25e3dff9b4ad15` |
| 44540138654 | 14581316892 | 9667988e (ledger ref) | 2027-02-17 | `cd3ecb1acf46b85320dfde171152902ce5ddf59b39e421e1af0c543ff576e47f` |
| 44099435137 | 14368962400 | b2cc023f | 2027-02-15 | `c6df26431c6c9a3be24eda76e5318c5f699aa2cf53ead2b62c921e0ccc65eaa2` |
| 44099435137 | 14361761029 | b2cc023f | 2027-02-15 | `c58e1c6a59ecf6de33de4eda17c2612a560ac36a7c2520c4c6a1c351505a1906` |
| 43722390664 | 14180309354 | e4c3f001 | 2027-02-13 | `d4de81488d91f589b4c89ee648fa93839e095202b8b3dbbbdf9fb3d04ff1a955` |
| 43439537482 | 14063678374 | 1b2870d3 | 2027-02-11 | `120de3e51d1c44b2f88f9380adba6211b6419c9ca6ba3637872ef83405fc492b` |
| 43035132369 | 13887288896 | 23a45fd3 | 2027-02-09 | `c0a8144d7644cd6c887e6c1b85f563c94e9146443d40b5e8af649f92af3dd0f5` |
| 42631415318 | 13692477760 | 70468122 | 2027-02-07 | `cfc2e550e90532e71ccd49e343e607115b52e015c77483886bd834cc95a54052` |

- Artifact keys: `run_id, run_date, commit_sha, branch, results[]{gpu_config, model, variant, server_args, partition, benchmarks[]{batch_size, input_len, output_len, latency_ms, ttft_ms, input_throughput, output_throughput, overall_throughput, acc_length}}`.
- The test definitions at the pin are `test/registered/e2e/models_large/test_glm52_fp8.py` and `test_nvidia_nemotron_3_super_nightly.py`. The MTP variants run EAGLE with steps 3, top-k 1 and 4 draft tokens; Nemotron runs with `--disable-radix-cache`.

### SGLang weekly job logs, in `r4data/sglang-weekly/<run>/job_<id>.log`

Each was fetched from `https://api.github.com/repos/sgl-project/sglang/actions/jobs/<id>/logs`:

| run (date, head) | job | sha256 | perf? |
|---|---|---|---|
| 47586346680 (12-06, 291fbfcc) | 145882332991 | `aa0714df0b3e88f266711ed257207c427b0c7ef5126096e9cd772f0f260a7075` | yes (6 configs × 3 bs) |
| 47586346680 | 145882332872 | `e27cb27c9802b9471c53383430fed65ef60dc2e5a9e857fafce216dcfed3d2b2` | MMLU |
| 49044372148 (12-12, f157ba0e) | 150858268262 | `5ea69b9d1fa3e067f24cb984c18df2f356124d8039ebf91b0270b42b45ea9edd` | yes (6 configs × 3 bs) |
| 49044372148 | 150858268209 | `b9e3053d93d3c101e00739261ff96edba090818fd11f3036ffb2f29a10cce55d` | MMLU |
| 46205182535 (11-29), 46071177773 (release/v1.0.0), 44965355448 (11-22), 41255710082 (11-01) | 141166264443, 141166264464, 140912136733, 140912136951, 137033116925, 137033116938, 124698375263, 124698375378 | `68561ddad7d6…`, `cedf875e841e…`, `25542b9d7ebe…`, `31ba97d2d4ab…`, `fb3c8fdbf29e…`, `cb6d61a00fab…`, `05c2421b3639…`, `e9084f82f5ba…` | MMLU only |

- Nightly `8-gpu-h200` job logs for runs 46663796074 and 45630467458 are in `r4data/sglang-nightly-logs/`. They carry no `[METRIC]` lines, because the perf is in the artifact.
- `test_glm53_flash_h200_*` is GSM8K accuracy only.

### Scripts (`~/.cache/blis-invariance/r4scripts/`)

| Script | sha256 |
|---|---|
| `infx_meta.py` | `ecaaae50612b02d092775e1d7f88566a7d554475c105a602597519465ee95325` |
| `infx_meta_agentic.py` | `6ab9ad5eb43e45a0de9308cb8188375e064576ed18bc95c2ea7eb65f7e09b1ae` |
| `vllmci_r4.py` | `280cc84780a0aa971d6e3cf2a7069703d6966d5797d42646b81b09aa9ae6da3b` |
| `sgl_h200.py` | `af200f4d4fb6c3dcbb408c7f984c8c6f6df3dbbcce98b91e060676d5ff6192e3` |
| `sgl_meta.py` | `8f2398486106daaa3078ccfa2bcdeebf25a6b4229668f4ac998d874e86d29a28` |
| `shape.py` | `8412676e825b3ec86332764d280f42c12f190c9ce3d92b29f7e551b2a9328931` |

Source clones: vLLM `~/.cache/blis-invariance/src-vllm/repo` and SGLang `~/.cache/blis-invariance/src-sglang`, both fetched 2026-12-19.
