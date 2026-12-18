# Development diagnosis, round 2 preview (hook theta breadth-h200_sxm-r2-light)

Experiment-only. Development cells only: held-out values stayed closed. Nothing was fitted or tuned, and nothing in step/ was edited. Scripts and data are in `diagnose-dev-r2/`. The large step logs and re-run outputs stayed in /tmp/blis-exp/diag and were not copied.

## Attribution summary

| miss | level | evidence |
|---|---|---|
| TTFT low everywhere (hook -38%) | **step pricing (prefill)** | Prefill steps would need 1.5-2.5x the hook's price to match measured (baseline: 1.03-1.37x). The hook's per-token prefill slope is 0.37-0.48x measured (minimax-m2.5 0.74). A perfectly priced prefill would close 84-112% of the 8k gap. About 70% of prefill time is MoE GEMMs, whose lowerings are guessed. Queue+admission and decode interleaving are a few ms. The client window adds only about 1-2 ms fixed (new aiohttp session, SSE first chunk). |
| MiniMax-M2.5 / M3 TP8 fixed TTFT 20-35 ms short (baseline and hook) | host/admission | It is fixed per request and present in both pricers. |
| F1 floor <=0.3% | measurement (floor definition) | Repeats are genuinely independent runs (distinct run ids, dates and curves). F1 is small because 1.4826 MAD is robust. Same-host spread is 0.1-3%, cross-host spread up to +137% ITL / +205% tput, and the RMS log residual is 7.5-14.6%. F1 is a same-host floor and must not stand in for a cross-host one. |
| Qwen3.5 vLLM CI TTFT ~16 s | **BLIS scheduling/caching**, plus a measurement-definition item | There is no cold start in the window (ready check plus 128 warm-ups first; DeepGEMM first-use JIT remains because `VLLM_DEEP_GEMM_WARMUP=skip`). Measured tput matches the simulated cold repetition 1, so in reality repetitions 2-3 got no prefix hits, while BLIS gives full hits for this hybrid model. Separately, the median TTFT at c128 over 256 requests sits on the boundary between waves and is unstable. |
| gpt-oss on h200-cw partial nodes (TTFT -80..-99%) | host contention (measurement environment) | 5 of 11 cw cells are sporadic outliers (TTFT 2.7-3.2 s, tput about halved). The same config is normal on other runs, and nodes have been shared since `--exclusive` was dropped on 2026-04-27. Baseline is within about 10% on normal cells. |
| DSV4 v0.21 TP8 8k c128 tput +141% | **step pricing** (recipe) | Mixed and prefill steps are priced too cheap (about 90 ms vs BLIS 204-209 ms vs about 230 ms measured per 512-token chunk). The eager max(G,H) composition hides host time. Decode at B>=8 is too dear (1.6x), with the MoE 38 of 52 ms, about 6x its roofline; the guessed Marlin MXFP4 tiles are suspect. |
| MiniMax-M3 TP4 ITL +80..116% | **step pricing** (recipe), plus a metric note | Decode at B32 is 48.5 ms (BLIS 29.6, measured about 22.5); the MoE is 42 ms. The recipe prices MiniMax-M3 MoE as BF16 Triton, but the checkpoint is mxfp8 (MXFP8 oracle). `resolve` ignores `max_cudagraph_capture_size`. ITL here is the gap between 20-token chunks (`stream_interval` 20): compare step times with TPOT. |

---

## 1. TTFT bias low: where the hook's TTFT goes (development, low concurrency)

