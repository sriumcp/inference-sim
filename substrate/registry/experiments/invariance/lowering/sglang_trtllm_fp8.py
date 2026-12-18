"""AI-native lowering (source-only) of FP8 GEMM launch configs on NVIDIA H200 (sm_90a, 132 SMs).

Every rule below is derived from source code, never from timings. Citations use
`repo@ref:path:line`. Refs used:

  SGLANG_044  = sglang@3e97c9239f   ("chore: bump sgl-kernel version to 0.4.4", the sgl-kernel
                                       source that python/pyproject.toml of SGLang v0.5.14 pins:
                                       sglang@v0.5.14:python/pyproject.toml:69 "sglang-kernel==0.4.4")
  SGLANG_047  = sglang@4358a1617c   ("chore: bump sgl-kernel version to 0.4.7"; pinned by
                                       sglang@v0.5.20:python/pyproject.toml:80 and
                                       sglang@v0.5.21:python/pyproject.toml:81 "sglang-kernel==0.4.7")
  CUTLASS     = cutlass@57e3cfb47a2d (v4.1.0-39), pinned by
                sglang@3e97c9239f:sgl-kernel/CMakeLists.txt:52 and
                sglang@4358a1617c:python/sglang/kernels/aot/CMakeLists.txt:53 (same commit)
  TRT-LLM     = TensorRT-LLM@v1.3.0rc20 / @v1.3.0rc29

Assumption (not source-verifiable): the PyPI wheel sglang-kernel==X was built from the commit that
bumped the version to X. The sm90 fp8 dispatch header is byte-identical between the 0.4.4 and
0.4.7 bump commits (checked with diff), so this assumption is only load-bearing if a wheel was
built from an unrelated commit.

All functions are vectorised over M (and N, K) with numpy broadcasting and return dict of arrays.
UNDET (-1) marks values that cannot be determined from source (closed-source heuristics or
runtime autotuning).
"""
from __future__ import annotations

import numpy as np

NUM_SMS = 132  # H200 SXM multiProcessorCount
UNDET = -1

# ----------------------------------------------------------------------------------------------
# Schedule legend (int code -> meaning)
# ----------------------------------------------------------------------------------------------
SCHEDULE_LEGEND = {
    -1: "UNDETERMINABLE from source (closed-source cuBLASLt heuristic or runtime autotuner)",
    0: "CUTLASS3x sm90 KernelTmaWarpSpecializedFP8FastAccum (1 producer + 1 consumer WG, "
       "NON-persistent: one CTA per output tile, grid rounded up to cluster multiples)",
    1: "CUTLASS3x sm90 KernelTmaWarpSpecializedPingpongFP8FastAccum + PersistentTileSchedulerSm90 "
       "(persistent, 2 consumer WGs ping-pong)",
    2: "CUTLASS3x sm90 KernelTmaWarpSpecializedCooperative(FP8FastAccum) (persistent)",
    3: "Triton tl.dot kernel (non-persistent, grid = tiles, GROUP_SIZE_M swizzle)",
    4: "DeepGEMM-style sm90 fp8 1x128/128x128 block-scale WGMMA kernel (persistent, TMA)",
    5: "cuBLASLt matmul (algorithm chosen by closed-source cublasLtMatmulAlgoGetHeuristic)",
    6: "CUTLASS 2.x sm89-style / other (see per-function notes)",
}


