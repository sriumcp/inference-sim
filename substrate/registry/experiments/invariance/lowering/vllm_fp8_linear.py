"""AI-native lowering of vLLM's FP8 linear-method kernels on H200 (sm_90a, 132 SMs).

Every rule below is read from source code, never from a timing. Citations use
``repo@tag:path:line``. Repositories and commits read:

  vllm        v0.24.0 ee0da84ab9e0, v0.25.0 702f4814fe54, v0.30.0 ced6857afa0e,
              v0.31.0 db9527a46873   (https://github.com/vllm-project/vllm)
  cutlass     v4.4.2 da5e086dab31 (pinned by vllm v0.24.0, v0.25.0),
              v4.7.1 cb4247394dd8 (pinned by vllm v0.30.0, v0.31.0)
              (https://github.com/NVIDIA/cutlass)
  flashinfer  v0.6.12 d768c14e7cf5, v0.6.13 57ba7eeb7ea3, v0.6.18.post1 8bc3b5780277,
              v0.7.0.post1 946200de1ae9  (https://github.com/flashinfer-ai/flashinfer)

Path abbreviations used in citations:
  DISP   = csrc/libtorch_stable/quantization/w8a8/cutlass/c3x/scaled_mm_sm90_fp8_dispatch.cuh
  BDISP  = csrc/libtorch_stable/quantization/w8a8/cutlass/c3x/scaled_mm_blockwise_sm90_fp8_dispatch.cuh
  CALLER = csrc/libtorch_stable/quantization/w8a8/cutlass/c3x/cutlass_gemm_caller.cuh
  HELPER = csrc/libtorch_stable/quantization/w8a8/cutlass/c3x/scaled_mm_helper.hpp
  EPI    = csrc/libtorch_stable/cutlass_extensions/epilogue/scaled_mm_epilogues_c3x.hpp
  BCAST  = csrc/cutlass_extensions/epilogue/broadcast_load_epilogue_c3x.hpp
  PTGQ   = csrc/libtorch_stable/quantization/w8a8/fp8/per_token_group_quant.cu
  COMMON = csrc/libtorch_stable/quantization/w8a8/fp8/common.cu
  KLIN   = vllm/model_executor/kernels/linear
  TSP    = include/cutlass/gemm/kernel/tile_scheduler_params.h
  GBLD   = include/cutlass/gemm/collective/builders/sm90_gmma_builder.inl
  EBLD   = include/cutlass/epilogue/collective/builders/sm90_builder.inl
  ECOL   = include/cutlass/epilogue/collective/sm90_epilogue_tma_warpspecialized.hpp
  FIK    = csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels/fp8_blockscale_gemm/fp8_blockscale_gemm_kernel.cuh
  FIJ    = csrc/nv_internal/tensorrt_llm/deep_gemm/jit_utils.cuh
  FIG    = csrc/nv_internal/tensorrt_llm/deep_gemm/fp8_gemm.cuh
Line numbers are at vllm@v0.31.0 / cutlass@v4.7.1 / flashinfer@v0.7.0.post1 unless a
tag is named. The GEMM dispatch files are byte-identical across the four vLLM tags
except one #include line (DISP, v0.24.0->v0.25.0), so their line numbers hold at every tag.

Conventions of the returned arrays
  * BM, BN, BK are the CTA tile in the KERNEL's own (M, N, K). When swap_ab is true the
    kernel computes D^T = W * X^T, so kernel-M is the weight's N and kernel-N is tokens.
  * kernel_m, kernel_n are the problem extents the kernel sees (after swap and padding).
  * grid_ctas is the number of CTAs launched (product of grid dims), clusters included.

Schedule legend (int code -> kernel)
  0  CUTLASS KernelTmaWarpSpecialized[FP8FastAccum]       non-persistent, 1 consumer WG, 256 thr
  1  CUTLASS KernelTmaWarpSpecializedPingpong[FP8FastAccum] persistent, 2 consumer WGs, 384 thr
  2  CUTLASS KernelTmaWarpSpecializedCooperative[FP8FastAccum] persistent, 384 thr
  3  CUTLASS KernelTmaWarpSpecializedCooperativeFP8BlockScaledAccum persistent, 384 thr
  4  CUTLASS KernelTmaWarpSpecializedPingpongFP8BlockScaledAccum    persistent, 384 thr
  5  DeepGEMM-sm90 JIT kernel in FlashInfer (TRT-LLM copy), swapAB variant, persistent grid = #SMs
  6  DeepGEMM-sm90 JIT kernel in FlashInfer, normal (non-swap) variant (FlashInfer's own M>=32
     branch; vLLM never routes M>=32 here, it calls DeepGEMM proper instead)
"""

from __future__ import annotations

import numpy as np

VERSIONS = ("0.24.0", "0.25.0", "0.30.0", "0.31.0")

SCHEDULE_LEGEND = {
    0: "KernelTmaWarpSpecializedFP8FastAccum (non-persistent)",
    1: "KernelTmaWarpSpecializedPingpongFP8FastAccum (persistent)",
    2: "KernelTmaWarpSpecializedCooperativeFP8FastAccum (persistent)",
    3: "KernelTmaWarpSpecializedCooperativeFP8BlockScaledAccum (persistent)",
    4: "KernelTmaWarpSpecializedPingpongFP8BlockScaledAccum (persistent)",
    5: "FlashInfer DeepGEMM-sm90 swapAB JIT (persistent, grid=#SMs)",
    6: "FlashInfer DeepGEMM-sm90 normal JIT (persistent, grid=#SMs)",
}
THREADS_BY_SCHEDULE = {0: 256, 1: 384, 2: 384, 3: 384, 4: 384}
# 0: cutlass@v4.7.1:include/cutlass/gemm/kernel/sm90_gemm_tma_warpspecialized.hpp:140-142
#    (1 load WG + size(TiledMma)=128, AtomLayout 1x1x1 at GBLD:569)
# 1,4: .../sm90_gemm_tma_warpspecialized_pingpong.hpp:131-135 (2 MMA WGs + 1 load WG)
# 2,3: .../sm90_gemm_tma_warpspecialized_cooperative.hpp:123-125 (AtomLayout 2x1x1 -> 256 + 128)