Method. 13 representative InferenceX development cells (c1-c8, 1k and 8k inputs, every development model
with low-concurrency cells) were re-run in hook mode with r2-light theta, the same per-cell flags as
hook-dev-r2, through a logging proxy around `step/stepmodel.py --serve`
(`/tmp/blis-exp/diag/scripts/wrap_stepmodel.py`; reproduced hook-dev-r2's TTFT to the µs). Each step's batch
and returned `t` were logged. Each request's prefill chunks were matched to steps by chaining rows
`[new, ctx]` back from `new+ctx = prompt_tokens` (every request matched). From the Result request rows:
TTFT = scheduling delay (arrival to first schedule: admission QueueingTime, plus waiting for the step that is
running) + the durations of the steps carrying its prefill chunks + residual (async start lag plus
OutputTokenProcessingTime). The "isolated" column re-prices each chunk alone through the same StepModel, so
isolated − steps is the cost of decode rows sharing the step. Scripts: `scripts/ttft_decomp.py`,
`scripts/two_point.py`. Data: `ttft_decomp.json` and `two_point.json` in /tmp/blis-exp/diag. vLLM CI development
cells are all c128, so none qualifies.

### Per cell (median over requests, ms)

| cell | meas TTFT | hook TTFT | sched | hook prefill steps (chunks) | isolated | resid | prefill needed to match | needed / hook | base TTFT | base window |
|---|---|---|---|---|---|---|---|---|---|---|
| dsv4 v0.21 tp8 1k c1 | 465.6 | 193.3 | 16.3 | 176.9 (2) | 176.9 | 0.0 | 449.3 | 2.54 | 415.7 | 399.4 |
| dsv4 v0.21 tp8 8k c1 | 3300.6 | 1381.4 | 18.6 | 1362.8 (15) | 1362.8 | 0.0 | 3281.9 | 2.41 | 3092.9 | 3074.3 |
| gpt-oss v0.20.2 tp1 1k c4 | 84.1 | 60.9 | 20.4 | 34.5 (1) | 34.1 | 5.6 | 58.2 | 1.68 | 79.0 | 58.2 |
| gpt-oss v0.20.2 tp1 8k c4 | 352.6 | 166.8 | 27.7 | 131.7 (1) | 131.0 | 5.8 | 319.0 | 2.42 | 326.8 | 300.0 |
| gpt-oss v0.22 tp4 8k c4 | 156.9 | 90.1 | 26.3 | 59.8 (1) | 59.3 | 3.6 | 127.0 | 2.12 | 141.9 | 115.1 |
| gpt-oss v0.22 tp8 8k c4 | 126.8 | 70.0 | 26.6 | 39.8 (1) | 39.3 | 3.1 | 97.1 | 2.44 | 100.4 | 74.0 |
| kimi v0.21 tp8 1k c8 | 132.2 | 98.4 | 24.2 | 60.8 (1) | 58.8 | 13.3 | 94.8 | 1.56 | 108.0 | 86.3 |
| kimi v0.22 tp8 8k c4 | 453.5 | 308.4 | 26.3 | 270.6 (1) | 268.2 | 11.1 | 416.2 | 1.54 | 398.8 | 372.5 |
| minimax-m2.5 v0.22 tp4 1k c4 | 105.4 | 69.7 | 21.5 | 38.8 (1) | 36.1 | 9.5 | 74.4 | 1.92 | 74.3 | 51.0 |
| minimax-m2.5 v0.22 tp4 8k c1 | 289.3 | 191.9 | 26.6 | 165.2 (1) | 165.2 | 0.0 | 262.7 | 1.59 | 177.4 | 150.8 |
| minimax-m3 tp4 1k c1 | 120.8 | 100.3 | 17.2 | 83.1 (1) | 83.1 | 0.0 | 103.6 | 1.25 | 118.0 | 100.8 |
| minimax-m3 tp4ep 8k c4 | 702.5 | 338.3 | 36.5 | 285.1 (1) | 284.1 | 16.0 | 650.0 | 2.28 | 564.3 | 533.4 |
| minimax-m3 tp8 8k c2 | 447.9 | 220.9 | 28.6 | 182.7 (1) | 181.4 | 6.3 | 413.1 | 2.26 | 347.6 | 318.9 |

How to read it:
- Scheduling delay and the residual are BLIS's own terms (not the hook's). They are the same in baseline and
  hook (base sched within 1-6 ms of hook sched), so they cannot explain why the hook is worse than baseline.
