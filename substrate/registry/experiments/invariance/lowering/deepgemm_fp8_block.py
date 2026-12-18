"""AI-native lowering (source-only) of DeepGEMM fp8 block-scaled dense GEMM launch configs on
NVIDIA H200 (sm_90a, 132 SMs, 227 KB opt-in smem / SM).

Kernel: `deep_gemm.fp8_gemm_nt((A_fp8[M,K], sfa_fp32[M,K/128]), (B_fp8[N,K], sfb_fp32[N/128,K/128]),
D_bf16[M,N])` -> on SM90 with FP32 scales and the default recipe (1,128,128) this always lands in
`sm90_fp8_gemm_1d2d` (1-D activation scales, 2-D weight scales), a PERSISTENT, warp-specialised
TMA + WGMMA kernel whose grid is exactly `num_sms` CTAs (clusters of 1 or 2).

Every rule is derived from source code, never from timings. Citations use `ref:path:line`.

Refs (DeepGEMM commits each engine version builds/pins):
  UP_A6B5  = deepseek-ai/DeepGEMM@a6b593d2826719dcf4892609af7b84ee23aaf32a
             pinned by vllm@v0.25.0:cmake/external_projects/deepgemm.cmake:31,33 and
             vllm@v0.25.0:tools/install_deepgemm.sh:9,11
  VLLMFORK = vllm-project/DeepGEMM@e1f418c2a4f20818221f6b0e578b4c2f634d4c3f ("upstream 2.8.0 + SM120
             port ..." per the cmake comment), pinned by
             vllm@v0.30.0 and vllm@v0.31.0:cmake/external_projects/deepgemm.cmake:31,36 and
             tools/install_deepgemm.sh:9,13 (identical in both tags)
  SGL013   = sgl-project/DeepGEMM@v0.1.3 (b4296edce3cd07e3b6392c8eb390cee9c41a6b70), the source of
             PyPI `sgl-deep-gemm==0.1.3` pinned by sglang@v0.5.14:python/pyproject.toml:68
  SGL020   = sgl-project/DeepGEMM@v0.2.0 (7fec51c2eeb29b755a27d86b851c9996b6b5dca5), the source of
             PyPI `sgl-deep-gemm==0.2.0` pinned by sglang@v0.5.20:python/pyproject.toml:79 and
             sglang@v0.5.21:python/pyproject.toml:80
  Assumption (not source-verifiable): the PyPI wheel was built from the same-named git tag
  (PyPI project_urls point to github.com/sgl-project/DeepGEMM; tag commit times precede the wheel
  upload times by ~30 min for both versions).

LINE NUMBERS: unless stated otherwise, `sm90.hpp:L` = csrc/jit_kernels/heuristics/sm90.hpp line L
at UP_A6B5. That file is BYTE-IDENTICAL at SGL013. At VLLMFORK and SGL020 the only differences
are (a) block_k is written `128 * 8 / get_num_element_bits(kind)` (=128 for FP8, same value) and
(b) PipelineConfig gets an extra `num_tma_store_stages = 2` field that does not enter the stage
count or the selection. Line offsets: VLLMFORK +0 for L<186, +1 for L>=186; SGL020 +2 for L<186,
+3 for L>=186. `common.hpp` (get_best_config), `scheduler/gemm.cuh:get_num_1d_blocks_per_group`
and the SM90 dispatch in csrc/apis/gemm.hpp are semantically identical across all four refs.
=> THE CONFIG SELECTION IS IDENTICAL FOR ALL SIX ENGINE VERSIONS. Differences are codegen only:
   * SGL020: sm90_fp8_gemm_1d2d.hpp:34-37 specialises N as a compile-time constant when
     block_m==128, block_n>128, cluster==1 and compiled_dims is empty (SGLang's python wrapper
     passes compiled_dims='' : SGL020:sgl_deep_gemm/__init__.py:74; SGL013 likewise ''), and
     sm90_fp8_gemm_1d2d.cuh:282 lowers `#pragma unroll` 8->2 for the 256x128 tile with all
     dims dynamic.  vLLM (UP_A6B5/VLLMFORK pybind default compiled_dims="nk",
     csrc/apis/gemm.hpp:740 / :859) compiles N and K as constants.
   * transpose_fp32 (only used if SFA is not already TMA-aligned) launches a different grid
     (see `_sfa_transform`).
"""
from __future__ import annotations