# CUTLASS pinned per vLLM tag: vllm@<tag>:CMakeLists.txt  set(CUTLASS_REVISION ...)
CUTLASS_REVISION = {
    "0.24.0": "v4.4.2",  # vllm@v0.24.0:CMakeLists.txt:407
    "0.25.0": "v4.4.2",  # vllm@v0.25.0:CMakeLists.txt:429
    "0.30.0": "v4.7.1",  # vllm@v0.30.0:CMakeLists.txt:487
    "0.31.0": "v4.7.1",  # vllm@v0.31.0:CMakeLists.txt:487
}
# None of the sm90 files used here (TSP, static/sm90 tile scheduler, GBLD, EBLD, ECOL,
# sm90_common.inl stage capacity) changes v4.4.2 -> v4.7.1 in a way that alters a launch:
# the diffs are can_implement(args, hw_info) signatures, KernelHardwareInfo copy semantics,
# an SM120-only mma() branch and an INTER-swizzle fallback for gated shapes.

# FlashInfer pinned per vLLM tag: vllm@<tag>:requirements/cuda.txt (flashinfer-python==)
FLASHINFER_VERSION = {
    "0.24.0": "0.6.12",        # vllm@v0.24.0:requirements/cuda.txt:12
    "0.25.0": "0.6.13",        # vllm@v0.25.0:requirements/cuda.txt:14
    "0.30.0": "0.6.18.post1",  # vllm@v0.30.0:requirements/cuda.txt:17
    "0.31.0": "0.7.0.post1",   # vllm@v0.31.0:requirements/cuda.txt:17
}
# FIK, FIJ, FIG, fp8_gemm_impl.cuh, fp8_blockscale_gemm.cu, csrc/fp8_blockscale_gemm_sm90_binding.cu
# and the Python fp8_blockscale_gemm_sm90 body are identical at all four FlashInfer tags
# (git diff --stat empty; md5 of the Python function equal).

SM90_SMEM_CAPACITY = 232448  # cutlass@v4.7.1:include/cutlass/gemm/collective/builders/sm90_common.inl:57
                             # flashinfer@v0.7.0.post1:FIJ:196 uses the same constant


def _norm_version(version: str) -> str:
    v = version.lstrip("v")
    if v not in VERSIONS:
        raise ValueError(f"version must be one of {VERSIONS}, got {version!r}")
    return v