- Decode interleaving is negligible at c≤8: isolated chunk prices are within 0-3 ms of the step prices.
- The TTFT gap sits in the price of the prefill step. Matching measured TTFT needs a prefill step 1.5-2.5×
  the hook's price, and 1.03-1.37× BLIS-baseline's (the window minus residual). The exceptions are
  minimax-m2.5 (1.7-1.8× baseline too) and minimax-m3 (1.26-1.32×).

### Fixed part vs per-token part (all 1k/8k pairs of one deployment at one concurrency ≤ 8)

TTFT ≈ a + b·P, solved from the 1k (P=912) and 8k (P=7323) cells of one deployment and concurrency
(measured / hook / baseline):

| deployment | c | a, ms | b, ms per 1k prompt tokens | hook b / meas b |
|---|---|---|---|---|
| dsv4 v0.21 tp8 | 1 | 62 / 24 / 35 | 442 / 185 / 418 | 0.42 |
| dsv4 v0.21 tp8 | 8 | 37 / 47 / 33 | 494 / 201 / 451 | 0.41 |
| gpt-oss v0.20.2 tp1 | 4 | 46 / 46 / 44 | 41.9 / 16.5 / 38.7 | 0.39 |
| gpt-oss v0.20.2 tp2 | 4 | 32 / 36 / 34 | 25.6 / 11.0 / 24.4 | 0.43 |
| gpt-oss v0.21/v0.22 tp4 | 4 | 23-24 / 30 / 28 | 18-19 / 8.2 / 15.6 | 0.43-0.45 |
| gpt-oss v0.22 tp8 | 4 | 21 / 28 / 25 | 14.4 / 5.7 / 10.3 | 0.40 |
| minimax-m2.5 v0.22 tp4 | 2 | 79 / 48 / 55 | 29.1 / 21.6 / 18.4 | 0.74 |
| minimax-m3 tp4ep | 8 | 65 / 111 / 85 | 89.6 / 32.8 / 66.6 | 0.37 |
| minimax-m3 tp8 | 8 | 101 / 67 / 61 | 46.4 / 22.3 / 40.4 | 0.48 |
| minimax-m3 tp8ep | 8 | 89 / 73 / 61 | 63.5 / 25.7 / 41.2 | 0.40 |

(gpt-oss v0.21 tp4 c8 is excluded: its measured 1k TTFT of 224 ms on h200-cw@40t is a host outlier, part 4.)

Attribution, per model:
- **The prefill price per token is the miss (step pricing, the hook).** The hook's prefill slope is
  0.37-0.48 × measured for every model except minimax-m2.5 (0.74). A perfectly priced prefill step closes
  86-112% of the hook's 8k gap on gpt-oss, dsv4 and minimax-m3 tp4ep/tp8ep, and most of the 1k gap where that
  gap is large (dsv4: 86-104%). BLIS-baseline's slope is 0.65-0.95 × measured.
  The detail of one 8k chunk on gpt-oss tp1 shows the hook's prefill as 70% MoE GEMMs (2 × 45 ms, both
  lowerings `guessed=1.00`), 14 ms prefill attention and 4 ms per projection, eager mode. DSV4 prefill is
  chunked at 512 tokens (15 chunks for 8k), each about 88 ms, 70% MoE (`guessed=0.92`). The suspects are the
  MoE prefill lowerings: large-M grouped GEMM efficiency in theta, or the expert-token routing count.
- **Fixed part (host/admission level, BLIS).** gpt-oss and dsv4 match within ±10 ms (hook 24-47 against
  measured 21-62). minimax-m2.5 (79 vs 48) and minimax-m3 tp8/tp8ep (89-101 vs 67-73) are short of a fixed
  20-35 ms in hook and baseline alike. That is a per-request cost that does not scale with the prompt and
  that BLIS does not charge: tokenizer or front-end time for the MiniMax models, or the per-step host on
  those deployments. minimax-m2.5's slope is also short in baseline (0.63 ×), so part of its gap is outside
  step pricing.