import numpy as np

NUM_SMS = 132  # H200 SXM multiProcessorCount (cudaDeviceProp), used by DeepGEMM unless set_num_sms
               # is called: UP_A6B5:csrc/jit/device_runtime.hpp:123-126 / VLLMFORK,SGL020:
               # csrc/runtime/runtime.hpp:76-79 (num_sms==0 -> device SM count).
               # Neither vLLM's DeepGemmFp8BlockScaledMMKernel path nor SGLang's
               # gemm_nt_f8f8bf16 path calls set_num_sms (SGLang only does it for the masked
               # grouped GEMM with overlap: sglang@v0.5.21:python/sglang/srt/layers/
               # deep_gemm_wrapper/entrypoint.py:72-74,301-311).
               # EXCEPTION: vLLM with DBO (micro-batch overlap) sets DeepGEMM num_sms to
               # total - VLLM_DBO_COMM_SMS (vllm@v0.31.0:vllm/v1/worker/ubatch_utils.py:119-120)
               # -> pass num_sms accordingly.

VERSION_TO_REF = {
    "vllm/0.25.0": "UP_A6B5",
    "vllm/0.30.0": "VLLMFORK",
    "vllm/0.31.0": "VLLMFORK",
    "sglang/0.5.14": "SGL013",
    "sglang/0.5.20": "SGL020",
    "sglang/0.5.21": "SGL020",
}
REF_COMMIT = {
    "UP_A6B5": "deepseek-ai/DeepGEMM@a6b593d2826719dcf4892609af7b84ee23aaf32a",
    "VLLMFORK": "vllm-project/DeepGEMM@e1f418c2a4f20818221f6b0e578b4c2f634d4c3f",
    "SGL013": "sgl-project/DeepGEMM@b4296edce3cd07e3b6392c8eb390cee9c41a6b70 (v0.1.3)",
    "SGL020": "sgl-project/DeepGEMM@7fec51c2eeb29b755a27d86b851c9996b6b5dca5 (v0.2.0)",
}

# ---- constants of SM90ArchSpec ---------------------------------------------------------------
SMEM_CAPACITY = 232448     # sm90.hpp:14
K_NUM_MAX_STAGES = 16      # sm90.hpp:149
BLOCK_K = 128              # sm90.hpp:60  (128 / sizeof(fp8)=1; VLLMFORK/SGL020: 128*8/8)
WGMMA_M = 64               # sm90.hpp:121,213
ELEM_AB = 1                # fp8 e4m3
ELEM_CD = 2                # bf16 output (sm90_fp8_gemm_1d2d.hpp:89 asserts bf16, no C)
INT64_MAX = np.iinfo(np.int64).max


