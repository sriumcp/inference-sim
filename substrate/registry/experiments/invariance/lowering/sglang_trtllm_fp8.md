# FP8 GEMM lowering on H200: version differences (source-only)

The code with per-rule `repo@ref:file:line` citations is in `sglang_trtllm_fp8.py` (run it to see the self-check).

## (a) SGLang 0.5.14 vs 0.5.21: `sgl_kernel.fp8_scaled_mm` plus the per-token quant

- **Pinned kernel package.** 0.5.14 pins `sglang-kernel==0.4.4` (source at sglang@3e97c9239f). 0.5.21 pins `0.4.7` (sglang@4358a1617c). In 0.4.7 the source moved to `python/sglang/kernels/aot/`. Both use the same CUTLASS commit, 57e3cfb (v4.1.0+39).
- **GEMM dispatch is identical.** `fp8_gemm_sm90_dispatch.cuh` is byte-identical between the two. The only `fp8_gemm_kernel.cu` diff adds scalar-A-scale epilogues for sm100/sm120, which do not affect per-token scales on sm90.
- **Buckets** (N thresholds 1280 and 4096):

  | M range | Condition | Tile | Cluster | Schedule | Stages |
  |---|---|---|---|---|---|
  | ≤ 16 | swap-AB | 64x16x256 | 1x2 if N ≤ 1280, else 1x1 | WS, not persistent | 11 |
  | 17–64, N ≤ 1280 | swap-AB | 64x16x256 | 1x4 | WS | 11 |
  | 17–32, N > 1280 | swap-AB | 64x32x256 | 1x1 | WS | 9 |
  | 33–64, N > 1280 | swap-AB | 64x64x256 | 1x1 | WS | 6 |
  | 65–128, N ≤ 4096 | | 64x64x128 | 1x1 | pingpong, persistent | 13 |
  | 65–128, N > 4096 | | 64x128x128 | 2x1 | pingpong, persistent | 8 |
  | > 128 | | 128x128x128 | 2x1 | pingpong, persistent | 6 |

  - Stage counts come from CUTLASS `StageCountAutoCarveout` with the epilogue smem worked out from the builder code.
  - The swap-AB configs pass `PersistentScheduler`, but their kernel schedule derives from `KernelTmaWarpSpecialized`. That makes them non-persistent: one CTA per tile, rounded up to the cluster.
  - The persistent grid follows CUTLASS's heuristic with `max_active_clusters=0` (GPC model: 18 SMs per GPC). This gives 132 CTAs for clusters of 1 or 2 on 132 SMs.
- **0.5.21 adds a tuned-Triton override** (`get_w8a8_channelwise_fp8_config`, on by default). It applies only if a `device_name=NVIDIA_H200,dtype=fp8_w8a8_channelwise` JSON exists, and none does (only L40S files ship). So H200 stays on CUTLASS.
- **The per-token quant changed implementation:**
  - 0.5.14 uses the AOT `sgl_per_token_quant_fp8` kernel. Its shared-memory path is dead code: it compares a byte count against `48`, so it always reloads from global.
  - 0.5.21 uses a JIT `per_token_quant_fp8.cuh`, with 16-byte vectors and `--use_fast_math` on sm90.
  - Both use the same grid rule: if M ≥ 132·2·8 = 2112, the warp kernel runs with `cdiv(M,8)` CTAs × 256 threads; otherwise M CTAs × 256 threads.
  - Both read the input twice from global and write M·K + 4M bytes.

## (b) SGLang 0.5.20: Triton `w8a8_block_fp8`

- **When it runs.** The fallback is reached from the DeepGEMM path only when N % 64 ≠ 0 (or the output is not bf16). K % 128 ≠ 0 would assert in `sglang_per_token_group_quant_fp8` first.
- **Config lookup.** It looks for `N=..,K=..,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128, 128].json`. There are 19 such H200 files, all with N%64 == 0 and K%128 == 0, so the fallback never uses them. It then picks the nearest M key, with ties going to the smaller key.
- **Otherwise the default config applies:** BM=64, BN=128, BK=128, GROUP_SIZE_M=32, 4 warps, 3 stages. The same default applies under `torch.compile`.
- **Grid** is `cdiv(M,64)·cdiv(N,128)`. There is no split-K and no persistence.
- **Activation quant.** The JIT `per_token_group_quant` flat kernel runs with `cdiv(M·K/128·8, 256)` CTAs × 256 threads in a single pass. It reads 2MK and writes MK + 4M·K/128.

## (c) TRT-LLM 1.3.0rc20 vs rc29 (torch flow, SM90)

- **FP8 per-tensor:**
  - The GEMM is `cublas_scaled_mm`, i.e. cuBLASLt. Tile, stages, split-K and grid are **not determinable** (closed-source heuristic).
  - The only source override is an M≤8 lookup table for (K,N) ∈ {(8192,8192), (8192,57344), (8192,14336)}, which forces algo 66. Whether cuBLASLt accepts that algo on sm90 is decided at run time.
  - Dynamic quant is memset + amax + apply + a bf16→fp32 cast of the scale. **This is the one rc20→rc29 difference:** the amax grid is 1024×1024 scalar in rc20 and `cdiv(MK/8,256)`×256 vectorised in rc29.
  - The cuBLAS workspace (32 MiB) is allocated on every call in rc20 and cached per stream in rc29.