### What the client's TTFT window holds that BLIS's does not (InferenceX client)

Client: `utils/bench_serving` = kimbochen/bench_serving @ ee867231de0b (local `~/.cache/blis-invariance/e2e/bench_serving/repo`),
`--backend vllm` → `async_request_openai_completions` (`backend_request_func.py:476`).
- The window opens at `st = time.perf_counter()` (`backend_request_func.py:270`), before `session.post`
  (:273). It closes at the first SSE `data:` chunk whose `choices` is non-empty (:279-299). The chunk is
  counted even when its text is empty (:290-291).
- **A new `aiohttp.ClientSession` per request** (:243). The TCP connect and HTTP request (the prompt sent
  as text, about 30-40 KB at 8k) fall inside the window. BLIS has no client/network term. This is a
  fixed cost of probably ≤1-2 ms on localhost, with no scaling to account for the slope.
- **Server tokenization of the prompt text.** The client sends `prompt` as a string
  (`benchmark_serving.py:127`, `tokenizer.decode` of random ids, re-encode loop :130-139), so the API
  server re-tokenizes it inside the window. BLIS charges this as admission, `host_admission_per_request`
  (16 ms) + `host_admission_per_token`. It shows here as sched rising from 20 ms at 1k to 28 ms at 8k, about
  1.2 ms per 1k tokens. The client's own tokenization is done before the run and falls outside the window.
- **Detokenize and SSE write of the first token.** BLIS charges this (`OutputTokenProcessingTime`, inside
  the residual).
- **Prompt-token-id serialization to the workers** (HOST_BOUNDARY §2(b), per-byte part unpriced). It is
  about 8k ints per new request, sub-millisecond, so it cannot account for the measured slope excess
  of ~20-300 ms per 1k tokens.
- **Client-side JSON parse and asyncio scheduling** at c≤8: tens of µs, negligible.

The vLLM `bench serve` client at the CI image commits is not checked out locally, so it was not read. Its
cells are all c128, so this decomposition does not apply to them.

**Conclusion.** The hook's TTFT bias (−38%) is a step-pricing miss. Its prefill steps are priced at about
0.4 × what the measured TTFT implies (BLIS-baseline about 0.9 ×), and the prefill MoE lowerings dominate.
Nothing in the client window that BLIS omits is large enough or scales with the prompt. MiniMax M2.5/M3
alone also have a fixed per-request gap of 20-35 ms, at the host/admission level, in both baseline and hook.

---

# Diagnosis, development cells, parts 2-4 (r2-light hook)

Development cells only; no held-out record or model file was opened (InferenceX rows filtered by dev record id; ci.vllm.ai read for development models only).

## 2. Floor sanity: are the InferenceX same-config repeats independent?

**Yes: every repeat is a separate run. None is a duplicate.** For the 18 development cells with repeats > 1 (history rows, `inferencex/raw/history/*.json`, dev ids only):

- **MiniMax-M2.5 TP4 v0.22.0 (8 cells):** the repeats come from three distinct GitHub runs: 26696239315/1 (05-30 23:11), 26980953103/2 (06-04 22:25) and 26986223642/2 (06-05 04:43). Each has its own curve_workflow_run_id (1960/1997/1998) and image v0.22.0.
- **MiniMax-M3 (10 cells):** two runs, 27447149961/2 (06-13) and 27513434236/1 (06-15), with ids 2024 and 2044.
- **Metric values:** they differ from the 3rd significant digit on. No row is copied.
- **Reproduce records:** these hold the scrubbed `vllm-non-default-args` only, not the server.log text. Identical engine args are expected for same-config repeats, so they cannot show duplication either way.

