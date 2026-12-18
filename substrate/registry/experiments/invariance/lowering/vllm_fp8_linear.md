# vLLM FP8 linear kernels on H200 (sm_90a): what changes between v0.24.0, v0.25.0, v0.30.0 and v0.31.0

The companion file `vllm_fp8_linear.py` turns these rules into code, with a citation on each one. Everything here comes from reading source; no timing was used.
Commits read: vllm v0.24.0 `ee0da84ab9e0`, v0.25.0 `702f4814fe54`, v0.30.0 `ced6857afa0e`, v0.31.0 `db9527a46873`; cutlass v4.4.2 `da5e086dab31`, v4.7.1 `cb4247394dd8`; flashinfer v0.6.12 `d768c14e7cf5`, v0.6.13 `57ba7eeb7ea3`, v0.6.18.post1 `8bc3b5780277`, v0.7.0.post1 `946200de1ae9`.

## Pinned dependencies

| vLLM | CUTLASS (`CMakeLists.txt` `CUTLASS_REVISION`) | FlashInfer (`requirements/cuda.txt`) |
|---|---|---|
| v0.24.0 | v4.4.2 (L407) | 0.6.12 (L12) |
| v0.25.0 | v4.4.2 (L429) | 0.6.13 (L14) |
| v0.30.0 | v4.7.1 (L487) | 0.6.18.post1 (L17) |
| v0.31.0 | v4.7.1 (L487) | 0.7.0.post1 (L17) |

None of the CUTLASS changes from v4.4.2 to v4.7.1 alters an sm90 launch. That holds for the tile scheduler params, the static scheduler, the sm90 GMMA builder and stage count, the epilogue builder and storage, and the `KernelHardwareInfo` defaults. The diffs are a `can_implement(args, hw_info)` signature change, a change to how `hw_info` is copied, an SM120-only `mma()` branch, an INTER-swizzle fallback for gated shapes, and green-context occupancy queries. vLLM does not use the green-context queries: it passes a default `hw_info`, so `max_active_clusters=0`.

None of the FlashInfer `fp8_blockscale_gemm_sm90` code changes across the four pins. The following files have an empty `git diff --stat`:
- the TRT-LLM `fp8_blockscale_gemm{.cu,_kernel.cuh}`
- the DeepGEMM `jit_utils.cuh`, `fp8_gemm.cuh` and `fp8_gemm_impl.cuh`
- the binding

The Python function body also has the same md5 at all four pins.

## GEMM dispatch tables: unchanged at all four tags

**(a) `scaled_mm_sm90_fp8_dispatch.cuh`.** The only diff in the four tags is v0.24.0→v0.25.0, line 7: an `#include` path change to `libtorch_stable/...`. The table is the same at every tag:

| m (tokens) | n | Tile | Cluster | Schedule | swap-AB | Stages* | Grid |
|---|---|---|---|---|---|---|---|
| ≤16 | ≤1280 | 64x16x256 | 1x2 | WS FP8FastAccum (non-persistent) | yes | 11 | all tiles |
| ≤16 | >1280 | 64x16x256 | 1x1 | WS (non-persistent) | yes | 11 | all tiles |
| (16,64] | ≤1280 | 64x16x256 | 1x4 | WS (non-persistent) | yes | 11 | all tiles |
| (16,64] | >1280 | 64x64x256 | 1x1 | WS (non-persistent) | yes | 6 | all tiles |
| (64,128] | any | 64x128x128 | 2x1 | Pingpong FP8FastAccum | no | 8 | persistent |
| ≥8192 and k≥6144 | any | 256x128x128 | 2x1 | Cooperative FP8FastAccum | no | 4 | persistent |
| else (>128) | any | 128x128x128 | 2x1 | Pingpong FP8FastAccum | no | 6 | persistent |

\*Stages come from `StageCountAutoCarveout<sizeof(epilogue SharedStorage)>`, derived by hand from CUTLASS source. The derivation assumes that empty EVT storage structs take 0 bytes. A small non-zero residue would not change any count above.

With `VLLM_BATCH_INVARIANT`, the M64 configs are selected by n only. In the Python wrapper, weights are padded at load time so that N and K are multiples of 16. When K%16≠0, every call adds one extra `F.pad` kernel on A. When N%16≠0, every call adds one extra copy kernel to slice the output.

