# DeepGEMM fp8 block-scaled dense GEMM on H200: lowering notes

The model is `deepgemm_fp8_block.py`, in the same directory. It reads only source code and uses no timings.

## Pinned DeepGEMM per engine version

| engine version | DeepGEMM source | where the pin is |
|---|---|---|
| vllm/0.25.0 | deepseek-ai/DeepGEMM@`a6b593d2826719dcf4892609af7b84ee23aaf32a` | `cmake/external_projects/deepgemm.cmake:31,33`, `tools/install_deepgemm.sh:9,11` |
| vllm/0.30.0 | vllm-project/DeepGEMM@`e1f418c2a4f20818221f6b0e578b4c2f634d4c3f` (the fork's dev branch: upstream 2.8.0 + SM120 port, …) | `deepgemm.cmake:31,36`, `install_deepgemm.sh:9,13` |
| vllm/0.31.0 | same as 0.30.0 | same |
| sglang/0.5.14 | PyPI `sgl-deep-gemm==0.1.3` = sgl-project/DeepGEMM tag `v0.1.3` (`b4296edc`) | `python/pyproject.toml:68` |
| sglang/0.5.20 | PyPI `sgl-deep-gemm==0.2.0` = sgl-project/DeepGEMM tag `v0.2.0` (`7fec51c2`) | `python/pyproject.toml:79` |
| sglang/0.5.21 | same as 0.5.20 | `python/pyproject.toml:80` |

I assumed, without proof from source, that each SGLang wheel was built from the git tag of the same name. The PyPI `project_urls` point at github.com/sgl-project/DeepGEMM, and each tag's commit time is about 30 minutes before the wheel upload.

## Heuristic (identical in all four DeepGEMM refs)

The call path on SM90 is `fp8_gemm_nt` (an alias of `fp8_fp4_gemm_nt`). The scales are FP32, so the default recipe is (1,128,128), and `gran_n=128` selects `sm90_fp8_gemm_1d2d`. The search is `get_best_config<SM90ArchSpec>`:

- **Candidates.** Each candidate is a combination of the following, enumerated in this order:
  - cluster (m×n): (1,1), (1,2), (2,1)
  - block_m: 64, 128, then 16 if M≤16, then 32 if M≤32, then 256
  - block_n: 16 to 192 in steps of 16, without 176 (the 1D2D unroll rule)
  - block_k: always 128
- **Filters.** A candidate is dropped if:
  - both block_m and block_n are above 128, or
  - it has fewer than 3 stages, or
  - it has fewer than 4 stages and block_m·block_n < 128·192.
- **Stages.** stages = min(16, (232448 − extra) / per_stage), where:
  - extra = align(bm·bn·2, 1024) + 256 + align(⌈K/128⌉·4·(128%bn==0 ? 1 : 2), 8)
  - per_stage = 128·bm + 128·bn + align(4·bm, 128)
  - So the stage count depends on K.
- **Score.**
  - num_cycles = max(L1 cycles, L2 cycles) / wave_efficiency.
  - The integer and float32 arithmetic is emulated bit-exactly.
  - The L2 bandwidth term is int(min(64·SMs, 6153.8)) = 6153.
  - A multicast candidate with only 1 wave scores INT64_MAX.
- **Ties.** The selection uses a strict `<`, so the earliest candidate in enumeration order wins a tie.
- **Launch.** The kernel is persistent: the grid is `num_sms` CTAs (132), with cluster dim 1 or 2. The multicast is on A when cluster_n is 2. Each CTA uses 128 TMA threads plus 128 (block_m ≤ 64) or 256 math threads. The L2 raster group is 8 or 16, picked in the scheduler.
- **SM count.** `num_sms` is 132 unless `set_num_sms` is called. vLLM calls it only when DBO is on (`v1/worker/ubatch_utils.py:119-120`: compute SMs = 132 − `VLLM_DBO_COMM_SMS`). SGLang calls it only for the masked grouped GEMM with overlap.

All six engine versions therefore make the same selection.

The only differences between versions are in code generation, not in the config:

- SGL020 compiles N as a constant for wide single-CTA 128×N tiles, and lowers `#pragma unroll` for the 256×128 tile.
- SGLang passes `compiled_dims=''`, while vLLM uses the pybind default `"nk"`. This changes JIT specialisation only.

## Extra kernels inside the timed call

- **vLLM.** `DeepGemmFp8BlockScaledMMKernel.apply_weights` runs activation quantisation first. This is the `per_token_group_fp8_quant` kernel, which is timed separately and not modelled here. It writes column-major, TMA-aligned FP32 scales, because `VLLM_USE_DEEP_GEMM_TMA_ALIGNED_SCALES` defaults to 1. DeepGEMM's SFA transform is then a no-op. The output buffer is a plain `torch.empty`, M is not padded, and the result is a `.to(bf16)` no-op plus a `view`. A bias, if present, adds one add kernel.
- **SGLang.** `deepgemm_w8a8_block_fp8_linear_with_fallback` runs `sglang_per_token_group_quant_fp8` with `column_major_scales=True, scale_tma_aligned=True` and `ue8m0=False` on SM90. This is also timed separately. DeepGEMM again does no transform. A bias adds `output += bias`.
- **Weight scales.** The 128×128 FP32 weight scales only get a host-side check on SM90. The E8M0 weight requantisation is done once at load time.
- **When a transform does happen.** If the SFA is not TMA-aligned (for example, vLLM with the env var set to 0 and M%4≠0), DeepGEMM launches either `transpose_fp32` or a torch `copy_`. The model covers this with `sfa_layout=`:
  - a6b5 and SGL013 use a grid of ⌈M/64⌉.
  - The vLLM fork and SGL020 use a grid of ⌈M/64⌉·⌈sf_k/128⌉.
- **N and K preconditions.** Both engines send the GEMM to DeepGEMM only when N%64==0 and K%128==0, otherwise they fall back. SGLang additionally requires the block to be [128,128].

## Not determinable from source

- Whether the SGLang wheels match their tags (assumed above).
- The per-tile dynamic disabling of TMA multicast at odd group tails. It is encoded in the scheduler, but it is a device-side runtime behaviour rather than a launch parameter.