**Why F1 is ≤ 0.3%.** The cause is the statistic, not duplicates.
- On one host, the repeats agree to 0.1-3%. The median max/min spread is 1.3% for TTFT and 0.3-0.5% for ITL, TPOT and tput.
- The few cross-host pairs differ hugely:
  - m2.5 8k c1, h200-cw@40t vs dgxc: ITL +137%, tput +205%.
  - m2.5 8k c64, cw@40t vs dgxc: TTFT +51%, tput +30%.
  - m2.5 1k c2, cw@40t vs dgxc: TTFT +48%.
- 1.4826·MAD is robust, so it discards those tails. Pooled over the 40 rows:

| metric | sigma (MAD) | 0.674 sigma | RMS of log residual | max spread |
|---|---|---|---|---|
| TTFT | 0.53% | 0.36% | 7.5% | 50% |
| ITL | 0.20% | 0.14% | 10.2% | 137% |
| TPOT | 0.27% | 0.18% | 14.6% | 234% |
| tput/GPU | 0.24% | 0.16% | 13.2% | 205% |

- 4 of the 40 residuals are exact zeros: the median row of each 3-repeat cell. They lower the MAD slightly; excluding them does not change the conclusion.
- **Verdict:** F1 same-host (≤ 0.3%) is a genuine same-host repeatability. It is not a floor for cross-host scoring. Each comparison should use the floor that matches its host key; the cw-partial cells need their own floor (part 4).

## 3. Qwen3.5 vLLM CI: TTFT 16.5 s measured vs 0.3-0.9 s simulated

**It is not a cold start inside the window.** perf-eval @a685abb and vLLM `benchmarks/serve.py` @2ef14f90f01f show:
- The server is healthy before the bench starts: `lib/run.sh:56-57` (`wait_healthy`) and `lib/server.sh:139-170`. torch.compile and CUDA-graph capture finish before /health.
- `vllm bench serve` runs a salted ready check (serve.py:939-970). It then sends 128 salted warm-ups of request 0, concurrently under the `max_concurrency` semaphore (serve.py:982-1017). Only then does `benchmark_start_time` start the clock (serve.py:1117).
- The recipe is `workloads/qwen3_5_h200.yaml`: TP8 + EP, max-num-seqs 256, `num_warmups: 128`, 256 prompts, conc 128, 3 repetitions.
- Each row is the median of the 3 repetitions' values (`lib/aggregate_perf.py:47`, `run_vllm_bench.sh:199-230`). `median_ttft` is `np.median` over the run's requests (serve.py:816).
- **One residual hot-path item:** `VLLM_DEEP_GEMM_WARMUP=skip` makes DeepGEMM JIT on demand in the hot path (envs.py:1764-1783 @2ef14). Qwen3.5-FP8 (block FP8) is the only development CI model that uses DeepGEMM. The 128 warm-ups exercise 8k prefill and decode at M ≤ 128 first, so most JIT lands before the clock. Unquantified, probably small.

**What the data say:**
1. **The measured repetitions got no prefix hits.** Measured tput/GPU (318-334) matches the simulated cold repetition 1: 334 base and 337 hook, error ≈ 1-5% (the rep-1 diagnostic row). The simulated repetitions 2-3 hit 2.0M cached tokens and reach 530-539. If repetitions 2-3 had hit in reality, the median of 3 would be ≈ 530.
   - vLLM @2ef14 does allow prefix caching for hybrid GDN models: `MambaModelConfig.verify_and_update_config` aligns `mamba_block_size` to `block_size` (model_executor/models/config.py:1361-1367). So the hits were possible in principle; capacity, eviction by the 1M warm-up tokens, or align-mode state caching left them out.
   - BLIS gives full hits, so **this is a BLIS caching/scheduling-level miss for hybrid models** (prefix-cache capacity or hybrid hit rule), not step pricing.
   - Compare gpt-oss: measured TTFT 0.15 s and tput 2830 fit the simulated cached repetitions (0.106 s, 2367). So gpt-oss's repetitions do hit, in reality and in BLIS.
   - Kimi (13.4 s vs 11.4 s) and gemma (6.4 s vs 3.5 s): BLIS has no hits for them either, so they are consistent.
