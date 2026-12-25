# Data survey, round 4: H100, B200 and B300 (metadata only)

Survey date: 2026-12-19. Companion to `DATA_SURVEY_R4.md` (H200), which it reuses for pins, method and the H200 sources. Read that first.

**Question:** which of H100, B200 and B300 is worth adding to round 4, for (1) like-for-like e2e validation cells at the pins and (2) a principled per-kernel θ fit?

**Pins:** vLLM `3b3ffc977c2a` (v0.35.0rc0+438; accept ±300 commits), SGLang `c4af57ff93f3` (accept ±1 release: v0.5.23 .. v1.0.1). Distances are `git rev-list` counts against the pin.

**How the data was read:**
- Downloads went into new directories under `~/.cache/blis-invariance/r4data/` (`h100-inferencex`, `h100-vllm-ci`, `hw-vllm-ci`, `h100-sglang`, `bw-sglang`, `hw-sglang-kernelbench`, `h100-aisimdata`, `h100-aisimulate`). Scripts are in `~/.cache/blis-invariance/r4scripts/`. All Python ran with `python3 -I`.
- API rows were reduced in memory to metadata columns. Job logs were parsed only for `[METRIC]` labels (model, batch size, lengths, GPU config) with values dropped. Kernel-bench records were read only for key names, benchmark ids and environment strings.
- **Exposure log:** no metric value (latency, throughput, TTFT, acceptance, kernel time) was printed or recorded for any GPU in this survey.

## Summary

| Rank | GPU | Pinned simple e2e cells | Repeats | Kernel data for θ | New Layer-3 motifs needed |
|---|---|---|---|---|---|
| **1** | **B200** | **vLLM CI: 4 models × 1 shape (8k/1k, 16 rows). SGLang nightly: 10 configs × 3 bs = 30 cells. SGLang weekly: 8 configs × 3 bs = 24 cells.** All catalog models | vLLM 3-5 commits per model; SGLang nightly 6 measurements per cell in ±300 (incl. a same-commit pair), 21 over ±1 release; weekly 2 | Full op-latency set (vLLM 0.32.0, SGLang 0.5.23, plus the fit-era versions); SGLang kernel-bench nightly at the pin | **Yes, many** (see "Blackwell structure") |
| **2** | **H100** | No InferenceX or vLLM CI cell at the pins. SGLang CI only: Llama-3.1-8B TP1 serving (2 tests) and Mixtral-8x7B TP2 (2 tests), nightly; weekly static batch Llama-3.1-8B TP1 + Qwen2-57B-A14B TP2 (5 bs × 4096/512) | nightly 6 commits (12-05..12-15, after v1.0.0); weekly 2 | **Near-identical to H200**: same op families, same versions, same collector commits as the data H200 θ was fitted on | **No** (Hopper, same motifs as H200) |
| 3 | B300 | None at the pins (no InferenceX single-turn, no vLLM CI device, SGLang weekly `8-gpu-b300` runs no perf). GB300 (Grace host) has SGLang nightly GLM-5.2-NVFP4 × 2 configs | — | Full op-latency set | Yes (as B200, plus Blackwell Ultra changes) |

**Recommendation:**
- **H100 is the cheap, principled addition for θ:** it is a θ *transfer* test on the H200 motifs with no new lowering, fitted on data from the same collectors. Its e2e validation is thin: small models (8B dense, 8x7B MoE) on SGLang only, at commits just past v1.0.0 (within ±1 release, not ±300). Worth adding as a second Hopper point, not as a headline validation set.
- **B200 is the only GPU with a rich pinned e2e set** (both engines, within ±300, 5 to 6 repeats). But a principled B200 θ needs new Layer-3 motifs for every major kernel family (tcgen05/TMEM, 2-CTA, block-scaled FP4/FP8, new attention kernels). Add it only if round 4 can afford that lowering work; otherwise use its e2e cells post hoc with a refit and label them as such.
- **B300: skip for round 4.** It adds kernel data but no pinned e2e cell.
- **InferenceX has no simple ISL/OSL run at either pin on any GPU** (see below), so for every GPU the pinned simple cells come from the engines' own CI.

## 1. End-to-end cells

### 1.1 InferenceX (priority source): no pinned single-turn run on any GPU

