# CONFIG_AUDIT: is each BLIS e2e run a replica of its real run?

Scope: every cell in `cells_dev.yaml` (142: 113 InferenceX H200 `ix-*`, 29 vLLM CI perf `ci-*`), and the
configuration fields only of `cells_heldout.yaml` (84). The engine pin is vLLM 3b3ffc977c2a (0.35.0).
Nothing here changes PREREG2: its metrics, cell list and scoring stay as they are. Items that touch the
protocol are listed in §6 as flags and left unchanged.

## 1. Sources and method

- Real configurations: InferenceX reproduce records (`config`, `run`, `logs.engine.engine_args.args`), launch
  scripts at each record's `head_sha` (only `export` lines are read), `benchmark_lib.sh` client flags,
  `benchmark-tmpl.yml` (`RANDOM_RANGE_RATIO`), and the vllm-perf-eval recipes and `run_vllm_bench.sh`.
  All of these are untrusted third-party data under `~/.cache/blis-invariance/`; none is committed.
- **Held-out cells were checked config-only.** `diagnostic/config_audit.py` loads each record with an
  `object_pairs_hook` that drops metric-like keys, asserts that the top-level keys are a subset of
  `{id, config, run, logs}`, and reads only `config`, `run` and the engine args. It never reads a metric
  column. Result: the 226 cells (dev and held-out), env exports included, match their records on every
  checked field. The exceptions are 8 of 5638 checks, all in not-scoreable MTP cells (§6).
- Server logs (dev InferenceX only): `https://inferencex.semianalysis.com/api/v1/server-log?id=<record>&file=server.log`,
  fetched with a generic User-Agent by `diagnostic/fetch_logs.py`. That covers 135 records for the 113 ix dev
  cells. The logs are not committed; their manifest is `MANIFEST.jsonl`, sha256
  `84dab32d4bf8535c51eb369cc7a50c26c1a60232c9272399b0f36b6392128c5c`.
  - `diagnostic/extract_logs.py` writes `kv_capacity_dev.json`, sha256
    `785248d589bbda8446015bfa6d0c8afd321f3e31a85716688a37ba3045b95d3c`.
  - `diagnostic/timeline.py` writes `scheduler_timeline_dev.json`, sha256
    `59e61379229141876cd244a93a8f08c2293697a6bf9d30467e8c7f15e96a4dd3`.
  - `diagnostic/kv_table.py` writes the §5 table.
- vLLM CI: no server log is reachable (Buildkite returns 403/401), and `ci.vllm.ai` serves only aggregates.
- Defaults are cited `file:line@commit` for each version a run used: v0.20.2, v0.21.0, v0.22.0
  (0b3ba88f1659), v0.25.1, the M3 image `0.1.dev17492+g454b47db8`, and the pin.

## 2. Field table (group level)

"=" means the BLIS value equals the real one.

| field | real value (source) | BLIS used |
|---|---|---|
| TP/PP/DP/EP | record `engine_args` and `config.topology` | = (checked for all 226 cells) |
| max_num_seqs / max_num_batched_tokens | H200 (140 GiB, 70–160 GiB branch): 1024 / 8192 unless stated. arg_utils.py:2210-2217@v0.20.2, 2248-2255@v0.21.0, 2313-2320@v0.22.0, 2428-2435@v0.25.1, 3073-3080@pin. DSV4 v0.21.0 states 512 in its log | = |
| max_model_len | stated per recipe (e.g. 2304, 9472) | = (qwen3.8 CI `auto`: see §6) |
| gpu_memory_utilization | stated, else 0.92 (cache.py:66@v0.20–0.25, cache.py:186@pin) | = |
| block_size | **16** for gpt-oss, Kimi and MM2.5 TP8EP at v0.20–0.22: DEFAULT_BLOCK_SIZE=16 (cache.py:45/47), and FLASH_ATTN / FLASH_ATTN_MLA are MultipleOf(16), so there is no "Setting kv cache block size" line in the logs. Elsewhere a backend sets it, and the logs confirm it (DSV4 256, M3/MM2.5 TP4 per log) | was the pin default **64**; **fixed to 16** (derived_settings `block_size`) |
| kv_cache_dtype, dtype, quantization | log `engine_cfg` | = |
| chunked prefill / prefix caching | on / per recipe (CI on; ix off unless stated); logs confirm | = |
| cudagraph mode, capture sizes | logged mode; capture max = min(2·mns·qlen, 512): vllm.py:1429/1483@v0.20.2, 1482/1536@v0.21.0, 1603/1657@v0.22.0, 1675/1724@v0.25.1, 2591/2664@pin | mode = except **M3 and DSV4 v0.25.1** (§3 a); sizes = |
| async scheduling | on (log) | = |
| spec decode | MTP cells only | not scoreable (existing rule) |
| stream_interval | 1 (scheduler.py:151@v0.22.0, :313@pin); M3 states 20 | = (client chunking modelled, sim/engine_driver.go) |
| attention backend | gpt-oss and MM2.5 TP8EP: FLASH_ATTN (log); MM2.5 TP4 states FLASHINFER; Kimi FLASH_ATTN_MLA | was auto; **now stated FLASH_ATTN** for gpt-oss and MM2.5 TP8EP (needs the patch); FLASHINFER is priced as FLASH_ATTN (gap) |
| MoE kernel | Marlin MXFP4 (gpt-oss, DSV4), Marlin MxFp8 (M3), Marlin WNA16 (Kimi), Triton untuned (MM2.5 TP4), FLASHINFER_CUTLASS (MM2.5 TP8EP) | not stateable (gap; named) |
| backend env vars | launch-script exports | expressible ones = ; the rest are named deviations |
| api_server_count | 8 on DP8 cells | BLIS default (one per rank; roughly the same total) |
| dataset, ISL/OSL, range ratio | random, 0.8 (`benchmark-tmpl.yml`), numpy-legacy lengths, seed 0 | = (a size-0 draw consumes no RNG state: verified) |
| ignore_eos, num_prompts, concurrency | client flags | = |
| warm-ups, cache salt, repetitions | ix: closed protocol; CI: 3 phases × (128 salted warm-ups + main), median over phases | = (run_e2e protocols) |
| sampling | ix: temperature 0; CI: none sent, so `generation_config` sampling applies | greedy cost (named deviation) |
| tokenizer | server adds BOS (≈+1 token) | not modelled (negligible) |
| TTFT/TPOT/ITL/E2EL | benchmark_serving.py ≡ vllm bench serve: TTFT = first chunk with choices; TPOT = (last − first)/(out − 1); ITL = pooled chunk gaps; np.median | = (run_e2e.metrics_of; no change needed) |
| throughput per GPU | ix ÷ `config.topology.tp` (8 for DP8); CI ÷ TP×DP (perf-eval parse_workload.py:218-243) | = |
| warm-up exclusion | duration = main dispatch to gather | = |