def _cdiv(a, b):
    return -(-np.asarray(a) // b)


def _roundup(a, b):
    return _cdiv(a, b) * b


# ==============================================================================================
# CUTLASS 3.x sm90 helpers (shared by the SGLang CUTLASS path)
# ==============================================================================================
# Pipeline-stage count: cutlass_3x_gemm_sm90_fp8 uses
#   Stages = StageCountAutoCarveout<sizeof(CollectiveEpilogue::SharedStorage)>
#   (sglang@3e97c9239f:sgl-kernel/csrc/cutlass_extensions/gemm/fp8_gemm_sm90_dispatch.cuh:72-74)
# and CUTLASS computes
#   stages = (cap/128*128 - roundup(carveout,128)) / (roundup(A_tile+B_tile,128) + 16)
#   (cutlass@57e3cfb:include/cutlass/gemm/collective/builders/sm90_gmma_builder.inl:71-87,
#    cap = sm90_smem_capacity_bytes = 232448: .../builders/sm90_common.inl:57;
#    16 B = sizeof(PipelineTmaAsync<1>::SharedStorage) = 2 x 8 B mbarriers).
# Epilogue SharedStorage (cutlass@57e3cfb:include/cutlass/epilogue/collective/
#   sm90_epilogue_tma_warpspecialized.hpp:161-230): union{smem_C, smem_D} (ReuseSmemC because
#   ElementC==ElementD==bf16, builders/sm90_builder.inl:71) + EVT fusion storage
#   (Sm90RowBroadcast keeps BN floats in smem: fusion/sm90_visitor_load_tma_warpspecialized.hpp:987;
#   Sm90ColBroadcast/AccFetch/Compute are empty: :1252) + LoadPipeline barriers (16 B x StagesC).
# Epilogue tile (EpilogueTileAuto, non-cooperative epilogue schedule TmaWarpSpecialized):
#   (min(64,BM), gcd(min(32,BN),BN))   builders/sm90_builder.inl:120-124 (N_perf=32 for bf16 D)
# StagesD = min(EpiTiles,2); StagesC = max(min(EpiTiles,4), StagesD+1)  builders/sm90_builder.inl:75-77
# smem alignment = 1 << (B+M+S) of the swizzle (detail/layout.hpp:420-423); the smem layout atom is
#   chosen by ss_smem_selector (builders/sm90_common.inl:283-312): row-major C/D (K-major on epiN)
#   or col-major C/D when swap_ab (MN-major on epiM). bf16: 64 el->SW128(1024B), 32->SW64(512B),
#   16->SW32(256B), 8->INTER(128B).
# NOTE: sizes of empty EVT nodes in cute::tuple are assumed 0 (EBO); any few-byte error is absorbed
# by the 512/1024-B struct alignment; margins were checked for every tile used here.
_SM90_SMEM_CAP = 232448


def _swz_align_bf16(extent):
    if extent % 64 == 0:
        return 1024
    if extent % 32 == 0:
        return 512
    if extent % 16 == 0:
        return 256
    return 128


def cutlass_sm90_fp8_stages(BM, BN, BK, swap_ab, out_bytes=2):
    """Scalar: mainloop pipeline stages for cutlass_3x_gemm_sm90_fp8 with ScaledEpilogue (bf16 out)."""
    from math import gcd
    epi_m = min(64, BM)
    epi_n = gcd(min(32, BN), BN)
    epi_tiles = (BM // epi_m) * (BN // epi_n)
    stages_d = min(epi_tiles, 2)
    stages_c = max(min(epi_tiles, 4), stages_d + 1)
    smem_cd = epi_m * epi_n * stages_c * out_bytes
    align = _swz_align_bf16(epi_m if swap_ab else epi_n)
    fusion = BN * 4  # Sm90RowBroadcast<float> smem
    tensors = int(_roundup(int(_roundup(smem_cd, align)) + fusion, align))
    shared = int(_roundup(tensors + 16 * stages_c, align))
    carveout = int(_roundup(shared, 128))
    stage_bytes = int(_roundup(BM * BK + BN * BK, 128)) + 16
    return (_SM90_SMEM_CAP // 128 * 128 - carveout) // stage_bytes


def _cutlass_persistent_grid(tiles_m, tiles_n, cm, cn, sm_count=NUM_SMS):
    """PersistentTileSchedulerSm90 launch grid (CTAs), default Arguments
    {max_swizzle_size=1, raster=Heuristic} (cutlass@57e3cfb:include/cutlass/gemm/kernel/
    static_tile_scheduler.hpp:92-95), hw_info.max_active_clusters = 0 (sglang caller only sets
    sm_count: sglang@3e97c9239f:sgl-kernel/csrc/cutlass_extensions/gemm/cutlass_gemm_caller.cuh:43-45;
    pingpong kernel keeps 0: cutlass@57e3cfb:include/cutlass/gemm/kernel/
    sm90_gemm_tma_warpspecialized_pingpong.hpp:237-247).
    Formula: cutlass@57e3cfb:include/cutlass/gemm/kernel/tile_scheduler_params.h:212-305 (grid),
    :331-352 (raster heuristic: AlongM iff tiles_n > tiles_m), :56-78 (get_max_cta_occupancy,
    max_sm_per_gpc=18), :360-384 (tile count rounded up to cluster)."""
    tiles_m = _roundup(tiles_m, cm)
    tiles_n = _roundup(tiles_n, cn)
    total = tiles_m * tiles_n
    csize = cm * cn
    if csize == 1:
        return np.minimum(sm_count, total)
    min_gpc = 1 if sm_count < 18 else sm_count // 18
    per_gpc = 18 - (18 % csize)
    cta_dev = min_gpc * per_gpc
    resid = 0 if sm_count < 18 else sm_count % 18
    cta_dev += resid - (resid % csize)
    cta_dev = min(sm_count, cta_dev)
    along_m = tiles_n > tiles_m
    # AlongN: grid=(cm, min(cta_dev/cm, total/cm)); AlongM: grid=(min(cta_dev/cn, total/cn), cn)
    g_alongn = cm * np.minimum(cta_dev // cm, total // cm)
    g_alongm = cn * np.minimum(cta_dev // cn, total // cn)
    return np.where(along_m, g_alongm, g_alongn)


def _out(shape, **kw):
    d = {}
    for k, v in kw.items():
        d[k] = np.broadcast_to(np.asarray(v), shape).copy()
    return d


# ==============================================================================================
# (a) SGLang 0.5.14 / 0.5.21 : sgl_kernel.fp8_scaled_mm on sm90
# ==============================================================================================
# Call path (dynamic per-token act, per-channel weight):
#   0.5.14: apply_fp8_linear -> sglang_per_token_quant_fp8 -> fp8_scaled_mm
#     sglang@v0.5.14:python/sglang/srt/layers/quantization/fp8_utils.py:1603-1605 (quant),
#     :1621-1637 (fp8_scaled_mm when cutlass_fp8_supported and weight_scale.numel()==N and
#     N%16==0 and K%16==0 and not use_triton_w8a8_fp8_kernel); cutlass_fp8_supported: :162-171.
#   0.5.21: same, sglang@v0.5.21:python/sglang/srt/layers/quantization/fp8_utils.py:2182 (quant),
#     :2106-2117 (gating), :2201-2239 (fp8_scaled_mm unless a tuned Triton tile exists:
#     get_w8a8_channelwise_fp8_config looks for
#     "N=..,K=..,device_name=NVIDIA_H200,dtype=fp8_w8a8_channelwise.json" in
#     python/sglang/kernels/ops/gemm/configs/ (fp8_kernel.py:616-663); at v0.5.21 only NVIDIA_L40S
#     channelwise files exist -> on H200 always CUTLASS fp8_scaled_mm).
#     fp8_scaled_mm -> Fp8ScaledMMOp (AOT backend first) -> sgl_kernel.fp8_scaled_mm
#     (sglang@v0.5.21:python/sglang/kernels/ops/gemm/__init__.py:75-83,157-162).
# Kernel: fp8_scaled_mm -> (sm_version>=90) cutlass_scaled_mm_sm90_fp8
#   sglang@3e97c9239f:sgl-kernel/csrc/gemm/fp8_gemm_kernel.cu:1155-1156
#   sglang@4358a1617c:python/sglang/kernels/aot/csrc/gemm/fp8_gemm_kernel.cu:1202-1203
#   (the sm100 branch is compiled only for sm_version>=100, so H200 takes sm90)
# Dispatch (identical in 0.4.4 and 0.4.7):
#   sglang@3e97c9239f:sgl-kernel/csrc/cutlass_extensions/gemm/fp8_gemm_sm90_dispatch.cuh:470-521
#   == sglang@4358a1617c:python/sglang/kernels/aot/csrc/cutlass_extensions/gemm/fp8_gemm_sm90_dispatch.cuh
#
#   bucket            M range            N cond     Tile(kernel MxNxK) Cluster  Sched  swapAB  lines
#   M16_smallN        [1,16]             N<=1280    64x16x256          1x2x1    WS(0)  yes     364-394
#   M16_largeN        [1,16]             N>1280     64x16x256          1x1x1    WS(0)  yes     396-426
#   M64_smallN        (16,64]            N<=1280    64x16x256          1x4x1    WS(0)  yes     266-296
#   M32_largeN        (16,32]            N>1280     64x32x256          1x1x1    WS(0)  yes     334-362
#   M64_largeN        (32,64]            N>1280     64x64x256          1x1x1    WS(0)  yes     298-328
#   M128_smallN       (64,128]           N<=4096    64x64x128          1x1x1    PP(1)  no      238-264
#   M128_largeN       (64,128]           N>4096     64x128x128         2x1x1    PP(1)  no      206-232
#   default           (128,inf)          any        128x128x128        2x1x1    PP(1)  no      122-149
#  (kNThreshold=1280: :470; kM128NThreshold=4096: :478)
# With swap_ab the kernel problem is (N, M, K) (:164), i.e. the 64-wide tile runs over N and the
# 16/32/64-wide tile over M. All configs set GemmUniversal<..., PersistentScheduler> (:113-117) but
# KernelTmaWarpSpecializedFP8FastAccum derives from KernelTmaWarpSpecialized
# (cutlass@57e3cfb:include/cutlass/gemm/dispatch_policy.hpp:118,153) which selects the
# NON-persistent kernel sm90_gemm_tma_warpspecialized.hpp:70, whose grid is
# get_tiled_cta_shape_mnl (:254-260) = tiles rounded up to the cluster shape.
# Split-K: none (GemmUniversalMode::kGemm, cutlass_gemm_caller.cuh:46-47). Workspace: torch.empty
# only (no memset kernel); persistent scheduler workspace is 0 B.
_SGL_FP8_BUCKETS = {
    # name: (BM, BN, BK, cm, cn, schedule, swap)
    "M16_smallN": (64, 16, 256, 1, 2, 0, 1),
    "M16_largeN": (64, 16, 256, 1, 1, 0, 1),
    "M64_smallN": (64, 16, 256, 1, 4, 0, 1),
    "M32_largeN": (64, 32, 256, 1, 1, 0, 1),
    "M64_largeN": (64, 64, 256, 1, 1, 0, 1),
    "M128_smallN": (64, 64, 128, 1, 1, 1, 0),
    "M128_largeN": (64, 128, 128, 2, 1, 1, 0),
    "default": (128, 128, 128, 2, 1, 1, 0),
}
_SGL_BUCKET_NAMES = list(_SGL_FP8_BUCKETS)
_SGL_BUCKET_STAGES = {k: cutlass_sm90_fp8_stages(v[0], v[1], v[2], bool(v[6]))
                      for k, v in _SGL_FP8_BUCKETS.items()}
# -> M16_*/M64_smallN: 11, M32_largeN: 9, M64_largeN: 6, M128_smallN: 13, M128_largeN: 8, default: 6


def _sgl_bucket_index(M, N):
    M = np.asarray(M)
    N = np.asarray(N)
    idx = np.select(
        [
            (M <= 16) & (N <= 1280),
            (M <= 16),
            (M <= 64) & (N <= 1280),
            (M <= 32),
            (M <= 64),
            (M <= 128) & (N <= 4096),
            (M <= 128),
        ],
        [0, 1, 2, 3, 4, 5, 6],
        default=7,
    )
    return idx


def sgl_fp8_scaled_mm_configs(M, N, K, version="0.5.14"):
    """sgl_kernel.fp8_scaled_mm (per-token A scale, per-channel B scale, bf16 out) on H200.
    version in {"0.5.14","0.5.21"}: identical GEMM dispatch (sgl-kernel 0.4.4 vs 0.4.7; the
    0.4.7 diff in fp8_gemm_kernel.cu only adds a scalar-A-scale epilogue for sm100/sm120 and a
    relaxed scales_a check; per-token scales_a (numel==M) is unchanged)."""
    if version not in ("0.5.14", "0.5.21"):
        raise ValueError(version)
    M, N, K = np.broadcast_arrays(np.asarray(M, dtype=np.int64), np.asarray(N, dtype=np.int64),
                                  np.asarray(K, dtype=np.int64))
    shape = M.shape
    idx = _sgl_bucket_index(M, N)
    tab = np.array([_SGL_FP8_BUCKETS[n] for n in _SGL_BUCKET_NAMES])
    stg = np.array([_SGL_BUCKET_STAGES[n] for n in _SGL_BUCKET_NAMES])
    BM, BN, BK, cm, cn, sched, swap = (tab[idx, j] for j in range(7))
    # kernel problem dims (swap -> (N, M))
    km = np.where(swap == 1, N, M)
    kn = np.where(swap == 1, M, N)
    tiles_m = _cdiv(km, BM)
    tiles_n = _cdiv(kn, BN)
    grid_nonpersist = _roundup(tiles_m, cm) * _roundup(tiles_n, cn)
    grid_pers = np.zeros(shape, dtype=np.int64)
    for c in ((1, 1), (2, 1)):
        sel = (sched == 1) & (cm == c[0]) & (cn == c[1])
        if np.any(sel):
            grid_pers[sel] = _cutlass_persistent_grid(tiles_m[sel], tiles_n[sel], c[0], c[1])
    grid = np.where(sched == 1, grid_pers, grid_nonpersist)
    return _out(
        shape,
        bucket=np.array(_SGL_BUCKET_NAMES)[idx],
        BM=BM, BN=BN, BK=BK, stages=stg[idx], cluster_m=cm, cluster_n=cn,
        schedule=sched, swap_ab=swap, split_k=1, persistent=(sched == 1).astype(int),
        grid_ctas=grid, threads_per_cta=_sgl_threads(sched),
        extra_kernels=0,  # quant is a separate op: see quant_pass(kind="sgl_per_token")
    )
def _sgl_threads(schedule):
    # KernelTmaWarpSpecialized: MaxThreadsPerBlock = size(TiledMma)=128 + 1 load WG = 256
    #   (cutlass@57e3cfb:include/cutlass/gemm/kernel/sm90_gemm_tma_warpspecialized.hpp:140-142)
    # Pingpong: 2 MMA WGs + 1 load WG = 384 (sm90_gemm_tma_warpspecialized_pingpong.hpp:131-140)
    return np.where(np.asarray(schedule) == 1, 384, 256)


# ==============================================================================================
# (b) SGLang 0.5.20 : Triton w8a8 block-fp8 GEMM (sglang_triton_w8a8_block_fp8)
# ==============================================================================================
# When reached: dispatch_w8a8_block_fp8_linear AUTO backend on H200 picks
#   deepgemm_w8a8_block_fp8_linear_with_fallback if ENABLE_JIT_DEEPGEMM
#   (sglang@v0.5.20:python/sglang/srt/layers/quantization/fp8_utils.py:799-810), which falls back to
#   triton_w8a8_block_fp8_linear iff not (N%64==0 and K%128==0) or out dtype != bf16 (:1092-1107).
#   (weight is [N,K]: weight.shape[0]=N, weight.shape[1]=K.)
#   Without DeepGEMM the AUTO chain also ends in Triton on sm90 (:823).
# Activation quant: per_token_group_quant_fp8(x, 128, column_major_scales=False) (:1294-1296)
#   = sglang_per_token_group_quant_fp8 on CUDA (sglang@v0.5.20:python/sglang/kernels/ops/
#   quantization/fp8_kernel.py:822-826), which ASSERTS K % group_size == 0 (:617-619) -> in practice
#   the Triton path is only reachable with K%128==0 and N%64!=0 (K%128!=0 crashes in the quant).
# Config: w8a8_block_fp8_matmul_triton (fp8_kernel.py:1536-1621):
#   configs = get_w8a8_block_fp8_configs(N,K,128,128) (:1563) -> JSON
#     "N={N},K={K},device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128, 128].json" in
#     python/sglang/kernels/ops/quantization/configs/ (:1313-1376; device_name =
#     torch.cuda.get_device_name().replace(' ','_'): an "NVIDIA H200 NVL" would not match);
#     BLOCK_SIZE_K clamped up to 128 if < 128 and 128 % BK != 0 (:1346-1352; never triggers for H200
#     files). Pick key minimising |key-M|, first (=smallest) key on ties (:1566; JSON keys ascending).
#   else default {BM=64, BN=128, BK=128, GROUP_SIZE_M=32, num_warps=4, num_stages=3} (:1569-1580).
#   Also returns None under torch.compile tracing (:1326-1327) -> default.
#   kernel = _w8a8_block_fp8_matmul on CUDA (:1429-1431); no split-K, no persistence:
#   grid = cdiv(M,BM)*cdiv(N,BN) (:1592-1595); kernel body :941-1030 (K loop over cdiv(K,BK),
#   needs_masking = K % BK != 0 (:1590)).
# All 19 NVIDIA_H200 [128,128] tables at v0.5.20 are for N%64==0 and K%128==0 shapes, so on the
# DeepGEMM-enabled path they are never used by the fallback; they are kept here for exactness when
# Triton is forced (DeepGEMM disabled). Tuple = (BM, BN, BK, GROUP_SIZE_M, num_warps, num_stages).
_SGL0520_H200_BLOCK_TABLES = {
    (512, 7168): {1: (64, 32, 128, 1, 4, 4), 2: (64, 32, 128, 1, 4, 4), 4: (64, 32, 128, 1, 4, 5), 8: (64, 32, 128, 64, 4, 4), 16: (64, 32, 128, 1, 4, 5), 24: (64, 32, 128, 1, 4, 5), 32: (64, 32, 128, 1, 4, 4), 48: (64, 32, 128, 16, 4, 4), 64: (64, 32, 128, 1, 4, 5), 96: (64, 32, 128, 1, 4, 4), 128: (64, 32, 128, 32, 4, 4), 256: (64, 32, 128, 16, 4, 4), 512: (64, 32, 128, 32, 4, 4), 1024: (64, 64, 128, 16, 4, 4), 1536: (64, 32, 128, 64, 4, 3), 2048: (64, 64, 128, 32, 4, 5), 3072: (64, 64, 128, 1, 4, 3), 4096: (64, 128, 128, 64, 4, 3)},
    (576, 7168): {1: (64, 32, 128, 1, 4, 4), 2: (64, 32, 128, 16, 4, 4), 4: (64, 32, 128, 16, 4, 4), 8: (64, 32, 128, 16, 4, 4), 16: (64, 32, 128, 1, 4, 4), 24: (64, 32, 128, 32, 4, 4), 32: (64, 32, 128, 1, 4, 4), 48: (64, 32, 128, 1, 4, 4), 64: (64, 32, 128, 32, 4, 4), 96: (64, 32, 128, 1, 4, 5), 128: (64, 32, 128, 64, 4, 4), 256: (64, 32, 128, 32, 4, 4), 512: (64, 64, 128, 16, 4, 4), 1024: (64, 32, 128, 64, 4, 4), 1536: (64, 64, 128, 32, 4, 5), 2048: (64, 64, 128, 64, 4, 3), 3072: (64, 128, 128, 64, 4, 3), 4096: (64, 64, 128, 16, 4, 3)},
    (1536, 7168): {1: (64, 32, 128, 64, 4, 5), 2: (64, 32, 128, 1, 4, 5), 4: (64, 32, 128, 1, 4, 4), 8: (64, 32, 128, 64, 4, 4), 16: (64, 32, 128, 64, 4, 4), 24: (64, 32, 128, 64, 4, 4), 32: (64, 32, 128, 32, 4, 4), 48: (64, 32, 128, 1, 4, 4), 64: (64, 32, 128, 16, 4, 4), 96: (64, 32, 128, 16, 4, 4), 128: (64, 32, 128, 32, 4, 4), 256: (64, 64, 128, 32, 4, 5), 512: (64, 32, 128, 1, 4, 3), 1024: (64, 64, 128, 32, 4, 3), 1536: (64, 64, 128, 64, 4, 3), 2048: (64, 64, 128, 16, 4, 3), 3072: (64, 64, 128, 64, 4, 3), 4096: (64, 128, 128, 16, 4, 3)},
    (2048, 512): {1: (64, 32, 128, 1, 4, 5), 2: (64, 32, 128, 32, 4, 5), 4: (64, 32, 128, 1, 4, 5), 8: (64, 32, 128, 1, 4, 4), 16: (64, 32, 128, 1, 4, 4), 24: (64, 32, 128, 16, 4, 4), 32: (64, 32, 128, 1, 4, 4), 48: (64, 32, 128, 32, 4, 4), 64: (64, 32, 128, 16, 4, 4), 96: (64, 32, 128, 1, 4, 4), 128: (64, 32, 128, 16, 4, 4), 256: (64, 64, 128, 32, 4, 4), 512: (64, 64, 128, 32, 4, 3), 1024: (64, 128, 128, 64, 4, 3), 1536: (64, 64, 128, 16, 4, 3), 2048: (64, 128, 128, 1, 4, 3), 3072: (64, 128, 128, 16, 4, 3), 4096: (64, 128, 128, 16, 4, 3)},
    (2304, 7168): {1: (64, 64, 128, 32, 4, 5), 2: (64, 64, 128, 1, 4, 5), 4: (64, 32, 128, 64, 4, 5), 8: (64, 32, 128, 1, 4, 5), 16: (64, 32, 128, 1, 4, 4), 24: (64, 32, 128, 16, 4, 4), 32: (64, 32, 128, 1, 4, 4), 48: (64, 32, 128, 64, 4, 4), 64: (64, 32, 128, 1, 4, 4), 96: (64, 64, 128, 32, 4, 5), 128: (64, 64, 128, 64, 4, 4), 256: (64, 32, 128, 1, 4, 4), 512: (64, 64, 128, 1, 4, 3), 1024: (64, 64, 128, 64, 4, 3), 1536: (64, 128, 128, 32, 4, 3), 2048: (64, 64, 128, 32, 4, 3), 3072: (64, 64, 128, 64, 4, 3), 4096: (64, 128, 128, 16, 4, 3)},
    (3072, 1536): {1: (16, 32, 128, 32, 4, 4), 2: (64, 64, 128, 1, 4, 4), 4: (64, 32, 128, 64, 4, 4), 8: (64, 32, 128, 1, 4, 4), 16: (64, 32, 128, 16, 4, 4), 24: (64, 32, 128, 64, 4, 4), 32: (64, 32, 128, 1, 4, 4), 48: (64, 32, 128, 1, 4, 4), 64: (64, 32, 128, 1, 4, 4), 96: (64, 64, 128, 1, 4, 4), 128: (64, 64, 128, 1, 4, 4), 256: (64, 32, 128, 64, 4, 3), 512: (64, 64, 128, 16, 4, 3), 1024: (64, 64, 128, 64, 4, 3), 1536: (64, 64, 128, 16, 4, 3), 2048: (64, 128, 128, 64, 4, 3), 3072: (64, 64, 128, 16, 4, 3), 4096: (64, 128, 128, 16, 4, 3)},
    (3072, 7168): {1: (64, 64, 128, 16, 4, 5), 2: (64, 64, 128, 1, 4, 5), 4: (64, 64, 128, 64, 4, 4), 8: (64, 32, 128, 1, 4, 5), 16: (64, 32, 128, 1, 4, 4), 24: (64, 32, 128, 16, 4, 4), 32: (64, 32, 128, 16, 4, 4), 48: (64, 32, 128, 1, 4, 4), 64: (64, 32, 128, 32, 4, 4), 96: (64, 64, 128, 64, 4, 4), 128: (64, 64, 128, 16, 4, 4), 256: (64, 32, 128, 1, 4, 3), 512: (64, 64, 128, 1, 4, 3), 1024: (64, 64, 128, 64, 4, 3), 1536: (64, 64, 128, 64, 4, 3), 2048: (64, 128, 128, 16, 4, 3), 3072: (64, 128, 128, 64, 4, 3), 4096: (64, 128, 128, 64, 4, 3)},
    (4096, 512): {1: (64, 64, 128, 16, 4, 5), 2: (64, 64, 128, 1, 4, 5), 4: (64, 64, 128, 1, 4, 4), 8: (64, 32, 128, 1, 4, 4), 16: (64, 32, 128, 1, 4, 4), 24: (64, 32, 128, 1, 4, 4), 32: (64, 32, 128, 16, 4, 4), 48: (64, 32, 128, 64, 4, 4), 64: (64, 32, 128, 1, 4, 4), 96: (64, 64, 128, 16, 4, 4), 128: (64, 64, 128, 16, 4, 4), 256: (64, 64, 128, 64, 4, 3), 512: (64, 128, 128, 16, 4, 3), 1024: (64, 128, 128, 64, 4, 3), 1536: (64, 128, 128, 64, 4, 3), 2048: (64, 128, 128, 32, 4, 3), 3072: (64, 128, 128, 16, 4, 3), 4096: (64, 128, 128, 64, 4, 3)},
    (4608, 7168): {1: (64, 64, 128, 16, 4, 5), 2: (64, 64, 128, 1, 4, 5), 4: (64, 64, 128, 32, 4, 4), 8: (64, 64, 128, 64, 4, 4), 16: (64, 64, 128, 32, 4, 4), 24: (64, 64, 128, 64, 4, 4), 32: (64, 64, 128, 16, 4, 4), 48: (64, 64, 128, 64, 4, 4), 64: (64, 64, 128, 16, 4, 4), 96: (64, 32, 128, 1, 4, 4), 128: (64, 32, 128, 1, 4, 3), 256: (64, 64, 128, 1, 4, 3), 512: (64, 64, 128, 32, 4, 3), 1024: (64, 64, 128, 32, 4, 3), 1536: (64, 64, 128, 64, 4, 3), 2048: (64, 128, 128, 64, 4, 3), 3072: (64, 128, 128, 64, 4, 3), 4096: (64, 128, 128, 64, 4, 3)},
    (7168, 256): {1: (16, 64, 128, 16, 4, 3), 2: (64, 64, 128, 16, 4, 3), 4: (64, 64, 128, 1, 4, 3), 8: (64, 64, 128, 16, 4, 3), 16: (64, 64, 128, 1, 4, 3), 24: (64, 64, 128, 16, 4, 3), 32: (64, 64, 128, 1, 4, 3), 48: (64, 64, 128, 1, 4, 3), 64: (64, 64, 128, 32, 4, 4), 96: (64, 64, 128, 16, 4, 5), 128: (64, 64, 128, 32, 4, 5), 256: (128, 64, 128, 64, 4, 4), 512: (64, 128, 128, 16, 4, 3), 1024: (64, 64, 128, 1, 4, 3), 1536: (128, 64, 128, 1, 4, 2), 2048: (128, 64, 128, 1, 4, 2), 3072: (128, 64, 128, 1, 4, 2), 4096: (128, 64, 128, 1, 4, 2)},
    (7168, 1024): {1: (64, 128, 128, 16, 4, 4), 2: (64, 64, 128, 16, 4, 5), 4: (64, 64, 128, 16, 4, 4), 8: (64, 64, 128, 32, 4, 4), 16: (64, 64, 128, 64, 4, 4), 24: (64, 64, 128, 1, 4, 4), 32: (64, 64, 128, 32, 4, 4), 48: (64, 64, 128, 64, 4, 4), 64: (64, 64, 128, 1, 4, 4), 96: (64, 64, 128, 1, 4, 3), 128: (64, 64, 128, 16, 4, 3), 256: (64, 128, 128, 32, 4, 3), 512: (64, 128, 128, 32, 4, 3), 1024: (64, 64, 128, 64, 4, 3), 1536: (64, 128, 128, 1, 4, 3), 2048: (64, 128, 128, 1, 4, 3), 3072: (64, 128, 128, 1, 4, 3), 4096: (64, 128, 128, 64, 4, 3)},
    (7168, 1152): {1: (16, 64, 128, 1, 4, 3), 2: (64, 64, 128, 1, 4, 5), 4: (64, 64, 128, 1, 4, 4), 8: (64, 64, 128, 16, 4, 4), 16: (64, 64, 128, 1, 4, 4), 24: (64, 64, 128, 64, 4, 4), 32: (64, 64, 128, 16, 4, 4), 48: (64, 64, 128, 16, 4, 4), 64: (64, 64, 128, 16, 4, 4), 96: (64, 64, 128, 16, 4, 3), 128: (64, 64, 128, 16, 4, 3), 256: (64, 128, 128, 32, 4, 3), 512: (64, 128, 128, 16, 4, 3), 1024: (64, 64, 128, 16, 4, 3), 1536: (64, 64, 128, 32, 4, 3), 2048: (64, 128, 128, 16, 4, 3), 3072: (64, 128, 128, 1, 4, 3), 4096: (64, 128, 128, 64, 4, 3)},
    (7168, 2048): {1: (64, 128, 128, 1, 8, 4), 2: (64, 64, 128, 32, 4, 5), 4: (64, 64, 128, 64, 4, 5), 8: (64, 64, 128, 16, 4, 4), 16: (64, 64, 128, 32, 4, 4), 24: (64, 64, 128, 16, 4, 4), 32: (64, 64, 128, 32, 4, 4), 48: (64, 64, 128, 32, 4, 4), 64: (64, 64, 128, 16, 4, 4), 96: (64, 64, 128, 1, 4, 4), 128: (64, 64, 128, 64, 4, 4), 256: (64, 128, 128, 32, 4, 3), 512: (64, 128, 128, 32, 4, 3), 1024: (64, 64, 128, 32, 4, 3), 1536: (64, 128, 128, 1, 4, 3), 2048: (64, 128, 128, 1, 4, 3), 3072: (64, 128, 128, 1, 4, 3), 4096: (64, 128, 128, 1, 4, 3)},
    (7168, 2304): {1: (16, 64, 128, 1, 4, 3), 2: (64, 64, 128, 32, 4, 4), 4: (64, 64, 128, 32, 4, 4), 8: (64, 64, 128, 32, 4, 4), 16: (64, 32, 128, 64, 4, 4), 24: (64, 32, 128, 64, 4, 4), 32: (64, 32, 128, 1, 4, 4), 48: (64, 32, 128, 32, 4, 4), 64: (64, 32, 128, 1, 4, 4), 96: (64, 64, 128, 32, 4, 4), 128: (64, 64, 128, 64, 4, 4), 256: (64, 128, 128, 16, 4, 3), 512: (64, 128, 128, 64, 4, 3), 1024: (64, 64, 128, 16, 4, 3), 1536: (64, 64, 128, 32, 4, 3), 2048: (64, 128, 128, 64, 4, 3), 3072: (64, 64, 128, 64, 4, 3), 4096: (64, 128, 128, 1, 4, 3)},
    (7168, 16384): {1: (64, 64, 128, 64, 4, 5), 2: (64, 64, 128, 1, 4, 5), 4: (64, 64, 128, 32, 4, 5), 8: (64, 64, 128, 64, 4, 4), 16: (64, 64, 128, 16, 4, 5), 24: (64, 64, 128, 64, 4, 4), 32: (64, 64, 128, 16, 4, 4), 48: (64, 64, 128, 16, 4, 4), 64: (64, 64, 128, 16, 4, 4), 96: (64, 64, 128, 1, 4, 5), 128: (64, 64, 128, 1, 4, 5), 256: (64, 128, 128, 16, 4, 3), 512: (64, 128, 128, 64, 4, 3), 1024: (64, 64, 128, 64, 4, 3), 1536: (64, 64, 128, 32, 4, 3), 2048: (64, 128, 128, 32, 4, 3), 3072: (64, 128, 128, 32, 4, 3), 4096: (64, 128, 128, 32, 4, 3)},
    (7168, 18432): {1: (64, 64, 128, 64, 4, 5), 2: (64, 64, 128, 1, 4, 5), 4: (64, 64, 128, 1, 4, 5), 8: (64, 64, 128, 32, 4, 4), 16: (64, 64, 128, 16, 4, 4), 24: (64, 64, 128, 64, 4, 4), 32: (64, 64, 128, 32, 4, 4), 48: (64, 64, 128, 64, 4, 4), 64: (64, 64, 128, 16, 4, 4), 96: (64, 64, 128, 1, 4, 5), 128: (64, 64, 128, 1, 4, 5), 256: (64, 128, 128, 32, 4, 3), 512: (64, 128, 128, 32, 4, 3), 1024: (64, 64, 128, 32, 4, 3), 1536: (64, 64, 128, 64, 4, 3), 2048: (64, 128, 128, 64, 4, 3), 3072: (64, 128, 128, 16, 4, 3), 4096: (64, 128, 128, 32, 4, 3)},
    (24576, 7168): {1: (64, 256, 128, 1, 8, 4), 2: (64, 256, 128, 64, 8, 4), 4: (64, 128, 128, 16, 4, 3), 8: (64, 128, 128, 32, 4, 3), 16: (64, 64, 128, 1, 4, 3), 24: (64, 64, 128, 16, 4, 3), 32: (64, 64, 128, 16, 4, 3), 48: (64, 64, 128, 32, 4, 3), 64: (64, 64, 128, 32, 4, 3), 96: (64, 64, 128, 64, 4, 3), 128: (64, 64, 128, 32, 4, 3), 256: (64, 128, 128, 16, 4, 3), 512: (64, 128, 128, 16, 4, 3), 1024: (64, 128, 128, 16, 4, 3), 1536: (64, 128, 128, 64, 4, 3), 2048: (64, 128, 128, 64, 4, 3), 3072: (64, 128, 128, 64, 4, 3), 4096: (64, 128, 128, 64, 4, 3)},
    (32768, 512): {1: (64, 256, 128, 1, 8, 4), 2: (64, 256, 128, 16, 8, 4), 4: (64, 256, 128, 1, 8, 3), 8: (64, 128, 128, 16, 4, 3), 16: (64, 128, 128, 32, 4, 3), 24: (64, 128, 128, 32, 4, 3), 32: (64, 128, 128, 64, 4, 3), 48: (64, 128, 128, 32, 4, 3), 64: (64, 128, 128, 16, 4, 3), 96: (64, 128, 128, 16, 4, 3), 128: (64, 128, 128, 32, 4, 3), 256: (64, 128, 128, 16, 4, 3), 512: (64, 128, 128, 1, 4, 3), 1024: (64, 128, 128, 1, 4, 3), 1536: (64, 128, 128, 1, 4, 3), 2048: (64, 128, 128, 1, 4, 3), 3072: (64, 128, 128, 1, 4, 3), 4096: (64, 128, 128, 1, 4, 3)},
    (36864, 7168): {1: (64, 128, 128, 16, 8, 3), 2: (64, 64, 128, 32, 4, 5), 4: (64, 64, 128, 16, 4, 5), 8: (64, 64, 128, 32, 4, 5), 16: (64, 64, 128, 64, 4, 3), 24: (64, 64, 128, 1, 4, 3), 32: (64, 64, 128, 1, 4, 3), 48: (64, 64, 128, 16, 4, 3), 64: (64, 64, 128, 1, 4, 3), 96: (64, 64, 128, 32, 4, 3), 128: (64, 64, 128, 64, 4, 3), 256: (64, 128, 128, 32, 4, 3), 512: (64, 128, 128, 64, 4, 3), 1024: (64, 128, 128, 64, 4, 3), 1536: (64, 128, 128, 64, 4, 3), 2048: (64, 128, 128, 64, 4, 3), 3072: (64, 128, 128, 64, 4, 3), 4096: (64, 128, 128, 64, 4, 3)},
}


def _sgl_block_table_lookup(N, K, M):
    t = _SGL0520_H200_BLOCK_TABLES.get((int(N), int(K)))
    if not t:
        return None
    keys = sorted(t)
    best = min(keys, key=lambda x: abs(x - int(M)))
    return t[best]


def sgl_triton_block_fp8_configs(M, N, K, version="0.5.20"):
    if version != "0.5.20":
        raise ValueError(version)
    M, N, K = np.broadcast_arrays(np.asarray(M, dtype=np.int64), np.asarray(N, dtype=np.int64),
                                  np.asarray(K, dtype=np.int64))
    shape = M.shape
    flat = []
    for m, n, k in zip(M.ravel(), N.ravel(), K.ravel()):
        cfg = _sgl_block_table_lookup(n, k, m)
        src = 1
        if cfg is None:
            cfg = (64, 128, 128, 32, 4, 3)
            src = 0
        flat.append(cfg + (src,))
    a = np.array(flat, dtype=np.int64).reshape(shape + (7,))
    BM, BN, BK, G, W, S, src = (a[..., j] for j in range(7))
    grid = _cdiv(M, BM) * _cdiv(N, BN)
    reachable = ((N % 64 != 0) & (K % 128 == 0)).astype(int)
    return _out(
        shape, BM=BM, BN=BN, BK=BK, stages=S, num_warps=W, group_size_m=G,
        threads_per_cta=W * 32, cluster_m=1, cluster_n=1, schedule=3, swap_ab=0, split_k=1,
        persistent=0, grid_ctas=grid, config_from_json=src, needs_masking=(K % BK != 0).astype(int),
        reachable_with_deepgemm=reachable, extra_kernels=0,
    )


# ==============================================================================================
# Quant passes
# ==============================================================================================
def quant_pass(M, K, kind, version, in_bytes=2):
    """Activation-quant kernel launch + DRAM-level byte counts.
    bytes_read counts every global load issued (both passes re-read input from global when the
    kernel does two passes; the second pass will usually hit L2 for small rows -- reported
    separately as bytes_read_unique)."""
    M, K = np.broadcast_arrays(np.asarray(M, dtype=np.int64), np.asarray(K, dtype=np.int64))
    shape = M.shape
    if kind == "sgl_per_token":
        # 0.5.14: AOT sgl_per_token_quant_fp8 (sglang@3e97c9239f:sgl-kernel/csrc/gemm/
        #   per_token_quant_fp8.cu:242-300). use_warp_kernel iff M >= sm_count*2*8 = 2112 (:252-254);
        #   warp kernel: grid=cdiv(M,8), 256 thr (:272-274), 1 warp/token; USE_SMEM is always false
        #   because `dynamicSmemSz >= DEFAULT_SHARED_MEM_THRESHOLD_KB` compares BYTES to 48 (:259-267)
        #   -> pass-2 re-reads global (:95-96). Small-batch kernel: grid=M, 256 thr (:284-287),
        #   CUB block reduce, two global passes (:149-174). vec16 if K%16==0 (:255).
        # 0.5.21 (Round 2 re-cite): the collector imports the AOT op directly, `from sgl_kernel import
        #   fp8_scaled_mm, sgl_per_token_quant_fp8` (aisim@5c0f54a55b:python/aisimulate/collector/
        #   sglang/collect_gemm.py:67-70) -> torch.ops.sgl_kernel.sgl_per_token_quant_fp8
        #   (sglang@4358a1617c:python/sglang/kernels/aot/python/sgl_kernel/gemm.py:71-76) whose source
        #   sglang@4358a1617c:python/sglang/kernels/aot/csrc/gemm/per_token_quant_fp8.cu is
        #   byte-identical to sglang@3e97c9239f:sgl-kernel/csrc/gemm/per_token_quant_fp8.cu:242-300
        #   (git diff empty). Same grid/bytes rule as 0.5.14; the JIT sglang.kernels.ops path is NOT
        #   what the collector times.
        if version not in ("0.5.14", "0.5.21"):
            raise ValueError(version)
        warp = M >= NUM_SMS * 2 * 8
        grid = np.where(warp, _cdiv(M, 8), M)
        return _out(shape, kernel=np.where(warp, "per_token_quant_fp8_warp", "per_token_quant_fp8_cta"),
                    grid_ctas=grid, threads_per_cta=256,
                    bytes_read=2 * M * K * in_bytes, bytes_read_unique=M * K * in_bytes,
                    bytes_written=M * K + 4 * M)
    if kind == "sgl_per_token_group128_jit_v2":
        # 0.5.14 DeepGEMM rows (Round 2): the collector calls sglang_per_token_group_quant_fp8(x, 128,
        #   column_major_scales=True, scale_tma_aligned=True, scale_ue8m0=False)
        #   (aic@e23be5a79:collector/sglang/collect_gemm.py:43,238-243); group 128 is in
        #   _V2_KERNEL_SUPPORTED_GROUP_SIZES -> enable_v2 -> sgl_per_token_group_quant_8bit_jit_v2
        #   (sglang@v0.5.14:python/sglang/srt/layers/quantization/fp8_kernel.py:544-582; import :77-79)
        #   -> JIT PerTokenGroupQuant8bitV2Kernel (sglang@v0.5.14:python/sglang/jit_kernel/
        #   per_token_group_quant_8bit_v2.py:20-35, csrc sglang@v0.5.14:python/sglang/jit_kernel/csrc/
        #   gemm/per_token_group_quant_8bit_v2.cuh). NaiveScheduler (:123-139): subwarps_per_block =
        #   16/8/4/2/1 by divisibility of num_groups, grid = num_groups / spb, block = spb *
        #   THREADS_PER_SUBWARP with THREADS_PER_SUBWARP = GROUP_SIZE/16 = 8 (:427); each lane one
        #   32-B load (:23, :244-260) and one 16-B fp8 store (:344-346), single pass (group in
        #   registers); column-major scale store, token stride 1 (:273-280); launched with PDL on sm90
        #   (:396-397; no schema field). Scale buffer [K/128, align(M,4)] fp32 transposed
        #   (fp8_kernel.py:490-498 @v0.5.14); only M*K/128 entries written.
        if version != "0.5.14":
            raise ValueError(version)
        G = K // 128
        ng = M * G
        spb = np.select([ng % 16 == 0, ng % 8 == 0, ng % 4 == 0, ng % 2 == 0], [16, 8, 4, 2], 1)
        return _out(shape, kernel="per_token_group_quant_8bit_v2_jit", grid_ctas=ng // spb,
                    threads_per_cta=spb * 8, bytes_read=M * K * in_bytes, bytes_read_unique=M * K * in_bytes,
                    bytes_written=M * K + 4 * M * G)
    if kind == "sgl_per_token_group128_colmajor":
        # 0.5.20 / 0.5.21 DeepGEMM rows (Round 2): sglang_per_token_group_quant_fp8 with
        #   column_major_scales=True, scale_tma_aligned=True, scale_ue8m0=False ->
        #   _run_per_token_group_quant_8bit_kernel -> JIT per_token_group_quant (the same flat kernel
        #   as 'sgl_per_token_group128'; sglang@v0.5.21:python/sglang/kernels/ops/quantization/
        #   fp8_kernel.py:488-560,567-619, identical to v0.5.20 per audit/audit_dense.json). Scales are
        #   COLUMN-MAJOR TMA-aligned [K/128, align(M,4)] fp32 transposed
        #   (create_per_token_group_quant_fp8_output_scale, v0.5.21 fp8_kernel.py:424-466, :460),
        #   not the row-major [M, K/128] of the Triton block path; bytes written are the same
        #   (M*K/128 entries; TMA padding rows untouched).
        if version not in ("0.5.20", "0.5.21"):
            raise ValueError(version)
        grid = _cdiv(M * (K // 128) * 8, 256)
        return _out(shape, kernel="per_token_group_quant_flat_colmajor", grid_ctas=grid, threads_per_cta=256,
                    bytes_read=M * K * in_bytes, bytes_read_unique=M * K * in_bytes,
                    bytes_written=M * K + 4 * M * (K // 128))
    if kind == "sgl_per_token_group128":
        # 0.5.20 Triton block path: sglang_per_token_group_quant_fp8(x,128,row-major fp32 scales)
        #   -> JIT per_token_group_quant flat kernel (sglang@v0.5.20:python/sglang/kernels/ops/
        #   quantization/fp8_kernel.py:528-604,607-659; csrc: sglang@v0.5.20:python/sglang/kernels/
        #   jit/csrc/gemm/per_token_group_quant.cuh:231-233 (256 thr, 16 el/lane, 8 lanes/group),
        #   :577-586 (blocks = cdiv(M*(K/128)*8, 256))). Single pass (group in registers).
        #   Scales: [M, K/128] fp32 row-major (fp8_kernel.py:510-514).
        if version != "0.5.20":
            raise ValueError(version)
        grid = _cdiv(M * (K // 128) * 8, 256)
        return _out(shape, kernel="per_token_group_quant_flat", grid_ctas=grid, threads_per_cta=256,
                    bytes_read=M * K * in_bytes, bytes_read_unique=M * K * in_bytes,
                    bytes_written=M * K + 4 * M * (K // 128))
    return _trtllm_quant_pass(M, K, kind, version, in_bytes, shape)


# ==============================================================================================
# (c) TensorRT-LLM 1.3.0rc20 / rc29, PyTorch flow (tensorrt_llm/_torch/modules/linear.py), H200
# ==============================================================================================
# --- c1. FP8 per-tensor (QuantAlgo.FP8, FP8QDQLinearMethod) ---------------------------------
# quant: static  -> torch.ops.tensorrt_llm.static_quantize_e4m3_per_tensor
#        dynamic -> torch.ops.tensorrt_llm.quantize_e4m3_per_tensor + scale.to(float32)
#   TensorRT-LLM@v1.3.0rc20:tensorrt_llm/_torch/modules/linear.py:641-651 (rc29: :753-763)
# GEMM: torch.ops.trtllm.cublas_scaled_mm (rc20 linear.py:680 / rc29 :800); the CUDA-core
#   cuda_scaled_mm branch (M<=8) needs module.enable_cuda_core, true only on SM89/SM120(/SM121 in
#   rc29) (rc20 linear.py:3261-3267 / rc29 :3849-3854) -> never on H200.
# cublas_scaled_mm -> cublasLtMatmul(OP_T, OP_N, n=N, m=M, k) i.e. computes D^T = W * A^T
#   (TensorRT-LLM@v1.3.0rc20:cpp/tensorrt_llm/thop/cublasScaledMM.cpp:236-237), FAST_ACCUM on,
#   workspace 32 MiB (cpp/include/tensorrt_llm/common/cudaUtils.h:59).
# Algo: find_special_algo (cublasScaledMM.cpp:66-108): key {max(nextPow2(M),8), K, N} in
#   fp8_algo_list (cpp/tensorrt_llm/thop/cublasScaledMMLut.h:112-121; identical rc20/rc29):
#   (8,8192,8192) (8,8192,57344) (8,8192,14336) -> forced algo 66 (nvjet) with listed tile/stages/
#   cga (tuned for Blackwell; whether cublasLt accepts it on sm90 is decided at run time by
#   checkTactic, cublasMMWrapper.cpp:210-212, else heuristic) -> UNDET either way on H200.
#   Every other shape: cuBLASLt closed-source heuristic -> tile/stages/split-K/grid UNDETERMINABLE.
# --- c2. FP8 per-token act / per-channel weight (FP8_PER_CHANNEL_PER_TOKEN, FP8RowwiseLinearMethod)
# quant: torch.ops.tensorrt_llm.quantize_e4m3_activation (rc20 linear.py:967 / rc29 :1101)
# GEMM: trtllm::fp8_rowwise_gemm through the AutoTuner (tensorrt_llm/_torch/custom_ops/
#   torch_custom_ops.py rc20:478-562 / rc29:480-562): 31 SM90 CUTLASS candidates
#   (cpp/tensorrt_llm/kernels/cutlass_kernels/fp8_rowwise_gemm/fp8_rowwise_gemm_template.h:721-760,
#   cpp/tensorrt_llm/kernels/cutlass_kernels/cutlass_heuristic.cpp:296-357), all
#   KernelTmaWarpSpecializedFP8FastAccum (non-persistent). Choice = measured per power-of-2 M bucket
#   at warm-up -> UNDETERMINABLE; on autotuner cache miss tactic -1 -> getConfigs()[0] = 64x16x128B,
#   cluster 1x1x1 (thop/fp8RowwiseGemm.cpp:86).
TRT_ROWWISE_FALLBACK = dict(BM=64, BN=16, BK=128, cluster_m=1, cluster_n=1)


def trtllm_fp8_configs(M, N, K, version="1.3.0rc20", mode="per_tensor"):
    """mode: "per_tensor" (cublas_scaled_mm) or "rowwise" (fp8_rowwise_gemm, autotuned)."""
    if version not in ("1.3.0rc20", "1.3.0rc29"):
        raise ValueError(version)
    M, N, K = np.broadcast_arrays(np.asarray(M, dtype=np.int64), np.asarray(N, dtype=np.int64),
                                  np.asarray(K, dtype=np.int64))
    shape = M.shape
    if mode == "per_tensor":
        mp2 = np.maximum(2 ** np.ceil(np.log2(np.maximum(M, 1))).astype(np.int64), 8)
        lut = np.zeros(shape, dtype=int)
        for (m_, k_, n_) in ((8, 8192, 8192), (8, 8192, 57344), (8, 8192, 14336)):
            lut |= (mp2 == m_) & (K == k_) & (N == n_)
        return _out(shape, BM=UNDET, BN=UNDET, BK=UNDET, stages=UNDET, cluster_m=UNDET,
                    cluster_n=UNDET, schedule=5, swap_ab=UNDET, split_k=UNDET, persistent=UNDET,
                    grid_ctas=UNDET, lut_forced_algo66=lut, closed_source=1,
                    extra_kernels=0)  # quant kernels: quant_pass(kind="trtllm_per_tensor_*")
    if mode == "rowwise":
        return _out(shape, BM=UNDET, BN=UNDET, BK=UNDET, stages=UNDET, cluster_m=UNDET,
                    cluster_n=UNDET, schedule=0, swap_ab=0, split_k=1, persistent=0,
                    grid_ctas=UNDET, autotuned=1,
                    fallback_grid_ctas=_cdiv(M, 64) * _cdiv(N, 16), extra_kernels=0)
    raise ValueError(mode)


# --- c3. FP8 block scales (FP8_BLOCK_SCALES; FP8BlockScalesLinearMethod) ----------------------
# SM90 branch: trtllm::fp8_quantize_1x128 then trtllm::fp8_block_scaling_gemm
#   (rc20 linear.py:1129-1133 / rc29 :1329-1333). The AutoTuner wrapper offers only tactic [0]
#   (rc20 torch_custom_ops.py:1970-1975 / rc29 :2351-2356) -> nothing measurement-driven.
# fp8_block_scaling_gemm -> fp8_block_scaling_gemm_hopper (cpp/tensorrt_llm/thop/
#   fp8BlockScalingGemm.cpp:156-187) -> runner->gemm -> fp8_gemm_run (sm != 89/120) -> gemm_dispatch
#   (cpp/tensorrt_llm/kernels/cutlass_kernels/fp8_blockscale_gemm/fp8_blockscale_gemm_kernel.cuh:
#   806-827, 640-679): NVRTC-JIT DeepGEMM port (cpp/include/tensorrt_llm/deep_gemm/*).
#   M >= 32: normal kernel, get_best_gemm_config(M, N, K, 1, 132)            (:652-665)
#   M <  32: swap-AB kernel, get_best_gemm_config(N, M, K, 1, 132, false, true) (:666-678)
# get_best_gemm_config: cpp/include/tensorrt_llm/deep_gemm/jit_utils.cuh:144-250 (rc20 == rc29):
#   block_m = 64 if shape_m <= 64 else 128                                       (:149)
#   block_n in 16..128 step 8; minimise waves=cdiv(tiles,132); tie -> larger last-wave util
#   (tiles%132, 0->132); tie -> smaller block_n                                  (:153-203)
#   stages: first of (8,7,6,5,4) [or (6,5,4) if 128 % block_n != 0] with smem <= 232448 (:205-229)
#   smem: get_smem_size (:93-133)
#   multicast 2 iff shape_m>=1024 and n%(2*block_n)==0 (normal) / shape_n>=1024 and
#     shape_m%(2*block_m)==0 (swap; shape_n=M<32 -> never)                       (:231-247, :135-142)
# Launch: gridDim = num_sms = 132 (persistent), cluster (multicast,1,1), block threads =
#   (block_m==64 ? 1 : 2)*128 math + 128 TMA (deep_gemm/fp8_gemm.cuh:183-197; fp8_gemm_impl.cuh:33-38).
# No split-K, no extra kernels inside the GEMM (out = empty_cuda).


def _dg_smem(stages, k, bm, bn, swap):
    if not swap:
        return (bm * bn * 2 + stages * bm * 128 + stages * bm * 4 + stages * bn * 128
                + -(-(-(-k // 128) * 4 * (1 if 128 % bn == 0 else 2)) // 8) * 8 + stages * 16)
    return (bn * bm * 2 + stages * bm * 128 + stages * (-(-(bn * 4) // 128) * 128) + stages * bn * 128
            + -(-(-(-k // 128) * 4) // 8) * 8 + stages * 16)


def _dg_best_config(sm, sn, k, swap, num_sms=NUM_SMS):
    bm = 64 if sm <= 64 else 128
    best_bn = None
    def waves(bn):
        return -(-(-(-sm // bm) * -(-sn // bn)) // num_sms)
    def util(bn):
        u = (-(-sm // bm) * -(-sn // bn)) % num_sms
        return num_sms if u == 0 else u
    for bn in range(16, 129, 8):
        if best_bn is None:
            best_bn = bn
            continue
        w, bw = waves(bn), waves(best_bn)
        if w < bw or (w == bw and (util(bn) > util(best_bn))):
            best_bn = bn  # (equal util with same bm and larger bn never wins)
    cands = (6, 5, 4) if 128 % best_bn != 0 else (8, 7, 6, 5, 4)
    stages, smem = 0, 0
    for s in cands:
        sz = _dg_smem(s, k, bm, best_bn, swap)
        if sz <= 232448:
            stages, smem = s, sz
            break
    mc = 1
    if not swap:
        if sm >= 1024 and sn % (best_bn * 2) == 0 and num_sms % 2 == 0:
            mc = 2
    else:
        if sn >= 1024 and sm % (bm * 2) == 0 and num_sms % 2 == 0:
            mc = 2
    return bm, best_bn, stages, mc, smem


def trtllm_fp8_block_configs(M, N, K, version="1.3.0rc20"):
    if version not in ("1.3.0rc20", "1.3.0rc29"):
        raise ValueError(version)
    M, N, K = np.broadcast_arrays(np.asarray(M, dtype=np.int64), np.asarray(N, dtype=np.int64),
                                  np.asarray(K, dtype=np.int64))
    shape = M.shape
    rows = []
    for m, n, k in zip(M.ravel(), N.ravel(), K.ravel()):
        swap = m < 32
        sm, sn = (n, m) if swap else (m, n)
        bm, bn, st, mc, smem = _dg_best_config(int(sm), int(sn), int(k), swap)
        rows.append((bm, bn, st, mc, smem, int(swap)))
    a = np.array(rows, dtype=np.int64).reshape(shape + (6,))
    BM, BN, ST, MC, SMEM, SW = (a[..., j] for j in range(6))
    # BM/BN are kernel-level: with swap_ab, BM tiles N (weights) and BN tiles M (tokens).
    km = np.where(SW == 1, N, M)
    kn = np.where(SW == 1, M, N)
    tiles = _cdiv(km, BM) * _cdiv(kn, BN)
    return _out(shape, BM=BM, BN=BN, BK=128, stages=ST, cluster_m=MC, cluster_n=1, schedule=4,
                swap_ab=SW, split_k=1, persistent=1, grid_ctas=NUM_SMS, tiles=tiles,
                threads_per_cta=np.where(BM == 64, 256, 384), smem_bytes=SMEM, extra_kernels=0)


def _trtllm_quant_pass(M, K, kind, version, in_bytes, shape):
    if version not in ("1.3.0rc20", "1.3.0rc29"):
        raise ValueError(f"{kind}: {version}")
    MK = M * K

    def vec_grid(n):  # scaleMatrixVecGridSize, cpp/tensorrt_llm/common/cudaFp8Utils.cu:40-45 (both tags)
        return np.maximum(1, np.minimum(_cdiv(n // 8, 256), 65536))

    if kind == "trtllm_per_tensor_static":
        # static_quantize_e4m3_per_tensor -> invokeQuantizeMatrix PER_TENSOR, bf16 16B-aligned:
        # vectorised kernel grid=scaleMatrixVecGridSize(MK) x 256 (cudaFp8Utils.cu:149-178), else
        # scalar 1024x256 (:181-182). Assumes aligned (torch allocations are 256B-aligned).
        return _out(shape, kernel="scaleMatrixPerTensorVec", grid_ctas=vec_grid(MK), threads_per_cta=256,
                    n_kernels=1, bytes_read=MK * in_bytes + 4, bytes_read_unique=MK * in_bytes + 4,
                    bytes_written=MK)
    if kind == "trtllm_per_tensor_dynamic":
        # quantize_e4m3_per_tensor (thop/fp8Op.cpp:96-148): invokeComputeScalesAndQuantizeMatrix
        # PER_TENSOR: cudaMemsetAsync(scale) + amax kernel + apply kernel; then python .to(float32)
        # on the 1-element bf16 scale (linear.py) = 1 tiny elementwise kernel.
        # amax kernel: rc20 grid 1024 x block 1024, scalar (cudaFp8Utils.cu rc20:538-542);
        #              rc29 grid scaleMatrixVecGridSize(MK) x 256, vectorised (rc29:598-621).
        if version == "1.3.0rc20":
            amax_grid, amax_thr = np.full(shape, 1024), 1024
        else:
            amax_grid, amax_thr = vec_grid(MK), 256
        return _out(shape, kernel="memset+amax+scaleMatrixPerTensorVec+cast", n_kernels=4,
                    grid_ctas=vec_grid(MK), threads_per_cta=256,  # apply kernel
                    amax_grid_ctas=amax_grid, amax_threads_per_cta=amax_thr,
                    bytes_read=2 * MK * in_bytes, bytes_read_unique=MK * in_bytes,
                    bytes_written=MK + 2 + 4)
    if kind == "trtllm_per_token":
        # quantize_e4m3_activation -> PER_TOKEN dynamicQuantizeMatrixPerToken: grid=M,
        # block=min(ceil32(K),1024), dyn smem=2K B (row cached in smem: one global read)
        # (cudaFp8Utils.cu rc20:498-516 / rc29:560-578); fallback (smem attr refused, 2K>=227KB only)
        # not modelled. Scale bf16 [M]; python .float() adds 1 elementwise kernel (2M read, 4M write).
        return _out(shape, kernel="dynamicQuantizeMatrixPerToken+cast", n_kernels=2, grid_ctas=M,
                    threads_per_cta=np.minimum(_cdiv(K, 32) * 32, 1024),
                    bytes_read=MK * in_bytes + 2 * M, bytes_read_unique=MK * in_bytes + 2 * M,
                    bytes_written=MK + 2 * M + 4 * M)
    if kind == "trtllm_1x128":
        # fp8_quantize_1x128 (thop/fp8Quantize.cpp rc20:33-88): fp8 [pad4(M),K] + fp32 scales
        # column-major [ceil(K/128), pad4(M)] (128B-aligned buffer: fp8_blockscale_gemm.cu:289-300);
        # kernel scale_1x128_kernel grid = num_sms*8 = 1056, block 256, grid-stride, one warp per
        # (row,128-col group) (fp8_blockscale_gemm_kernel.cuh:182-274, launch :599-616). Padding rows
        # are never written. Single pass.
        return _out(shape, kernel="scale_1x128_kernel", n_kernels=1, grid_ctas=NUM_SMS * 8,
                    threads_per_cta=256, bytes_read=MK * in_bytes, bytes_read_unique=MK * in_bytes,
                    bytes_written=MK + 4 * M * _cdiv(K, 128))
    raise ValueError(kind)


# ==============================================================================================
# self-check
# ==============================================================================================
if __name__ == "__main__":
    Ms = np.array([1, 16, 48, 100, 1024, 9000])
    N = K = 4096
    keys = ["BM", "BN", "BK", "stages", "cluster_m", "cluster_n", "schedule", "swap_ab", "split_k",
            "persistent", "grid_ctas"]

    def show(title, d):
        print(f"\n== {title}")
        print("   M " + " ".join(f"{k:>10s}" for k in keys))
        for i, m in enumerate(Ms):
            print(f"{m:>5d} " + " ".join(f"{int(d[k][i]):>10d}" for k in keys))

    for v in ("0.5.14", "0.5.21"):
        d = sgl_fp8_scaled_mm_configs(Ms, N, K, v)
        show(f"SGLang {v} sgl_kernel.fp8_scaled_mm  buckets={list(d['bucket'])}", d)
        q = quant_pass(Ms, K, "sgl_per_token", v)
        print("   quant grid", q["grid_ctas"], "read", q["bytes_read"], "written", q["bytes_written"])
    d = sgl_triton_block_fp8_configs(Ms, N, K, "0.5.20")
    show("SGLang 0.5.20 triton w8a8 block fp8 (forced; N=K=4096 is DeepGEMM-aligned so not reached)", d)
    print("   num_warps", d["num_warps"], "group_size_m", d["group_size_m"], "json", d["config_from_json"])
    q = quant_pass(Ms, K, "sgl_per_token_group128", "0.5.20")
    print("   quant grid", q["grid_ctas"], "read", q["bytes_read"], "written", q["bytes_written"])
    for v in ("1.3.0rc20", "1.3.0rc29"):
        show(f"TRT-LLM {v} fp8 per-tensor (cuBLASLt: UNDET=-1)", trtllm_fp8_configs(Ms, N, K, v))
        show(f"TRT-LLM {v} fp8_block_scaling_gemm", trtllm_fp8_block_configs(Ms, N, K, v))
        for kind in ("trtllm_per_tensor_dynamic", "trtllm_per_token", "trtllm_1x128"):
            q = quant_pass(Ms, K, kind, v)
            print(f"   {kind}: grid", q["grid_ctas"], "read", q["bytes_read"], "written", q["bytes_written"],
                  ("amax_grid " + str(q["amax_grid_ctas"])) if "amax_grid_ctas" in q else "")

    # invariants
    assert _SGL_BUCKET_STAGES == {"M16_smallN": 11, "M16_largeN": 11, "M64_smallN": 11, "M32_largeN": 9,
                                  "M64_largeN": 6, "M128_smallN": 13, "M128_largeN": 8, "default": 6}
    d = sgl_fp8_scaled_mm_configs(Ms, N, K)
    assert list(d["bucket"]) == ["M16_largeN", "M16_largeN", "M64_largeN", "M128_smallN", "default", "default"]
    assert list(d["grid_ctas"]) == [64, 64, 64, 128, 132, 132]
    print("\nself-check OK")