`availability` (sha256 `4ded0889…`, the same snapshot as the H200 survey) and `benchmarks/history` for six models × three ISL/OSL pairs (75,968 rows, metadata only) show:

- The last single-turn (random ISL/OSL) run on **any** GPU is 2026-11-05 (MI300X/MI325X/MI355X, SGLang v0.5.22 / v0.5.12), plus H200 DeepSeek-R1 SGLang v0.5.22 on 12-11 (in the H200 survey).
- Per GPU, newest single-turn run and its image:
  - **H100:** 2026-10-20, Qwen3.5-397B FP8, SGLang `v0.5.21-cu130`, TP8+EP8 MTP, 8k/1k, conc 4-32. (vLLM: newest 06-13, image `vllm/vllm-openai:minimax-m3`; newest tagged v0.22.0 on 06-04.) Not at either pin.
  - **B200:** 2026-10-20, Qwen3.5 FP4, SGLang `v0.5.21-cu130`, TP2/TP4 (± MTP), 8k/1k. Not at either pin.
  - **B300:** 2026-10-20/22, DeepSeek-R1 FP4/FP8 and Qwen3.5 FP4/FP8 on SGLang `v0.5.21`/`v0.5.22`. Not at either pin.
  - **GB200/GB300:** 2026-10-20, dynamo-sglang `v0.5.21`/`v0.5.22`. Not at either pin.
  - **MI355X/MI325X/MI300X:** last on 11-05, SGLang `v0.5.22-rocm` / `v0.5.12-rocm`. Not at either pin.
- **Agentic (low priority):** H100 has AgentX runs of DSV4.1-Flash on vLLM (12-08, 12-16), GLM-5.3-Flash on SGLang (12-09, 12-11), Ergo (12-12) and MiniMax-M3.1-Flash (11-18). B200 has 22 and B300 27 agentic (model, framework, precision, spec) groups since 11-01. Their images were not checked; on H200 the same models ran at `vllm-openai:v0.35.0` and `sglang:v1.0.0`.

### 1.2 vLLM CI (ci.vllm.ai `/api/perf`)

- `perf/filters` (sha256 `5c8a35f0…`) lists the devices `b200, b300, gb300, h200, mi300x, mi350x, mi355x, tpu7x, xpu`. **There is no H100 device.**
- All 34 HF-named models were fetched; 897 rows on B200/B300/H100, **all B200**. **No B300 row exists.**
- B200 commits within ±300 of the pin: `89994346` (−62), `f07ca063` (+61), `2ef14f90` (+159), `b6ca270c` (+187), `a7969e71` (+276). Outside: 35 commits from −2746 to −418 and 9 from +369 to +1008.

| Model (catalog) | Recipe (perf-eval `a685abb`, `workloads/*_b200.yaml`) | Commits in ±300 | MTP |
|---|---|---|---|
| gpt-oss-120b (`gpt-oss-120b`) | TP1, no prefix cache, 8192/1024, conc 128, 512 prompts | 5 | — |
| MiniMax-M3-NVFP4 (`minimax-m3-nvfp4`) | TP2, 8192/1024, **conc 16**, 512 prompts | 5 | — |
| Qwen3.5-397B-A17B-NVFP4 (`qwen3.5-397b-a17b-nvfp4`) | TP8+EP, prefix cache on, 8192/1024, conc 128, 256 prompts | 3 (−62, +61, +276) | — |
| Qwen3.8-Flash-Next-FP8 (`qwen3.8-flash-next-fp8`) | TP4+EP, MTP k=2, 8192/1024, conc 128, 256 prompts | 3 (−62, +61, +276) | MTP 2; acceptance **not** in the API |
| GLM-5.3-Flash | TP4 | 0 (only −2746..−2124 and +816..+1008) | — |

- Each row is the median of 3 within-job repetitions, as on H200. Total in ±300: **4 cells, 16 rows**.

### 1.3 SGLang CI

