# COVERAGE_R5: round-5 dev coverage, H200 (Phase B2)

Dev only; no PREREG4 section 2 held-out value was read. Scored with `score_r5_cov.sh` (list: `cells_r5_dev.list`) at the
layered default theta h200-r12m, both cores; results `results/score-dev-r5cov-*.json.gz`; table by `coverage_r5.py`.
"Scored" = like-for-like passes and the layered core runs the cell. B200/H100 cells are out of scope (H200 only).

## 1. Round-4 held-out becomes dev

`make_cells_r5_r4ho.py` relabels `cells_r4_heldout.yaml` (19 cells) and `cells_heldout.yaml` (84) as
`cells_r5_r4ho_dev.yaml` and `cells_r5_r4ho_ix_dev.yaml`; only `split.role` changes. Measured rows are built as in
round 4: InferenceX from `sim/score/testdata/r3-heldout-input.json.gz` (`ix_rows.py`), SGLang by `w5/sgl_rows.py`
(two model labels added), vLLM CI from the perf cache plus `perf_zai-org__GLM-5.3-Flash.json` (sha f019f322...).
The scores reproduce round 4's held-out numbers (InferenceX 54 scored, medians 9.3/15.6; CI r4 cell 1 scored).

## 2. SGLang server args, every role

Round 4 refused the 15 held-out SGLang cells for untranslated args. `w5/sgl_server_args.py` now states each launch
from the test file at every row's commit (test_glm52_fp8.py is byte-identical at all five commits and the pin) or
the job logs' `command=` line (MiniMax-M2.5, both runs identical), the harness tail as for the dev cells.
- Every flag lands on a port field and is expressed or identical, except `--enable-metrics` (GLM-5.2). The port has
  no field (#2460). Classified `irrelevant` by code analysis in `derived_settings.yaml` (every reader at the pin
  feeds a Prometheus collector or time_stats; none gates a schedule, batch, memory or kernel decision; unpriced host
  bookkeeping of microseconds per iteration). Test: `TestScore_GLM52EnableMetricsIsResolvedByTheCommittedRule`
  (mutation-checked: value flipped in the rule, test fails).
- Result: all 15 cells pass like-for-like. None is scored, because the layered core does not lower their forwards
  (GlmMoeDsa 9, MiniMaxM2 6: #2344). Dev cells already hit the same gap (Glm4Moe 3, LongcatFlashNgram 3: #2344, #3178).
- bs1: the dev set holds bs1 cells for every SGLang role: nightly Nemotron (2), weekly Kimi (2), GLM-4.6, LongCat,
  and now GLM-5.2 (3), MiniMax (2). The 4 Nemotron/Kimi bs1 cells score; the others stop at the lowering gap.

## 3. vLLM CI pin window

Fetched `ci.vllm.ai/api/perf` whole into `/tmp/r5cov/fetch1` (sha d9b07ba4...) and the GLM-5.3-Flash file. Of the
H200 rows not in the 2026-12-18 cache, none is inside +-300 commits of 3b3ffc977c2a (distance = ahead - behind of
`gh api compare`): every new row is at +613 or beyond (the 12-18..12-21 images). No dev cells added.
Acceptance: no log records it for any CI row, so case (c): the 4 speculative cells stay unscored
(`engine.speculative_acceptance`) and the 16 r3 cells stay "acceptance unknown".

## 4. InferenceX agentic SGLang v1.0 (H200): not added

40 rows at image v1.0.0: GLM-5.3-Flash 11 (conc 2-32), Qwen3.8-Flash-Next 29. Launch commands in
`ix_agentic_r5_launch.json` (from `reproduce?id=`, no metric). Findings:
- Acceptance is not unlogged: the launch env forces it, `SGLANG_SIMULATE_ACC_LEN` 3.6 (GLM) / 2.32 (Qwen; 2.06 once;
  one Qwen row states none), `match-expected`, real draft tokens. The port lists it `not_modelled` (#2460), and no
  classifier rule yet maps it to the replay acceptance input.
- Other blocking settings: HiCache on for 12 rows (`enable-hierarchical-cache`, hicache-size 50/120), hybrid
  Mamba/checkpoint cache (`hybrid-cache-checkpoints-level 3`, `mamba-radix-cache-strategy extra_buffer`), per-conc
  `max-running-requests`, MTP depth varying within a model (2/3 steps).
- `blis score` has no agentic client protocol (closed, repetitions, static-batch only); `blis replay
  --agentic-scenario` exists but the Weka corpus `semianalysis_cc_traces_weka_062126(_256k)` is not in the cache,
  and conc means session-tree lanes with duration 3600 s. Metrics are aiperf's, no server logs.
Verdict: not resolvable per the classifier now; needs a scorer protocol, the corpus and an acceptance rule.

## 5. Scoreboard (dev, all H200 cells scored; median |err| %, standard / layered; floor clause not applied)

| Source | n | TTFT | ITL / latency | TPOT | tput |
|---|---|---|---|---|---|
| InferenceX | 127 | 9.5 / 9.5 | 8.0 / 15.3 | 8.7 / 15.2 | 8.2 / 13.8 |
| vLLM CI | 16 | 33.2 / 40.2 | 19.4 / 13.6 | 17.8 / 9.2 | 13.9 / 20.6 |
| SGLang nightly | 6 | 29.5 / 17.0 | 14.2 / 1.7 | | 7.9 / 8.0 |
| SGLang weekly | 6 | 0.7 / 4.6 | 15.8 / 3.6 | | 18.3 / 8.1 |

Layered meets E2' (0.8x) on: CI ITL, TPOT; nightly TTFT, latency; weekly latency, tput. It loses on InferenceX
ITL/TPOT/tput (the round-4 held-out cells, now dev, are worse than the dev ones: 15.6 vs 14.8 ITL) and on CI TTFT/tput.

## 6. Coverage, before -> after this task (cells / scored)

| Source | before | after | refused, by reason (after) |
|---|---|---|---|
| InferenceX | 113 / 73 | 180 / 127 | 53: `frontend.tokenizer_microbatching` (round-4 classification, unchanged) |
| vLLM CI | 37 / 15 | 58 / 16 | 16 acceptance unknown; 15 DeepGEMM warm-up; 4 max_model_len; 4 speculative acceptance; 1 TRITON_PTXAS_PATH; 1 gemma fp8 block size (#2425); 1 layered-core refusal |
| SGLang nightly | 6 / 6 | 15 / 6 | 9 layered lowering: GlmMoeDsa (#2344) |
| SGLang weekly | 12 / 6 | 18 / 6 | 6 MiniMaxM2, 3 Glm4Moe (#2344); 3 LongcatFlashNgram (#3178) |

Biggest coverage levers left: layered lowering of GLM-5.2/MiniMax/GLM-4.6/LongCat on SGLang (21 cells, translated and
waiting), then the DeepGEMM warm-up class (15 CI cells).