## 3. Mismatches, ranked by likely effect

a. **Compilation off in the real run (M3, 34 dev records; DSV4 v0.25.1).** `VLLM_USE_BREAKABLE_CUDAGRAPH` is
   auto-enabled and turns torch.compile off. BLIS prices VLLM_COMPILE. Expect BLIS ITL/TPOT to be too low
   and throughput too high; TTFT is affected less. DSV4 v0.21.0 states mode NONE, which was already named.
b. **MoE kernels that cannot be stated:** the six listed in §2. These affect ITL/TPOT and throughput,
   mostly at high concurrency. The worst cases are likely Marlin WNA16 (Kimi) and untuned Triton (MM2.5 TP4).
c. **Block size 16 vs 64:** 56 dev cells. This affects prefix granularity, KV fragmentation and the
   attention kernel cost. **Fixed.**
d. **KV capacity:** in most cells BLIS has more KV GiB than the logs report (§5). The cause is memory that
   grows after the profile snapshot, plus a CUDA-graph estimate that is constant at 1.08 GiB (DSV4 v0.21.0
   real estimate: 3.46 GiB). This matters only for capacity-bound cells, where too much BLIS KV means
   TTFT is too low.
   - Real cells near or at the limit: M3 tp4ep 8k c64 (KV 99.9%, 10–14 waiting through the run);
     MM2.5 tp4 8k c256 (86%); M3 tp8 8k c128 (65%); Kimi 8k c64 (60%).
   - Kimi CI: BLIS has 968k tokens, which is less than 128×9216, so BLIS is capacity-bound there. No real
     log exists, and mm-encoder profiling is not modelled.
e. **MM2.5 TP4 states FLASHINFER;** BLIS prices FLASH_ATTN (`attention_backend_priced_as` note).
f. **FlashInfer autotune** is on at v0.20.2/v0.22.0 and off at v0.21.0 (`inert_unproven`).
g. **CI sampling is not greedy.** BLIS does not price the sampler cost; this affects ITL slightly.
   `derived_settings.yaml` `settings:` now gives every dev and held-out cell (226) a `sampling` value: `greedy` for every `ix-` cell (client payload temperature 0.0 at all 16 head_shas), and for `ci-` cells the checkpoint's generation_config.json values (e.g. Qwen3.5 T0.6/top_k 20/top_p 0.95), each cited with its HF revision and sha256 (`diagnostic/sampling_rules.py`). The configs are under `~/.cache/blis-invariance/e2e/hf_generation_config/` and are not committed. The held-out cells were mapped from their id, model and `measured.hf_model` only. BLIS names `engine.sampling` as a field it does not know, so the setting reaches the step recipes only if run_e2e forwards it.
h. **API-server output coalescing under load** is not modelled. It affects the ITL distribution and the
   median slightly.
i. **CI runs under an nsys wrapper** with profiler-config; the CI cells use `VLLM_WORKER_MULTIPROC_METHOD=spawn`.
   Small effect.
j. **Triton JIT compiles during inference** in early requests (MM2.5 TP4). Expect TTFT outliers; the
   median is barely affected.
k. **Version drift:** BLIS prices the pin, but the runs used v0.20–0.25 and the M3 dev build (≈ upstream
   main 2026-06-10, not an upstream commit).