Runner map at the pin (SGLang's scripts/ci/runner_configs.yml): `1-gpu-large` = 1×H100, `2-gpu-large` = 2×H100, `4-gpu-h100`, `1-gpu-b200`/`4-gpu-b200` = B200, `8-gpu-b200`, `8-gpu-b300`, `4-gpu-gb300`; `1-gpu-small` = RTX 5090.

**B200: nightly `consolidated-metrics`** (the 23 artifacts already saved for the H200 survey; re-read for B200 labels only). Static batch `bench_one_batch_server`, bs 1/8/16 × 8192/512:

| Config | Catalog | Spec |
|---|---|---|
| `8-gpu-b200` Nemotron-3-Super-120B BF16: TP8; TP8+MTP | `nemotron-3-super-120b-a12b-bf16` | EAGLE on the MTP variant, `acc_length` logged |
| `8-gpu-b200` Nemotron-3-Super-120B NVFP4: TP8; TP8+MTP | `nemotron-3-super-120b-a12b-nvfp4` | as above |
| `8-gpu-b200` Inkling-NVFP4: TP8 | `inkling-nvfp4` | — |
| `8-gpu-b200` GLM-5.2-FP8: TP8; TP8+DP8; TP8+DP8+MTP | `glm-5.2-fp8` | EAGLE on the MTP variant |
| `4-gpu-b200` Laguna-S-2.1-NVFP4: TP1 | `laguna-s-2.1-nvfp4` | — |
| `4-gpu-b200` Laguna-XS-2.1-NVFP4: TP1 | `laguna-xs-2.1-nvfp4` | — |
| *(GB300, not B300)* `4-gpu-gb300` GLM-5.2-NVFP4: TP4+MTP; TP4+DP4+DPA+MTP | `glm-5.2-nvfp4`, hardware `gb300` | EAGLE |

- 10 B200 configs × 3 = **30 cells**. Commits as on H200: in ±300, `af80e8ce` (−233), `0ebfaa35` (−18), `c17042d2` (+148), `7716b0de` (+291) and `31694664` on `release/v1.0.0` uploaded twice (**same-commit pair**): 6 measurements per cell. Over ±1 release: 21 per cell.
- **Split note:** GLM-5.2-FP8 is the SGLang held-out model on H200. Its B200 values are a different hardware cell, but if B200 is added, decide in the PREREG whether a model held out on one GPU may be dev on another.

**B200: weekly `weekly-test-8-gpu-b200`** (job logs only, no artifact). Static batch, bs 1/8/16 × 8192/512. Runs `291fbfcc` (+917, 12-06) and `f157ba0e` (+1561, 12-12), both between v1.0.0 and v1.0.1:

- GLM-4.6 TP8; Kimi-K2.5 TP8 and TP8+DP8; MiniMax-M2.5 TP8+EP8 and TP8+DP8+EP8+DPAttn; Mistral-Large-3-675B TP8, TP8+MTP and NVFP4. **8 configs × 3 = 24 cells, 2 measurements each.** All in the catalog (`glm-4.6`, `kimi-k2.5`, `minimax-m2.5`, `mistral-large-3-675b-instruct-2512`, `…-nvfp4`).
- `weekly-test-4-gpu-b200` and `weekly-test-8-gpu-b300` emitted no perf `[METRIC]`.

**H100: nightly `nightly-test-1-gpu-large` / `nightly-test-2-gpu-large`** (job logs; 89 logs from 24 nightly and 10 weekly runs, 11-05..12-19). Perf tests at the pin (`test/registered/basic_perf/`):

| Test | Model (catalog) | Parallelism | Workload |
|---|---|---|---|
| `TestServingThroughput.test_offline_throughput_default` | Llama-3.1-8B-Instruct (`llama-3.1-8b-instruct`) | TP1 | `bench_serving` random 4096/2048 (defaults of `run_bench_server_traffic`), 500 prompts, rate ∞ |
| `TestServingLatency.test_online_latency_default` | Llama-3.1-8B-Instruct | TP1 | random 4096/2048, 100 prompts, Poisson rate 1 |
| `TestMoEThroughput.test_moe_offline_throughput_default` | Mixtral-8x7B-Instruct-v0.1 (catalog has `mixtral-8x7b-v0.1`, same architecture) | TP2 | random 4096/2048, 300 prompts, rate ∞ |
| `TestMoEThroughput.test_moe_tp2_bs1` | Mixtral-8x7B-Instruct-v0.1 | TP2 | static batch bs 1, 256/256 |
| `TestPPThroughput` (2 tests) | not resolved | PP | long-context prefill; decode |
| `TestEagle3Latency`, `TestLoRALatency`, `TestVLMServingFa3` | Llama-3.1-8B (+EAGLE3 draft), LoRA, VLM | TP1 | ShareGPT or adapter/VLM workloads: not simple ISL/OSL |

- `[METRIC]`-tagged output starts on **2026-12-05**. Runs with the Llama serving pair: `4d2b0aea` (12-05), `bdb329b6` (12-07), `f0707d2d` (12-09), `a9e45487` (12-11), `5cd87a12` (12-15); 12-13 `ab05fea2` lacks the serving-throughput job. Mixtral: the same five plus 12-13 (6 commits). Distances: see "SGLang distances" below. Earlier logs print results untagged; they were not parsed.
- Several of these jobs end in `failure` because of other tests in the same shard; the perf tests themselves emitted metrics.
- Acceptance: EAGLE3 logs `accept_length`; the simple-ISL/OSL tests have no spec decoding.

**H100: weekly `weekly-test-2-gpu-large`** (`test/registered/perf/models/test_text_models_perf.py`, `test_server_batch`): Llama-3.1-8B-Instruct TP1 and Qwen2-57B-A14B-Instruct TP2 (**not in the catalog**), batch sizes 1, 1, 8, 16, 64 × 4096/512 (the first bs-1 run is a warm-up). Two runs with perf: `291fbfcc` (12-06) and `f157ba0e` (12-12). VLM perf in the same job is out of scope. `weekly-test-1-gpu-large` and `weekly-test-4-gpu-h100` emit accuracy metrics only.

**SGLang distances** (pin `c4af57ff93f3`):
- H100 nightly perf commits: `4d2b0aea` +891, `bdb329b6` +1064, `f0707d2d` +1259, `a9e45487` +1468, `ab05fea2` +1601 and `5cd87a12` +1792. All are on main after v1.0.0 (11-30) and before v1.0.1 (12-18), so **none is within ±300**: they are ±1-release cells only.
- Weekly: `291fbfcc` +917 and `f157ba0e` +1561.
- Kernel-bench nightly: `f4284f29` −76, `324668d8` −15, `0de06898` +73, `4791be01` +150, `01656b48` +241 and `a92f5a1e` +292 are **within ±300**. The later runs range from `f300e5fa` +390 to `a45533e4` +1070.

### 1.4 Ranked e2e cell sets

| Rank | Set | GPU | Engine | Cells | Repeats | Pin window |
|---|---|---|---|---|---|---|
| E1 | SGLang nightly static batch, 10 configs | B200 | SGLang | 30 | 6 (±300, same-commit pair), 21 (±1 release) | ±300 |
| E2 | vLLM CI 8k/1k serving | B200 | vLLM | 4 | 3-5 commits × median-of-3 | ±300 |
| E3 | SGLang weekly static batch, 8 configs | B200 | SGLang | 24 | 2 | ±1 release |
| E4 | SGLang nightly serving: Llama-3.1-8B TP1 (offline and online), Mixtral-8x7B TP2 (offline, bs1 static) | H100 | SGLang | 4 tests | 5-6 commits | ±1 release |
| E5 | SGLang weekly static batch Llama-3.1-8B TP1 (+ Qwen2-57B TP2 after onboarding) | H100 | SGLang | 4 (+4) | 2 | ±1 release |
| E6 | SGLang nightly GLM-5.2-NVFP4, 2 configs | GB300 | SGLang | 6 | as E1 | ±300 |
| — | anything on B300 | B300 | — | 0 | — | — |

## 2. Kernel-level data for θ

### 2.1 Op-latency collections (the source of the H200 θ fit)

The H200 θ was fitted on the op-latency tables in the public `ai-dynamo/aisimulate` repository at `8ae6b6580` (2026-10-29), `systems/data/h200_sxm` (see `breadth/BRIEF.md`, `breadth/timing_protocols.json.gz`). Since then the tables moved to the Hugging Face dataset `ai-dynamo/aisim-data` (revision `314ce55a65a9a6ed4a2e08f6d902bd1d31a57b24`, 2026-12-16; the repo HEAD `98a88463` fetches it in CI). Coverage, vLLM and SGLang only:

| Family | H100 | H200 | B200 | B300 |
|---|---|---|---|---|
| gemm | vLLM 0.24-0.32, SGLang 0.5.6-0.5.23 | same | vLLM 0.24-0.32 (+0.27.1), SGLang 0.5.14-0.5.23 | same as B200 (+ DSV4.1 dev sets) |
| attention, encoder_attention, linear_attention, mla, mla_bmm, msa, sparse_attention, mhc, quantize | vLLM 0.24/0.25/0.30/0.32, SGLang 0.5.14/0.5.21/0.5.23 | same | same | same (+ vLLM 0.31) |
| moe | vLLM 0.24-0.32, SGLang 0.5.6-0.5.23 | same (+ vLLM 0.19) | same (+ 0.16/0.17/0.22/0.27.1) | same |
| comm | NCCL 2.23/2.27.3/2.29.2/2.30.7; vLLM and SGLang custom all-reduce | NCCL 2.26.2 instead of 2.27.3 | NCCL 2.27.3-2.30.7 | NCCL 2.27-2.29.7 |
| kda, glm53_attention | yes | yes | kda yes, **glm53_attention no** | yes |
| file count | 651 | 655 | 641 | 705 |

**H100 versus H200, file level** (the 2026-10-29 snapshot the fit used):
- 330 vs 328 files. The same 16 op families at the same framework versions.
- Differences: H100 has NCCL 2.27.3 (H200: 2.26.2), SGLang gemm 0.5.6.post2 and mla 0.5.9; H200 has vLLM 0.18.0 comm and 0.19.0 moe.
- Table rows (from `collection_meta.yaml`): gemm 681,269 vs 681,309; attention 460,304 vs 460,296; moe 374,921 vs 375,297; sparse_attention 594,361 vs 600,962; mla 55,254 vs 61,554; msa 105,802 vs 106,977.
- The case-plan hashes match and the collector commits are the same set (`3c6b058f2`, `5c0f54a55`, `cbaf51b64`, `ee219cc60`, …). Those commits are already audited in `breadth/timing_protocols.json.gz` (CUDA-graph capture of `repeat_n` calls, event-timed replays, `latency = elapsed / runs / repeat_n`). **The H200 lowering and timing protocol therefore apply to H100 unchanged.**

**Newer collections (2026-11 campaign), all four GPUs:** vLLM 0.32.0 (`vllm/vllm-openai:v0.32.0`) and SGLang 0.5.23 (`lmsysorg/sglang:v0.5.23`). These are the versions nearest the pins: vLLM 0.32 is 3 releases before v0.35, and SGLang 0.5.23 is one release before v1.0.0.
- Collector commits: `4de994111`, `e22b5faed`, `381cc8516` and `7a601bcc2`. **None is in `timing_protocols.json.gz`; audit them before use.**
- gemm rows: H100 110,213 (vLLM) and 111,518 (SGLang); B200 148,558 and 151,182; B300 148,590 and 151,182.

### 2.2 SGLang kernel-bench nightly (new; at the pin)

`kernel-bench-nightly.yml` runs the JIT-kernel benchmarks under `test/registered/kernels/benchmark/` each night on `1-gpu-large` (H100), `1-gpu-b200` and `1-gpu-small` (5090). Each run uploads JSONL records as artifacts.
- **Record fields:**
  - `params`: the shape.
  - `metrics`: `p50_us`, `avg_us`, `n` and the raw `samples_us`.
  - `gpu_before`/`gpu_after`: SM clock, temperature and throttle reasons.
  - `env`: GPU name, SM count, compute capability, driver, CUDA, torch, triton and commit.
- **H100 coverage** (2,426 records per run): tiny GEMM (864), per-token-group quant (384), HiCache H2D/D2H copies (420), MoE routing/reorder, qk-norm+RoPE, fused norms, draft sampling.
- **B200 coverage** (7,304 per run): top-k (paged, ragged, packed: 2,721), qk-norm (1,344), activations (840), DSV4 decode (504), quant (290), tiny GEMM (864), CuTe-DSL dual GEMM, softmax.
- **Use:** small and elementwise ops and copies, measured at the pin's commits with clock and throttle state recorded. It has **no** large GEMM, attention or MoE GEMM, so it supplements the op-latency tables and cannot replace them. Its timing harness has not been audited.
- **Saved:** the records for 1-gpu-large and 1-gpu-b200 from 15 nightly runs, 11-24 (`f4284f29`, −76) to 12-07 and 12-18 (`e555245e`), plus one baseline. **Records expire 30 days after upload.** The 11-24 set expires 2026-12-24, so the at-pin window is now saved locally only. Six of these runs (11-24..11-29) are within ±300 of the SGLang pin, on both H100 and B200.

### 2.3 Other sources checked

- **DeepGEMM** (`09e7d8e`): the README quotes H800 figures only. No machine-readable result set.
- **FlashMLA** (`98cea92`): the README quotes B200 and H800 headline figures only.
- **FlashInfer and NCCL:** benchmark scripts but no published per-shape results.
- None of these is fit-grade.
- **InferenceX**: e2e only, no per-kernel rows.

## 3. Spec sources

The catalog records `h100.yaml`, `b200.yaml` and `b300.yaml` carry the same fields as `h200.yaml` (peak TFLOPS, FP8 TFLOPS, HBM bandwidth, memory, TDP, NVLink, SM count, compute capability, host CPU). B200 and B300 also carry `TFlopsNVFP4`.

- **H100 (GH100, 132 SMs):**
  - Cited: NVIDIA H100 datasheet, CUDA GPUs list, DGX H100 user guide, vLLM issue 26836 and InferenceX logs for the device memory.
  - The θ lowering also uses the boost clock. On H200 it is derived from the datasheet FP32 peak, 67 TF / (132 × 256) = 1.98 GHz; H100 SXM has the same FP32 peak and SM count, so the derivation carries over.
  - Local copies: `~/.cache/blis-invariance/src-docs/h100.html` and `blog_hopper.*`.
  - What differs from H200: HBM3 at 3.35 TB/s versus 4.8 TB/s, 80 GB, and NCCL 2.27.3 in the comm tables.
- **B200:**
  - Cited: NVIDIA B200 datasheets, Chips and Cheese's B200 article, the CUDA GPUs list, DGX B200, InferenceX run logs, the `aisimulate` `b200_sxm.yaml`, and a deviceQuery dump in NVIDIA's `trt-samples-for-hackathon-cn` (`…/DeviceInfo/output/b200.txt`, which gives the clocks, SM count and L2).
- **B300:**
  - Cited: the NVIDIA datasheet, the "Inside NVIDIA Blackwell Ultra" developer blog, and the CUDA GPUs list.
  - The record gives `SMCount: 148`. Check it against the per-GPU SM count in the Blackwell Ultra blog before any per-SM lowering.
- **All four GPUs:** `aisim` `systems/<sku>.yaml` has the same keys for each (mem_bw, empirical bandwidth factor, constant latency, power, sm_version, intra- and inter-node and PCIe bandwidth).

## 4. Blackwell: kernel families that change structure (new Layer-3 motifs)

A B200 or B300 θ cannot reuse the Hopper motifs for these families:

- **Dense and grouped GEMM:**
  - `tcgen05` MMA (UMMA) replaces `wgmma`. The accumulator moves from registers to **TMEM**, which needs explicit alloc and dealloc and TMEM-to-register copies for the epilogue.
  - **2-CTA (cta_group::2)** MMA pairs share operands across a CTA pair.
  - Cluster Launch Control replaces the persistent-scheduler patterns.
  - Affected kernels: CUTLASS SM100, DeepGEMM SM100 and CuTe-DSL GEMMs, including the dual GEMM in kernel-bench.
- **Block-scaled low precision:** native MXFP8, MXFP4 and NVFP4 MMA with scale factors (UE8M0 / E4M3) read by the tensor core. The NVFP4 models in the B200 cells (MiniMax-M3, Qwen3.5, Nemotron, Inkling, Laguna) need FP4 GEMM and MoE motifs that H200 has no counterpart for.
- **Attention:**
  - Different kernels serve prefill, decode and MLA: TRT-LLM-gen FMHA and MLA cubins via FlashInfer, CUTLASS SM100 FMHA, FlashAttention-4 (CuTe DSL) and FlashMLA's SM100 kernels.
  - Each has its own pipeline (TMEM-resident S/P, softmax warps and correction warps), so the FA3/Hopper motif does not transfer.
  - B300 (Blackwell Ultra) also raises the softmax exponent throughput, which changes the softmax share again.
- **MoE:** TRT-LLM-gen fused MoE, CUTLASS SM100 grouped GEMM and FlashInfer CuTe-DSL MoE, each with block-scaled FP4/FP8 variants.
- **Communication:** NVLink 5 (1.8 TB/s per GPU bidirectional versus 0.9 on Hopper) and NVLS. The all-reduce and all-to-all curves need their own fit, not a scaled Hopper one.
- **Unchanged in kind:** elementwise, norm, RoPE, quant and copy kernels are still memory-bound streaming ops. Their motifs transfer with new bandwidth and launch constants.

## 5. Provenance (fetched 2026-12-19 UTC)

**InferenceX** (`https://inferencex.semianalysis.com/api/v1/…`), in `r4data/h100-inferencex/`:
- `availability` `4ded0889bc3375aaaf6f31e4208a1dc40ca26ec290c3033638645fc705c1d4c7`; `framework-releases` `344b33680b682d70ca67c0b936e4b1de9e536d26e7dbf88982832f1d421c49c5`; `latest-images` `9f8a7976051737c5edf593fa6eed2b17ecf0d869d1a6781c6562453898000da0`.
- `benchmarks/history?model=M&isl=I&osl=O` for M in {DeepSeek-R1-0528, Qwen-3.5-397B-A17B, gpt-oss-120b, MiniMax-M2.5, MiniMax-M3, Llama-3.3-70B-Instruct} × (I, O) in {(1024, 1024), (8192, 1024), (1024, 8192)}. The raw responses were hashed in memory; the 18 hashes are in `single.json` → `provenance`. The metadata file `single.json` has sha256 `b18a9112d630a20072210258e869945283e761e4f3b1e5ec506b6714676547e8`.

**vLLM CI** (`https://ci.vllm.ai/api/perf…`):
- `perf/filters` `5c8a35f06c2b98cc3c3643c69c1b7d97d0444fdf62ab4529cd4d8316e1b1218f` (in `h100-vllm-ci/`).
- `perf?model=<m>` for 34 models. Per-URL hashes are in `hw-vllm-ci/meta.json` (sha256 `3929a3525089e1c1f8d235fbe6ed83df32b1fa7aaa50b0da47ed9c2a5493ca23`), for example `nvidia/MiniMax-M3-NVFP4` `9dd5a4e8…`, `nvidia/Qwen3.5-397B-A17B-NVFP4` `3d560d96…`, `openai/gpt-oss-120b` `d00601e0…`, `Qwen/Qwen3.8-Flash-Next-FP8` `436b6608…`.
- Recipes: vllm-project/perf-eval `a685abb587da83c01640e06256ac1c67a8054cc7`, `workloads/*_b200.yaml`.

**SGLang CI** (`https://api.github.com/repos/sgl-project/sglang/actions/…`):
- **H100 job logs** (`jobs/<id>/logs`): 89 logs in `r4data/h100-sglang/logs/` plus 14 in `r4data/h100-sglang/`. The run, job and conclusion lists are `nightly_runs.txt` (`31329223…`), `weekly_runs.txt` (`8f7ac4e2…`) and `h100_jobs.txt` (`1c40f0cf…`). The per-file sha256 values are in `MANIFEST.sha256` (`7e2f346f6931d77cb09f34c20faa9d8fe2651ca8698bf6a8a77af5e72119551d`).
  - Key jobs: weekly `2-gpu-large` 145882332868 (`3d6a1b34…`, 291fbfcc) and 150858268190 (`7822ac5e…`, f157ba0e); nightly 12-07 `1-gpu-large` 146694274783 (`9e5b3f05…`) and `2-gpu-large` 146694274993 (`2fbeb38f…`).
- **B200/B300 weekly job logs**, in `r4data/bw-sglang/`, `MANIFEST.sha256` `427f34cacbba227cb1c9b042d169539492ccb814ae8712ba90dc177218920d82`:
  - `8-gpu-b200`: 145882332932 (`0acedff2…`) and 150858268300 (`5b416a7c…`).
  - `8-gpu-b300`: 145882332944 (`d3b1f821…`) and 150858268168 (`ac8a9ba3…`).
  - `4-gpu-b200`: 145882332891 (`7821427f…`) and 150858268183 (`c378dbda…`).
- **B200 nightly consolidated metrics:** the same 23 zips as the H200 survey (hashes there), in `r4data/sglang-nightly/`.
- **Kernel-bench records** (`artifacts/<id>/zip`), in `r4data/hw-sglang-kernelbench/`: 31 zips with `MANIFEST.sha256` `d8127c9234d18deb4931946b9836139c8af7726c2e918fa1b0b43305d00e623c`. Examples:
  - 12-18 `1-gpu-large` 17280282463: `ef0d5466…`
  - 12-18 `1-gpu-b200` 17241907235: `99ed7837…`
  - baseline 17279934099: `23f850c4…`
  - 11-24 `1-gpu-large`: `1c4e2e33…`
  - 11-24 `1-gpu-b200`: `f2c48191…`
- Test sources: SGLang at the pin, `test/registered/basic_perf/*.py`, `test/registered/perf/models/test_text_models_perf.py`, `python/sglang/test/test_utils.py` (default models and `bench_serving` defaults) and SGLang's scripts/ci/runner_configs.yml.

**Op-latency data:**
- `https://huggingface.co/api/datasets/ai-dynamo/aisim-data`, in `r4data/h100-aisimdata/info.json`, sha256 `a265607031ac8c1bc9ce423bf379fed765370a4011e12a182716209ff99334c7`. It is the file listing only; no table was downloaded.
- `collection_meta.yaml` for `gemm/{vllm/0.32.0,sglang/0.5.23}` on the four GPUs, fetched from `…/resolve/314ce55a…/data/op-latency/<sku>/…`:

| sku | vLLM 0.32.0 | SGLang 0.5.23 |
|---|---|---|
| h100_sxm | `b6de63b4ba18697ed4b2c6caa528c8647b4d09cad0d351d16d2ec0d7ff0e62cb` | `ba10dc7f132935d3a8ec34003cc9942074eaf5e55fb382cbd725ae590eb9d5cb` |
| h200_sxm | `0c00fae4de6005984a576f7af011e38910ceb8b2dfd5c393500a75f9f05f0cd6` | `502d9bb6ce12ca54f2569187bccbdf9858dba015cc3af8d3c346e1c9da0b1616` |
| b200_sxm | `ff0b2731395a6e2431202374d0c41d80d995f6c0301034b044557b958ae6e8de` | `ff6d968c3002fd4a817ab29eea46ee107a181c99ba375362996caa2fc5a18eba` |
| b300_sxm | `f4abfbb0109c0bc9ffed2fb9ac96ba0229b0dbd2b62881bc6fc8caa9b5f01295` | `db08526860710169e1d5a7042b4871f3d5597e19ba38dae64bc358fcdd5d8605` |

- `https://github.com/ai-dynamo/aisimulate` HEAD `98a88463946d14ae3bbf1008ade6407b69217802` (blob-less clone, tree only), in `r4data/h100-aisimulate/`. The H100/H200 file comparison used the existing local snapshot at `8ae6b6580`.

**Scripts** (`~/.cache/blis-invariance/r4scripts/`):

| Script | sha256 |
|---|---|
| `infx_meta_h100.py` | `455213c2c2c61fb3d6a65cf8d2f151373723dcf3e6903366a771c0a3dd6d472e` |
| `vllmci_hw.py` | `ca78355f116df5ec0632dd817a9f92d197b8a61db8c8b221fc024a0a27bc01ea` |
| `sgl_gpucfg.py` | `7173425412b357e98576f0642a4a575e92a9d035bbfb6d7213456a17bf770a94` |
| `sgl_bw.py` | `a09ed5f17cddb5932e03bec0ed406379bedc77dce7043623d9d06fb022484e5c` |
| `sgl_h100_logmeta.py` | `d196d55c0a9980c2a8f5ccc9038a9a10909be9747904fb8aa5d9956ddd1e0513` |
| `sgl_metric_shape.py` | `be058097bd7982ebe08e33f69bc3ee8197cbe1a68c6962a0f9be0037bca73b01` |
| `sgl_metric_labels.py` | `ca7b4f76f53a06838fcab4d733e1507371358e8025177da1347458a3ac1fd9d7` |
| `sgl_metric_labels_all.py` | `95a66c1d2d54c5b7066ae133e836834a378f474e72aba85419c52d97e71178b3` |
| `sgl_h100_presence.py` | `75caa04d6f8002129f55046bc75759b2d47fb7da623f95aa1e4bc4bb388ad000` |
| `kb_meta.py` | `7a84c67b90a9bd454ada5d0ffdb1728a6ffb032a23fad5451139f0818f6189e6` |