**(b) `scaled_mm_blockwise_sm90_fp8_dispatch.cuh`.** Identical at all four tags.
- `swap_ab = M % 4 != 0`:
  - No swap: 128x128x128, cluster 1x2, Cooperative FP8BlockScaledAccum, 6 stages.
  - Swap: 128x16x128, cluster 1x1, Pingpong FP8BlockScaledAccum, 12 stages.
- Both configs use the persistent scheduler.
- The wrapper adds no M padding: `num_token_padding=None`.
- The quant kernel writes the activation scales column-major directly (`column_major_scales=True`). `B.T` and `Bs.T` are views, so no layout-transform kernel runs.

**Persistent grid.** This uses the CUTLASS `PersistentTileSchedulerSm90` heuristic with `max_swizzle=1` and raster order Heuristic: AlongM if tiles_n > tiles_m, otherwise AlongN.
- Cluster size 1: grid = min(132, tiles).
- Larger clusters: the GPC heuristic with 18 SMs per GPC gives 132 CTAs for cluster size 2 and 116 for size 4. The grid is truncated to the tile count.

**Kernel selection on H200 did not change.**
- Per-token path: CUTLASS at every tag.
  - In v0.24.0 and v0.25.0, Marlin is listed first, but it is gated to cc<89.
  - FlashInfer FP8 needs cc≥100.
- Block path: the order is FlashInfer/DeepGEMM-dynamic, then DeepGEMM, then CUTLASS at every tag. So the CUTLASS block kernel runs only when DeepGEMM is unavailable or a layer fails its N%64 or K%128 checks.

## (c) FlashInfer block-FP8 path (vLLM: M<32 via `torch.cond`)

This path does not change across the four FlashInfer pins. vLLM sets `apply_input_quant=False` and passes BF16 activations, so vLLM launches no quant kernel itself.

FlashInfer launches two kernels:
1. `scale_1x128_kernel<<<num_sms*8 = 1056, 256>>>`. This is a grid-stride loop with one warp per 128-element group. Loads are 4-byte `bf16x2`; stores are 1-byte fp8.
2. The DeepGEMM-sm90 swapAB JIT GEMM:
   - Grid is always `num_sms` (132), and there are 384 threads per block.
   - block_m = 128 if N > 64.
   - block_n is the smallest of {16, 24, …, 128} that gives the fewest waves and the highest last-wave utilisation. For M<32 this is 16.
   - Stages: 8 for typical N and K.
   - No TMA multicast.

For M≥32 vLLM goes to DeepGEMM proper (not modelled). That branch calls the same vLLM `per_token_group_quant_fp8` CUDA kernel, with column-major scales.

## (d) Activation quantisation: what changed

### Per-token dynamic FP8, CUTLASS per-channel path (a)

