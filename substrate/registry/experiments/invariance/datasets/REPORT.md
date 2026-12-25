# Public datasets on how cuBLAS/cuBLASLt (and other inference kernels) run on Hopper

Survey date: 2026-12-17. All downloaded material sits under `$BLIS_INV_CACHE/datasets/<name>/`. It was read as data only and nothing in it was executed. The extracted pairs are in `cublas_kernel_pairs.csv`, built by `$BLIS_INV_CACHE/scripts/build_csv.py`.

## Bottom line

- **No public dataset found sweeps shapes against the cuBLAS kernel it launches on H100 or H200 at scale.** Every real (shape → `nvjet_*` kernel) pair found comes from small, incidental captures: one vLLM layer trace, one GitHub issue, and one research write-up. Together they give **19 distinct bf16 (shape, kernel) pairs on Hopper**, written to the CSV as **49 observed launch rows**. A further **310 FP32/TF32 pairs** come from HTA's H100 Kineto sample trace (2023; see section P below), for a CSV total of **359 rows**.
- The large, well-run datasets either are not Hopper (FlashInfer-Trace is B200/GB200, the lrmbbj traces are A800, NYU GEMM is consumer GPUs) or have no kernel names (Vidur, Azure, KernelBench).
- **The best Hopper source with kernel names plus launch configurations, but no shapes,** is the rich7421 H100 SXM Nsight Systems SQLite profile. It records the cuBLAS version 12.8.3.14 and has full grid, block, register and shared-memory data for every launch. Shapes could only be reconstructed from the model architecture.
- **The Azure AI-benchmarking-guide FP8 cuBLASLt table is plausible** (1290–1382 TFLOPS on H100, about 65–70% of the 1979 TFLOPS dense FP8 peak). It is usable as an end-to-end throughput reference, with caveats: the algorithm is cuBLAS's first choice, L2 is warm, clocks are not locked, and no kernel names are recorded. (Correction: an earlier draft of this report wrongly treated 989 TFLOPS, the dense BF16 peak, as the FP8 peak.)

## Catalogue

Authenticity grades: **A** = primary raw capture from an identifiable producer with metadata; **B** = credible but derived, incomplete or summarised; **C** = unusable or rejected.

### Sources with cuBLAS kernel names on Hopper (used for the CSV)

1. **DGK1105/accelsim-llm-perf-power** (GitHub, MIT, commit a3d9ae3, 2026-09)
   - **What it is:** an NVBit/Accel-Sim trace of one decoder layer (`model.layers.12`) of Qwen2.5-0.5B, served by vLLM 0.27.1 with `enforce_eager` on an **NVIDIA H100 PCIe**.
   - **Versions:** driver 580.105.08; torch 2.13.0+cu130, so cuBLAS 13.0.x is bundled, but the exact build is not recorded.
   - **Contents:** `results/*/simulator_stdout.txt.gz` holds each of the 96 kernels with its real launch grid and block, plus the kernel name. There are 1 prefill and 7 decode passes. Cycle counts and power are simulated: AccelWattch with V100 coefficients, so the watts are relative only.
   - **Shapes:** not printed. Derived as follows:
     - M = grid.x of vLLM's `fused_add_rms_norm` launch (one CTA per token). This gives 10 for prefill (the README says 11 tokens) and 1 for decode.
     - N and K come from the Qwen2.5-0.5B config and the README's role table.
     - The tile and grid arithmetic is consistent with these shapes, e.g. gate_up N=9728 / 128 = 76 = 4×19 CTAs, and down-proj 16 N-tiles × split-K 3 = 48 = 4×12.
   - **Interesting finding:** cuBLAS uses split-K plus `splitKreduce` for the down-projection (K=4864) at M ≤ 10.
   - **Grade: A** for the kernel names and grids. The shape assignment is inferred, but checked against the tile arithmetic.

2. **NVIDIA/TensorRT issue #4955** (filed 2026-11-25; GitHub terms of service, no data licence)
   - **What it is:** 8 bf16 `nn.Linear` shapes (M×K×N = 1224/50 × …) run on an "H100 (sm_90), 96 GB". That is probably a GH200/H100-96GB part, so the SKU is ambiguous.
   - **Versions:** PyTorch 2.15.0+cu132.
   - **Methodology:** Nsight Systems kernel time, mean of 440 kernels inside NVTX ranges, random weights.
   - **Contents:** both the cuBLASLt kernel and the TensorRT kernel are given, but in **abbreviated form only** (e.g. "nvjet_sm90_tst 256x96"). There is no grid.
   - **Grade: B.** The reporter's repro scripts are included in the issue.