def _cdiv(a, b):
    return -(-np.asarray(a) // b)


def _round_up(a, b):
    return _cdiv(a, b) * b


# ---------------------------------------------------------------------------------------
# CUTLASS stage count (StageCountAutoCarveout<sizeof(CollectiveEpilogue::SharedStorage)>)
# ---------------------------------------------------------------------------------------

def _swizzle_alignment(width_elems: int, elem_bytes: int = 2) -> int:
    """Byte alignment of the epilogue smem layout atom picked by ss_smem_selector.

    cutlass@v4.7.1:include/cutlass/gemm/collective/builders/sm90_common.inl:270-325
    (SW128 if the contiguous extent covers 128 B, else SW64, SW32, INTER) and
    cutlass@v4.7.1:include/cutlass/detail/layout.hpp:423-426 (alignment = 2^(B+M+S):
    SW128 Swizzle<3,4,3> -> 1024, SW64 <2,4,3> -> 512, SW32 <1,4,3> -> 256, INTER -> 128).
    """
    nbytes = width_elems * elem_bytes
    if nbytes % 128 == 0:
        return 1024
    if nbytes % 64 == 0:
        return 512
    if nbytes % 32 == 0:
        return 256
    return 128


def _epilogue_smem_bytes(BM, BN, cooperative, c_is_void, d_mn_major, fusion_bytes,
                         out_bytes=2):
    """sizeof(CollectiveEpilogue::SharedStorage) for the sm90 TMA epilogue.

    Epilogue tile (EpilogueTileAuto): EBLD:114-128 — cooperative (min(128,BM), gcd(min(32,BN),BN));
      warp-specialized/pingpong (min(64,BM), gcd(min(N_perf,BN),BN)), N_perf=32 for 16-bit D.
    StagesC/StagesD/ReuseSmem: EBLD:66-86 (ReuseSmem iff C,D same width and >8 bit; C=void -> no
      reuse; StagesD=min(EpiTiles,2); StagesC=max(min(EpiTiles,4),StagesD+1) when reusing).
    Storage: ECOL:161-229 (union of C and D sized with StagesC when reusing; D only when C=void;
      FusionCallbacks::SharedStorage after it; LoadPipeline = PipelineTransactionAsync<StagesC>
      whose SharedStorage is 2*StagesC 8-byte barriers). Struct padded to its max alignment.
    ASSUMPTION (cannot be confirmed without compiling): empty fusion-node storage structs
      collapse to 0 bytes inside cute::tuple (EBO). A non-zero residue would not change any
      stage count computed in this module (checked by hand for all 9 configs).
    """
    if cooperative:
        epi_m = min(128, BM)
    else:
        epi_m = min(64, BM)
    epi_n = int(np.gcd(min(32, BN), BN))
    epi_tiles = (BM // epi_m) * (BN // epi_n)
    stages_d = min(epi_tiles, 2)
    reuse = not c_is_void  # C and D are both 16-bit in every vLLM sm90 fp8 config
    stages_c = max(min(epi_tiles, 4), stages_d + 1) if reuse else min(epi_tiles, 4)
    if c_is_void:
        coll = epi_m * epi_n * stages_d * out_bytes
    else:
        coll = epi_m * epi_n * stages_c * out_bytes
    align = _swizzle_alignment(epi_m if d_mn_major else epi_n, out_bytes)
    tensor = int(_round_up(coll + fusion_bytes, align))
    total = int(_round_up(tensor + 16 * stages_c, align))
    return total, (epi_m, epi_n, stages_c, stages_d)


def _cutlass_stages(BM, BN, BK, carveout, a_bytes=1, b_bytes=1, scale_a_floats=0,
                    scale_b_floats=0):
    """GBLD:69-85 compute_stage_count_or_override(StageCountAutoCarveout) and
    GBLD:88-105 compute_stage_count_with_blockwise_scale:
      stage = round_up(A+B(+scales), 128) + sizeof(PipelineTmaAsync<1>::SharedStorage)=16
      stages = (232448 - round_up(carveout,128)) // stage
    """
    stage = BM * BK * a_bytes + BN * BK * b_bytes + 4 * (scale_a_floats + scale_b_floats)
    stage = int(_round_up(stage, 128)) + 16
    return (SM90_SMEM_CAPACITY - int(_round_up(carveout, 128))) // stage


# Per-token CUTLASS configs (DISP). Fields: BM,BN,BK, cluster_m,cluster_n, schedule, swap_ab
_FP8_CFG = {
    # DISP:102-119  sm90_fp8_config_default (M in (128,inf)): Pingpong FP8FastAccum,
    #               Tile 128x128x128, Cluster 2x1x1, epilogue TmaWarpSpecialized
    "default":     (128, 128, 128, 2, 1, 1, False),
    # DISP:121-139  sm90_fp8_config_M8192_K6144: Cooperative FP8FastAccum, 256x128x128, 2x1x1
    "M8192_K6144": (256, 128, 128, 2, 1, 2, False),
    # DISP:141-157  sm90_fp8_config_M128 (M in (64,128]): Pingpong, 64x128x128, 2x1x1
    "M128":        (64, 128, 128, 2, 1, 1, False),
    # DISP:159-177  sm90_fp8_config_M64_N1280: KernelTmaWarpSpecializedFP8FastAccum, 64x16x256,
    #               Cluster 1x4x1, swap_ab=true
    "M64_N1280":   (64, 16, 256, 1, 4, 0, True),
    # DISP:179-197  sm90_fp8_config_M64_N8192: WS FP8FastAccum, 64x64x256, 1x1x1, swap_ab
    "M64_N8192":   (64, 64, 256, 1, 1, 0, True),
    # DISP:199-217  sm90_fp8_config_M16_N1280: WS FP8FastAccum, 64x16x256, 1x2x1, swap_ab
    "M16_N1280":   (64, 16, 256, 1, 2, 0, True),
    # DISP:219-237  sm90_fp8_config_M16_N8192: WS FP8FastAccum, 64x16x256, 1x1x1, swap_ab
    "M16_N8192":   (64, 16, 256, 1, 1, 0, True),
}
_FP8_CFG_NAMES = list(_FP8_CFG)


def _fp8_cfg_stages(name, bias=False):
    BM, BN, BK, cm, cn, sched, swap = _FP8_CFG[name]
    # Fusion storage: EPI:151-176 ScaledEpilogue = EVT(mul, ColOrScalar(a_scales),
    #   EVT(mul, RowOrScalar(b_scales), Acc)); BCAST:73-79 RowOrScalar keeps float[CTA_N] in smem,
    #   BCAST:285-293 ColOrScalar has empty storage. Bias: EPI ScaledEpilogueBias adds
    #   Sm90RowBroadcast (bf16[CTA_N], cutlass@v4.7.1:.../sm90_visitor_load_tma_warpspecialized.hpp:1377-1378);
    #   ScaledEpilogueColumnBias (swap configs) adds Sm90ColBroadcast with empty storage (:1642).
    fusion = 4 * BN + (2 * BN if (bias and not swap) else 0)
    # ElementC = ElementD (bf16/fp16) — DISP:24-25 — so C is non-void and smem is reused.
    # swap_ab -> C/D layouts transposed (column-major, M-major) — DISP:66-67.
    carve, _ = _epilogue_smem_bytes(BM, BN, cooperative=(sched == 2), c_is_void=False,
                                    d_mn_major=swap, fusion_bytes=fusion)
    return _cutlass_stages(BM, BN, BK, carve)


# ---------------------------------------------------------------------------------------
# CUTLASS sm90 persistent tile scheduler grid
# ---------------------------------------------------------------------------------------

def _max_cta_occupancy(cluster_size, sms):
    """TSP:56-79 get_max_cta_occupancy with max_sm_per_gpc = 18 (TSP:291)."""
    max_sm_per_gpc = 18
    min_num_gpc = 1 if sms < max_sm_per_gpc else sms // max_sm_per_gpc
    per_gpc = max_sm_per_gpc - (max_sm_per_gpc % cluster_size)
    cta = min_num_gpc * per_gpc
    resid = 0 if sms < max_sm_per_gpc else sms % max_sm_per_gpc
    cta += resid - (resid % cluster_size)
    return min(cta, sms)


def _persistent_grid(tiles_m, tiles_n, cm, cn, sms):
    """CUTLASS PersistentTileSchedulerSm90 launch grid.

    * vLLM passes a default KernelHardwareInfo (CALLER:41): sm_count=0 -> queried from the device
      (cutlass@v4.7.1:.../sm90_gemm_tma_warpspecialized_pingpong.hpp:229-234), max_active_clusters=0
      (:237-240) -> the GPC heuristic branch, never cudaOccupancyMaxActiveClusters.
    * vLLM passes default scheduler Arguments (CALLER:39): max_swizzle_size=1,
      raster_order=Heuristic (cutlass@v4.7.1:include/cutlass/gemm/kernel/static_tile_scheduler.hpp:92-95)
      -> log_swizzle=0 (TSP:311-326).
    * Tiles rounded up to the cluster (TSP:367-379); raster AlongM iff tiles_n > tiles_m else
      AlongN (TSP:331-345); cluster 1 -> min(sms, tiles) (TSP:258-265); otherwise
      min(cta_per_device/cluster_dim, tiles/cluster_dim) along the raster (TSP:284-304).
    Returns (grid_ctas, raster) with raster 0=AlongM, 1=AlongN.
    """
    pm = _round_up(tiles_m, cm)
    pn = _round_up(tiles_n, cn)
    total = pm * pn
    along_m = pn > pm
    if cm * cn == 1:
        ctas = np.minimum(sms, total)
    else:
        cta_dev = _max_cta_occupancy(cm * cn, sms)
        ctas = np.where(along_m,
                        np.minimum(cta_dev // cn, total // cn) * cn,
                        np.minimum(cta_dev // cm, total // cm) * cm)
    return ctas, np.where(along_m, 0, 1)


def _nonpersistent_grid(tiles_m, tiles_n, cm, cn):
    """cutlass@v4.7.1:include/cutlass/gemm/kernel/sm90_gemm_tma_warpspecialized.hpp:253-260:
    grid = get_tiled_cta_shape_mnl = tiles rounded up to the cluster shape (TSP:367-379).
    vLLM names PersistentScheduler for these configs (DISP:95-97) but this kernel only accepts
    it as an alias and launches one CTA per output tile (sm90_gemm_tma_warpspecialized.hpp:111)."""
    return _round_up(tiles_m, cm) * _round_up(tiles_n, cn)


def _empty_result(shape):
    z = lambda dt: np.zeros(shape, dtype=dt)  # noqa: E731
    return {k: z(np.int64) for k in ("BM", "BN", "BK", "stages", "cluster_m", "cluster_n",
                                     "schedule", "grid_ctas", "threads", "kernel_m",
                                     "kernel_n", "tiles_m", "tiles_n", "raster")} | {
        "swap_ab": z(bool), "persistent": z(bool)}


# ---------------------------------------------------------------------------------------
# (a) CutlassFP8ScaledMMLinearKernel — per-token activation / per-channel weight
# ---------------------------------------------------------------------------------------

def cutlass_fp8_configs(M, N, K, version, num_sms=132, bias=False, batch_invariant=False):
    """Launch configuration of ops.cutlass_scaled_mm for per-token x per-channel FP8 on sm90.

    Routing on H200: KLIN/__init__.py:420-429 lists FlashInferFP8ScaledMMLinearKernel first but it
    needs cc>=100 (KLIN/scaled_mm/flashinfer.py:50-51) and only per-tensor scales (:62-63);
    Marlin needs cc<89 (vllm@v0.24.0:KLIN/scaled_mm/marlin.py:46-50, where it was listed first)
    -> CutlassFP8ScaledMMLinearKernel at every tag.

    Python side per call (KLIN/scaled_mm/cutlass.py, unchanged v0.24.0..v0.30.0; v0.31.0 only
    changes is_supported):
      * weights padded at load so K,N are multiples of 16 (cutlass.py:212-213); the kernel sees
        N_pad, K_pad. A is F.pad-ed per call iff K%16 (cutlass.py:261-262, extra kernel); output is
        sliced + .contiguous() iff N%16 (cutlass.py:270-271, extra copy kernel).
      * vllm/_custom_ops.py:807-816: CUTLASS iff b dims %16 (always true after padding).
      * HELPER:22-27: numel(a_scales) in {1, M} and numel(b_scales) in {1, N} -> fp8 non-block path.
    Dispatch: DISP:318-349 (m,n,k = a.size(0), b.size(1), a.size(1)), or under
    VLLM_BATCH_INVARIANT DISP:352-379 via csrc/.../c3x/scaled_mm_sm90_fp8.cu:17-29.
    The dispatch table is identical at v0.24.0, v0.25.0, v0.30.0, v0.31.0.
    """
    v = _norm_version(version)
    del v  # dispatch identical at every tag (only DISP:7 #include path changed v0.24->v0.25)
    M, N, K = np.broadcast_arrays(np.asarray(M, np.int64), np.asarray(N, np.int64),
                                  np.asarray(K, np.int64))
    Np = _round_up(N, 16)
    Kp = _round_up(K, 16)
    m, n, k = M, Np, Kp

    if batch_invariant:
        names = np.where(n <= 1280, "M64_N1280", "M64_N8192")  # DISP:371-378
    else:
        names = np.select(
            [(m <= 16) & (n <= 1280), m <= 16,            # DISP:322-329
             (m <= 64) & (n <= 1280), m <= 64,            # DISP:330-337
             m <= 128,                                    # DISP:338-341
             (m >= 8192) & (k >= 6144)],                  # DISP:342-344
            ["M16_N1280", "M16_N8192", "M64_N1280", "M64_N8192", "M128", "M8192_K6144"],
            default="default")                            # DISP:345-348

    out = _empty_result(M.shape)
    out["config"] = names
    for name in _FP8_CFG_NAMES:
        sel = names == name
        if not np.any(sel):
            continue
        BM, BN, BK, cm, cn, sched, swap = _FP8_CFG[name]
        # swap_ab: prob_shape = (n, m, k) — DISP:253-255
        km = np.where(swap, n[sel], m[sel])
        kn = np.where(swap, m[sel], n[sel])
        tm = _cdiv(km, BM)
        tn = _cdiv(kn, BN)
        if sched == 0:
            grid = _nonpersistent_grid(tm, tn, cm, cn)
            raster = np.full(tm.shape, -1)
            persistent = False
        else:
            grid, raster = _persistent_grid(tm, tn, cm, cn, num_sms)
            persistent = True
        for key, val in (("BM", BM), ("BN", BN), ("BK", BK), ("cluster_m", cm),
                         ("cluster_n", cn), ("schedule", sched),
                         ("stages", _fp8_cfg_stages(name, bias)),
                         ("threads", THREADS_BY_SCHEDULE[sched])):
            out[key][sel] = val
        out["swap_ab"][sel] = swap
        out["persistent"][sel] = persistent
        out["grid_ctas"][sel] = grid
        out["raster"][sel] = raster
        out["kernel_m"][sel] = km
        out["kernel_n"][sel] = kn
        out["tiles_m"][sel] = tm
        out["tiles_n"][sel] = tn
    out["pad_a_kernel"] = (K % 16) != 0      # cutlass.py:261-262
    out["slice_out_kernel"] = (N % 16) != 0  # cutlass.py:270-271
    return out


# ---------------------------------------------------------------------------------------
# (b) CutlassFp8BlockScaledMMKernel — 1x128 activation groups, 128x128 weight blocks
# ---------------------------------------------------------------------------------------

def cutlass_fp8_block_configs(M, N, K, version, num_sms=132):
    """Launch configuration of the sm90 CUTLASS blockwise FP8 GEMM.

    Routing on H200 (KLIN/__init__.py:455-466, same order at all four tags apart from added
    entries): FlashInferFp8DeepGEMMDynamicBlockScaledKernel, then DeepGemmFp8BlockScaledMMKernel,
    then CutlassFp8BlockScaledMMKernel. The CUTLASS kernel is therefore only reached when DeepGEMM
    is not installed/supported or the layer fails the FlashInfer/DeepGEMM can_implement checks
    (N%64, K%128, bf16 in/out: vllm/utils/flashinfer.py:1195-1218). Not determinable from code:
    whether DeepGEMM is installed in the deployment.

    Python side per call:
      * activation quant: QuantFP8(group 1x128, column_major_scales=True, use_ue8m0=False,
        num_token_padding=None) — KLIN/scaled_mm/cutlass.py:276-286 (no M padding; the base
        get_output_padding returns None, KLIN/base.py:282-292). Scales are written column-major
        by the quant kernel itself (vllm/model_executor/layers/quantization/utils/fp8_utils.py:598-616);
        no separate transpose kernel. Bs.T / B.T are views (cutlass.py:320-327).
      * HELPER:39-55 checks a_scales [M, ceil(K/128)], b_scales [ceil(K/128), ceil(N/128)].
    Dispatch BDISP:204-225, identical at all four tags:
      swap_ab = (M % 4) != 0                                  BDISP:210
      no swap: Tile 128x128x128, Cluster 1x2x1, Cooperative FP8BlockScaledAccum,
               epilogue TmaWarpSpecializedCooperative, scale granularity (1,128,128)  BDISP:212-216
      swap:    Tile 128x16x128,  Cluster 1x1x1, Pingpong FP8BlockScaledAccum,
               epilogue TmaWarpSpecialized, granularity (128,1,128)                   BDISP:220-224
    Both use GemmUniversal with the default (void) scheduler -> PersistentTileSchedulerSm90
    (BDISP:125-126), default hw_info/scheduler args (CALLER:39-47).
    """
    _norm_version(version)
    M, N, K = np.broadcast_arrays(np.asarray(M, np.int64), np.asarray(N, np.int64),
                                  np.asarray(K, np.int64))
    swap = (M % 4) != 0
    out = _empty_result(M.shape)
    # No-swap: epilogue C=void (BDISP:49) -> D only, cooperative epi tile (128,32), row-major D.
    carve_ns, _ = _epilogue_smem_bytes(128, 128, cooperative=True, c_is_void=True,
                                       d_mn_major=False, fusion_bytes=0)
    st_ns = _cutlass_stages(128, 128, 128, carve_ns, scale_a_floats=128 // 1,
                            scale_b_floats=128 // 128)  # GBLD:1151-1155
    # Swap: pingpong epi tile (64,16), transposed (M-major) D.
    carve_s, _ = _epilogue_smem_bytes(128, 16, cooperative=False, c_is_void=True,
                                      d_mn_major=True, fusion_bytes=0)
    st_s = _cutlass_stages(128, 16, 128, carve_s, scale_a_floats=128 // 128,
                           scale_b_floats=16 // 1)
    km = np.where(swap, N, M)
    kn = np.where(swap, M, N)
    BM = np.full(M.shape, 128)
    BN = np.where(swap, 16, 128)
    cm = np.ones(M.shape, np.int64)
    cn = np.where(swap, 1, 2)
    tm = _cdiv(km, BM)
    tn = _cdiv(kn, BN)
    grid_s, rast_s = _persistent_grid(tm, tn, 1, 1, num_sms)
    grid_ns, rast_ns = _persistent_grid(tm, tn, 1, 2, num_sms)
    out.update(BM=BM, BN=BN, BK=np.full(M.shape, 128), stages=np.where(swap, st_s, st_ns),
               cluster_m=cm, cluster_n=cn, schedule=np.where(swap, 4, 3), swap_ab=swap,
               persistent=np.ones(M.shape, bool), grid_ctas=np.where(swap, grid_s, grid_ns),
               threads=np.full(M.shape, 384), kernel_m=km, kernel_n=kn, tiles_m=tm,
               tiles_n=tn, raster=np.where(swap, rast_s, rast_ns))
    return out


# ---------------------------------------------------------------------------------------
# (c) FlashInferFp8BlockScaledMMKernel (inside FlashInferFp8DeepGEMMDynamicBlockScaledKernel)
# ---------------------------------------------------------------------------------------

def _fi_smem(stages, K, bm, bn, swap):
    """FIJ:91-127 get_smem_size (block_k = 128)."""
    G = _cdiv(K, 128)
    if swap:
        return (bn * bm * 2 + stages * bm * 128 + stages * (_cdiv(bn * 4, 128) * 128)
                + stages * bn * 128 + _cdiv(G * 4, 8) * 8 + stages * 16)
    extra = _cdiv(G * 4 * np.where(128 % bn == 0, 1, 2), 8) * 8
    return bm * bn * 2 + stages * bm * 128 + stages * bm * 4 + stages * bn * 128 + extra + stages * 16


def _fi_best_config(sm, sn, K, sms, swap):
    """FIJ:137-231 get_best_gemm_config(shape_m=sm, shape_n=sn, ...). Vectorised over arrays."""
    sm, sn, K = np.broadcast_arrays(sm, sn, K)
    bm = np.where(sm <= 64, 64, 128)                                     # FIJ:142
    best_bn = np.zeros(sm.shape, np.int64)
    best_waves = np.full(sm.shape, np.iinfo(np.int64).max)
    best_util = np.zeros(sm.shape, np.int64)
    for bn in range(16, 129, 8):                                         # FIJ:146-148
        blocks = _cdiv(sm, bm) * _cdiv(sn, bn)
        waves = _cdiv(blocks, sms)                                       # FIJ:153-157
        util = blocks % sms
        util = np.where(util == 0, sms, util)                            # FIJ:151, 159-163
        # FIJ:167-191: first candidate wins; later one wins on fewer waves, or same waves and
        # strictly higher last-wave util (smaller block_n tie-break can never fire because
        # candidates are visited in increasing block_n and block_m is fixed).
        take = (best_bn == 0) | (waves < best_waves) | ((waves == best_waves) & (util > best_util))
        best_bn = np.where(take, bn, best_bn)
        best_waves = np.where(take, waves, best_waves)
        best_util = np.where(take, util, best_util)
    stages = np.zeros(sm.shape, np.int64)
    for s in (8, 7, 6, 5, 4):                                            # FIJ:199-212
        allowed = (s <= 6) | (128 % best_bn == 0)
        fits = (_fi_smem(s, K, bm, best_bn, swap) <= SM90_SMEM_CAPACITY) & allowed & (stages == 0)
        stages = np.where(fits, s, stages)
    # FIJ:215-227 multicast 2 iff the token extent >= 1024 and divisibility holds
    if swap:
        mc = np.where((sn >= 1024) & (sm % (bm * 2) == 0) & (sms % 2 == 0), 2, 1)
    else:
        mc = np.where((sm >= 1024) & (sn % (best_bn * 2) == 0) & (sms % 2 == 0), 2, 1)
    return bm, best_bn, stages, mc


def flashinfer_fp8_block_configs(M, N, K, version, num_sms=132):
    """FlashInfer fp8_blockscale_gemm_sm90 as called by vLLM for block-FP8 linears on sm90.

    vLLM side (identical v0.24.0..v0.31.0 except docstrings):
      * KLIN/scaled_mm/flashinfer.py:298-313: torch.cond(M < 32, flashinfer swapAB, DeepGEMM);
        VLLM_BATCH_INVARIANT forces DeepGEMM (:298-299). So vLLM routes here only for M < 32
        (`vllm_routes_here`).
      * apply_input_quant = False (flashinfer.py:90, 171): vLLM launches NO quant kernel; the BF16
        activation goes to FlashInfer, which quantises internally (see quant_pass kind
        'flashinfer_1x128').
      * Enabled by VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER (default 1, vllm/envs.py:1657-1659) and
        cc==90 (vllm/utils/flashinfer.py:1177-1192); requires bf16 in/out, N%64==0, K%128==0
        (vllm/utils/flashinfer.py:1195-1218) AND DeepGEMM supported (fallback must also be
        supported, KLIN/scaled_mm/BlockScaledMMLinearKernel.py:173-191).
    FlashInfer side (same code at 0.6.12, 0.6.13, 0.6.18.post1, 0.7.0.post1):
      * fp8_gemm_run(bf16 A): scale_1x128_kernel then GEMM (FIK:1437-1456).
      * gemm_dispatch (FIK:1335-1375): shape_m >= 32 -> normal DeepGEMM config on (M, N);
        else swapAB: get_best_gemm_config(shape_m=N, shape_n=M, swap_ab=True) (FIK:1362-1371).
      * Launch: persistent, gridDim = num_sms (FIG:252), cluster (num_tma_multicast,1,1) (FIG:259-262),
        blockDim = 128 + (block_m==64 ? 1 : 2) * 128 (csrc/.../deep_gemm/fp8_gemm_impl.cuh:29-32).
      * Requires the DeepGEMM JIT include dirs to be set (FIK:1166-1170, FlashInfer sets them in
        flashinfer/gemm/gemm_base.py get_fp8_blockscale_gemm_runner_sm90). If unset, the
        gemm_dispatch_old path runs instead (FIK:1203) — not modelled.
    BK = 128 always. For swap, BM is the weight-N tile and BN the token tile.
    """
    _norm_version(version)
    M, N, K = np.broadcast_arrays(np.asarray(M, np.int64), np.asarray(N, np.int64),
                                  np.asarray(K, np.int64))
    swap = M < 32                                                        # FIK:1345-1346
    bm_s, bn_s, st_s, mc_s = _fi_best_config(N, M, K, num_sms, True)
    bm_n, bn_n, st_n, mc_n = _fi_best_config(M, N, K, num_sms, False)
    out = _empty_result(M.shape)
    BM = np.where(swap, bm_s, bm_n)
    BN = np.where(swap, bn_s, bn_n)
    km = np.where(swap, N, M)
    kn = np.where(swap, M, N)
    out.update(BM=BM, BN=BN, BK=np.full(M.shape, 128), stages=np.where(swap, st_s, st_n),
               cluster_m=np.where(swap, mc_s, mc_n), cluster_n=np.ones(M.shape, np.int64),
               schedule=np.where(swap, 5, 6), swap_ab=swap, persistent=np.ones(M.shape, bool),
               grid_ctas=np.full(M.shape, num_sms), threads=128 + np.where(BM == 64, 1, 2) * 128,
               kernel_m=km, kernel_n=kn, tiles_m=_cdiv(km, BM), tiles_n=_cdiv(kn, BN),
               raster=np.full(M.shape, -1))
    out["vllm_routes_here"] = M < 32
    out["smem_bytes"] = np.where(swap, _fi_smem(st_s, K, bm_s, bn_s, True),
                                 _fi_smem(st_n, K, bm_n, bn_n, False))
    return out


# ---------------------------------------------------------------------------------------
# (d) activation quantisation launched inside forward()
# ---------------------------------------------------------------------------------------

def _groups_per_block(num_groups):
    """PTGQ:322-336 (v0.31.0; v0.24.0:158-172) GetGroupsPerBlock: 16/8/4/2/1 by divisibility."""
    g = np.asarray(num_groups)
    return np.select([g % 16 == 0, g % 8 == 0, g % 4 == 0, g % 2 == 0], [16, 8, 4, 2], 1)


def quant_pass(M, K, kind, version, num_sms=132, register_path_aligned=True):
    """Activation-quant kernel(s) the linear's forward() launches before the GEMM.

    kind:
      'per_token_cuda'     (a) with QuantFP8 enabled as a CUDA custom op (eager / -O0, or
                           custom_ops contains +quant_fp8): ops.scaled_fp8_quant ->
                           dynamic_per_token_scaled_fp8_quant.
      'per_token_inductor' (a) under the DEFAULT config: VLLM_COMPILE + inductor appends 'none'
                           to custom_ops (vllm@v0.31.0:vllm/config/vllm.py:1788-1795; same block
                           at v0.24.0:1148-1155) and nothing adds +quant_fp8 for non-block
                           weights, so QuantFP8.forward_native (input_quant_fp8.py:184-231) is
                           traced and Inductor emits a Triton kernel. Its grid/block come from
                           Inductor heuristics, NOT from vLLM source: reported as -1.
      'group128'           (b) the DeepGEMM branch (M>=32) of the dynamic FlashInfer/DeepGEMM
                           kernel: fp8_utils.per_token_group_quant_fp8 CUDA kernel, called
                           directly, not through QuantFP8 (vllm@v0.31.0:vllm/model_executor/kernels/
                           linear/scaled_mm/flashinfer.py:274-313), so it is the CUDA kernel in the
                           collector too.
                           Round 2 (audit/audit_dense.json): NOT the CUTLASS block path in the
                           collector. With a MODEL config holding block-quantised weights vLLM adds
                           +quant_fp8 (has_blocked_weights reads self.quant_config:
                           vllm@v0.31.0:vllm/config/vllm.py:1756-1771; dd10e03f95:1150-; v0.30.0:1576-),
                           but the collector's VllmConfig() has quant_config None
                           (aisim@cbaf51b64f:python/aisimulate/collector/vllm/collect_gemm.py:254,
                           aisim@ee219cc60e:...:253, aisim@bf65f5b0e:...:342), so CUTLASS-block
                           rows run QuantFP8.forward_native under Inductor:
                           lowering/inductor_fp8_quant.py group_quant_launch.
      'flashinfer_1x128'   (c) FlashInfer-internal scale_1x128_kernel (vLLM launches none itself).
    Fusion caveat (not resolved here): with +quant_fp8 or a non-native rms_norm IR op, vLLM's
    fuse_norm_quant / fuse_act_quant passes are on (vllm@v0.31.0:vllm/config/vllm.py:156-174) and
    may replace rms_norm+quant or silu_mul+quant pairs by one fused kernel, removing this
    standalone launch for those linears. Which linears are affected is a graph property.

    Returns dict of arrays: grid_ctas, block_threads, bytes_read (compulsory, bf16 input once),
    bytes_read_issued (global loads the kernel issues), bytes_written (fp8 data + fp32 scales),
    kernels_launched, vec_load_bytes, vec_store_bytes, smem_bytes, pdl.
    """
    v = _norm_version(version)
    M, K = np.broadcast_arrays(np.asarray(M, np.int64), np.asarray(K, np.int64))
    shape = M.shape
    full = lambda x: np.full(shape, x, dtype=np.int64)  # noqa: E731
    out = {}
    if kind in ("per_token_cuda", "per_token_inductor"):
        # Data: read M*K bf16; write M*K fp8 + M fp32 scales (_custom_ops.py:1879-1884 allocates
        # scale (M,1); num_token_padding None for CUTLASS, ScaledMMLinearKernel.py:115-119,186-187).
        out["bytes_read"] = M * K * 2
        out["bytes_written"] = M * K + 4 * M
        out["kernels_launched"] = full(1)
        if kind == "per_token_cuda":
            # COMMON:467-500 (v0.31.0; v0.24.0:383-420): grid = num_tokens, block = min(K, 256);
            # kernel COMMON:204-245: pass 1 vectorize_read_with_alignment<16> (16 elems = 32 B)
            # for absmax + cub BlockReduce<256>; pass 2 re-reads the row and writes 16 fp8 (16 B).
            # Unchanged at all four tags (v0.30->v0.31 change in common.cu is per-TENSOR only).
            out["grid_ctas"] = M.copy()
            out["block_threads"] = np.minimum(K, 256)
            out["bytes_read_issued"] = 2 * M * K * 2
            out["vec_load_bytes"] = full(32)
            out["vec_store_bytes"] = full(16)
            out["smem_bytes"] = full(-1)  # cub TempStorage, static; size not derived here
            out["pdl"] = np.zeros(shape, bool)
        else:
            for key in ("grid_ctas", "block_threads", "bytes_read_issued", "vec_load_bytes",
                        "vec_store_bytes", "smem_bytes"):
                out[key] = full(-1)  # Inductor-generated: not determinable from vLLM source
            out["pdl"] = np.zeros(shape, bool)
        return out

    G = _cdiv(K, 128)
    num_groups = M * G
    out["bytes_read"] = M * K * 2
    out["bytes_read_issued"] = M * K * 2
    out["bytes_written"] = M * K + 4 * M * G
    out["kernels_launched"] = full(1)

    if kind == "flashinfer_1x128":
        # FIK:1450 scale_1x128_kernel<<<num_sms*8, 256>>> (grid-stride over one warp per 128-group,
        # FIK:839-841); lanes load bf16x2 (4 B) twice (FIK:850-857), store fp8 bytes one at a time
        # (FIK:877-885); scales column-major with M padded to 4 (FIK:836, 873-874).
        out["grid_ctas"] = full(num_sms * 8)
        out["block_threads"] = full(256)
        out["vec_load_bytes"] = full(4)
        out["vec_store_bytes"] = full(1)
        out["smem_bytes"] = full(0)
        out["pdl"] = np.zeros(shape, bool)
        return out

    if kind != "group128":
        raise ValueError(f"unknown kind {kind!r}")

    # per_token_group_quant_fp8 -> per_token_group_quant_8bit (PTGQ:863-870 at v0.31.0)
    if v in ("0.24.0", "0.25.0"):
        # v0.24.0 PTGQ:200-206 / v0.25.0 PTGQ:210-216: groups_per_block = GetGroupsPerBlock(num_groups),
        # 16 threads per group, grid = num_groups / gpb (exact), smem = gpb*group*2 (v0.24.0:216-217).
        gpb = _groups_per_block(num_groups)
        out["grid_ctas"] = num_groups // gpb
        out["block_threads"] = gpb * 16
        out["smem_bytes"] = gpb * 128 * 2
        out["vec_load_bytes"] = full(16)   # vec_size = 16/sizeof(bf16) = 8 elems (PTGQ:49)
        out["vec_store_bytes"] = full(8)   # 8 fp8 per vector (PTGQ:81)
        # PDL (cudaLaunchKernelEx + ProgrammaticStreamSerialization) added in v0.25.0
        # (vllm@v0.25.0:PTGQ:222-233, commit 23aed9b0ee #46508).
        out["pdl"] = np.full(shape, v == "0.25.0")
        return out

    # v0.30.0+: odd row counts use the next even row count's geometry (vllm@v0.30.0:PTGQ:218-232,
    # commit c2ea9f1a5f #56478); grid = ceil(num_groups / gpb) with a bounds-checked instance.
    gpb = _groups_per_block((M + (M & 1)) * G)
    smem_grid = _cdiv(num_groups, gpb)
    if v == "0.30.0":
        out["grid_ctas"] = smem_grid
        out["block_threads"] = gpb * 16
        out["smem_bytes"] = gpb * 128 * 2
        out["vec_load_bytes"] = full(16)
        out["vec_store_bytes"] = full(8)
        out["pdl"] = np.ones(shape, bool)
        return out

    # v0.31.0: register-resident path (commit f550ad8bf7 #55330) when group_size==128, bf16/fp16,
    # contiguous, input and output 16-B aligned (PTGQ:307-320). 256 threads/block, 8 threads/group
    # -> 32 groups/block, grid = ceil(num_groups/32) (PTGQ:388-396, 440-462); each thread loads
    # 2x uint4 = 32 B and stores one uint4 = 16 B fp8 (PTGQ:225-232, 288-291); no smem.
    # Alignment of x.data_ptr() is a runtime property (true for fresh allocations; a strided
    # view with an odd offset would fall back to the v0.30.0 geometry).
    reg = np.full(shape, bool(register_path_aligned))
    out["grid_ctas"] = np.where(reg, _cdiv(num_groups, 32), smem_grid)
    out["block_threads"] = np.where(reg, 256, gpb * 16)
    out["smem_bytes"] = np.where(reg, 0, gpb * 128 * 2)
    out["vec_load_bytes"] = np.where(reg, 32, 16)
    out["vec_store_bytes"] = np.where(reg, 16, 8)
    out["pdl"] = np.ones(shape, bool)
    return out


# ---------------------------------------------------------------------------------------
# self-check
# ---------------------------------------------------------------------------------------

def _fmt_gemm(cfg, i):
    sw = "swapAB" if cfg["swap_ab"][i] else "noswap"
    ps = "persist" if cfg["persistent"][i] else "nonpers"
    return (f"{cfg['BM'][i]:>3}x{cfg['BN'][i]:<3}x{cfg['BK'][i]:<3} st={cfg['stages'][i]:<2} "
            f"cl={cfg['cluster_m'][i]}x{cfg['cluster_n'][i]} sch={cfg['schedule'][i]} {sw} {ps} "
            f"tiles={cfg['tiles_m'][i]}x{cfg['tiles_n'][i]} grid={cfg['grid_ctas'][i]} "
            f"thr={cfg['threads'][i]}")


if __name__ == "__main__":
    Ms = np.array([1, 16, 48, 100, 1024, 9000])

    # Hand-derived stage counts (see _epilogue_smem_bytes / _cutlass_stages docstrings).
    expect = {"default": 6, "M8192_K6144": 4, "M128": 8, "M64_N1280": 11, "M64_N8192": 6,
              "M16_N1280": 11, "M16_N8192": 11}
    for nm, st in expect.items():
        assert _fp8_cfg_stages(nm) == st, (nm, _fp8_cfg_stages(nm))
        assert _fp8_cfg_stages(nm, bias=True) == st, nm
    assert _max_cta_occupancy(2, 132) == 132 and _max_cta_occupancy(4, 132) == 116

    for (N, K) in ((4096, 4096), (1024, 8192)):
        print(f"\n=== N={N} K={K} ===")
        ref = None
        for ver in VERSIONS:
            a = cutlass_fp8_configs(Ms, N, K, ver)
            b = cutlass_fp8_block_configs(Ms, N, K, ver)
            c = flashinfer_fp8_block_configs(Ms, N, K, ver)
            key = [tuple(np.asarray(d[k]).tolist()) for d in (a, b, c) for k in
                   ("BM", "BN", "stages", "grid_ctas", "schedule")]
            if ref is None:
                ref = key
            assert key == ref, "GEMM launch configs must not differ across vLLM tags"
        a = cutlass_fp8_configs(Ms, N, K, "0.31.0")
        b = cutlass_fp8_block_configs(Ms, N, K, "0.31.0")
        c = flashinfer_fp8_block_configs(Ms, N, K, "0.31.0")
        print("(GEMM configs identical at v0.24.0, v0.25.0, v0.30.0, v0.31.0)")
        for i, m in enumerate(Ms):
            print(f"M={m:<5} (a) {a['config'][i]:<12} {_fmt_gemm(a, i)}")
            print(f"        (b) {'':<12} {_fmt_gemm(b, i)}")
            tag = "" if c["vllm_routes_here"][i] else "  [vLLM uses DeepGEMM for M>=32]"
            print(f"        (c) {'':<12} {_fmt_gemm(c, i)} smem={c['smem_bytes'][i]}{tag}")
        for ver in VERSIONS:
            print(f"-- quant @ v{ver}")
            for kind in ("per_token_cuda", "group128", "flashinfer_1x128"):
                q = quant_pass(Ms, K, kind, ver)
                row = " ".join(f"{g}/{t}" for g, t in zip(q["grid_ctas"], q["block_threads"]))
                print(f"   {kind:<17} grid/threads: {row}  pdl={bool(q['pdl'][0])}")
        q = quant_pass(Ms, K, "group128", "0.31.0")
        print("   bytes (M, read, written):",
              list(zip(Ms.tolist(), q["bytes_read"].tolist(), q["bytes_written"].tolist())))
