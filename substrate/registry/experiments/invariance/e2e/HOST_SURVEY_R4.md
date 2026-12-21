# HOST_SURVEY_R4: public measurements of per-step host (CPU) overhead, vLLM and SGLang

Round 4, item A2/A3 follow-up (ATTRIBUTION_R4 §5: "a host-side CPU trace of one PIECEWISE decode and one
eager prefill step"). Survey date 2026-12-20. Pins: vLLM 0.35.0 at `3b3ffc977c` (2026-12-07), SGLang 1.0.0
(2026-12-04). Rule: GPU traces are found, never generated (DESIGN_R4 §2.6 rule 5). Downloads are under
`~/.cache/blis-invariance/hostovh/<name>/` (not committed). The values below are derived values with their
source URL and the sha256 of the snapshot taken (first 16 hex digits). θ host terms are scoped `HostCPU`, so
each source's host CPU is named where it is stated.

## 1. Verdict

**No usable host-only row exists for the joint fit today.** No public source gives a host measurement for a
model, step and version that BLIS's layered core lowers. The layered forward (`engines/vllm/core/lowering/forward.go`
`lowerForward`) lowers gpt-oss, MiniMax-M2, Gemma-4, DeepSeek-V4 and Kimi. Every clean host-bound measurement
found is of the Qwen3.5 family (Qwen3.6-35B-A3B, Qwen3.8-27B), which falls into `default: return nil`, or of
SGLang, which has no layered host counts. A row cannot be formed without counts at the same model, batch and
version, and making the counts would be new L6 lowering work. So PREREG3 amendment 6 is **not** written, `r4fit/joint.py`
is unchanged, and t_host, t_pyop and t_frame do not move.

The sources do give three facts that need no BLIS counts (§3), and they make one cheap matched row possible (§4).

## 2. Sources

Distance is counted in commits to the pin (GitHub compare API, 2026-12-20).