3. **NaciCankaya/hardware_rounding_error_predictor** (GitHub, Apache-2.0, commit 2d5a644)
   - **What it is:** a cuBLASLt heuristic inspector (`cublaslt_inspect.cu`, top-1 algo with tile, split-K and reduction scheme) plus torch.profiler, run on Qwen3-4B FFN shapes (M = 100, 250, 1000, 4000) on A100, L40S and H100.
   - **Contents:** only one H100 kernel name is published: down_proj M=100 → `nvjet_sm90_tst_64x104_64x10_4x1_v_bz_splitK_TNT` (split_k=3, WORKSPACE_OUTTYPE). The notebook output shows `kernel=none` for the other shapes. No CUDA version or SKU is given.
   - **Also useful:** an analysis showing that the nvjet cubins are not present as ELF in `libcublasLt` (the `.cask_resource` section is encoded).
   - **Grade: B.**

### Hopper sources with kernel names but no shapes

4. **HF `rich7421/fastvideo-wan-h100-sp1-nsys`** (CC-BY-4.0, 2026-05)
   - **What it is:** an Nsight Systems export (SQLite, 158 and 181 MB) of FastVideo running Wan2.1-T2V-1.3B on an **H100 SXM**, with an FA2 profile and an FA3 profile.
   - **Versions (from `TARGET_INFO_SYSTEM_ENV`):** CUDA 12.8.0, **libcublas 12.8.3.14**, cuDNN 9.7.0.66, NCCL 2.25.1, driver 580.95.05, nsys 2026.2.1, run on Modal.
   - **Contents:** `CUPTI_ACTIVITY_KIND_KERNEL` has every launch with grid, block, registers, static/dynamic shared memory, cluster dimensions and timestamps. The NVTX ranges have aten op names (`aten::mm, op_id=…`) **but no shapes**, because `record_shapes` was not used.
   - **cuBLAS kernels observed:**

     | Kernel | Grid | Block | Registers | Dynamic smem | Mean duration |
     |---|---|---|---|---|---|
     | `nvjet_tst_192x192_64x4_2x1_v_bz_coopB_TNN` | 2×66 | 384 | 168 | 213,196 B | 0.83 ms |
     | `nvjet_tst_192x192_64x4_1x2_h_bz_coopB_TNN` | 2×66 | 384 | 168 | 213,196 B | 2.76 ms |
     | `…_coopB_bias_TNN` | 2×66 | 384 | 168 | 213,196 B | 0.49 ms |

     All three launch 132 persistent CTAs. The profile also contains cuDNN `sm90_xmma_fprop_implicit_gemm_*` convolutions (the VAE) and FA3 `FlashAttnFwdSm90` (132 CTAs × 384 threads, 216 KB smem).
   - **Shapes:** could be rebuilt only from the Wan2.1 architecture, so none were added to the CSV.
   - **Grade: A** as a raw capture.

5. **GitHub issue snippets** that name a kernel without a full shape: JAX-Toolbox PR #2428 (H100: `nvjet_tst_256x128_64x4_1x2_h_bz_coopA_NNT`, shape not stated), nsys-ai #575, and NVIDIA forum threads. These are anecdotal and not tabulated.

### Hopper timing datasets without kernel names

6. **microsoft/vidur `data/profiling/compute/h100/*`** (MIT)
   - **Contents:** per-operator timing statistics (min, max, mean, median, std):
     - `mlp.csv`: attn_pre_proj, attn_post_proj, mlp_up_proj, mlp_down_proj, norms, rope, versus num_tokens and TP degree. Llama-2-7B has 1,044 rows × 58 columns.
     - `attention.csv`: prefill and decode attention versus batch, KV size, chunk size and backend; 58,632 rows.
     - `network/h100_dgx` and `h100_pairwise_nvlink`: all_reduce and send_recv versus size and number of workers.
   - **Models:** Llama-2-7B/70B, CodeLlama-34B, InternLM-20B, Phi-2, Qwen-72B.
   - **Missing metadata:** SKU (H100 DGX implied), library versions, clocks and L2 policy are not recorded in the CSVs. The paper describes CUDA-event timing with Sarathi/vLLM kernels.
   - **Related:** the HF `project-vajra/*-h100` and `nccl-*-h200-nvl` datasets are by the same group (they use .csv.xz files) and are similarly unlabeled.
   - **Grade: B.**

