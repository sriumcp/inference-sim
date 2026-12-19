# Kernel-trace survey, round 4: public GPU kernel evidence near the BLIS pins (metadata only)

Survey date: 2026-12-19. Companion to `DATA_SURVEY_R4.md` (H200 e2e) and `DATA_SURVEY_R4_HW.md` (H100/B200/B300), whose pins, method and access routes it reuses. Read those first.

**Purpose:** find authoritative, public, kernel-level evidence (kernel names, shapes, launch configs, per-kernel times, op order, collective algorithm choices) to validate BLIS's kernel selection (Layer 4) and per-kernel pricing/op sequences (Layer 5) for the vLLM and SGLang lowerings. We generate no traces.

**Pins (`stack.json`, confirmed):** vLLM `3b3ffc977c2acdaebfd3b02ac61ad88584266408` (v0.35.0rc0+438 on main, 2026-12-07); SGLang `c4af57ff93f301846fa1da4c31f8523c08c7510d` (main, 2026-11-25; the `v1.0.0` tag is 489 behind, 37 off-line). Distances are `git rev-list` counts against the pin (`+` ahead, `−` behind), computed in the local clones `~/.cache/blis-invariance/src-vllm/repo` and `src-sglang`.

**GPU priority:** H200, then B200, then H100.

**Method:**
- Scripts: `/tmp/trsurvey/` (hashes at the end). Python always ran with `python3 -I`.
- Downloads were made only for artifacts that expire within 11 days. Each went into its own new directory under `~/.cache/blis-invariance/r4traces/`.
- Other sources were read in memory for structure and labels only, then hashed and dropped.
- **Exposure log:** no metric value (latency, throughput, per-kernel time, TFLOPS) was printed or recorded. What was printed: kernel names, kernel-family counts, op-type counts, server arguments and backend-selection log lines.

## Summary

- **The best L4/L5 source is InferenceX OperatorX** (rank K1).
  - It runs per-op benchmarks through vLLM's own layers on H100, H200, B200 and B300.
  - Every op records the vLLM kernel class it selected (`backend_meta.vllm_kernels`, `vllm_quant_method`, the relevant `VLLM_*` env).
  - It also runs a torch-profiler kernel breakdown for every op: full mangled kernel names with template parameters, grid, block, registers, shared memory, occupancy, count per call and time per call, plus a timeline.
  - This includes cuBLAS `nvjet`/`sm90_xmma` names per GEMM shape.
  - Its nearest H200 image is vLLM `8ca76632` (−1475, v0.34.0rc1.dev672), one release before the pin. **It has no SGLang backend.**
- **There is a kernel-name record at the vLLM pin commit itself** (rank K2): vLLM CI's `kernrec` table, keyed by CI step.
  - It includes 5 H200 end-to-end model steps (DeepSeek-R1, DeepSeek-V3.2 and Nemotron-3-Super, 8xH200), 28 H100 rows and 46 B200 rows.
  - It holds sets of kernel names only: no shapes, timing or order.
- **Backend-selection logs at the pins** come from InferenceX server logs (K3) and SGLang CI job logs (K4):
  - vLLM v0.35.0 on H200 prints a "Backends selected for <model>" table (attention, linear and MoE kernel class per module) and the all-reduce backend order.
  - SGLang v1.0.0 and nightlies print the resolved `server_args`, the DeepGEMM JIT kernel type per (N, K, groups), and Triton fused-MoE default-config fallbacks per (E, N, dtype, block).
- **No public nsys or torch-profiler serving trace exists at or near either pin on any NVIDIA GPU.**
  - The vLLM `perf-eval` pipeline does record nsys traces of the server on H200 and B200 at the same commits as the vLLM CI perf rows. But it is a private Buildkite pipeline (HTTP 403), so it is unreachable.
  - The InferenceX `profile.yml` torch traces have expired.
- **No public `NCCL_DEBUG=INFO` log** with algorithm and protocol choices exists for an NVIDIA run near either pin.
  - The only collective evidence is the backend dispatch order vLLM logs (K3) and SGLang's FlashInfer AllReduce-fusion lines.
  - NCCL algorithm and protocol must stay a modelled choice.

## Ranked sources (usefulness for H200 L4/L5 validation of the vLLM 0.35 / SGLang 1.0 lowering)