**CUDA kernel** (`common.cu`, `dynamic_per_token_scaled_fp8_quant`): unchanged at all four tags.
- Grid = M, block = min(K, 256).
- Two passes over the row: absmax, then quantise. Loads are 32 B (16 bf16); stores are 16 B.
- The v0.30→v0.31 change to `common.cu` (#58194, vectorised flat abs-max) touches only the dynamic **per-tensor** kernel.

**Which implementation actually runs** is the same at every tag:
- Under the default VLLM_COMPILE + Inductor, vLLM appends `custom_ops=['none']` and nothing adds `+quant_fp8` for non-block weights. So `QuantFP8.forward_native` is traced and Inductor generates a Triton kernel.
- Its grid and block come from Inductor heuristics, not from vLLM source, so they cannot be determined here. They are reported as -1.
- The CUDA kernel runs only in eager mode, at `-O0`, or when `+quant_fp8` is set.

### Per-token-group-128 FP8 (b), and the DeepGEMM branch of (c)

vLLM force-enables `+quant_fp8` whenever the weights are block-quantised (`vllm/config/vllm.py`, `has_blocked_weights`). So the CUDA kernel `per_token_group_quant.cu` runs at every tag, through `QuantFP8.forward_cuda` → `fp8_utils.per_token_group_quant_fp8` → `torch.ops._C.per_token_group_fp8_quant`. The Triton fallback runs only for non-contiguous x.

| tag | grid | block | smem | per-thread I/O | other |
|---|---|---|---|---|---|
| v0.24.0 | num_groups / gpb, where gpb = largest of {16,8,4,2,1} dividing num_groups | gpb·16 | gpb·256 B | 16 B loads, 8 B stores, group staged in smem | plain `<<<>>>` launch |
| v0.25.0 | same | same | same | same | **PDL added** (#46508: `cudaLaunchKernelEx` with programmatic stream serialization; `cudaGridDependencySynchronize` / `cudaTriggerProgrammaticLaunchCompletion`); DeviceGuard added |
| v0.30.0 | ceil(num_groups / gpb), where gpb is computed from **(M rounded up to even)·G** | gpb·16 | gpb·256 B | same | **odd-row fix** (#56478): odd M takes the next even M's geometry, plus a bounds-checked instance; PDL. The packed UE8M0 kernel also gains group_size 32 (#56215; DeepGEMM-UE8M0 only, not used on sm90 here). |
| v0.31.0 | **ceil(num_groups / 32)** | **256** | **0** | **32 B loads (2×uint4), 16 B stores, register-resident** | **register path** (#55330), used when group=128, input is bf16/fp16, and both buffers are contiguous and 16 B aligned; otherwise falls back to the v0.30 geometry. PDL. |

Bytes per call are the same at every tag: read M·K·2; write M·K + 4·M·⌈K/128⌉. The v0.24.0 and v0.25.0 kernels cache each group in smem, so input is read once at every tag.

Example: K=7168 (G=56), M=1/3/7:

| tag | grid | threads |
|---|---|---|
| v0.24.0 / v0.25.0 | 7/21/49 | 128 |
| v0.30.0 | 4/11/25 | 256 |
| v0.31.0 | 2/6/13 | 256 (no smem) |

For K=4096 (G=32) and every M, the geometry from v0.24.0 to v0.30.0 is the same: 16 groups per block. v0.31.0 halves the CTA count.

### Python side

**v0.25.0→v0.30.0.**
- `fp8_utils.py` drops the registered `triton_per_token_group_quant_fp8` custom op.
- `QuantFP8.forward_hip` drops its `use_triton` branch. This is ROCm only.
- The DeepGEMM-packed path now also requires `not static and group_size==128`.

**v0.30.0→v0.31.0.** `forward_hip` and `forward_xpu` now dispatch on the class. The rest is docstring changes.

There was no switch from CUDA to Triton or `torch.compile` on the CUDA block path in this range. On the per-token path, the default configuration was already, and still is, Inductor-generated Triton.

## Cannot be determined from code
- The Inductor Triton kernel for per-token quant under the default compile: its grid, block, and whether it fuses with neighbours.
- Whether the `fuse_norm_quant` and `fuse_act_quant` passes (enabled when `+quant_fp8` or a non-native rms_norm is active) replace the standalone quant launch for a given linear. This is a graph property.
- Whether DeepGEMM is installed, which decides whether the CUTLASS block kernel is reached at all.
- The 16 B alignment of `x.data_ptr()`, which gates the v0.31.0 register path.
- Exact `sizeof` of empty EVT storage. The stage counts are robust to it, as noted above.

## Round 2 (audit/audit_dense.json)

- `quant_pass('group128')` docstring corrected: the "+quant_fp8 force-enabled" claim holds only for a
  model `VllmConfig` with block-quantised weights (`has_blocked_weights` reads `self.quant_config`,
  vllm@v0.31.0 `vllm/config/vllm.py:1756-1771`). In the collector (`VllmConfig()`, aisim@cbaf51b64f
  `collector/vllm/collect_gemm.py:254`, ee219cc60e `:253`, bf65f5b0e `:342`) CUTLASS-block rows run the
  Inductor kernel (`inductor_fp8_quant.group_quant_launch`). `'group128'` stays correct for the DeepGEMM
  branch, which calls `fp8_utils.per_token_group_quant_fp8` directly (vllm@v0.31.0
  `scaled_mm/flashinfer.py:274-313`).