def _cdiv(a, b):
    return -(-np.asarray(a, dtype=np.int64) // b)


def _align(a, b):
    return _cdiv(a, b) * b


def _swizzle_mode(nbytes):
    # utils.hpp:13-21 get_swizzle_mode: first of {128,64,32,16} dividing block_size*elem_size
    for mode in (128, 64, 32, 16):
        if nbytes % mode == 0:
            return mode
    raise AssertionError("unreachable")


def _block_n_candidates():
    # sm90.hpp:39-57: step = lcm(16, block_n_multiple_of) with block_n_multiple_of = 1 by default
    # (heuristics/runtime.hpp:14; only changed by deep_gemm.set_block_size_multiple_of, which
    # neither engine calls on this path) -> step 16; start = step (the 1D1D/FP32 exception at
    # :43-48 does not apply); end = 192 for Kernel1D2D (:51-52, "register spills").
    return list(range(16, 192 + 1, 16))


def _enumerate_layouts():
    """Static candidate list in the exact enumeration order of sm90.hpp:71-113.

    M-dependent block_m candidates (16, 32) are included and masked per element later.
    Returns list of (block_m, block_n, cluster_m, cluster_n, m_max) where m_max is the largest M
    for which this block_m is a candidate (None = always)."""
    # sm90.hpp:23   block_m_candidates = {64, 128}
    # sm90.hpp:25   if m <= 16: push 16 ;  sm90.hpp:26  if m <= 32: push 32
    # sm90.hpp:29-30 cd_dtype != float (bf16) -> push 256
    bm_list = [(64, None), (128, None), (16, 16), (32, 32), (256, None)]
    out = []
    # sm90.hpp:63-67: multicast disabled only for KGrouped(>4 groups)/Batched -> not for Normal
    for cm in (1, 2):                                   # sm90.hpp:71
        for cn in (1, 2):                               # sm90.hpp:72
            if cm * cn > 2:                             # sm90.hpp:74 "We only support cluster 2"
                continue
            for bm, m_max in bm_list:                   # sm90.hpp:81
                for bn in _block_n_candidates():        # sm90.hpp:82
                    # sm90.hpp:84 1D2D unroll requirement (drops block_n = 176)
                    if bn > BLOCK_K and (bn % (bn - BLOCK_K) != 0 and BLOCK_K % (bn - BLOCK_K) != 0):
                        continue
                    # sm90.hpp:89-91 masked/psum multicast legality: not GemmType::Normal -> n/a
                    # sm90.hpp:94 at least one dim <= 128
                    if bm > 128 and bn > 128:
                        continue
                    # sm90.hpp:98-103 swizzle A/B: K-major, inner = block_k*1B = 128 -> 128B;
                    # always a multiple of 64, never filtered for FP8.
                    out.append((bm, bn, cm, cn, m_max))
    return out


_LAYOUTS = _enumerate_layouts()


def _stages(bm, bn, K):
    """sm90.hpp:148-187 get_pipeline_config for Kernel1D2D, Normal, bf16 D. K-dependent."""
    smem_cd = _align(bm * bn * ELEM_CD, 1024)                       # sm90.hpp:154-155
    smem_barriers = K_NUM_MAX_STAGES * 8 * 2                         # sm90.hpp:156
    smem_a = bm * BLOCK_K * ELEM_AB                                  # sm90.hpp:159
    smem_b = bn * BLOCK_K * ELEM_AB                                  # sm90.hpp:160
    smem_sfa = _align(bm * 4, 128)                                   # sm90.hpp:163-164
    smem_sfb = 0                                                     # sm90.hpp:165-166 (1D1D only)
    use_uniform_sfb = 1 if BLOCK_K % bn == 0 else 2                  # sm90.hpp:169
    smem_extra_sfb = _align(_cdiv(K, BLOCK_K) * 4 * use_uniform_sfb, 8)  # sm90.hpp:170-171
    smem_extra = smem_cd + smem_barriers + smem_extra_sfb            # sm90.hpp:178 (no tensormap)
    per_stage = smem_a + smem_b + smem_sfa + smem_sfb                # sm90.hpp:179
    stages = np.minimum((SMEM_CAPACITY - smem_extra) // per_stage, K_NUM_MAX_STAGES)  # :180-182
    smem_size = smem_extra + stages * per_stage                      # sm90.hpp:184
    return stages, smem_size


def _layout_cycles(bm, bn, cm, cn, M, N, K, num_sms):
    """sm90.hpp:201-238 get_layout_info, emulating the C++ integer / float32 arithmetic exactly."""
    num_blocks = _cdiv(M, bm) * _cdiv(N, bn)                         # :202-205 (num_groups=1)
    num_waves = _cdiv(num_blocks, num_sms)                           # :206
    num_last = num_blocks % num_sms                                  # :207
    last_wave_util = np.where(num_last == 0, num_sms, num_last)      # :208
    # :211 `const int l2 = std::min(64. * num_sms, 8e6 / 1.3e3)` -> double, truncated to int
    l2_bw = int(min(64.0 * num_sms, 8e6 / 1.3e3))                    # 6153 for 132 SMs
    l1_bw = 128 * num_sms                                            # :212
    k64 = np.asarray(K, dtype=np.int64)
    l2_ab = k64 * (bm // cn + bn // cm) * ELEM_AB                    # :220 (int division)
    l1_ab = k64 * (bm + bn) * ELEM_AB                                # :221
    l1_tc = k64 * (max(WGMMA_M, bm) + bn) * ELEM_AB + bm * bn * ELEM_CD   # :222-223
    cd = bm * bn * ELEM_CD * 1                                       # :224 (no accumulation)
    l2_cyc = (l2_ab + cd) * num_blocks // l2_bw                      # :228 int64 division
    l1_cyc = (l1_ab + l1_tc + cd) * num_blocks // l1_bw              # :229 int64 division
    # :230 float wave_efficiency = (float)num_blocks / (num_waves * num_sms)  -> float32
    we = num_blocks.astype(np.float32) / (num_waves * num_sms).astype(np.float32)
    # :231 int64 num_cycles = max(l1,l2) / wave_efficiency : int64 -> float32, f32 divide, trunc
    mx = np.maximum(l1_cyc, l2_cyc).astype(np.float32)
    cycles = np.trunc((mx / we).astype(np.float32)).astype(np.int64)
    # :234-235 multicast is disabled (score = INT64_MAX) when there is only one wave
    if cm * cn > 1:
        cycles = np.where(num_waves <= 1, INT64_MAX, cycles)
    return cycles, num_blocks, num_waves, last_wave_util


def _num_1d_blocks_per_group(bm, bn, multicast_on_a, num_sms):
    """scheduler/gemm.cuh:14-26 (all refs): L2 swizzle group size, candidates {8,16}, strict <."""
    best, best_usage = 0, None
    for c in (8, 16):
        if multicast_on_a:
            usage = c * bn + -(-num_sms // c) * bm
        else:
            usage = c * bm + -(-num_sms // c) * bn
        if best_usage is None or usage < best_usage:
            best, best_usage = c, usage
    return best


def _sfa_transform(M, K, ref, sfa_layout):
    """Extra kernel launched INSIDE fp8_gemm_nt to bring SFA into MN-major TMA-aligned layout.

    csrc/apis/layout.hpp:39-41 (UP_A6B5,SGL013; :37-39 VLLMFORK,SGL020): (FP32,1,128) on SM90 ->
    get_mn_major_tma_aligned_tensor(sf). smxx_layout.hpp:117-119 (UP_A6B5) returns sf unchanged if
    stride(-2)==1 and stride(-1)==align(M,4) (utils/math.hpp get_tma_aligned_size: align(x,16/4)).
    SFB (FP32,128,128): layout.hpp:43-45 only checks the layout on the host -> never a kernel.

    sfa_layout:
      'tma_aligned' (DEFAULT for both engines on H200):
         vLLM: QuantFP8(column_major_scales=True, tma_aligned_scales=VLLM_USE_DEEP_GEMM_TMA_ALIGNED_SCALES)
               (vllm@v0.31.0:vllm/model_executor/kernels/linear/scaled_mm/deep_gemm.py:38-44; env
               default "1": vllm@v0.31.0:vllm/envs.py:1595-1597, same at v0.25.0:1468-1470,
               v0.30.0:1547-1549), strides (1, align(M,4)) via
               vllm/model_executor/layers/quantization/utils/fp8_utils.py:599-610.
         SGLang: sglang_per_token_group_quant_fp8(column_major_scales=True, scale_tma_aligned=True,
               scale_ue8m0=False on SM90) (sglang@v0.5.21:python/sglang/srt/layers/quantization/
               fp8_utils.py:1247-1254; v0.5.14 :731-738); allocation in
               create_per_token_group_quant_fp8_output_scale (sglang@v0.5.14:python/sglang/srt/
               layers/quantization/fp8_kernel.py:490-499) -> strides (1, align(M,4)).
         -> no extra kernel.
      'colmajor' (vLLM with VLLM_USE_DEEP_GEMM_TMA_ALIGNED_SCALES=0): strides (1, M). Already
         aligned iff M%4==0. Otherwise the tensor is non-contiguous (sf_k>1) -> torch copy_
         (smxx_layout.hpp:125-128), except M==1 which is "contiguous" -> transpose_fp32.
      'rowmajor': contiguous [M, sf_k] -> transpose_fp32 kernel.
    transpose_fp32 grid: UP_A6B5/SGL013 (smxx_layout.hpp:130-139): (cdiv(M,64), 1), 512 thr;
                         VLLMFORK/SGL020 (smxx_layout.hpp:77-99 VLLMFORK): (cdiv(M,64)*cdiv(sf_k,128), 1), 512 thr.
    Returns (kind, grid_x, bytes) with kind 0=none, 1=transpose_fp32 (JIT), 2=torch copy_.
    """
    M = np.asarray(M, dtype=np.int64)
    sf_k = _cdiv(K, 128)
    aligned = _align(M, 4)
    nbytes = (M * sf_k + aligned * sf_k) * 4
    if ref in ("UP_A6B5", "SGL013"):
        tgrid = _cdiv(M, 64)
    else:
        tgrid = _cdiv(M, 64) * _cdiv(sf_k, 128)
    if sfa_layout == "tma_aligned":
        kind = np.zeros_like(M)
    elif sfa_layout == "colmajor":
        kind = np.where(M % 4 == 0, 0, np.where((M == 1) | (sf_k == 1), 1, 2))
    elif sfa_layout == "rowmajor":
        kind = np.where((M % 4 == 0) & (sf_k == 1), 0, 1)
    else:
        raise ValueError(sfa_layout)
    grid = np.where(kind == 1, tgrid, 0)
    return kind, grid, np.where(kind == 0, 0, nbytes)


def configs(M, N, K, version: str, num_sms: int = NUM_SMS, sfa_layout: str = "tma_aligned"):
    """Exact DeepGEMM sm90_fp8_gemm_1d2d launch config for D[M,N] = A[M,K] @ B[N,K]^T.

    Vectorised over broadcastable M, N, K. Preconditions enforced by the callers:
    N % 64 == 0 and K % 128 == 0 (vllm@v0.31.0:vllm/utils/deep_gemm.py:1031-1039;
    sglang@v0.5.21:python/sglang/srt/layers/quantization/fp8_utils.py:1228-1231), else the
    engines fall back to a non-DeepGEMM kernel (not modelled here -> valid=False).
    """
    if version not in VERSION_TO_REF:
        raise KeyError(f"unknown version {version!r}; known: {sorted(VERSION_TO_REF)}")
    ref = VERSION_TO_REF[version]
    if num_sms % 2 != 0:
        raise ValueError("config.hpp:51 asserts num_sms % 2 == 0")
    M, N, K = np.broadcast_arrays(np.asarray(M, np.int64), np.asarray(N, np.int64),
                                  np.asarray(K, np.int64))
    shape = M.shape
    valid = (N % 64 == 0) & (K % 128 == 0) & (M > 0)
    # csrc/apis/gemm.hpp:21-26 early_return: M==0 or N==0 -> no launch at all.

    best_cycles = np.full(shape, INT64_MAX, dtype=np.int64)
    have = np.zeros(shape, dtype=bool)
    sel = {k: np.zeros(shape, dtype=np.int64) for k in
           ("block_m", "block_n", "cluster_m", "cluster_n", "stages", "smem_bytes",
            "num_blocks", "waves", "last_wave_util", "cand_index")}

    for idx, (bm, bn, cm, cn, m_max) in enumerate(_LAYOUTS):
        if num_sms % (cm * cn) != 0:                       # sm90.hpp:78-79
            continue
        ok = np.ones(shape, dtype=bool) if m_max is None else (M <= m_max)   # sm90.hpp:25-26
        st, smem = _stages(bm, bn, K)
        # sm90.hpp:107-108 stage-count filter ("at least 3; at least 4 for small tiles")
        ok &= ~((st < 3) | ((bm * bn < 128 * 192) & (st < 4)))
        cyc, nb, nw, lwu = _layout_cycles(bm, bn, cm, cn, M, N, K, num_sms)
        # common.hpp:20-26: first candidate is the initial best; later ones replace it only if
        # strictly smaller num_cycles (sm90.hpp:241-243) -> ties keep the EARLIEST in
        # enumeration order (cluster (1,1) < (1,2) < (2,1); block_m 64,128,16,32,256; block_n asc).
        take = ok & (~have | (cyc < best_cycles))
        best_cycles = np.where(take, cyc, best_cycles)
        have |= ok
        for key, val in (("block_m", bm), ("block_n", bn), ("cluster_m", cm), ("cluster_n", cn),
                         ("stages", st), ("smem_bytes", smem), ("num_blocks", nb), ("waves", nw),
                         ("last_wave_util", lwu), ("cand_index", idx)):
            sel[key] = np.where(take, val, sel[key])
    # sm90.hpp:116 DG_HOST_ASSERT(not candidates.empty()) -- always non-empty for K%128==0 here.

    bm, bn = sel["block_m"], sel["block_n"]
    cm, cn = sel["cluster_m"], sel["cluster_n"]
    multicast = cm * cn
    multicast_on_a = cn > 1      # sm90_fp8_gemm_1d2d.hpp:65 `cluster_n > 1` -> kIsTMAMulticastOnA
    num_math_threads = np.where(bm <= 64, 128, 256)             # sm90.hpp:191
    group = np.zeros(bm.shape, dtype=np.int64)
    for b_m in np.unique(bm):
        for b_n in np.unique(bn):
            for moa in (False, True):
                msk = (bm == b_m) & (bn == b_n) & (multicast_on_a == moa)
                if msk.any():
                    group[msk] = _num_1d_blocks_per_group(int(b_m), int(b_n), moa, num_sms)

    sfa_kind, sfa_grid, sfa_bytes = _sfa_transform(M, K, ref, sfa_layout)
    sf_k = _cdiv(K, 128)

    out = {
        "valid": valid,
        "deepgemm_ref": np.full(shape, REF_COMMIT[ref], dtype=object),
        "kernel": np.full(shape, "sm90_fp8_gemm_1d2d", dtype=object),
        "block_m": bm, "block_n": bn, "block_k": np.full(shape, BLOCK_K, dtype=np.int64),
        "stages": sel["stages"],
        "cluster_m": cm, "cluster_n": cn,
        "multicast": multicast,                       # cluster size = TMA multicast factor (1|2)
        "multicast_on_a": multicast_on_a,             # True: 2 CTAs share A tile (cluster along N)
        # sm90_fp8_gemm_1d2d.hpp:130-132 (UP_A6B5) / :129-134 (VLLMFORK): grid = num_sms CTAs,
        # cluster dim = cluster size; the scheduler (scheduler/gemm.cuh:180 UP_A6B5) walks tiles
        # block_idx = iter*num_sms + blockIdx.x -> PERSISTENT.
        "persistent": np.ones(shape, dtype=bool),
        "num_ctas": np.full(shape, num_sms, dtype=np.int64),
        "num_clusters": num_sms // multicast,
        "num_tiles": sel["num_blocks"],
        "waves": sel["waves"],                         # sm90.hpp:206 ceil(tiles / num_sms)
        "last_wave_util": sel["last_wave_util"],       # sm90.hpp:207-208
        "heuristic_cycles": best_cycles,               # the score used for selection
        "num_threads": 128 + num_math_threads,         # sm90.hpp:190-195 (128 TMA + math WGs)
        "num_math_threads": num_math_threads,
        "smem_bytes": sel["smem_bytes"],               # sm90.hpp:184 dynamic smem per CTA
        # utils.hpp get_swizzle_mode on K-major inner dim / store_block_n*2 (sm90.hpp:133-139)
        "swizzle_a": np.full(shape, 128, dtype=np.int64),
        "swizzle_b": np.full(shape, 128, dtype=np.int64),
        "swizzle_cd": np.vectorize(lambda n: _swizzle_mode(int(n) * ELEM_CD), otypes=[np.int64])(bn),
        # scheduler/gemm.cuh:14-26 + :103-139: tiles are rasterised in groups of `sched_group`
        # m-blocks (or n-blocks when multicast_on_a) for L2 reuse.
        "sched_group": group,
        # --- no padding: M tail handled by TMA OOB; output allocated with exact [M, N] ----------
        "m_padded": M.copy(),
        # --- bytes touched by the GEMM kernel (compulsory, ignoring L2 re-reads) ----------------
        "bytes_a": M * K, "bytes_b": N * K,
        "bytes_sfa": _align(M, 4) * sf_k * 4,
        "bytes_sfb": _cdiv(N, 128) * sf_k * 4,
        "bytes_d": M * N * ELEM_CD,
        # --- extra kernels inside the timed fp8_gemm_nt call -----------------------------------
        "extra_sfa_kernel": sfa_kind,      # 0 none (default), 1 transpose_fp32, 2 torch copy_
        "extra_sfa_grid": sfa_grid,
        "extra_sfa_bytes": sfa_bytes,
        "n_extra_kernels": (sfa_kind != 0).astype(np.int64),
    }
    return out


if __name__ == "__main__":
    Ms = np.array([1, 16, 64, 128, 1024, 8192])
    for (N, K) in ((7168, 7168), (2048, 7168)):
        for ver in ("vllm/0.25.0", "vllm/0.31.0", "sglang/0.5.14", "sglang/0.5.21"):
            c = configs(Ms, N, K, ver)
            print(f"== {ver}  N={N} K={K}")
            print(" M      BM  BN BK st cl(mxn) mcA tiles waves lastw thr  smem   grp cycles")
            for i, m in enumerate(Ms):
                print(f" {m:<6d} {c['block_m'][i]:3d} {c['block_n'][i]:3d} {c['block_k'][i]:3d}"
                      f" {c['stages'][i]:2d} {c['cluster_m'][i]}x{c['cluster_n'][i]}"
                      f"     {int(c['multicast_on_a'][i])}  {c['num_tiles'][i]:5d} {c['waves'][i]:5d}"
                      f" {c['last_wave_util'][i]:5d} {c['num_threads'][i]:3d} {c['smem_bytes'][i]:6d}"
                      f" {c['sched_group'][i]:3d} {c['heuristic_cycles'][i]}"
                      f"  extra={c['n_extra_kernels'][i]}")
    # identical-heuristic self-check across all versions
    Mg, Ng, Kg = np.meshgrid(np.arange(1, 9000, 37), np.arange(64, 24577, 512),
                             np.arange(128, 16385, 1024), indexing="ij")
    ref = configs(Mg, Ng, Kg, "vllm/0.25.0")
    for v in VERSION_TO_REF:
        o = configs(Mg, Ng, Kg, v)
        same = all(np.array_equal(o[k], ref[k]) for k in
                   ("block_m", "block_n", "stages", "cluster_m", "cluster_n", "num_ctas"))
        print(f"{v}: selection identical to vllm/0.25.0 on sweep: {same}")