| Rank | Source | Engine / version (distance) | GPUs | Models / ops | Contains | Granularity | Retention |
|---|---|---|---|---|---|---|---|
| **K1** | InferenceX **OperatorX** (DB API + GH Actions artifacts) | vLLM `8ca76632` (**−1475**, v0.34.0rc1.dev672); v0.33.0 (−3193); `39983a5e` (−3795); B200 also `40941f2c` (−2620) and a MiniMax custom image | **H200**, H100, B200, B300 | gemm/moe/attn testlists: DeepSeek-V4, Kimi-K3, MiniMax-M3, Qwen3.5, GLM-5, gpt-oss, synthetic GEMMs; parallel splits tp/ep/dp/dcp 1-8 | **L4:** selected vLLM kernel class and quant method per op; mangled kernel names (DeepGEMM template args = tile config, CUTLASS, cuBLAS `nvjet`, FlashMLA/FA, Triton, NCCL, custom AR). **L5:** per-kernel count and time per call, grid/block/regs/smem/occupancy, span/busy/gap/overlap, timeline, SM clock and throttle telemetry | per op × shape × rank | DB API live (no revision); **GH artifacts: 14 days** (saved, see Downloads) |
| **K2** | vLLM CI **kernrec** kernel table (public S3) | **at the pin** (`3b3ffc97`, published 2026-12-07T22:33Z), plus 15 more commits within ±300 | H200 (5 rows), H100 (28), B200 (46), L4 (3), 175 rows without a GPU label | CI steps incl. `lm-eval-deepseek-r1-{tp,dp}-8xh200`, `lm-eval-deepseek-v32-{tp,dp}-8xh200`, `lm-eval-nemotron-3-super-8xh200`, `kernels-deepgemm-test-h100`, `kernels-fp8-moe-test-*h100`, `kernels-b200`, `v1-attention-b200`, … | **L4:** the set of mangled kernel names each step launched (CUPTI; includes CUDA-graph-captured, cuBLAS, DeepGEMM/FlashInfer JIT, Triton), with completeness flags. Companion `kernel_symbol_map` maps symbol → source file | per CI step (union over its tests and processes); **no shapes, timing or order** | S3 objects; no lifecycle published (fetch before relying on them) |
| **K3** | InferenceX **server logs** (`/api/v1/server-log`) of AgentX runs | vLLM **v0.35.0 tag** (−438); SGLang **v1.0.0 tag** (−489); nightlies vLLM `f07ca063` (**+61**, H100), SGLang `96367507` (**+177**, B200), `888fd080` (**+256**, B200), `0361759a` (+502, H200) | H200, H100, B200 | DSV4.1-Flash (vLLM v0.35.0, H200, 32 runs); Qwen3.8-Flash-Next (SGLang v1.0.0, H200, 29); GLM-5.3-Flash (SGLang v1.0.0, H200 11, H100 6); others in the table below | **L4:** vLLM "Backends selected" table (attention backend per layer group, linear kernel class, MoE experts class) and all-reduce backend dispatch order per process group; SGLang `server_args`, attention/linear-attn/GDN kernel choice, MoE Triton config misses, FlashInfer AR-fusion backend, CUDA-graph capture sizes | per server start | API live; all 324 NVIDIA runs since 11-15 report logs available |
| K4 | SGLang CI **job logs** (already saved for `DATA_SURVEY_R4*`) | nightly `0ebfaa35` (**−18**), `cb4d34b2`, weekly `291fbfcc` (+917), `f157ba0e` (+1561) | H200 (8-gpu-h200), B200, H100 | GLM-5.2-FP8, Nemotron-3-Super, DeepSeek-V3/V3.2, MiMo-V2.5, GLM-5.3-Flash, Kimi-K2.5, MiniMax-M2.5, GLM-4.6, LongCat-Flash-Lite | **L4:** `server_args` (e.g. `attention_backend` fa3/dsa/dsv4, `moe_runner_backend` auto/deep_gemm/flashinfer_cutlass, `moe_a2a_backend` deepep); `DeepGEMM JIT Compiling for <GEMM_NT_F8F8BF16> N=…, K=…, num_groups=…`; `Using default MoE kernel config … E=…,N=…,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128, 128]`. No `NCCL INFO` lines | per test server start | GitHub logs ~90 days (2027-02-23 onward); saved copies in `r4data/` |
| K5 | `ai-dynamo/aisim-data` **fpm step captures** (HF rev `314ce55a`) | SGLang 0.5.23 (−2289); vLLM 0.34.0 | H200 | Qwen3.8-Flash-Next-FP8 SGLang TP2/EP2 and TP4/EP4 MTP3 (c1-c16, 2 seeds); Qwen3-32B-FP8 vLLM TP2 | **L5 (step level):** per forward pass, the batch composition (prefill/decode counts, extend and past-KV lengths, spec steps and accept lengths) and `device_time_s_by_category`. No kernel names | per engine step | HF, versioned |
| K6 | vLLM `perf-eval` **nsys traces** (`results/<name>/nsys/*.nsys-rep`) | every vLLM CI perf commit (incl. the ±300 rows in `DATA_SURVEY_R4.md` V1) | H200, B200 | the 11 H200 and 4 B200 perf models | full server nsys trace of one profiled wave (up to 100 engine iterations) | full timeline | **not accessible:** Buildkite `vllm/perf-eval` returns 403 (login) |

