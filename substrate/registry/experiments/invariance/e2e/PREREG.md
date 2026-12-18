# E2E pre-registration (amendment 7, E1/E2): declared 2026-12-18, before any e2e metric value is read

Status: DECLARED 2026-12-18. Git is unavailable (OneDrive will not serve a pack file), so the declaration is fixed by this file's sha256, recorded in ITERATIONS.md before any scoring.
Nothing below is based on a metric value: see DATA_SURVEY.md for how only metadata was read.

## 1. Source and epoch

The data is InferenceX, the H200 single-node vLLM nightlies of the **v0.10.2 epoch**:
- runs from 2025-09-29 to 2025-10-28;
- image `vllm/vllm-openai:v0.10.2` (tag only: no digest was recorded, a known gap);
- client `kimbochen/bench_serving@499c0b1`.

| Model | Type | Launch script blob | Repo sha |
|---|---|---|---|
| openai/gpt-oss-120b (MXFP4) | MoE | `benchmarks/gptoss_fp4_h200_slurm.sh` a71bf40220 | 372a8dc6e2 … ac1998a504 |
| nvidia/Llama-3.3-70B-Instruct-FP8 | dense | `benchmarks/70b_fp8_h200_slurm.sh` eb46455bc2 | same range |

- A cell is (model, TP ∈ {1,2,4,8}, ISL/OSL ∈ {1k/1k, 1k/8k, 8k/1k}, conc ∈ {4,8,16,32,64}). That gives 120 cells.
- Each cell has 23-27 nightlies.
- A nightly belongs to the epoch only if its run's head_sha holds the two script blobs above. That list is fixed by `scripts/infx_epochs.py` before any value is read.

Why this epoch:
- It is the only public H200 set with a concurrency sweep and more than 5 repeats of an identical configuration (image, script and client), on both a MoE and a dense model in the catalog.

Known costs:
- vLLM 0.10.2 is far older than the BLIS pin (0.35.0). Lowering must follow 0.10.2's source.
- The runner cluster (cw/nb/nv) of each nightly is unknown.
- MiniMax-M2.7 and GLM-5.3 are not available. DeepSeek-R1/SGLang is a candidate extension only, and only after its image for Sep-Oct is resolved.

Secondary source:
- The vLLM CI perf spot check runs gpt-oss-120b TP4 and MiniMax-M2.5 TP4+EP at 8k/1k, conc 128, on the nightlies nearest the pin (`899943466f2d`, `f07ca06331e1`).
- It is scored separately. It is never pooled with the primary source, and has no noise floor of its own.

## 2. Split (fixed now; it follows BLIS's ledger, so it was not chosen by us)

The ledger roles are a seeded draw made before this experiment.

**Development** = ledger `fit` cells: 35 cells (gpt-oss 17, Llama 18). BLIS-today has already fit on these.
- gpt-oss:
  - tp1 8k1k c8
  - tp2 1k1k c4/8/16; 8k1k c16
  - tp4 1k1k c4/64; 1k8k c4/8/16/32; 8k1k c4/8/16
  - tp8 1k1k c64; 1k8k c4; 8k1k c4
- Llama:
  - tp1 1k1k c64; 1k8k c8/16; 8k1k c4/8/16/32
  - tp2 1k1k c4/8/16; 1k8k c4/8/16; 8k1k c8
  - tp4 1k8k c16
  - tp8 1k8k c16/32; 8k1k c4

**Held-out** = ledger `anchor` cells: 15 cells.
- gpt-oss: tp1 1k1k c8/32; tp1 1k8k c16/32/64; tp2 1k8k c8/64.
- Llama: tp4 1k1k c4/32/64; tp4 8k1k c4/8; tp8 1k1k c4/8/64.

**Not touched**: the 70 sealed cells (ledger select/validate/held). They stay the project's hold-out and are never read here.

Other epochs (v0.11.x) and other models may be added only by a dated amendment declared before they are read.

## 3. Metrics and aggregation

Per nightly row, three metrics:
- `median_ttft`;
- `median_itl` (primary) and `median_tpot` (reported);
- `output_tput_per_gpu`.

Per cell and metric:
- measured value m = median across the cell's nightlies;
- error = |sim − m| / m.
- E1: the median error over the held-out cells is at most 10%, for each metric.
- Also reported: p90 error, per-model breakdown, and the development error.

## 4. Noise floor (from repeats)

Per cell and metric:
- σ = 1.4826·MAD of log(value) across that cell's nightlies.
- Floor for a single run: a perfect model scores median |rel err| ≈ 0.674σ.
- Floor for the cell median: 0.674σ·1.2533/√n.

Reporting:
- Both floors are reported next to every error.
- The pooled floor is the median over cells.
- The floor includes variation across clusters and nights, which this data cannot separate.
- A cell with fewer than 10 nightlies is reported but excluded from E1.

## 5. BLIS-today baseline (E2)

1. Run `blis run` at this worktree's base commit, with the embedded catalog and registry and no changes, on every cell, using the scenario and workload of section 6.
2. Score it identically to section 3.
3. Run it again at the candidate commit.

Notes:
- The engine stays pinned to vLLM 0.35.0, because BLIS has no 0.10.2 engine. This version gap is a named part of the baseline error.
- Development errors are flagged "in-sample for BLIS-today".

## 6. Settings to replicate (from the scripts at those shas and the client at 499c0b1)

Server (`vllm serve`):
- `--tensor-parallel-size TP`
- `--max-num-seqs CONC`: equal to the client concurrency.
- `--gpu-memory-utilization 0.9`
- `max-num-batched-tokens 8192`
- `async-scheduling: true`
- prefix caching off
- chunked prefill: V1 default (on)
- `max-model-len`: ISL+OSL+20 for 1k/1k, ISL+OSL+200 for any 8k shape
- gpt-oss only: `cuda-graph-sizes 2048`
- Llama only: `kv-cache-dtype fp8`
- `TORCH_CUDA_ARCH_LIST=9.0`
- one H200 SXM node, with only TP GPUs allocated (`--gres=gpu:TP`, exclusive).

Client (`benchmark_serving.py`):
- backend vllm, which uses `/v1/completions` with streaming;
- `--dataset-name random`, seed 0, so the same prompts run every night;
- input length uniform integer in [⌊0.8·ISL⌋, ISL] and output length in [⌊0.8·OSL⌋, OSL] (`--random-range-ratio 0.8`);
- prompts are decoded random token ids without re-encoding, so the server-side prompt length can differ from the sampled length (to be priced from the tokenizer);
- `ignore_eos`;
- `num_prompts = 10·CONC`, `--max-concurrency CONC` (a closed-loop semaphore), `--request-rate inf`, so all requests are ready at t0;
- one unscored test request before t0 serves as the only warm-up.

Metric definitions:
- TPOT = (E2E − TTFT)/(out−1) per request;
- ITL = per-chunk gaps, pooled;
- output throughput = Σ output tokens / (last completion − t0);
- InferenceX divides by the GPU count to get per-GPU throughput.