| # | Source | Version (distance to pin) | Host CPU | GPU | What it measures | Usable as an L6-matched row? |
|---|---|---|---|---|---|---|
| H1 | InferenceX OperatorX GH artifacts (159 zips, `~/.cache/blis-invariance/r4traces/operatorx-gh`); code `SemiAnalysisAI/InferenceX@f7b0f325` `operatorx/runners/common/timing.py`, `profiling.py` | vLLM `8ca76632` (0.34.0rc1.dev672, -1475), 0.33.0, `39983a5e` | not recorded (`run.hostname` only) | H100, H200, B200 | per-op GPU time, eager (29,199 rows) and graph (28,899 rows); kernel timeline, `gap_us` | **No.** By design it hides host time. Timing spins the GPU for ~50 ms (`_SHIELD_CYCLES` 1e8) before the 10 iterations, and the profiler pass spins after every flush (comment: "so launches queue behind it and the timeline shows device time, not host gaps"). `gap_us` (8-14 us) is the device-side gap between queued kernels, not CPU time. Chrome traces (`OPERATORX_PROFILE_TRACE_DIR`) are not in the artifacts. |
| H2 | tgarg01/h100-vllm-profiling-results@3055905d, `runs/2026-10-09_qwen3.8-27b_bf16_initial` (nsys `cuda,nvtx,osrt`); `analysis/C6_graphs_vs_eager.csv` sha256 `fbea35dafd9e1ecd`, `config.json` `715b5ffde6ce5960`, `C1_phase_summary.csv` `ed24223cfe8b3ce2` | vLLM 0.31.0 (-4948), torch 2.13.0 | GCP a3-highgpu-1g: Intel Xeon Platinum 8481C (Sapphire Rapids; base 1.9-2.0, all-core ~2.9-3.0, max 3.3 GHz per GCP CPU-platform docs and third-party listings) | H100 80GB HBM3 | Qwen3.8-27B BF16 TP1 decode, ctx 512, enforce_eager (compile NONE, no graph) vs graphs, B=1 and B=32: step median, GPU busy %, kernels per step | **No**: Qwen3.5-family architecture, not lowered. Cleanest host-bound step found (GPU busy 38%). |
| H3 | vLLM PR #64825 (open), description (author's H200 run) | main `2eae56c4ba` (-2874) and `f905e7007` (-2148); Qwen3.5 runs with compile NONE and breakable graphs since #51012 (merged 2026-10-29, before the pin), and #63406 keeps the 512-token prefill-graph ceiling on Hopper, so at the pin a 1k prefill is eager as measured | not stated ("96 cores") | H200 NVL | Qwen3.6-35B-A3B-FP8 TP1, one 1k-token eager prefill, nsys: span 85 ms, GPU busy 20.6 ms, 1,512 eager kernels, median launch gap 40-120 us. Snapshot sha256 `97508f198ae3e820` | **No**: not lowered |
| H4 | vLLM PR #64825, comment by carmenlok | main `f905e7007` (-2148) | AMD Threadripper PRO 9975WX (Zen 5), clock capped at 5.5 (stock) / 3.0 / 2.0 / 1.2 GHz; 4 cores at 2.0 GHz same as all cores | RTX PRO 6000 Blackwell Max-Q | the same 1k eager prefill, median of 20: 38.1 / 53.2 / 79.5 / 125.1 ms; GPU-bound floor ~40 ms | **No**: not lowered. Gives the clock law (§3b). |
| H5 | vLLM PR #64825, comment by Noman654 | vLLM 0.31 | not stated | H100 80GB | Qwen3.8-27B-FP8 mixed steps of 512-2,048 tokens: GPU 67% busy over 4 s; py-spy shows the main thread launching kernels | No (aggregate only) |
| H6 | vLLM issue #59534 | v0.25 vs v0.26 (FA K/V-view change); environment v0.30.0 (-5649), torch 2.13 | not stated | 8xH100 TP8 | torch-profiler CPU time per FA attention call: K/V view ops `unbind`+2x`select` 11.6 us vs `transpose`+`split`+2x`narrow` 17.0 us; `unified_attention_with_output` 134.1 vs 155.2 us. Snapshot `a29922732640041c` | Partly: the op is the L6 `attn.forward_fa` + `attn.kv_cache_update` pair (counted at the pin), but the times are under torch.profiler, which inflates host time (~3.2x in arXiv 2605.30571), the model is not named, and the CPU is not named. |
| H7 | vLLM issue #64572 | main `4e0ad5720` (-2894), torch 2.14.0, Python 3.12.3 | not stated (RTX 5090 desktop) | RTX 5090 | host time per call, no profiler, N=2000: `transpose`+`split` 5.23-5.44 us; plus 2x `view(fp8)` 6.97-7.23 us; cached hit 0.12 us. Snapshot `fe9ef0ad82b68e08` | No (micro, CPU unknown). It is the only clean per-binding figure: **about 0.9 us per `view` binding**, 5.3 us for the transpose+split chain. |
| H8 | vLLM PR #64890 | base `8581ff06`, torch 2.14.0 | macOS arm64 (Apple Silicon), CPU-only | none | host view access, quantized Triton KV views: 2.47-3.33 us before, 0.115 us cached. Snapshot `f9bbbb8e33ff3b50` | No (arm64 host, not a serving CPU) |
| H9 | vLLM PR #42131 (via search) | older (decode fast path) | not stated | B200 | scheduler 0.2 -> 0.04 ms/step, prepare_inputs ~0.05 ms saved | No (scheduler/input prep, not counted per action) |
| S1 | SGLang PR #51885 (merged 2026-11-20) | `ea442ff4` (v1.0.0 is 37 ahead / 153 behind: same release window) , torch 2.14.1 | not stated (A800 server, cores 0-31 pinned) | A800-SXM4-80GB | Qwen3-30B-A3B W4A16 Humming MoE, graphs off: eager decode step B=1 65.4-69.6 ms; one eager MoE layer 302-332 us at 1-128 tokens (host-bound), `prepare_buffers` 48.1 -> 29.1 us. Snapshot `893b31555b52c6e0` | No: SGLang has no layered host counts |
| S2 | SGLang PR #56519 (open) | main, Dec 2026 | not stated | 8x GB300 | DSpark decode: -14 and -11 us/step from removing per-step Event allocation and D2H copies | No (deltas only) |
| S3 | SGLang PR #4790 (2025, closed) | 2025 | not stated | A800 | +1% throughput from dropping one event in the overlap scheduler | No |