### K1 detail: OperatorX

- **Code:** `SemiAnalysisAI/InferenceX` `operatorx/`. `runners/common/profiling.py` defines the per-op torch-profiler breakdown: 3 replays with a 512 MB L2 flush, kineto kernel events, launch args. `CI.md` holds the runner map: `h200-dgxc`, `b200-nscale`, `h100-dsxe`/`h100-dgxc`, `b300-dsxe`.
- **Per-row fields:**
  - `op{type,args,backend,sources}`.
  - `metrics.backend_meta`: `vllm_quant_method`, `vllm_kernels` (e.g. `fp8_linear: FlashInferFp8DeepGEMMDynamicBlockScaledKernel`), the `VLLM_*` env and `engine_args`.
  - `metrics.profile.kernels[]{name,cat,grid,block,regs,smem,blocks_per_sm,warps_per_sm,occupancy_pct,count_per_call,us_per_call}`, plus `timeline`, `span/busy/gap/overlap_us` and `streams`.
  - `metrics.telemetry`: SM clock, power, throttle reasons.
  - Multi-rank cases carry `metrics.ranks.per_rank[]` with one profile each.
- **Kernel-name coverage (count only):** the 12-15 H200 run `49657790266` (vLLM `8ca76632`, testlists `gemm_deepseek_v4, gemm_minimax_m3, moe_deepseek_v4, moe_qwen3_5`) has 12,116 rows, 12,025 of them with kernel lists, and **2,239 distinct kernel names**. Rows per family:

  | Family | Rows |
  |---|---|
  | CUTLASS | 9,963 |
  | cuBLAS `nvjet` | 9,424 |
  | Triton | 3,392 |
  | NCCL | 1,462 |
  | DeepGEMM | 1,362 |
  | flash-attn | 1,013 |
  | Triton `fused_moe` | 380 |
  | vLLM custom all-reduce | 110 |

- **DB runs** (`https://inferencex.semianalysis.com/api/v1/operatorx/runs`, sha256 `15fb5be0…`; per run `/runs/<id>`, per result `/runs/<id>/results/<index>`). The H200 runs:

  | run | date | image (vLLM) | testlists | sha256 of `/runs/<id>` |
  |---|---|---|---|---|
  | 45500696749 | 11-24 | `nightly-8ca76632` (−1475) | gemm_qwen3_5, moe_qwen3_5 (2108 ok) | `6d83c3c9…` |
  | 45500701079 | 11-24 | `nightly-8ca76632` | attn_qwen3_5 (1485 ok) | `ccefcb19…` |
  | 44435746862 | 11-19 | v0.33.0 (−3193) | attn_deepseek_v4 | `2c53c645…` |
  | 43260858566 | 11-12 | v0.33.0 | attn_deepseek_v4/kimi_k3/minimax_m3 | `895db20c…` |
  | 43084623087 | 11-11 | v0.33.0 | moe_deepseek_v4/kimi_k3/minimax_m3 | `11adf021…` |
  | 43084619443 | 11-11 | MiniMax custom image (`8744dd2f`, not on main) | 7 gemm testlists, 10,111 cases | `e11b94ce…` |
  | 3629xxxxxxx | 09-24..28 | `nightly-cd10ed6f` (−5686) | gemm, moe, attn | see `/tmp/trsurvey/ix/opx/meta.json` |

  - H100 has the same `8ca76632` pair (45500686987 `91f6854d…`, 45500692160 `36901c99…`).
  - B200 runs use `40941f2c` (−2620) or the MiniMax custom image (45500704182 `414135d1…`, 45500707047 `4df63cce…`).