7. **Azure/AI-benchmarking-guide** (MIT, commit 8979d58)
   - **Files:** `Azure_Results/ND_H100_v5_results.md` and `ND_H200_v5_results.md`. Both are markdown summaries; no raw logs are published.
   - **Systems:**

     | | ND H100 v5 | ND H200 v5 |
     |---|---|---|
     | GPU | H100 80GB HBM3 | H200 141GB |
     | CPU | Xeon 8480C | Xeon 8480C |
     | CUDA | 12.6 | 12.8 |
     | Driver | 560.35.03 | 570.133.20 |
     | NCCL | 2.18.5 | 2.26.2 |
     | PyTorch | 2.5.1 | 2.7.0 |

   - **GEMM methodology:** `cublaslt_gemm` from a fork of SuperBench (`gitaumark/superbenchmark`):
     - curand uniform(-1,1) inputs, TN layout, FP8 e4m3, batch 1.
     - **Heuristic top-1 algorithm (no algo ID or kernel printed).**
     - 10,000 warmup and 1,000 timed iterations under one cudaEvent pair.
     - No L2 flush and no clock lock.
     - TFLOPS = m·n·(2k−1)/t.
     - Shapes: 1024³ … 32768³, 1024×2145×1024, 6144×12288×12288 and 802816×192×768.
   - **GEMM table, re-assessed:**
     - Reported dense FP8 e4m3: **H100** 274 (1024³), 1011 (2048³), 1217 (4096³), 1290 (8192³), 1377 (16384³) and 1382 (32768³) TFLOPS; 410.7 (1024×2145×1024), 1351 (6144×12288×12288) and 664 (802816×192×768).
     - **H200:** 403, 1135, 1249, 1269, 1305 and 1333 TFLOPS for the same cubes; 648 and 840 for the two odd shapes.
     - The dense FP8 peak for H100/H200 SXM is **1979 TFLOPS** (NVIDIA datasheet; 3958 is the with-sparsity figure; the BLIS catalog `h200.yaml` gives TFlopsFP8: 1979.0). The large cubes therefore reach 65–70% of peak, which is plausible for cuBLASLt FP8 with an FP32 accumulator under a sustained-power clock.
     - The small shapes are dominated by launch and latency effects, and they too look consistent.
     - It is odd that H200 is slightly *below* H100 on the large cubes despite identical compute. That fits clock and power variation; there is no lock and no repeat statistics.
   - **Caveats on the GEMM table:**
     - It is a single summary with no raw logs and no variance.
     - The cuBLASLt build is only "CUDA 12.6 / 12.8".
     - TFLOPS uses m·n·(2k−1).
     - The output type of the fork's FP8 path is not stated in the results.
     - Back-to-back launches keep the weights L2-resident for the small shapes, so small-shape TFLOPS are optimistic compared with inference, where each weight is read once.
     - No algo ID or kernel name, so no rows are added to the CSV.
   - **Other tables:**
     - HBM bandwidth (BabelStream): 2.90–3.18 TB/s on H100 and 4.00–4.57 TB/s on H200. Plausible.
     - nvbandwidth: H2D/D2H 51–55 GB/s and D2D read 672/778 GB/s.
     - NCCL AllReduce (nccl-tests, **NVLS, in-place, single node, 8 GPUs**): bus bandwidth from 1 KB to 8 GB, reaching 478.9 GB/s (H100) and 480.9 GB/s (H200). Plausible, and the most useful table here.
     - FlashAttention-2 forward (hdim 128, batch 2, seq 8192): 327.9 and 329.3 TFLOPS.
     - TRT-LLM throughput. The script now pins TRT-LLM v1.3.0rc14, but the version that produced the tables is not stated.
   - **Grade:** B across the board. Produced by Microsoft/Azure, plausible against hardware peaks, methodology readable in the code, but summarised only, with no raw logs.

8. **microsoft/superbenchmark** (MIT, commit d7135b7, v0.12 config)
   - **No published H100/H200 numbers anywhere in the repository** (configs, docs, website or tests/data). The H100 mentions are release notes and an "ND v5" configuration only.
   - **Methodology, `cublaslt-gemm`:**
     - TN layout. **Matrices are constant-initialised (A=1, B=2) upstream**, which skews power and clocks compared with random data.
     - The algorithm is the heuristic top-1 (`cublasLtMatmulAlgoGetHeuristic`, workspace 2·m·n). The optional `-a` autotune times the top-8 heuristic algorithms. **Neither the algorithm ID nor the kernel name is reported.**
     - Defaults: 20 warmup and 50 timed iterations under one cudaEvent pair. No L2 flush, no clock lock.
     - Output: m, n, k, batch, time_us, TFLOPS.
     - The ND v5 configuration (`azure_ndv5.yaml`) runs 4096³, 8192³ and 16384³ for fp8e4m3, fp8e5m2, fp64, fp32, fp16, bf16 and int8.
   - **Other microbenchmarks:** `kernel-launch` times an empty kernel in event mode and in wall mode (no CUDA-graph variant). There are also `cublas-function`, `gemm-flops` (cutlass_profiler; the SM90 FP8 filter is `cutlass3x_sm90_tensorop_*gemm_e4m3…`), `mem-bw`, `gpu-copy-bw`, `nvbandwidth`, `nccl-bw`, `nccl-lat` (warmup 20, 1000 iterations), `ib-loopback` and `dist-inference`.
   - **Test fixtures:**
     - `tests/data/cublaslt_ncu.log` is a real ncu capture: 2208×2048×5608 FP8 → `cutlass3x_sm100_tensorop_s64x256x32gemm_f8_f8_f32_f16_f16_64x256x128_1x1x1_0_tnn_align4_1sm_bias_f16_relu_aux_scalemax`, grid (9,32,1), block 384. It is **CC 10.0 (Blackwell), not Hopper**, so it was not added to the CSV.
     - `nvbandwidth_results.log` is from a GH200.
   - **Grade:** A for methodology and code; no Hopper data.