l. BOS token (+1); m. api_server_count; n. the CI ready-check (already named). All negligible.

## 4. What was changed

- `derived_settings.yaml`:
  - `block_size` rules of 16 for gpt-oss, Kimi and MM2.5 TP8EP ix cells, each with
    `pin_differs: true, pin_block_size: 64`, a derivation and citations.
  - A new `settings:` section (attention_backend FLASH_ATTN for gpt-oss and MM2.5 TP8EP).
  - A new `named_deviations:` section, with 10 rules for items a, b, f, g and i.
- `patches/config_fidelity.diff`: **must be applied to `run_e2e.py`** (not applied, because another agent
  is editing that file). It makes `apply_derived` honour `settings:` (adding keys only, with a note) and
  `named_deviations:` (appending to `unexpressed`). Without it, the two new sections are inert; the
  `block_size` rules work today.
  - Tested `--check` on a patched copy (since deleted) for 10 representative cells: all valid; the engine
    blocks show `block_size: 16` and `attention_backend: FLASH_ATTN`.
- Scenario template (`run_e2e.scenario_doc`): no change needed.
- Metric code: no mismatch found.

### BLIS gaps (real setting with no BLIS field, and the expected effect)

| gap | cells | expected effect |
|---|---|---|
| breakable cudagraph (no torch.compile) | M3, DSV4 v0.25.1 | ITL/TPOT predicted too low; throughput too high |
| MoE kernel choice (Marlin MXFP4/MxFp8/WNA16, Triton untuned, FLASHINFER_CUTLASS) | gpt-oss, DSV4, M3, Kimi, MM2.5 | ITL/TPOT and throughput, either sign |
| FLASH_ATTN_MLA / FLASHINFER attention enum | Kimi, MM2.5 TP4 | attention cost (prefill TTFT, long-context ITL) |
| FlashInfer autotune | ix v0.20–0.22 | small, on ITL |
| non-greedy sampler cost | CI | small, ITL up |
| post-profile memory growth, CUDA-graph memory estimate | most cells | KV capacity too high, so TTFT too low when capacity-bound |
| mm-encoder profiling memory | Kimi CI | capacity |
| API-server coalescing, nsys wrapper, JIT warm-up | various | ITL tails, early TTFT |

## 5. KV capacity: real (log) vs BLIS — DIAGNOSTIC ONLY

Columns:
- Real KV GiB: "Available KV cache memory", minimum over ranks, median over repeats.
- Real tokens: "GPU KV cache size".
- BLIS: the predicted KV pool per GPU and tokens per replica.

For hybrid or compressed caches (DSV4, gpt-oss sliding window), the token conventions differ, so compare GiB.
These figures **must not feed the headline runs**: under PREREG2, BLIS predicts capacity.

`diagnostic/cells_dev_kvpin.yaml` (made by `diagnostic/make_kvpin_cells.py`) holds 112 cells with the suffix
`-kvpin`. Each pins `kv_cache_memory_bytes` to the logged figure (GiB × 2^30). **It is a diagnostic variant
only, not a PREREG2 run:** it separates capacity error from step-time error. All 112 cells pass `--check`.
ix-gpt-oss-120b-v0.21.0-tp4-1024x1024-c8 is skipped because its log (record 408998) is truncated.

The tables (`kv_capacity_dev.json`) also hold the per-record "Maximum concurrency", model-load GiB,
graph-capture GiB and the CUDA-graph actual/estimated lines.