- **Not yet in the DB (GitHub artifacts only, saved):** H200 runs at `8ca76632`:
  - **49657790266** (12-15): DeepSeek-V4 and MiniMax-M3 GEMMs, DeepSeek-V4 MoE, Qwen3.5 MoE.
  - **49654645571** (12-15): mixed images `8ca76632`, v0.33.0 and MiniMax custom.
  - H200 runs at `39983a5e` (−3795): 49629179382, 48653892751, 48658609150 and 48419296119 (`attn_formats`, `moe_formats`, `gemm_formats` dev testlists).
  - H100 run 49657859045 at `8ca76632`.
  - B200 `*_formats` runs at `39983a5e`: 48653911893, 48658627791, 48253441828, 48239862940 (`gemm_qwen3_5`).
- **Use for BLIS:**
  - L4: compare BLIS's chosen kernel class and tile per (op, shape, dtype, TP/EP) with `vllm_kernels` and the dominant mangled name. DeepGEMM and CUTLASS template arguments give the tile and cluster config; `nvjet` names identify the cuBLAS heuristic choice per GEMM shape.
  - L5: per-kernel time and launch geometry on H200 for the same shapes.
  - Caveat: this is vLLM `8ca76632`, not the pin. Re-check any selection rule that changed between v0.34 and v0.35 in the source (`src-vllm-pin`) before treating a mismatch as a BLIS error.

### K2 detail: kernrec

- **Recorder:** `vllm-project/ci-infra` `buildkite/ci_selector/recorders/kernrec/` (HEAD `c43eb6a3`). It is a CUPTI injection library armed on scheduled "Full CI" runs of the public `vllm/ci` pipeline.
- **Publishing:** `collect.sh` builds `kernel_table.json.gz` (version 3: `names[]`, and `rows{step_key:{kernels[idx],backend,trace_complete,passed,complete,dropped,jobs,processes,shards}}`). It publishes it with `kernel_symbol_map.json.gz` to `https://vllm-ci-selector.s3.us-west-2.amazonaws.com/ci/kernrec/<commit>/`. The bucket is public-read, with no listing; `latest.json` names the newest.
- **At the pin `3b3ffc97`:**
  - `kernel_table.json.gz`: sha256 `a459ad102349f174ea5f09aadc09f1fbc9ebfb0c0bfa33244e8f3f7f6315ee02`, 482,588 B. 257 rows, 20,569 names.
  - Name families: `nvjet` 5,244, `cutlass` 4,330, `sm100` 4,069, `deep_gemm` 2,144, `triton` 1,091, `flashinfer` 462, `fmha` 293, `flash_fwd` 223, `sm90_xmma` 55, `nccl` 41, `fused_moe` 25.
  - `kernel_symbol_map.json.gz`: sha256 `8b83a37d7243592dd5b6b3386ced676866c9bcee3723a21461455023c8e2ee24`.
  - Both were read in memory and not kept.
- **Other published commits within ±300 of the pin** (found by probing every main commit 11-01..12-18; 89 published in total): `13b5165c` (−357), `653a5d1d` (−322), `5bfbdca9` (−264), `e6c9c458` (−226), `1bd0ced1` (−144), `281bfa5e` (−120), `f7a4f898` (−94), `b338d208` (−80), `8e2ee500` (−58), `cc5391ef` (+65), `e375d681` (+162), `7db633e1` (+235), `b6ff8524` (+280), `31ee9563` (+338), `a4eb68bd` (+372). The full list is in `/tmp/trsurvey/kernrec_hits.txt`.
- **Use for BLIS:**
  - **Presence check (L4):** every kernel family BLIS lowers an op to for a given model on H200 should appear in that model's step set. Conversely, kernels in the set that BLIS never prices flag missing ops.
  - The 8xH200 lm-eval steps are full serving runs of DSR1, DSV3.2 and Nemotron-3-Super at the pin, with TP and DP variants.

### K3 detail: InferenceX server logs

- **Access:**
  - File list: `/api/v1/server-log-files?id=<id>`.
  - Content: `/api/v1/server-log?id=<id>&file=<path>&download=1`. The engine log is `srt-single-node-logs/logs/worker-*_agg_w0.out`.
  - Availability: `/api/v1/log-availability?ids=…`.