2. **A median over 256 requests at conc 128 is a knife-edge statistic.** It falls between the 128-request burst at t0 and the staggered second wave. Simulated rep-1 quantiles:
   - q45 0.91 s, q50 0.92 s, q55 2.13 s, q75 10.68 s;
   - the first wave alone has median 10.6 s (base) and 8.3 s (hook), max 21 s.
   - The measured 16.5 s means at least half of the real requests waited ≥ 16 s. That fits slower real first-wave prefill (about 1.5× the simulated rate) and/or a second wave that also queues.
   - This is a measurement-definition sensitivity plus a possible prefill-rate miss. It is not a cold start.
   - Recommendation: score Qwen3.5 CI on repetition 1 (no hits, as measured) and report TTFT with this sensitivity flag.

## 4. gpt-oss on h200-cw partial nodes (@20t/@40t): TTFT -80..-99%

**Context (HARDWARE.md:40-42):** h200-cw is a Xeon 8562Y+ host with 128 vCPU. From 2026-04-27 the launcher dropped `--exclusive` (commit a2e296d5e), so TP2 and TP4 jobs share a node with other jobs: 20 or 40 torch threads. The server logs carry no lscpu, NUMA or hostname line (HARDWARE.md:106), so contention cannot be measured directly.

Measured gpt-oss TTFT, same configuration, full node vs cw:

| config | full node (dgxc/nb): TTFT, tput/GPU | cw: TTFT, tput/GPU | BLIS base |
|---|---|---|---|
| TP4 1k c16 v0.22 | neighbours c8-c32 on dgxc/nb: ~41-52 ms | **cw@40t: 3210 ms, tput 360 (half)** | 45 ms, 760 |
| TP4 1k c8 v0.21 | c4 nb 40.7 ms | **cw@40t: 224 ms, ITL 5.7 vs 4.0** | 43 ms |
| TP2 8k c32 v0.22 | c16 dgxc 239 ms | **cw@20t: 2752 ms, tput 619 vs 900 sim** | 241 ms |
| TP4 8k c16 | — | v0.20.2 cw@40t: **395 ms, ITL 9.2**; v0.21.0 cw@40t: 152 ms, ITL 5.5 | 151 ms |
| TP1 8k c16 | v0.21 nb: 374 ms | v0.20.2 cw (TP1, no thread line): **1207 ms** | 349 ms |
| TP2 1k c64 / TP2 8k c4 / TP4 8k c8 | 91 / 237 / 166 ms | cw: 70 / 220 / 148 ms (normal) | 78 / 213 / 144 ms |

- **The outliers are intermittent and confined to shared cw nodes:** 5 of the 11 cw cells. The same host class with the same args is normal in other runs; for example, TP4 8k c16 is 395 ms on v0.20.2 and 152 ms on v0.21.0, both cw@40t.
- **What the outliers look like:** TTFT is inflated by up to seconds, throughput is roughly halved, and ITL rises 40-70%. This fits a server whose host side (API server, tokenizer/detokenizer, scheduler thread) is starved, or that shares PCIe/NIC/CPU with a co-tenant. It does not fit a step-pricing error: BLIS-today is within about 10% on the normal cw and full-node cells.
- **Classification:** host contention (host/admission level, measurement condition). Exclude the cw-partial outliers from step-model scoring, or score them under a separate host key with its own floor.
- **Separate hook issue on full nodes too:** the hook's gpt-oss TTFT is -40 to -50% on every 8k cell, for example TP1 8k c4 dgxc: 353 ms measured, 327 base, 167 hook. That is a hook prefill-pricing miss (part 1's scope), independent of host.

**Out of scope, noted:** MiniMax-M3 runs with `stream_interval: 20`, so its ITL is the gap between chunks (about 20× TPOT). BLIS reproduces that (base ITL/TPOT ≈ 20). The hook's M3 ITL error therefore tracks its decode-step (TPOT) error, which is part 5's scope.