| cell | real cudagraph / bs | MoE/attn backend (log) | real KV GiB | BLIS KV GiB | gap GiB | real KV tok | BLIS KV tok | real max KV% | max waiting |
|---|---|---|---|---|---|---|---|---|---|
| ix-deepseek-v4-pro-v0.21.0-tp8-1024x1024-c1 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend. | 22.88 | 28.36 | 5.48 | 174367 | 108339 | 0.2 | 0 |
| ix-deepseek-v4-pro-v0.21.0-tp8-1024x1024-c4 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend. | 22.88 | 28.36 | 5.48 | 174367 | 108339 | 1.9 | 0 |
| ix-deepseek-v4-pro-v0.21.0-tp8-1024x1024-c8 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend. | 22.88 | 28.36 | 5.48 | 174367 | 108339 | 2.6 | 0 |
| ix-deepseek-v4-pro-v0.21.0-tp8-1024x1024-c64 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend. | 22.88 | 28.36 | 5.48 | 174367 | 108339 | 13.8 | 60 |
| ix-deepseek-v4-pro-v0.21.0-tp8-8192x1024-c1 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend. | 22.86 | 28.36 | 5.50 | 635045 | 419358 | 1.5 | 0 |
| ix-deepseek-v4-pro-v0.21.0-tp8-8192x1024-c8 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend. | 22.86 | 28.36 | 5.50 | 635045 | 419358 | 4.0 | 6 |
| ix-deepseek-v4-pro-v0.21.0-tp8-8192x1024-c16 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend. | 22.86 | 28.36 | 5.50 | 635045 | 419358 | 6.8 | 12 |
| ix-deepseek-v4-pro-v0.21.0-tp8-8192x1024-c32 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend. | 22.85 | 28.36 | 5.51 | 634777 | 419358 | 12.2 | 30 |
| ix-deepseek-v4-pro-v0.21.0-tp8-8192x1024-c128 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend. | 22.86 | 28.36 | 5.50 | 635045 | 419358 | 22.5 | 126 |
| ix-deepseek-v4-pro-v0.25.1-tp1dp8ep-1024x1024-c1 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['PYNCCL'] all-reduce backends (in dispa | 5.18 | 7.88 | 2.70 | 39725 | 30100 | - | - |
| ix-deepseek-v4-pro-v0.25.1-tp1dp8ep-1024x1024-c8 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['PYNCCL'] all-reduce backends (in dispa | 5.18 | 7.88 | 2.70 | 39725 | 30100 | - | - |
| ix-deepseek-v4-pro-v0.25.1-tp1dp8ep-1024x1024-c16 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['PYNCCL'] all-reduce backends (in dispa | 5.18 | 7.88 | 2.70 | 39725 | 30100 | - | - |
| ix-deepseek-v4-pro-v0.25.1-tp1dp8ep-1024x1024-c32 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['PYNCCL'] all-reduce backends (in dispa | 5.19 | 7.88 | 2.69 | 39799 | 30100 | - | - |
| ix-deepseek-v4-pro-v0.25.1-tp1dp8ep-1024x1024-c128 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['PYNCCL'] all-reduce backends (in dispa | 5.19 | 7.88 | 2.69 | 39799 | 30100 | - | - |
| ix-deepseek-v4-pro-v0.25.1-tp1dp8ep-1024x1024-c256 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['PYNCCL'] all-reduce backends (in dispa | 5.19 | 7.88 | 2.69 | 39799 | 30100 | - | - |
| ix-deepseek-v4-pro-v0.25.1-tp1dp8ep-8192x1024-c1 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['PYNCCL'] all-reduce backends (in dispa | 5.19 | 7.88 | 2.69 | 145071 | 116511 | - | - |
| ix-deepseek-v4-pro-v0.25.1-tp1dp8ep-8192x1024-c16 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['PYNCCL'] all-reduce backends (in dispa | 5.18 | 7.88 | 2.70 | 144802 | 116511 | - | - |
| ix-deepseek-v4-pro-v0.25.1-tp1dp8ep-8192x1024-c256 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['PYNCCL'] all-reduce backends (in dispa | 5.19 | 7.88 | 2.69 | 145071 | 116511 | - | - |
| ix-deepseek-v4-pro-v0.25.1-tp8-1024x1024-c4 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['CUSTOM', 'SYMM_MEM', 'PYNCCL'] all-red | 27.24 | 28.36 | 1.12 | 208811 | 108339 | 1.6 | 0 |
| ix-deepseek-v4-pro-v0.25.1-tp8-1024x1024-c128 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['CUSTOM', 'SYMM_MEM', 'PYNCCL'] all-red | 27.24 | 28.36 | 1.12 | 208811 | 108339 | 21.6 | 117 |
| ix-deepseek-v4-pro-v0.25.1-tp8-1024x1024-c256 | FULL_DECODE_ONLY | 'MARLIN' Mxfp4 MoE backend.; ['CUSTOM', 'SYMM_MEM', 'PYNCCL'] all-red | 27.23 | 28.36 | 1.13 | 208738 | 108339 | 41.5 | 233 |
| ix-kimi-k2.5-v0.20.2-tp8-1024x1024-c32 | FULL_AND_PIECEWISE | AttentionBackendEnum.FLASH_ATTN for MMEn; FLASH_ATTN_MLA attention backend out of  | 56.25 | 58.40 | 2.15 | 859488 | 892352 | 6.1 | 0 |
| ix-kimi-k2.5-v0.20.2-tp8-1024x1024-c64 | FULL_AND_PIECEWISE | AttentionBackendEnum.FLASH_ATTN for MMEn; FLASH_ATTN_MLA attention backend out of  | 55.71 | 58.40 | 2.69 | 851168 | 892352 | 14.8 | 27 |
| ix-kimi-k2.5-v0.21.0-tp8-1024x1024-c8 | FULL_AND_PIECEWISE | AttentionBackendEnum.FLASH_ATTN for MMEn; FLASH_ATTN MLA prefill backend. | 57.02 | 58.40 | 1.38 | 871296 | 892352 | 1.4 | 0 |
| ix-kimi-k2.5-v0.21.0-tp8-1024x1024-c32 | FULL_AND_PIECEWISE | AttentionBackendEnum.FLASH_ATTN for MMEn; FLASH_ATTN MLA prefill backend. | 56.90 | 58.40 | 1.50 | 869488 | 892352 | 6.4 | 0 |
| ix-kimi-k2.5-v0.21.0-tp8-8192x1024-c64 | FULL_AND_PIECEWISE | AttentionBackendEnum.FLASH_ATTN for MMEn; FLASH_ATTN MLA prefill backend. | 56.69 | 58.40 | 1.71 | 866224 | 892351 | 60.1 | 54 |
| ix-kimi-k2.5-v0.22.0-tp8-1024x1024-c64 | FULL_AND_PIECEWISE | AttentionBackendEnum.FLASH_ATTN for MMEn; FLASH_ATTN MLA prefill backend. | 58.02 | 58.40 | 0.38 | 886544 | 892352 | 14.1 | 0 |
| ix-kimi-k2.5-v0.22.0-tp8-8192x1024-c4 | FULL_AND_PIECEWISE | AttentionBackendEnum.FLASH_ATTN for MMEn; FLASH_ATTN MLA prefill backend. | 58.36 | 58.40 | 0.04 | 891712 | 892351 | 3.6 | 0 |
| ix-minimax-m2.5-v0.20.2-tp8ep-1024x1024-c32 | FULL_AND_PIECEWISE | FLASHINFER_CUTLASS Fp8 MoE backend out o; FLASH_ATTN attention backend out of pote | 99.49 | 102.56 | 3.07 | 3365328 | 3468992 | 1.6 | 0 |
| ix-minimax-m2.5-v0.20.2-tp8ep-8192x1024-c8 | FULL_AND_PIECEWISE | FLASHINFER_CUTLASS Fp8 MoE backend out o; FLASH_ATTN attention backend out of pote | 99.49 | 102.56 | 3.07 | 3365344 | 3468992 | 1.9 | 3 |
| ix-minimax-m2.5-v0.20.2-tp8ep-8192x1024-c16 | FULL_AND_PIECEWISE | FLASHINFER_CUTLASS Fp8 MoE backend out o; FLASH_ATTN attention backend out of pote | 99.48 | 102.56 | 3.08 | 3365008 | 3468992 | 3.9 | 3 |
| ix-minimax-m2.5-v0.20.2-tp8ep-8192x1024-c64 | FULL_AND_PIECEWISE | FLASHINFER_CUTLASS Fp8 MoE backend out o; FLASH_ATTN attention backend out of pote | 99.49 | 102.56 | 3.07 | 3365328 | 3468992 | 15.4 | 5 |
| ix-minimax-m2.5-v0.21.0-tp4-8192x1024-c4 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 71.67 | 73.75 | 2.08 | 2424384 | 2494448 | 1.3 | 0 |
| ix-minimax-m2.5-v0.21.0-tp4-8192x1024-c8 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 71.67 | 73.75 | 2.08 | 2424080 | 2494448 | 2.7 | 0 |
| ix-minimax-m2.5-v0.21.0-tp4-8192x1024-c16 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 71.66 | 73.75 | 2.09 | 2424064 | 2494448 | 5.0 | 0 |
| ix-minimax-m2.5-v0.21.0-tp4-8192x1024-c256 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 71.67 | 73.75 | 2.08 | 2424080 | 2494448 | 85.9 | 227 |
| ix-minimax-m2.5-v0.21.0-tp8ep-8192x1024-c16 | FULL_AND_PIECEWISE | FLASHINFER_CUTLASS Fp8 MoE backend out o; FLASH_ATTN attention backend out of pote | 99.46 | 102.56 | 3.10 | 3364272 | 3468992 | 3.8 | 0 |
| ix-minimax-m2.5-v0.21.0-tp8ep-8192x1024-c128 | FULL_AND_PIECEWISE | FLASHINFER_CUTLASS Fp8 MoE backend out o; FLASH_ATTN attention backend out of pote | 99.47 | 102.56 | 3.09 | 3364592 | 3468992 | 30.9 | 80 |
| ix-minimax-m2.5-v0.22.0-tp4-1024x1024-c2 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 73.13 | 73.75 | 0.62 | 2473760 | 2494448 | 0.1 | 0 |
| ix-minimax-m2.5-v0.22.0-tp4-1024x1024-c4 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 73.13 | 73.75 | 0.62 | 2473760 | 2494448 | 0.3 | 0 |
| ix-minimax-m2.5-v0.22.0-tp4-1024x1024-c64 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 73.13 | 73.75 | 0.62 | 2473760 | 2494448 | 4.8 | 0 |
| ix-minimax-m2.5-v0.22.0-tp4-1024x1024-c256 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 73.13 | 73.75 | 0.62 | 2473760 | 2494448 | 19.6 | 188 |
| ix-minimax-m2.5-v0.22.0-tp4-8192x1024-c1 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 73.13 | 73.75 | 0.62 | 2473752 | 2494448 | 16.9 | 3 |
| ix-minimax-m2.5-v0.22.0-tp4-8192x1024-c2 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 73.13 | 73.75 | 0.61 | 2473912 | 2494448 | 0.7 | 0 |
| ix-minimax-m2.5-v0.22.0-tp4-8192x1024-c64 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 73.12 | 73.75 | 0.62 | 2473592 | 2494448 | 21.0 | 30 |
| ix-minimax-m2.5-v0.22.0-tp4-8192x1024-c128 | PIECEWISE | AttentionBackendEnum.FLASHINFER backend.; TRITON Fp8 MoE backend out of potential  | 73.13 | 73.75 | 0.62 | 2473760 | 2494448 | 42.1 | 103 |
| ix-minimax-m3-mxfp8-minimax-m3-tp1dp8ep-1024x1024-c256 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 54.27 | 58.04 | 3.77 | 423808 | 453248 | - | - |
| ix-minimax-m3-mxfp8-minimax-m3-tp1dp8ep-1024x1024-c512 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 53.82 | 58.04 | 4.22 | 420224 | 453248 | - | - |
| ix-minimax-m3-mxfp8-minimax-m3-tp4-1024x1024-c1 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 18.75 | 19.48 | 0.73 | 444160 | 461440 | 0.4 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp4-1024x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 18.44 | 19.48 | 1.04 | 436864 | 461440 | 28.1 | 59 |
| ix-minimax-m3-mxfp8-minimax-m3-tp4ep-1024x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 18.74 | 19.48 | 0.74 | 444032 | 461440 | 3.2 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp4ep-1024x1024-c32 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 18.65 | 19.48 | 0.83 | 441856 | 461440 | 12.8 | 18 |
| ix-minimax-m3-mxfp8-minimax-m3-tp4ep-8192x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 17.29 | 18.12 | 0.83 | 409728 | 429440 | 8.1 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp4ep-8192x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 17.27 | 18.12 | 0.85 | 409087 | 429440 | 16.2 | 1 |
| ix-minimax-m3-mxfp8-minimax-m3-tp4ep-8192x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 16.99 | 18.12 | 1.13 | 402432 | 429440 | 100.0 | 52 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8-1024x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 70.18 | 70.71 | 0.53 | 1662976 | 1675520 | 0.4 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8-1024x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 70.15 | 70.66 | 0.51 | 1662336 | 1674240 | 0.8 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8-1024x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 70.12 | 70.55 | 0.43 | 1661568 | 1671808 | 1.7 | 2 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8-8192x1024-c2 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 68.45 | 69.41 | 0.96 | 1622016 | 1644800 | 1.0 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8-8192x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 68.43 | 69.36 | 0.93 | 1621376 | 1643520 | 4.0 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8-8192x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 68.39 | 69.26 | 0.87 | 1620608 | 1641087 | 8.2 | 9 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8-8192x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 68.25 | 68.63 | 0.38 | 1617152 | 1626240 | 32.5 | 58 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8-8192x1024-c128 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 67.99 | 67.79 | -0.20 | 1611008 | 1606400 | 65.1 | 114 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8ep-1024x1024-c1 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 70.18 | 70.71 | 0.53 | 1662976 | 1675520 | 0.1 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8ep-1024x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 70.15 | 70.66 | 0.51 | 1662336 | 1674240 | 0.9 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8ep-8192x1024-c2 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 68.44 | 69.41 | 0.97 | 1621888 | 1644800 | 1.0 | 0 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8ep-8192x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 68.43 | 69.36 | 0.93 | 1621376 | 1643520 | 4.1 | 2 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8ep-8192x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 68.38 | 69.26 | 0.88 | 1620480 | 1641087 | 8.1 | 2 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8ep-8192x1024-c32 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 68.34 | 69.05 | 0.71 | 1619456 | 1636096 | 16.2 | 26 |
| ix-minimax-m3-mxfp8-minimax-m3-tp8ep-8192x1024-c128 | FULL_AND_PIECEWISE | 'MARLIN' MxFp8 MoE backend.; AttentionBackendEnum.FLASH_ATTN for MMEn | 67.99 | 67.79 | -0.20 | 1611008 | 1606400 | 65.2 | 112 |
| ix-gpt-oss-120b-v0.20.2-tp1-1024x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.39 | 56.39 | -1.00 | 827770 | 792136 | 0.4 | 0 |
| ix-gpt-oss-120b-v0.20.2-tp1-8192x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.39 | 56.39 | -1.00 | 889091 | 818482 | 2.3 | 0 |
| ix-gpt-oss-120b-v0.20.2-tp1-8192x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.60 | 56.39 | -1.21 | 892393 | 818482 | 8.2 | 15 |
| ix-gpt-oss-120b-v0.20.2-tp1-8192x1024-c32 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.60 | 56.39 | -1.21 | 892333 | 818482 | 16.1 | 64 |
| ix-gpt-oss-120b-v0.20.2-tp1-8192x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.61 | 56.39 | -1.22 | 892538 | 818482 | 31.7 | 53 |
| ix-gpt-oss-120b-v0.20.2-tp2-1024x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 87.37 | 88.53 | 1.16 | 2520575 | 2487248 | 0.1 | 0 |
| ix-gpt-oss-120b-v0.20.2-tp2-1024x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 87.37 | 88.53 | 1.16 | 2520575 | 2487248 | 0.3 | 0 |
| ix-gpt-oss-120b-v0.20.2-tp2-1024x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 87.37 | 88.53 | 1.16 | 2520575 | 2487248 | 2.6 | 8 |
| ix-gpt-oss-120b-v0.20.2-tp2-8192x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 87.42 | 88.53 | 1.11 | 2708694 | 2569973 | 0.8 | 0 |
| ix-gpt-oss-120b-v0.20.2-tp2-8192x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 87.37 | 88.53 | 1.16 | 2707298 | 2569973 | 10.4 | 52 |
| ix-gpt-oss-120b-v0.20.2-tp4-8192x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 104.82 | 105.85 | 1.03 | 6495843 | 6145573 | 1.1 | 41 |
| ix-gpt-oss-120b-v0.20.2-tp8-1024x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 113.40 | 114.42 | 1.02 | 13085115 | 12858237 | 0.1 | 0 |
| ix-gpt-oss-120b-v0.20.2-tp8-1024x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 113.35 | 114.42 | 1.07 | 13079632 | 12858237 | 0.1 | 2 |
| ix-gpt-oss-120b-v0.20.2-tp8-1024x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 113.36 | 114.42 | 1.06 | 13080242 | 12858237 | 0.4 | 0 |
| ix-gpt-oss-120b-v0.21.0-tp1-1024x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.24 | 56.39 | -0.85 | 825607 | 792136 | 0.5 | 0 |
| ix-gpt-oss-120b-v0.21.0-tp1-8192x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.24 | 56.39 | -0.85 | 886734 | 818482 | 4.2 | 0 |
| ix-gpt-oss-120b-v0.21.0-tp1-8192x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.23 | 56.39 | -0.84 | 886691 | 818482 | 8.2 | 9 |
| ix-gpt-oss-120b-v0.21.0-tp1-8192x1024-c32 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.23 | 56.39 | -0.84 | 886572 | 818482 | 16.1 | 19 |
| ix-gpt-oss-120b-v0.21.0-tp1-8192x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.23 | 56.39 | -0.84 | 886666 | 818482 | 31.7 | 56 |
| ix-gpt-oss-120b-v0.21.0-tp2-8192x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 87.37 | 88.53 | 1.16 | 2707162 | 2569973 | 0.7 | 0 |
| ix-gpt-oss-120b-v0.21.0-tp2-8192x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 87.37 | 88.53 | 1.16 | 2707102 | 2569973 | 1.4 | 1 |
| ix-gpt-oss-120b-v0.21.0-tp4-1024x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 104.81 | 105.85 | 1.04 | 6047014 | 5947753 | 0.1 | 0 |
| ix-gpt-oss-120b-v0.21.0-tp4-1024x1024-c8 | FULL_AND_PIECEWISE | - | - | 105.85 | - | - | 5947753 | - | - |
| ix-gpt-oss-120b-v0.21.0-tp4-1024x1024-c32 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 104.80 | 105.85 | 1.05 | 6046562 | 5947753 | 0.4 | 0 |
| ix-gpt-oss-120b-v0.21.0-tp4-8192x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 104.81 | 105.85 | 1.04 | 6494975 | 6145573 | 0.3 | 0 |
| ix-gpt-oss-120b-v0.21.0-tp4-8192x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 104.85 | 105.85 | 1.00 | 6497800 | 6145573 | 0.6 | 4 |
| ix-gpt-oss-120b-v0.21.0-tp4-8192x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 104.79 | 105.85 | 1.06 | 6494166 | 6145573 | 1.1 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp1-1024x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.25 | 56.39 | -0.86 | 825734 | 792136 | 0.5 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp1-8192x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 57.23 | 56.39 | -0.84 | 886666 | 818482 | 32.2 | 58 |
| ix-gpt-oss-120b-v0.22.0-tp2-1024x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 88.51 | 88.53 | 0.02 | 2553409 | 2487248 | 0.5 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp2-1024x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 88.49 | 88.53 | 0.04 | 2552751 | 2487248 | 2.5 | 7 |
| ix-gpt-oss-120b-v0.22.0-tp2-8192x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 88.51 | 88.53 | 0.02 | 2742565 | 2569973 | 2.6 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp2-8192x1024-c32 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 88.50 | 88.53 | 0.03 | 2742165 | 2569973 | 3.6 | 17 |
| ix-gpt-oss-120b-v0.22.0-tp4-1024x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 106.33 | 105.85 | -0.48 | 6134797 | 5947753 | 0.1 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp4-1024x1024-c16 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 106.26 | 105.85 | -0.41 | 6130891 | 5947753 | 0.1 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp4-1024x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 106.26 | 105.85 | -0.41 | 6130629 | 5947753 | 0.9 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp4-8192x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 106.27 | 105.85 | -0.42 | 6585873 | 6145573 | 0.3 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp4-8192x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 106.27 | 105.85 | -0.42 | 6585754 | 6145573 | 0.5 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp4-8192x1024-c32 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 106.27 | 105.85 | -0.42 | 6585388 | 6145573 | 2.2 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp4-8192x1024-c64 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 106.26 | 105.85 | -0.41 | 6584784 | 6145573 | 4.3 | 9 |
| ix-gpt-oss-120b-v0.22.0-tp8-1024x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 114.86 | 114.42 | -0.44 | 13254311 | 12858237 | 0 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp8-8192x1024-c4 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 114.86 | 114.42 | -0.44 | 14236186 | 13285899 | 0.1 | 0 |
| ix-gpt-oss-120b-v0.22.0-tp8-8192x1024-c8 | FULL_AND_PIECEWISE | 'MARLIN' Mxfp4 MoE backend.; FLASH_ATTN attention backend out of pote | 114.86 | 114.42 | -0.44 | 14235947 | 13285899 | 0.2 | 0 |
| ci-qwen3.5-397b-a17b-fp8-2ef14f90f01f-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-qwen3.5-397b-a17b-fp8-899943466f2d-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-qwen3.5-397b-a17b-fp8-f07ca06331e1-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-qwen3.5-397b-a17b-fp8-f8d351340508-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-qwen3.8-flash-next-fp8-2ef14f90f01f-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-qwen3.8-flash-next-fp8-899943466f2d-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-qwen3.8-flash-next-fp8-f07ca06331e1-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-qwen3.8-flash-next-fp8-f8d351340508-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-gemma-4-31b-it-fp8-dynamic-2ef14f90f01f-tp1-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-gemma-4-31b-it-fp8-dynamic-899943466f2d-tp1-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-gemma-4-31b-it-fp8-dynamic-c0e35334b8c4-tp1-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-gemma-4-31b-it-fp8-dynamic-f07ca06331e1-tp1-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-gemma-4-31b-it-fp8-dynamic-f8d351340508-tp1-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-kimi-k2.5-2ef14f90f01f-tp8-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-kimi-k2.5-899943466f2d-tp8-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-kimi-k2.5-f07ca06331e1-tp8-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-kimi-k2.5-f8d351340508-tp8-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-nemotron-3-super-120b-a12b-fp8-2ef14f90f01f-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-nemotron-3-super-120b-a12b-fp8-899943466f2d-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-nemotron-3-super-120b-a12b-fp8-f07ca06331e1-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-nemotron-3-super-120b-a12b-fp8-f8d351340508-tp8ep-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-gpt-oss-120b-2ef14f90f01f-tp4-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-gpt-oss-120b-899943466f2d-tp4-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-gpt-oss-120b-f07ca06331e1-tp4-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-gpt-oss-120b-f8d351340508-tp4-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-glm-5.1-fp8-2ef14f90f01f-tp8-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-glm-5.1-fp8-899943466f2d-tp8-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-glm-5.1-fp8-f07ca06331e1-tp8-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |
| ci-glm-5.1-fp8-f8d351340508-tp8-8192x1024-c128 | no server log | - | - | - | - | - | - | - | - |

Summary of the KV GiB gap (BLIS − real):
- DSV4 v0.21.0: +5.5.
- DSV4 v0.25.1: +1.1 (TP8), +2.7 (DP8).
- Kimi: up to +2.7.
- MM2.5: +0.6 to +3.1.
- M3: −0.2 to +4.2.
- gpt-oss: −1.2 to +1.2.

No server log exists for any CI cell, including Qwen3.5 tp8ep, which sits 1.3% from a prefix-cache cliff
under BLIS's own capacity. Its real capacity cannot be checked.

## 5b. Per-request detail and the scheduler timeline (dev cells only)

- **No per-request data exist for any cell.**
  - InferenceX: `benchmark_lib.sh` passes `--save-result` without `--save-detailed`, and
    `benchmark_serving.py` (around line 915) strips `ttfts`/`itls`. The artifacts have expired.
  - vLLM CI: `run_vllm_bench.sh` passes only `--save-result`, and vllm `serve.py`@899943466f2d:2516-2530
    strips `input_lens`/`output_lens`/`start_times`/`ttfts`/`itls`. The ci.vllm.ai API holds only
    median/mean/p99, and the Buildkite logs are 403/401.
- So for ci-qwen3.5-…-899943466f2d, the distribution of arrivals vs first tokens cannot be measured, and
  neither can bunching. No dev cell can be identified as bimodal in TTFT.
- InferenceX dev logs do give a 10-s scheduler timeline (prompt and generation throughput, running,
  waiting, KV%) for 121 of 135 records. DP8 records have none: vLLM disables stats logging when
  `api_server_count > 1`. This timeline is in `scheduler_timeline_dev.json`, and at 10 s granularity it
  shows prefill bursts:
  - Kimi 8k c64: prompt throughput alternates between 2–5k and 11–12k tok/s with steady running=64.
  - MM2.5 tp4 8k c256: a ramp from 2.8k to 25k tok/s.
  - M3 tp4ep 8k c64 runs KV-full (99%) with 10–14 waiting, so its queueing is set by capacity.
  - None of these logs shows preemption.
- CI: no timeline is reachable.

## 6. Protocol flags (not changed; PREREG2 governs them)

- qwen3.8 CI states `--max-model-len auto` and glm-5.1 CI states `--chat-template-content-format string`.
  Neither is named in `unexpressed`. Both sit in not-scoreable MTP cells, so no score changes.
- M3: the image is a dev build (`0.1.dev17492+g454b47db8`) that is not on upstream, and it loads two HF
  snapshots. Version-matched defaults cannot be cited for it; it is named as a deviation.
- The headline runs use BLIS-predicted capacity (PREREG2); the kvpin variant is diagnostic only.