- **Samples read** (only selection lines grepped; the files were deleted):
  - id 449412, vLLM v0.35.0, H200, DSV4.1-Flash, TP4: log sha256 `654d22156233ce12a5d981a495f55a451d46be68c557b163b577f233e67da5bd`. Contains:
    - "Backends selected for DeepseekV41ForCausalLM": `FLASHMLA_SPARSE_DSV41 [kv_cache=fp8_ds_mla]`, `DEEPSEEK_SPARSE_SWA`, `DEEPSEEK_V41_INDEXER`, `BF16Mxfp8LinearMethod`, `EmulationMxfp8LinearKernel`, `HummingIndexedExperts [w=float4e2m1, a=float8_e4m3fn]`; and the same for the DSpark draft.
    - The all-reduce order for `tp:0` (`FLASHINFER, CUSTOM, SYMM_MEM, PYNCCL`) and `ep:0` (`PYNCCL`).
    - The CUDA graph mode `FULL_AND_PIECEWISE`, breakable graphs, and the FlashInfer autotune cache key.
  - id 449118, SGLang v1.0.0, H200, Qwen3.8-Flash-Next, TP2/EP2 EAGLE: log sha256 `19c9da7bd28961b26d877703ec2b4ba77c54a8b953480a7154b04ae26738bc28`. Contains:
    - `server_args` (`attention_backend` flashinfer, `linear_attn_backend` triton, `moe_runner_backend` auto, `fp8_gemm_runner_backend` auto).
    - "Using FlashInfer GDN kernels" and "Linear attention kernel backend: decode=flashinfer, prefill=flashinfer, verify=flashinfer".
    - "FlashInfer AllReduce Fusion … backend=trtllm".
    - A Triton MoE default-config miss for `E=256,N=640`.
    - CUDA-graph capture batch and token lists.
    - Zero `NCCL INFO` lines.
- **NVIDIA runs since 11-15 with logs** (from the saved `r4data/inferencex/meta/agentic.json`):

  | GPU | Engine | Model | Image | Runs |
  |---|---|---|---|---|
  | H200 | vLLM | DSV4.1-Flash | v0.35.0 | 32 (449263-449425) |
  | H200 | vLLM | MiniMax-M3.1-Flash | `8ca76632` | 8 |
  | H200 | SGLang | Qwen3.8 | v1.0.0 | 29 (449114-449304) |
  | H200 | SGLang | Qwen3.8 | `3079fec2` (+1285) | 19 |
  | H200 | SGLang | Qwen3.8 | `ef615896` (+1496) | 19 |
  | H200 | SGLang | Qwen3.8 | v0.5.23 | 10 |
  | H200 | SGLang | GLM-5.3-Flash | v1.0.0 | 11 |
  | H200 | SGLang | GLM-5.3-Flash | `2e64d25d` (+1726) | 11 |
  | H200 | SGLang | DSV4.1-Flash | `0361759a` (+502) | 10 |
  | H100 | vLLM | DSV4.1-Flash | `f07ca063` (+61) | 8 |
  | H100 | vLLM | DSV4.1-Flash | `1b7ddf0e` (−422) | 8 |
  | H100 | vLLM | DSV4.1-Flash | `5a6706eb` (+696) | 8 |
  | H100 | SGLang | GLM-5.3-Flash | v1.0.0 | 6 |
  | H100 | SGLang | GLM-5.3-Flash | `3079fec2` | 6 |
  | B200 | SGLang | Qwen3.8 | `888fd080` (+256) | 18 |
  | B200 | SGLang | Qwen3.8 | `a8ac8659` (−279) | 5 |
  | B200 | dynamo-SGLang | Qwen3.8 | `96367507` (+177) | 9 |
  | B200 | SGLang | DSV4.1-Flash | `11249fb5` (+972) | 7 |
  | B200 | vLLM | DSV4.1-Flash | `f5d93296` (−1941) | 11 |

### K4 detail: SGLang CI logs

- The files and their hashes are in `DATA_SURVEY_R4.md` / `_HW.md` (`r4data/sglang-nightly-logs/`, `sglang-weekly/`, `bw-sglang/`, `h100-sglang/`).
- **Nearest the pin:** nightly run 45630467458, job 139262304367 (`0ebfaa35`, −18, `8-gpu-h200`; file sha256 prefix `83da49bd91e06917`). It has 20 server starts:
  - `attention_backend`: dsa ×13, fa3 ×7.
  - `moe_runner_backend`: auto ×13, deep_gemm ×3, flashinfer_cutlass ×4.
  - deepep a2a ×3.
  - 116 DeepGEMM JIT kernel-shape lines.