Searched with no host-time result: vLLM and SGLang issues and PRs for "CPU overhead", "host overhead", "python
overhead", "launch overhead", "launch-bound", "nsys", "zero-overhead"; the web for PyTorch per-op dispatch cost on
a named Xeon (only rules of thumb, 1-5 us per op, already the t_pyop band source). No public nsys/Chrome trace with
CPU rows at or near the pin was found, as TRACE_SURVEY_R4 found.

## 3. What the sources settle without BLIS counts

**(a) Host cost per eager launch does not depend on batch (H2, SPR 8481C, v0.31, compile NONE).**
B=1: 60.54 ms per step, 2,464 launches, GPU busy 38.4%, idle 37.6 ms. B=32: 64.52 ms, 2,592 launches, busy 45.3%.
The step is host-bound, so host per launch is 60.54/2464 = **24.6 us** at B=1 and 64.52/2592 = **24.9 us** at B=32.
At about 3.0 GHz all-core this is roughly 74k cycles per launch. This supports the L6 form: host counts depend on the op
sequence, not on B. It is per launch, not per action, so it is an aggregate and does not split t_host, t_pyop and t_frame.

**(b) Eager host time scales as 1/f_CPU (H4, Zen 5).** At 1.2, 2.0 and 3.0 GHz the eager 1k prefill takes
125.1, 79.5 and 53.2 ms, all above the ~40 ms GPU floor. ms x GHz = 150, 159 and 160, so about **155-160 M cycles
per step**, constant, and the same with 4 cores as with all of them. Host work is single-thread and compute-bound. So a
`HostCPU`-scoped θ carries across CPUs of one microarchitecture as cycles/f, and the scope can name the CPU model and
clock. At 5.5 GHz the host would be ~29 ms < GPU 38 ms, which matches the observed GPU-bound 38.1 ms.

**(c) The serving host is ~3x slower than a fast desktop for the same step (H3 vs H4).** The same model, step and
config near the same commits: 85 ms span on the H200 NVL host (1,512 launches, ~56 us per launch) against ~29 ms of host at
5.5 GHz Zen 5. A micro-benchmark taken on a desktop (H7, H8) therefore cannot price a serving CPU without the
host-CPU scope. H7's ~0.9 us per view binding, scaled by ~3x, is ~2.7 us, which lies inside the t_pyop band
[0.5, 15] and close to the fitted 2.96 us. This is a consistency check, not a fit: H7's CPU is unknown.

Per-launch host prices differ between models: ~25 us (H2, dense hybrid decode, SPR) and ~56 us (H3, MoE hybrid
prefill, unknown 96-core host). A per-launch price is not invariant; it depends on the Python path behind each
launch, so counts are needed. This is the L6 argument restated with data.

## 4. Cheapest defensible next step (reported, not fitted)

1. **Matched rows from H2/H3/H4 (best value).** Lower the Qwen3.5 family (`Qwen3_5*ForConditionalGeneration`,
   GDN hybrid; catalog has `qwen3.6-35b-a3b`, `qwen3.8-27b`) on the layered core, with the compile-NONE
   module-frame counts that `host_counts_l6.json` `eager_prefill.module_forward` lists as **open**. Then:
   - H2 gives two host-only decode rows (B=1, B=32) on a named CPU (SPR 8481C). Its measured 2,464 / 2,592
     launches per step check the launch count *separately from* the price. That is the count-vs-price split A2 needs.
   - H4 gives four prefill rows on one named CPU at four clocks, a direct test of the 1/f scope.
   - H3 gives one H200-host row (CPU unnamed; band only).
   The version gap (v0.31 for H2, -4948) needs the counts at that version, or a code diff showing the eager
   path is unchanged up to the pin.
2. **Per-launch band check (cheap, no fit).** Price an eager decode of a lowered dense-attention model with the current θ
   and report host/launches. Compare it with the 25-56 us per launch of §3a/§3c. A value far outside that range flags the
   price (or the counts) without fitting anything.
3. **CPython per-call proxy for t_frame.** The public pyperformance results (speed.python.org) give call
   benchmarks on a named machine. They price a bare frame (tens of ns) and so bound t_frame from below only.
   This is weaker than 1 or 2 and is not used.

Nothing here was fitted. θ (`h200-r11a`, `h200-tframe`) is unchanged.
