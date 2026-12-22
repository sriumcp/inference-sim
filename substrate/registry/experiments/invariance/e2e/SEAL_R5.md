# Round 5 held-out seal (metadata only)

Sealed 2026-12-21 on `exp/r5-seal` (from `fork/exp/r4-int` 185c65abd). **No measured value (TTFT, ITL, TPOT,
throughput, latency, rps) of any candidate was opened.** Only identities, configuration, counts and hashes were
read. Nothing was fetched in this step: the InferenceX metadata is the round-4 survey's reduced copy (metrics map
dropped in memory), and the ConfigIQ files are the three metadata files only (no parquet).

## 1. InferenceX DeepSeek-V4.1-Flash, vLLM v0.35.0, H200 (agentic traces)

Never scored or opened by a round:
- Not in any `cells_*.yaml` (dev or held-out; r3, r4, r4_hw), not in `freeze-heldout-r4final.json`, not in any
  `score-*-r4final-*.json.gz` (no `v4.1` or `agent` string), not in ROUND4.md results.
- PREREG3 §2.3 listed it as a not-gated diagnostic, "scored once after the vLLM freeze". ROUND4.md reports no such
  score, so it was never scored. Its 32 run ids are absent from the ledger (`substrate/catalog/ledger`).
- Git history: only the survey commits (ca02b6b52, ab30d1960) mention id 449412, with metadata only.
- Residual exposure: one request timeline (id 449412, TP4 conc 1, 12-12 run) was downloaded in round 4
  (`tl_449412.json`, 120 KB; sha `16268f03...b11a0` for the gz blob). The survey states only its structure (column
  names) was read, and its columns include `ttftMs`. Treat id 449412 as **possibly exposed**; the other 31 are clean.
- Older DSV4.1-Flash H200 vLLM runs (nightly 09-xx, v0.32.0, v0.33.0) are not candidates (wrong version). A
  v0.33.0 supplement was in the ledger until #3094 and was never used by a round.