- The H200 weekly job 145882332991 (`291fbfcc`) logs:
  - Triton default-config misses for `E=257,N=256 fp8 [128,128]`, `E=32,N=2048 fp8`, `E=64,N=176`, `E=8,N=1408` and `E=256,N=256/512` on `NVIDIA_H200`.
  - 389 DeepGEMM JIT lines.
- **There is no SGLang counterpart to K1 or K2:** SGLang CI uploads no profiler traces and no kernel-name records at the pin. Its kernel-bench nightly (`DATA_SURVEY_R4_HW.md` §2.2) covers small ops only, on H100 and B200, not H200.

## Sources checked and found empty or unusable

| Source | Finding |
|---|---|
| vLLM CI (`.buildkite` at the pin) | no nsys, torch-profiler or `NCCL_DEBUG` step |
| vLLM `perf-eval` (`a685abb5`, README "Nsight Systems traces", added 2026-10-06 in `dbb9c0a`) | nsys traces on H200 and B200 exist as Buildkite artifacts, but the pipeline is private (`buildkite.com/vllm/perf-eval` → 403). `vllm/ci` and `vllm/performance-benchmark` are public |
| ci.vllm.ai `/api/perf` | metrics only; no trace or log link |
| InferenceX `profile.yml` (torch-profiler trace artifacts) | 298 runs, the last on 2026-10-23 (failed/cancelled) and the last success on 09-03; artifacts expired (API returns 0) |
| InferenceX CollectiveX (`/api/v1/collectivex/runs?version=1`) | EP dispatch/combine timing only; `NCCL_DEBUG=INFO` is used only to diagnose EFA GDA. No algorithm or protocol records |
| PyTorch `pytorch-integration-testing` `vllm-profiling.yml` | weekly torch traces to S3 (180 days), but on A100 with OPT-125m only |
| SGLang CI workflows at the pin | no profiler or trace upload; `NCCL_DEBUG=INFO` only in an AMD RCCL test |
| `ai-dynamo/aisim-data` `collection_meta.yaml` | collector, image and row counts; no kernel names. Kernel-level tables are op latencies without names (see `DATA_SURVEY_R4_HW.md` §2.1) |
| HF `flashinfer-ai/flashinfer-trace` | last updated 2026-06-09: too old |
| Engine blogs (LMSYS SGLang v1.0 announcement 2026-12-04; vLLM docs for `vllm bench forward --profile-dir`) | no attached H200 trace. `vllm bench forward --profile-dir` (vLLM PR #61692, **in the pin**) writes per-case `.kernels.json` and Perfetto traces, but nobody publishes its output |
| `NCCL_DEBUG=INFO` on NVIDIA near the pins | none found in any public CI, InferenceX log or blog |

## Recommended use (H200 first)

1. **L4, vLLM:**
   - Score BLIS's kernel selection against K1 `vllm_kernels` and the dominant kernel names for the DeepSeek-V4, MiniMax-M3 and Qwen3.5 GEMM/MoE/attention shapes at `8ca76632`.
   - Cross-check presence against the K2 sets at the pin itself for DSR1, DSV3.2 and Nemotron-3-Super on 8xH200.
   - Confirm the attention, linear and MoE classes and the AR order with the K3 v0.35.0 DSV4.1-Flash tables.
2. **L5, vLLM:** K1 per-kernel time and launch geometry per shape on H200. It is the only public per-kernel timing for these engines on H200, so treat it as one release off the pin. Run a same-shape comparison, with the gate declared before opening values.
3. **L4, SGLang:**
   - K3 (v1.0.0 H200 Qwen3.8 and GLM-5.3-Flash) and K4 (`0ebfaa35` H200 GLM-5.2 and Nemotron) for backend choice.
   - DeepGEMM kernel-type and shape lines, and Triton config fallback lines.
   - There is no per-kernel name or timing set for SGLang on H200.
4. **L5 step level, SGLang:** K5 (0.5.23 Qwen3.8 step captures) gives per-step device time against batch composition.
5. **B200:** K1 B200 runs (`40941f2c`, MiniMax custom image, `39983a5e`), the K2 B200 rows (46 at the pin) and the K3 B200 SGLang `888fd080`/`96367507` logs.
6. **H100:** K1 at `8ca76632` (gemm/moe/attn Qwen3.5 and the 12-16 DSV4/MiniMax set), the K2 H100 rows (28) and K3 vLLM `f07ca063` (+61).

## Downloads (artifacts about to expire)

- **Saved:** `~/.cache/blis-invariance/r4traces/operatorx-gh/<run>/<artifact_id>/a.zip`.
  - These are all 159 unexpired artifacts (manifests, shards and summaries) of successful `operatorx-sweep.yml` runs since 2026-11-01, 94 MB in total.
  - Retention is **14 days**: they expire between 2026-12-21 and 2026-12-31.
  - `MANIFEST.tsv` (run, artifact id, name, created, expires, zip sha256) has sha256 `97ce71b3ddd6824f1d7f8f03a97ab81eee3eccaa0164757beb7496a5525475bf`.
  - Fetched from `https://api.github.com/repos/SemiAnalysisAI/InferenceX/actions/artifacts/<id>/zip`.
- **Key H200 zips** (zip sha256):
  - Run 49657790266, `8ca76632`, expiring 12-29:
    - manifest 16933589215 `3c7c813d…`
    - summary 16938391532 `4eef6cab…`
    - shards 16935158204 `0230aee6…`, 16935539606 `68790189…`, 16936008126 `24822cc4…`, 16936492697 `9e804041…`, 16937087611 `1658536b…`, 16937128839 `ea93a82f…`, 16938705419 `d8a85352…`, 16938840676 `51769884…`
  - Run 49654645571, mixed images, expiring 12-29: manifest 16932383479 `602f5239…`; 10 shards, listed in `MANIFEST.tsv`.
  - Run 49657859045, H100 at `8ca76632`, expiring 12-30: manifest 16935710297 `a7b7da39…`.
- **Not downloaded (not expiring):** kernrec S3 tables, InferenceX DB and server logs, aisim-data, SGLang job logs (already saved in rounds 2-4).

## Provenance (fetched 2026-12-19 UTC)

- **Repos read:**
  - `vllm-project/perf-eval` `a685abb587da83c01640e06256ac1c67a8054cc7`
  - `vllm-project/ci-infra` `c43eb6a3359064ebfdb83fb87f438f4254f49173`
  - `vllm-project/vllm-dashboard` `ccd0ed52ef4ec3acfd46edaeba0e50c3f1c58240`
  - `SemiAnalysisAI/InferenceX` main (2026-12-19; `operatorx/`, `.github/workflows/profile.yml` sha256 `2a8fb1a2…`)
  - `SemiAnalysisAI/InferenceX-app` main (API routes)
  - `pytorch/pytorch-integration-testing` main
- **kernrec:** `latest.json` named commit `20ede350` (build 111672, 2026-12-17). The probe covered 3,759 main commits from 11-01 to 12-18 with HEAD requests only.
- **OperatorX DB:** run metadata for the 49 NVIDIA runs is in `/tmp/trsurvey/ix/opx/meta.json` (image, software, counts, per-run sha256; no values).
- **aisim-data:** `profiling.jsonl.gz` for Qwen3.8 H200 SGLang 0.5.23 TP2/EP2 c8 seed42, sha256 `f968496182de355c5a82013e8f5869f4204c8e5978333c29d1e72ecbf17aec40` (80,491 records; structure only).
- **Scripts** (`/tmp/trsurvey/`):

| Script | sha256 |
|---|---|
| `probe_kernrec.sh` | `721aae8ce9b4e73708cb98ad9fd6b76cad3cde72d4853b6f45962f119aaa6ecd` |
| `kernrec_meta.py` | `7145ffabcb79c3c4cfe336d6e7ddc65ce39b8cb9b0fc2156e0ff40259d434f3e` |
| `opx_meta.py` | `b8487494c98b50c9931d82dd371efcbe230557273c968386e196160ab51a8b4f` |
| `opx_zipmeta.py` | `7aee1956e7a1af7302dbffa2e60b1cd1d674f106c8284ccf3930739b7437f235` |
| `opx_man2.py` | `db54f316b111fac7d807272e4898af59d90460b2024fed9e17739f2eb73b1031` |
| `opx_kn.py` | `8c4aa92ac1be31c2371cb3b2fee29e66e76f9226b900070efcffc6b2af7939f4` |
| `hf_peek.py` | `d76ea4f84d54399d1ddfec47f8a9865cc27f4b10ae3b135a1a357edc5a0ac1a5` |