---

## 5. DSV4 v0.21 TP8 and MiniMax-M3 TP4: hook step time vs BLIS vs measured (development only)

### Method

- **Hook prices.** The hook-mode run was repeated for 4 cells with a tee wrapper, `/tmp/blis-exp/diag/tee_stepmodel.py`. It forwards the protocol to `step/stepmodel.py` unchanged and logs every `(batch, t)`. The cells' e2e metrics reproduce `hook-dev-r2` exactly.
- **BLIS prices.** A temporary Go test (since deleted) priced every logged batch with BLIS's own `kernelPricer.StepTime` on the cell's scenario. Both sides price the same batches.
- **Op breakdown.** `/tmp/blis-exp/diag/detail.py` rebuilds the StepModel from the logged init line and argv, then runs it with `detail=True`.
- **Measured values.** These are the cells' InferenceX values from `score-dev-r2.json`.
- **No FPM comparison.** FPM rows for DSV4 and MiniMax-M3 are sealed (BRIEF_STEP: only MiniMax-M2.7 0.25.1 may be opened), so no FPM comparison was made.

### DSV4-Pro v0.21.0 TP8 (recipe vllm-0.21.0 + `_arch_deepseek_v4.py`; `cudagraph_mode FULL_DECODE_ONLY`, mnbt 512)

Per-step medians on identical batches:

| batch | hook ms | BLIS ms | measured proxy |
|---|---|---|---|
| decode B1 (ctx 1.8k) | 11.2 | 11.2 | c1 ITL 12.5 |
| decode B64 (ctx 1.4k), 1k/1k c64 | 51.6 | 31.7 | c64 ITL 32.5 |
| decode B56 @ 7.75k | 49.1 | 30.3 | - |
| mixed B56–64 + 450-token chunk (1k/1k c64) | 90 | 204 | - |
| mixed B56 + 456 @ 4k (8k/1k c128, every step) | 95.9 | 209 | c128 ITL 231 |
| prefill chunk 512 @ ctx 0 / 4k / 7.7k | 88 / 94 / 94 | 203 / 208 / 208 | c1 TTFT: 465 ms for 2 chunks (1k), 3301 ms for ~14.5 chunks (8k), about 230 ms per chunk |

**Diagnosis.** There are two opposite errors.

**(a) Mixed and prefill steps are priced at 0.44× BLIS and about 0.4× measured.** In the 8k/1k c128 cell, KV limits the batch to about 56 running requests and every step is mixed. That alone gives the e2e result: tput +141% and latencies −59%.

The prefill step is EAGER (G 88 ms, H 65 ms) and is composed as max(G, H+chain), so all of the eager host issue is hidden under G. Even G+H is 153 ms, below the measured ~230 ms per chunk.

The cost is also nearly flat in context (88 to 94 ms), so the gap is a fixed per-chunk cost the recipe does not price. Without sealed FPM rows I cannot attribute it to a single op. The candidates are:
- serial host issue in eager mode, or CPU-GPU syncs in DSV4 prefill metadata (composition level);
- Marlin MoE at T=512: 31 ms per layer kind, guessed 0.92.

**(b) Decode at B≥8 is priced at 1.5–1.7× BLIS and measured.** The MoE dominates: 2 × 19.2 ms of 51.6 ms at B64, which is about 0.63 ms per MoE layer, against a weight-read roofline of about 0.11 ms (≈243 distinct MXFP4 experts, 2.2 MB per rank each, 4.8 TB/s). The lowering prices the expert weight stream at about 18% of HBM bandwidth.

The suspect is the Marlin MXFP4 W4A16 MoE lowering (`_arch_deepseek_v4.py:416-443`, `PIN._moe_frame(... "vllm_compressedtensorsw4a4mxfp4moe_marlin_marlinexperts_situ_as_silu" ...)`). The recipe itself notes "Marlin MoE lowering (vLLM v0.24/v0.25 structure; mma.sync tiles guessed)" at `_arch_deepseek_v4.py:514`. At v0.21 the backend choice (Marlin on sm90) is cited and looks right; the kernel's cost is what is wrong.