9. **HF `sayakpaul/kernel-benchmarks`** (2026-12-15; licence not stated)
   - **What it is:** FlashAttention-2/3, paged attention, activation, Mamba and FLA kernels run on L4, A100 and **H200**.
   - **Methodology:** HF Jobs; PyTorch 2.11.0, CUDA 13.0; 20 warmup and 100 timed calls; wall-clock and CUDA-event medians with raw samples kept; a throttle flag (4 H200 rows were power-capped); pinned kernel-hub revisions.
   - **Size:** 120 rows in total, 40 of them H200.
   - **Grade: A-** for secondary attention timing.

10. **KernelBench** (HF `ScalingIntelligence/*` and `Infatoshi/kernelbench-v3-runs`, CC-BY-4.0)
    - **Contents:** H100 reference timings (`ref_ms`) for fixed problems, including matmul shapes. They are eager/compiled PyTorch baselines recorded inside agent-evaluation runs.
    - **Gaps:** no kernel names, and methodology is only at the blog level.
    - **Grade: B-.**

### Rejected or not applicable

| Dataset | Reason |
|---|---|
| HF `lrmbbj/torch-profiler-traces` | Real Kineto traces with kernel names and grids, but the hardware is **A800-SXM4** (Ampere). Rejected; the 5 GB of files were deleted. |
| HF `flashinfer-ai/flashinfer-trace` (Apache-2.0) | Real serving-derived workloads and baseline timings, but every one of the 7,735 evaluated traces is **B200 or GB200**. Useful only for shape distributions. |
| HF `NYUGPUClass/GEMM_*` | Consumer and workstation GPUs only (2080 Ti, 1650, 4060 Ti, RTX Pro 6000), no Hopper. The "cuBLAS" rows report grid/block 16×16, 36 registers and 2,176 B of smem: a naive-kernel configuration, not cuBLAS. The launch columns look computed, not measured. Rejected. |
| HF `bcui2/NCU_report` | Real ncu reports on **GH200**, but for Triton, TileLang and cuTile kernels, not cuBLAS. A possible secondary source for GH200 roofline metrics only. |
| HF `sarimahsan101/Kernix-NCU-dataset`, `gittensor-model-hub/cuda-nsys-training` | LLM-training corpora generated by models or agents; no Hopper (A100, L4, T4, RTX 5090). Rejected as a data source. |
| HF `GPUMODE/kernelbot-data` | Competition submissions on MI300, B200 and others. Not cuBLAS, not Hopper. |
| AgentPerfBench (arXiv 2609.34683) | Claims 148k NCU kernel rows including H100, but the hosting is "[anonymized for review]". Unverifiable; follow up when it is de-anonymised. |
| AISimulate / AIConfigurator | Skipped as instructed. AIConfigurator ships per-SKU `gemm_perf` tables for H100/H200 measured through TRT-LLM, with timing but no cuBLAS kernel names. |


## P. PyTorch's own public data

