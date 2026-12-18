# Triton block-FP8 GEMM (SGLang 0.5.20) and the activation-quant kernels on sm_90

Everything here comes from reading source; nothing was compiled or timed. Triton ships Linux-only wheels, so no TTGIR, PTX or SASS was produced. Citations are in `triton_w8a8_block_fp8_sm90.yaml` and `quant_kernels.yaml`.

## Part A: `_w8a8_block_fp8_matmul` (64x128x128, 4 warps, 3 stages)

**Versions.**
- SGLang 0.5.20 pins torch 2.13.0, and torch 2.13.0 requires `triton==3.7.1`.
- At v0.5.20 the kernel file is `python/sglang/kernels/ops/quantization/fp8_kernel.py`, not `srt/layers/...`.

**MMA.**
- `tl.dot` becomes MMAv3 (wgmma) with warps [4,1], i.e. one warpgroup.
- Each k-block issues 4 × `wgmma.m64n128k32.f32.e4m3.e4m3`, with both operands taken from shared memory.
- The cc90 default `max_num_imprecise_acc = 2**30` means there is no split partial accumulator.
- The dot has no accumulator input (C = 0, so `useC=0`). The loop accumulator is separate.

**The scale multiply serialises the MMA.**
- `accumulator += tl.dot(a,b) * a_s * b_s` is not folded into the dot. `CombineDotAdd` needs `add(dot, d)` directly, and on sm90 it also needs `maxNumImpreciseAcc==0` for fp8.
- In the WGMMA pipeliner (`dotCanBeProperlyAsync`, Rule 2), a dot whose result is used unconditionally inside the loop cannot be async. Triton therefore inserts `warp_group_dot_wait{pendings=0}` right after every dot. The depth-1 in-flight pipelining is never applied.
- Per k-block the sequence is:
  1. Wait for cp.async.
  2. 4 wgmma, then commit.
  3. Wait 0.
  4. 64 FMUL + 64 FFMA per thread to promote into the accumulator.
  5. Issue the cp.async for k+2.
- So the tensor cores sit idle during the promote and the wait. Only the global→smem copies (prefetch distance 2) and the other resident CTAs (≤3 per SM) overlap with the MMA.

**Loads.**
- A and B go through `cp.async.cg` 16 B (12 per thread per k-block), not TMA. TMA is used only for `tl.make_tensor_descriptor` loads.
- There are 3 smem buffers: stageDiff 2, plus one extra buffer that is reserved for wgmma pipelining that never happens here. That gives **73,728 B** plus a small conversion scratch, so smem limits occupancy to **3 CTAs/SM**.
- The scale loads (`a_s`, a 64-row gather, and `b_s`) are not pipelined. They are synchronous `ld.global` in the same iteration.

**Grid and epilogue.**
- The grid is `cdiv(M,64)·cdiv(N,128)`: one tile per CTA, not persistent, no split-K, grouped raster with GROUP_SIZE_M=32.
- Edge tiles wrap their loads with `% M` / `% N` instead of masking (the fallback only runs when N%64≠0).
- The epilogue converts to bf16 and does a masked `st.global` of 16 KB per tile, overlapping only with other CTAs.

**Undeterminable from source:** registers, the exact scratch size, the cp.async wait count (derived by hand as 2), the scale-load layout, and the store vector width.

## Part B: activation quant (bytes in flight per thread)

| kernel | loads/thread in flight | passes | reduction | grid | PDL |
|---|---|---|---|---|---|
| vLLM v0.25/v0.30 smem | 1×16 B | 1 read (smem-staged) | 16-lane shuffle | num_groups/gpb, gpb·16 thr | yes, wait at start |
| vLLM v0.31 register (16 B-aligned bf16, group 128) | 2×16 B | 1 | 8-lane shuffle | ceil(groups/32)×256 | yes |
| sgl per_token_quant_fp8 | 1×16 B per iteration, strided loop | **2 reads** | CTA: shuffle+smem+3 syncs; warp: shuffle | M×256 (M<2112) or cdiv(M,8)×256 | **no** |
| sgl per_token_group_quant flat | 2×16 B | 1 | 8-lane shuffle (all 8 lanes store the scale) | cdiv(M·G·8,256)×256 | yes (sm≥90) |
| TRT-LLM fp8_quantize_1x128 (rc20 = rc29) | 2×4 B | 1, grid-stride | warp shuffle (6) | fixed 1056×256 | no |
| FlashInfer scale_1x128 (0.6.12–0.7.0.post1, same blob) | 2×4 B | 1, grid-stride | warp shuffle | fixed 1056×256 | no |
| TRT-LLM per-tensor amax rc20 | 1×2 B scalar | grid-stride | block reduce + bf16 **atomicCAS loop**, 1024 CTAs on one address | fixed 1024×1024 | no |
| TRT-LLM per-tensor amax rc29 | 1×16 B | effectively one shot | block reduce + bf16 CAS, one per CTA | clamp(cdiv(MK/8,256))×256 | no |
| TRT-LLM per-tensor apply (both) | 1×16 B → 8 B store | one shot | none | same as rc29 amax | yes (default on) |

Notes on the table:
- The per-tensor path is: memset, then amax, then apply, then a scale `.to(fp32)`. It reads the activation twice.
- The 1x128 kernels write column-major scales with M padded to 4.

**PDL.** Every kernel with PDL waits (`griddepcontrol.wait` / `cudaGridDependencySynchronize`) before its first load and triggers after its last store. So PDL hides only launch and prologue latency, never the overlap of memory traffic.

**Per-SM bytes-in-flight bounds**, assuming full residency (2048 threads; registers undeterminable):
- 32 KiB for 16 B/thread kernels.
- 64 KiB for 32 B/thread kernels.
- 16 KiB for the 1056-CTA 1x128 kernels.

At decode, most of these grids cover far fewer than 132 SMs.