In 1k/1k cells errors (a) and (b) partly cancel: hook TPOT is right while ITL is +59% and TTFT −57%.

### MiniMax-M3-MXFP8 TP4 / TP4+EP (recipe vllm-0.35.0, `layers_minimax_m3`; the measured image is the custom `minimax-m3` tag)

| cell | decode B | hook ms | BLIS ms | measured TPOT |
|---|---|---|---|---|
| TP4+EP 1k/1k c32 | 1 / 8 / 32 | 10.0 / 33.8 / 48.5 | 9.6 / 19.2 / 29.6 | 25.4 (ITL 449 ms per 20-token chunk, so ≈22.5 ms per token) |
| TP4 1k/1k c64 | 1 / 8 / 64 | 7.4 / 28.8 / 53.5 | 8.8 / 18.2 / 39.6 | 34.3 |

Mixed steps run at 0.78–0.88× BLIS, a minor effect. Over the whole run the hook's step time is 1.56× BLIS (TP4+EP c32) and 1.26× BLIS (TP4 c64).

**Op breakdown at B32 (TP4+EP).** `moe` is 42.1 of 48.5 ms (guessed=1), `msa_decode` 1.8, `shared_expert` 1.1. MoE grows from 5.1 ms at B1 to 17.2 at B8 and 42.1 at B32: it scales with the number of distinct experts and is about 3× the BF16 weight-read roofline (≈14 ms at B32 under EP4).

**Suspected recipe errors:**
1. **MXFP8 checkpoint priced as BF16 MoE.** `vllm-0.35.0.py:889-893` prices the MoE as "FlashInfer CuTe-DSL SM90 BF16 cute_dsl_fused_moe_bf16 ... priced with the unquantized Triton fused-MoE lowering" for every MiniMaxM3 checkpoint. The catalog graph `minimax-m3-mxfp8` states `quant_method: mxfp8, weight_dtype: fp8`. At the pin, MXFP8 MoE goes through `vllm/model_executor/layers/fused_moe/oracle/mxfp8.py:18-33,119-160`: the first supported backend by priority, i.e. TRTLLM / DeepGEMM / CuTe-DSL, then MARLIN, ..., TRITON_MXFP8 on sm90. Which of these passes on sm90 is not yet verified. In every case the weights are 1 byte, not 2, and the kernel is not the unquantized Triton one. This error alone is worth about 2× on the MoE weight stream.
2. **Triton fused-MoE lowering overprices memory-bound decode.** It runs about 3× the roofline even at BF16; the same pattern appears in the DSV4 Marlin lowering.
3. **Stated capture size ignored.** `max_cudagraph_capture_size` (32 in the c32 cell) is not read by `resolve` (`vllm-0.35.0.py:126-146`), which uses `max_capture = min(mns*q*2, 512)`. The cfg summary shows 512. Steps with B above the stated size are priced as FULL graphs. This has no effect at c32, but in c64 cells it understates cost, the opposite direction to the error above.

### Attribution summary

- **DSV4 8k c128 tput +141%:** step pricing of the mixed/prefill step. It is about 0.4× measured; BLIS prices it close to measured (≈0.9×). The missing part is a fixed per-chunk cost, either eager host/sync (composition) or the prefill MoE.
- **DSV4 decode ITL:** step pricing, the Marlin MoE decode lowering at 1.6×.
- **MiniMax-M3 TP4 ITL +80..116%:** step pricing, the MoE (dtype and kernel choice, recipe error 1, plus lowering efficiency).
- None of these is BLIS scheduling or a measurement definition: on identical batches, BLIS's own prices match measured within about 10%.
- The MiniMax-M3 measured ITL is a 20-token chunk gap (`stream_interval: 20`); compare TPOT, not ITL, to step times.

---