**P1. PyTorch HUD benchmark data** (hud.pytorch.org; the pytorch/test-infra repo is BSD)
- **What it covers:** operator microbenchmarks, TorchInductor dashboards, gpt-fast/vLLM and TritonBench results, all on H100.
- **How it is stored:** the data lives in ClickHouse table `benchmark.oss_ci_benchmark_v3`. Its schema, in `test-infra/clickhouse_db_schema/benchmark.oss_ci_benchmark_v3/schema.sql`, has runners (GPU name and type), dependencies (versions), benchmark/model `extra_info` maps, and `metric.benchmark_values`. There are **no kernel-name fields**; shapes appear only inside `extra_info` or the model name.
- **Raw uploads:** they go to S3 bucket `ossci-benchmarks` (the upstream benchmark repository's upload_benchmark_results.py script).
- **Access:**
  - The S3 bucket returns **403 AccessDenied** to anonymous listing.
  - The HUD pages and the `/api/clickhouse/*` and `/api/benchmark/*` endpoints return **HTTP 429 behind a Vercel bot checkpoint**, both to curl and to the fetch tool.
  - **No public bulk export exists.** The data can be viewed interactively in a browser, but it cannot be downloaded authentically here.
- **Grade:** n/a (not retrievable). Its provenance is good (PyTorch CI on known runners), so it is worth an export request.

**P2. TritonBench** (`meta-pytorch/tritonbench`, BSD-3, commit b62cd9d)
- **Backends:** the `gemm` operator has `aten_matmul` (the baseline, i.e. cuBLAS via torch), `aten_tunableop_matmul`, Triton tutorial/persistent/ops, `pt2_*` max-autotune variants (with TMA on Hopper), streamk, and so on. `fp8_gemm` has H100 blockwise run configurations.
- **No committed results:**
  - The only data file is `operators/gemm/amd.csv`, an AMD shape list.
  - `benchmarks/tagging/tests/sample_kineto_trace.json` is a 1.7 KB **synthetic unit-test fixture** (kernel `triton_gemm_kernel_0d1d2d`, empty args). Rejected.
- **Where its H100 results go:** HUD (P1), via `.ci/test_infra/oss_ci_benchmark_v3.py`, which records latency/TFLOPS per backend and input. Kernel names are not uploaded.

**P3. Holistic Trace Analysis sample traces** (`facebookresearch/HolisticTraceAnalysis`, MIT, commit 6bdc67c)
- **`tests/data/h100/h100_trace.json.gz`** (5.9 MB) is a **real Kineto trace** with these properties:
  - `deviceProperties`: "NVIDIA H100", CC 9.0, 132 SMs, 95 GiB. That points to H100 NVL or a 96 GB part; the SKU is not stated.
  - Rank 1 of 2, NCCL, `record_shapes=1`.
  - Captured 2023-07 (from the timestamps). The torch, CUDA and cuBLAS versions are not recorded; mid-2023 builds would be CUDA 12.1-era cuBLAS.
- **Workload:** an FP32 training run (TF32 enabled): an MLP/transformer-like model with hidden sizes 256–4800 and 512 tokens, forward and backward.
- **Kernel events** carry grid, block, registers per thread, shared memory, warps per SM and duration. The CPU ops carry `Input Dims` and `Input type`.
- **Extraction method:** kernel → `correlation` → `cudaLaunchKernel` → innermost enclosing `aten::mm/addmm/bmm/baddbmm` on the launching thread.
  - Result: **310 unique (op, M, N, K, dtype, kernel, grid, block) pairs**, with mean kernel duration and launch counts. 54 GEMM kernels could not be matched.
  - Kernels seen: `sm90_xmma_gemm_f32f32_tf32f32_f32_{tn,nn,nt}_n_tilesize{64x64,64x128,128x64}x32_warpgroupsize1x1x1_execute_segment_k_off_kernel__51_cublas` (80 pairs), `cutlass_80_tensorop_s1688gemm_*` (143), `sm80_*` (30), `splitKreduce_kernel` (53) and gemv (4).
- **Limits:** layout comes only from the kernel-name suffix, because strides were not recorded. It is not bf16/fp16 and not nvjet, so it reflects pre-12.8 cuBLAS heuristics for FP32/TF32 only.
- **Grade: A** as a raw capture. It is relevant to tile/grid modelling, not to current bf16 inference kernels.
- **Other HTA traces checked:** `inference_single_rank` is Volta-class, `trace_diff` is A100 and `vision_transformer` is V100. None are Hopper.

**P4. Forum and issue reports**
- discuss.pytorch.org thread 220947: H100, torch 2.7.1 + CUDA 12.6 switches matmul from `sm90_xmma` to `nvjet_tst`.
- NVIDIA forum thread 348958: H100 NVL, CUDA 12.1 → 12.8 replaces `cutlass_80_tensorop…`/`sm90_xmma…_cublas` with `nvjet_tst…`. It gives kernel times of 6.1→5.2 µs and 13.2→10.5 µs, plus a graph-launch-delay change.
- Both give **no shapes** and truncated names, so they are anecdotal only and not in the CSV.

## The CSV: `cublas_kernel_pairs.csv`

- **Columns:** source, gpu, cuda_or_torch, dtype, layout, M, N, K, op, kernel, grid, block, kernel_time_us, shape_provenance, notes.
- **M/N/K convention:** PyTorch `F.linear` terms: M = tokens, N = out_features, K = in_features. In cuBLAS's column-major view the call is TN with M and N swapped, and the nvjet tile's first dimension runs along N.
- **Row counts:** **359 rows.**
  - 40 from accelsim: 8 passes × 4 GEMMs plus 8 splitKreduce launches; 10 distinct shape/kernel pairs.
  - 8 from TensorRT #4955.
  - 1 from rounding_error_predictor.
  - 310 from the HTA H100 trace. These are aggregated unique pairs; `kernel_time_us` is the mean, and the launch count is in `op`.

## Gaps and suggestions

- Nobody publishes a cuBLASLt `CUBLASLT_LOG_LEVEL` or algo-ID sweep for Hopper. The cheapest authentic route to one remains the cuBLASLt heuristic query itself (`cublasLtMatmulAlgoGetHeuristic`). That needs a CUDA toolkit but **no GPU-time measurement** to get the algo and tile for each shape, though it does need a device handle.
- For the other kernels (FA3, FlashInfer, DeepGEMM, Triton MoE, NCCL), the authentic public material on Hopper is:
  - rich7421 (FA3 launch configurations);
  - sayakpaul (FA2/FA3 timings on H200);
  - Vidur / project-vajra (attention and all-reduce timings on H100/H200);
  - the Azure NCCL NVLS table.
  No DeepGEMM or Triton-MoE Hopper dataset with shapes was found beyond the authors' own README tables.

## E. Engine-level published performance (vLLM, SGLang, TRT-LLM) on Hopper, plus Blackwell for later

Level key: **K** = kernel, **S** = step (one forward pass/iteration), **R** = request/end-to-end. "Here" means this sandbox, using no credentials.

### E0. NVIDIA AISimulate FPM dataset (`nvidia/aisimulate-fpm-dataset` @ ab834fc9, Apache-2.0). Inventory taken from the HF API and the dataset's own catalog index file only.

- **Size and contents:** 1,129 files, 1.50 GB. There are 61 configurations, 322,643 source forward-pass rows and 291 measurement files.
- **Level: S.** Each record is a forward-pass measurement (`forward-pass-measurement-v1`). It holds the scheduler state (the scheduled and queued requests, with their token counts) and the rank-local wall time for every DP rank, under explicit grouping rules (docs/measurement-protocols.md in that repository). Request metrics are recovered separately (`audit/request-metrics-*`).
- **Provenance:** NVIDIA, produced from the internal AISimPlayground at a named revision plus public ai-dynamo/aisimulate and dynamo revisions.
- **Grade: A.** This is the only public source with per-step batch composition.

Hopper coverage. The H200 part is already in `fpm/`.

| Model | GPU | Engine | Parallelism |
|---|---|---|---|
| MiniMax-M2.7 | H200 SXM | vLLM 0.25.1 | dep2, dep4, pure-tp2, pure-tp4, tep2, tep4 |
| DeepSeek-V4.1-Flash | H200 SXM | SGLang dev build c4ca651192e5 (2 snapshots) | pure-tp4 |
| GLM-5.3-Flash | H200 SXM | vLLM 0.31.0 | pure-tp4, pure-tp8 |
| GLM-5.3-Flash | H200 SXM | SGLang 0.5.20 | pure-tp4, pure-tp8 |
| GLM-5.3-Flash | H100 SXM | vLLM 0.31.0 | pure-tp8 (0.6 MB) |
| GLM-5.3-Flash | H100 SXM | SGLang 0.5.20 | pure-tp8 (0.6 MB) |

**Blackwell coverage (for later):**

- **B200:**
  - MiniMax-M2.7: vLLM 0.25.1 dep4/tep4.
  - DSV4-Flash-0731: vLLM 0.25.1 dep4/tep4.
  - DSV4-Pro: vLLM 0.28.0 dep8.
  - DSV4.1-Flash: SGLang dev pure-tp4 ×2.
  - GLM-5.2-NVFP4: SGLang pure-tp8; vLLM 0.25.1 dep8/tep8.
  - MiniMax-M3-NVFP4: vLLM 0.28.0 tp4.
- **B300:**
  - DSV4-Pro: SGLang dep8.
  - DSV4.1-Flash: SGLang tp2/tp4.
  - GLM-5.3-Flash and its NVFP4 variant: SGLang 0.5.20 tp2/tp4; vLLM 0.31.0 tp1/2/4.
- **GB200:**
  - DSV4.1-Flash: SGLang tp4.
  - GLM-5.2-NVFP4: vLLM 0.28.0 dep16 (163 MB).
  - GLM-5.3-Flash and its NVFP4 variant: SGLang and vLLM, tp2/tp4.
- **GB300:**
  - DSV4-Pro: vLLM 0.26.0 dep8/tep8.
  - DSV4.1-Flash: SGLang tp2.
  - Kimi-K3: vLLM tep8 and tp8-dcp8.
  - GLM-5.3-Flash: tp1/2/4.
  - Inkling-NVFP4: vLLM 0.27.0 dep4/tp4/tp8. This is **886 MB, the only part over 200 MB.**
- **History:** 10 superseded snapshots.

There is no Llama/Qwen dense coverage and no TRT-LLM.

### E1. vLLM

- **Performance dashboard** (perf.vllm.ai → hud.pytorch.org/benchmark/llms?repoName=vllm-project/vllm):
  - **Level: R.** It covers latency, throughput and fixed-QPS serving. The metrics are TTFT/TPOT/ITL percentiles and token throughput.
  - It runs on H100, B200 and others, every 4 h, from `pytorch/pytorch-integration-testing` (`vllm-benchmarks/`), and is stored in the HUD ClickHouse database (see P1).
  - **Not downloadable here:** the HUD returns 429 behind a bot check, and S3 returns 403.
  - The test definitions are public: `.buildkite/performance-benchmarks/tests/*.json`, with fixed models, TP, and `input_len`/`output_len`, plus `random`/`sharegpt` datasets.
  - Buildkite artifacts (raw `benchmark_results.json`) are on public build pages, but the API needs a token.
  - **Grade:** B (CI-produced, version = commit); availability is browser-only.
- **The repo itself contains no result JSONs.** `benchmarks/` and `.buildkite/` hold scripts and test specs only. `benchmarks/kernels/*` are kernel microbenchmark scripts (MoE/fused, DeepGEMM, attention), with **no committed outputs**.
- **vLLM blog:** curated request-level throughput/latency figures for a stated version, model, GPU and TP. These are narrative-level, with no raw data. Grade C+ for fitting.

### E2. SGLang

- **The repo has no committed result data.** `benchmark/*/README.md` (e.g. `deepseek_v3`, `blog_v0_2`, `kernels/fused_moe_triton`) give commands and, in places, summary numbers. `benchmark/kernels/fused_moe_triton/tuning_text.json` is a tuning input, not results.
- **Nightly CI:** results live in GitHub Actions run logs and summaries. There is no public export and no dashboard data file.
- **LMSYS blog:** for example, the DeepSeek PD/EP posts on 96×H100 and the GB200 parts 1–2 give per-node or per-GPU throughput at stated configurations. That is level R, but some posts include per-phase breakdowns (prefill/decode throughput at a stated batch size and tokens per node), which is close to S for decode.
- **Grade:** B− (vendor narrative; configurations are stated, raw data is not published).

### E3. SemiAnalysis InferenceX (`SemiAnalysisAI/InferenceX`, Apache-2.0 code, commit 1281a7d)

- **Level: R.** It is a continuous, multi-engine serving benchmark.
  - Per configuration (hardware, framework, precision, prefill/decode TP/EP/DP-attention, disaggregation, ISL/OSL, concurrency) it reports TTFT/TPOT/ITL/E2EL mean, median, p99 and std, interactivity, and total/input/output throughput per GPU.
  - Each entry links `run_url` (the GitHub Actions run) and, where present, the `image`. Older entries have `image: null`, so the engine version must then be taken from the run.
- **Downloadable here:** the public JSON API `https://inferencex.semianalysis.com/api/v1/benchmarks?model=<name>` works with no credentials. It covers 20 models.
  - Sample: `inferencex/api/llama33_70b.json`, 1.0 MB, 681 rows.
    - H200: TRT 72, vLLM 60.
    - H100: vLLM 45.
    - B200: TRT 144, vLLM 120.
    - AMD: 240.
- **Other material:**
  - Actions artifacts (≈180k, needing a token) hold server logs and power audits. Server logs could yield per-step scheduler lines for some engines, but downloading them needs auth.
  - The repo also contains `collectivex`, `operatorx` and `ubenchX` micro-benchmark harnesses. The BLIS registry already cites CollectiveX through `api/v1/collectivex`; that endpoint path now returns 404 without query parameters.
- **Data licence:** the code is Apache-2.0, but the dashboard and API data carry no explicit licence. The README asserts that only that repo is "official", so cite the run URLs.
- **Grade: A−** at level R (raw runs traceable).

### E4. MLPerf Inference (mlcommons/inference_results_v5.1 and v6.0; Apache-2.0 for v5.1 and v6.0, none declared for v5.0)

- **Size:** the repos are 268 MB (v5.1), 227 MB (v6.0) and 532 MB (v5.0). Only the trees and `summary_results.json` were fetched (2.2 MB and 0.8 MB).
- **Level: R, aggregated.** The metric is Tokens/s or Samples/s for Offline, Server and Interactive scenarios. Server and Interactive have TTFT/TPOT latency constraints enforced by loadgen. Results are official and audited, and each comes with a system description JSON (hardware, CPU, accelerator count, software stack).
- **Hopper LLM entries in v5.1:**
  - llama2-70b (99 and 99.9): TRT ~58, vLLM 11, SGLang v0.4.9 4.
  - llama3.1-405b: TRT 13.
  - llama3.1-8b: TRT 13, vLLM 2.
  - mixtral-8x7b: TRT 4.
  - deepseek-r1 Offline: TRT 1.
- **Hopper LLM entries in v6.0:** llama2-70b (TRT/vLLM), llama3.1-8b TRT, gpt-oss-120b vLLM and qwen3-vl vLLM.
- **Software versions:** TensorRT 10.8–10.13 with CUDA 12.8–13.0; vLLM 0.9.2/0.10.0/0.15.x.
- **Per-step detail:** none. Each result directory's `mlperf_log_detail.txt` has loadgen latency percentiles and settings, not batch composition. The engine configuration (max batch, max tokens) is in `measurements.json` and the code.
- **Grade: A** for authenticity. Weak for fitting, because it reports only peak throughput under heavily tuned TRT engines.

### E5. TRT-LLM

- **docs/source/developer-guide/perf-overview.md, in that repository:**
  - **Level: R.** It reports `trtllm-bench` output throughput per GPU under max load, at fixed ISL/OSL.
  - GPUs: H100 SXM (DGX H100), H200 SXM (DGX H200), B200, GB200.
  - Models: Llama-3.3-70B FP8 TP2 (e.g. H200 2,587 and H100 2,209 tok/s/GPU at 1000/1000), GPT-OSS-20B/120B, DSR1 (H200 DEP8 FP8), Llama-4 Maverick and Qwen3-235B.
  - The TRT-LLM version comes from the doc's git history.
  - Grade B+.
- **`tests/microbenchmarks/attention_perf/golden_attention.json`:**
  - **Level: K.** These are per-GPU golden attention kernel times (FMHA context, XQA decode) keyed by device name, including "NVIDIA H100 80GB HBM3". Example: context FMHA 1.2344 ms, cv 0.47%, n=5.
  - Shapes come from `attention_perf_harness.py`. Some entries are provisional (n=1). The repo licence is Apache-2.0.
  - It is small but authentic kernel truth for FMHA and XQA on H100.

### E6. NVIDIA "AI Inference Performance" data feed (`developer.nvidia.com/search-data/nv_inference_benchmark.json`, 497 KB, downloaded to `nvidia_inference_benchmark/`)

- **Level: R.** 577 rows: hardware, framework (vLLM, SGLang, TRT-LLM, and Dynamo variants of each), model, precision, TP/EP/DP/PP and prefill/decode split, ISL/OSL, concurrency, TTFT/TPOT/ITL/E2EL percentiles, throughput per GPU and per MW, and dataset statistics.
- **Hopper rows:** H200 vLLM 75, SGLang 20, Dynamo-vLLM 27, Dynamo-TRT 19; H100 vLLM 20. Dates 2026-03 to 2026-12.
- **No engine version column.** 16 of the 161 Hopper rows link an InferenceX Actions run as `source_run_url`, so part of the feed is InferenceX data re-published by NVIDIA.
- **Licence:** NVIDIA website terms (no data licence).
- **Grade: B.**

### E7. PyTorch gpt-fast (`meta-pytorch/gpt-fast`, BSD-3)

- The README tables give batch-1 decode tokens/s and effective memory bandwidth, but **on A100-80GB (330 W power cap) only**. There are no H100 numbers, and the torch version and timing method are not stated.
- **Not usable for Hopper.** The PyTorch blog posts on gpt-fast/torchao give H100 figures as narrative only.

### Usefulness ranking

**(a) Fitting hardware coefficients** (needs controlled, decomposable measurements):

1. FPM, the H200 slice: per-step wall time with known batch composition, on four engine/version pairs.
2. Kernel-level truth already in hand:
   - HTA H100 trace (GEMM tiles/grids and durations);
   - TRT-LLM `golden_attention.json` (H100 FMHA/XQA);
   - Azure NCCL NVLS and HBM tables;
   - Vidur's H100 per-operator and all-reduce CSVs.
3. InferenceX API: low-concurrency TPOT points, where decode is near batch 1, constrain bandwidth and launch terms.
4. Everything else (MLPerf, TRT-LLM perf-overview, NVIDIA feed, blogs): peak-throughput aggregates only, good as sanity bounds.

**(b) Validating step composition** (scheduler, batching, chunked prefill, DP/EP):

1. FPM (the only source with per-iteration scheduled/queued requests).
2. InferenceX: concurrency sweeps by engine and parallelism give TTFT/TPOT/throughput curves to match end-to-end. Its server logs hold per-step data but need a token.
3. NVIDIA feed and vLLM HUD: the same kind of data, less traceable or not downloadable.
4. MLPerf: scenario-constrained aggregates.
5. LMSYS/vLLM blogs.