Candidate: 2 runs x 2 configs x 8 concurrencies = 32 records (16 cells x 2 runs). All `vllm/vllm-openai:v0.35.0`,
H200, `mtp` spec_method and `fp4` precision as the API labels them (the survey's "dspark k=5, synthetic acceptance
3.51" comes from the run config, to be re-checked against `reproduce` at scoring), offload off, ep 1, conc
1,2,4,8,16,32,64,128. API: `https://inferencex.semianalysis.com/api/v1/`.

| Run (date, workflow run, image digest) | TP | ids (conc 1,2,4,8,16,32,64,128) |
|---|---|---|
| 12-09, 3114, d1fdd7c6... | 4 | 449265, 449266, 449268, 449270, 449264, 449267, 449269, 449263 |
| 12-12, 3131, 626d4b15... | 4 | 449412, 449413, 449415, 449417, 449411, 449414, 449416, 449410 |
| 12-09, 3114, d1fdd7c6... | 8 | 449273, 449274, 449276, 449278, 449272, 449275, 449277, 449271 |
| 12-12, 3131, 626d4b15... | 8 | 449420, 449421, 449423, 449425, 449419, 449422, 449424, 449418 |

Metadata endpoints (all fetched in round 4; shas in DATA_SURVEY_R4.md): `benchmarks/history?model=DeepSeek-V4.1-Flash
&benchmarkType=agentic_traces` (raw sha 24a87961...ebcbee), `reproduce?id=449412` and `id=449420`.

| File | sha256 |
|---|---|
| `~/.cache/blis-invariance/r4data/inferencex/meta/agentic.json` (reduced, no metrics) | fbbef4e385e0f29ae8d8a43bed70f5041b02da4aa589353a79fc38368f8008c7 |
| `agentic_probe/reproduce_id_449412.json` | 512705074106d8a1823437a916b353e9602b23d7ddbf16361053fb7a7cf62dba |
| `agentic_probe/reproduce_id_449420.json` | 22d3d1c58757d1c091027b6e4f17ffb09c38709b788fad3cf1433d2199821a7e |

## 2. ConfigIQ (redhat-performance/configiq-performance-upstream-data @ 9a3f3cc45d7ae846e4613dabc9dcb9a3784a0106)

| File | sha256 |
|---|---|
| manifest.json | 8e90b490e316c63ba937d60f978c0f2508e11385583df5077b8a9db61d9b94d8 |
| schema.json | 87d7242cff29aacc8e2087f88205540c93bf85621773c29f76e4b4f8a949de42 |
| README.md | a5e1dc0e9d0873e29d204b08fcb2e1dfb36ba944145ccb6c50a580d6998e80c2 |

The manifest has 14 pairs (7 H200, 4 MI355X, 2 B200 with gemma/nemotron/gpt-oss..., 1 MI300X) and states rows and
file hashes per pair but **no vLLM versions** (versions are a parquet column; README: plain upstream release labels
only). Rows are summary plus per-turn rows. CC BY 4.0. GuideLLM measurements, a source no round has used.

### Split rule (fixed before computing; one salt, one try)

Over the 7 H200 pairs, key = `sha256("r5-ciq-split|" + pair_id)` hex. Sort ascending; the first `floor(7/2) = 3`
pairs are held-out, the rest dev. Required check: held-out has >=1 model family present in our dev cells and
>=1 model absent from every dev cell. Both hold, so no fallback was needed.

| key (first 16 hex) | pair_id | rows | split | family in our dev cells? | round-4 overlap |
|---|---|---|---|---|---|
| 31ef91dee01474ca | moonshotai_kimi_k2_5__h200 | 47 | **held-out** | yes (r3, r4 dev) | kimi-k2.5 was r3 held-out (3 cells) and r4 held-out (vLLM CI cell); also r4 SGLang dev |
| 5c66e55498fc87b3 | redhatai_gemma_4_26b_a4b_it_fp8_dynamic__h200 | 158 | **held-out** | model no; gemma-4-31b yes | sibling of r4 held-out gemma-4-31b-it-fp8-dynamic |
| 8864e13da82316f1 | openai_gpt_oss_120b__h200 | 669 | **held-out** | yes (heavy dev) | r3 held-out (19 cells) and dev; not r4 held-out |
| 991f3ef42eb980de | deepseek_ai_deepseek_v4_pro__h200 | 285 | dev | yes | r3 held-out (opened post-hoc) |
| 9b1f0dd5e8854320 | google_gemma_4_31b_it__h200 | 270 | dev | yes | r4 held-out model (vLLM CI gemma-4-31b-it-fp8-dynamic) |
| a59bc8d16fe93a13 | redhatai_gemma_4_26b_a4b_it__h200 | 257 | dev | model no | gemma-4-26B-A4B never used |
| dd28b962fcc7b6cf | nvidia_nvidia_nemotron_3_super_120b_a12b_fp8__h200 | 517 | dev | yes | r4 dev |

Held-out: 874 rows in 3 pairs; dev: 1,129 rows in 4 pairs. Non-H200 pairs are out of scope for H200 θ.

Caveats for the next step (not decided here): (a) kimi and gpt-oss families were held out earlier on other sources,
so held-out status here means "new source, unopened values", not "new model"; the unseen-model evidence is the
gemma-4-26B-A4B fp8-dynamic pair only. (b) The dev gemma-4-26B-A4B bf16 pair shares weights-architecture with the
held-out fp8 pair, so a fit on it is a near-sibling leak by design; either move it to held-out (whole models rule,
DATA_SURVEY_R4 split principle 1) or accept and state it. The mechanical rule is pair-level as requested. (c) Versions
and configs per row are unread; the like-for-like check against the pins (vLLM 3b3ffc97) happens at scoring.

## 3. Not done

No parquet downloaded, no metric column read, no InferenceX value read, no scoring.