- **FP8 rowwise (per-token):** `fp8_rowwise_gemm` is chosen by the AutoTuner from 31 CUTLASS candidates, all non-persistent WS. The choice is **not determinable** from source. On a cache miss it falls back to 64x16x128, cluster 1x1.
- **FP8 block:**
  - The GEMM is the NVRTC DeepGEMM port, fully determinable and unchanged between rc20 and rc29.
  - Swap-AB is used when M < 32.
  - BLOCK_M = 64 if the GEMM's own M ≤ 64, else 128. That M is N_orig when swapped.
  - BLOCK_N is chosen from 16..128 in steps of 8 by fewest waves (`cdiv(tiles,132)`), then best last-wave utilisation, then smallest BLOCK_N.
  - Stages: the largest of 8..4 (or 6..4 if 128 % BN ≠ 0) whose smem fits in 232448 bytes.
  - TMA multicast is 2 when M ≥ 1024 and N % (2·BN) == 0.
  - Grid is persistent at 132 CTAs, with 256 threads if BLOCK_M = 64, else 384.
  - The `fp8_quantize_1x128` quant runs a fixed 1056×256 grid-stride kernel. It reads 2MK and writes MK + 4M·⌈K/128⌉. Scales are column-major with M padded to 4 (padding rows are not written).

## Explicitly undeterminable

- The TRT-LLM per-tensor cuBLASLt algorithm.
- The TRT-LLM rowwise autotuned tactic.
- Whether the PyPI wheels were built from exactly the version-bump commits. This only matters if the wheel differs, since the dispatch source is identical across 0.4.4..0.4.7.
- Device-name matching for "H200 NVL" variants. JSON lookups require exactly `NVIDIA_H200`.

## Round 2 (audit/audit_dense.json)

- **New kind `sgl_per_token_group128_jit_v2` (SGLang 0.5.14 DeepGEMM rows).** The collector calls
  `sglang_per_token_group_quant_fp8(..., column_major_scales=True, scale_tma_aligned=True)`
  (aic@e23be5a79 `collector/sglang/collect_gemm.py:43,238-243`); group 128 enables v2 ->
  `sgl_per_token_group_quant_8bit_jit_v2` (sglang@v0.5.14
  `python/sglang/srt/layers/quantization/fp8_kernel.py:543-580`) -> JIT
  `jit_kernel/csrc/gemm/per_token_group_quant_8bit_v2.cuh`: grid = num_groups / spb (spb 16/8/4/2/1 by
  divisibility, `:123-139`), 8 threads per group (`:427`), 32-B loads, 16-B fp8 stores, column-major scale
  store, PDL on sm90 (`:396-397`, no schema field). Replaces the 0.5.20 flat kernel that was ASSUMED.
- **New kind `sgl_per_token_group128_colmajor` (0.5.20 / 0.5.21 DeepGEMM rows).** It is the same flat JIT
  kernel and the same bytes, but the scales are column-major TMA-aligned [K/128, align(M,4)]
  (sglang@v0.5.21 `python/sglang/kernels/ops/quantization/fp8_kernel.py:424-466, 488-619`). The
  0.5.21 "ASSUMED" note in gemm_hw.py is removed.
- `sgl_per_token` 0.5.21 re-cited: the collector imports the AOT `sgl_kernel.sgl_per_token_quant_fp8`
  (aisim@5c0f54a55b `collector/sglang/collect_gemm.py:67-70`). Its source,
  sglang@4358a1617c `python/sglang/kernels/aot/csrc/gemm/per_token_quant_fp8.cu`, is byte-identical to
  sglang@3e97c9239f `sgl-kernel/csrc/gemm/per_token_quant_fp8.cu`. The JIT/`--use_fast_math` note is
  dropped. Numbers are unchanged.
- `gemm.copies` (../gemm.py):
  - sglang/0.5.20 uses `collect_gemm_0520.py` persistent bytes (fp8_block: N*K+M*K+4N+4M; fp8: nothing
    added, no transient), from aisim@bf65f5b0e `collector/sglang/collect_gemm_0520.py:216-228`.
  - The TRT-LLM copy rule uses the device L2 of 52428800 B, not 50e6 (aic@dec5f4cd2
    `collector/trtllm/collect_gemm.py:54-62,177-179`; aisim@3c6b058f2f `:182-184`;
    hopper_facts.yaml:68).
  - The other copy-rule cites now point at the collection commits.
- Triton w8a8 block fp8 (`breadth/lower_gemm._struct`): ilp is now the per-config occupancy
  SMEM_PER_SM // (stages*(BM+BN)*BK + 1024), as in `gemm_hw._lowered_v5`, instead of a hard-coded 3.
- Effect at PRIOR_MU, waves (median measured/predicted):

  | kernel_source | before | after |
  |---|---|---|
  | sglang DeepGEMM 0.5.14 | 0.971 | 0.974 |
  | TRT-LLM torch_flow rc20 | 1.030 | 1.027 |
  | TRT-LLM torch_flow rc29 | 0.993 | 0.989 |

  sglang 0.5.20 DeepGEMM and Triton block are unchanged to 3 digits.
