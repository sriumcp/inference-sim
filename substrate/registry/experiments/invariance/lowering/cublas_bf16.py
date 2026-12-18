"""cuBLAS bf16 GEMM launch-structure space on H200 (sm_90), from public evidence.

Covers y = F.linear(x, W), x [M,K] bf16, W [N,K] bf16, no bias, bf16 out, as
timed by the AISimulate h200_sxm `gemm` rows (vLLM / SGLang F.linear, TRT-LLM
torch_flow -> F.linear).  Companion notes with citations: cublas_bf16.md.

What this module does NOT do: predict which config cuBLAS picks.  That
heuristic is closed source (see cublas_bf16.md section 6), so
`predicted_config` returns only the fields the evidence fixes, and
`guess_config` is an explicitly unvalidated guess, scored against the public
examples by `check_examples()`.

Frames.  PyTorch calls cuBLAS in column-major with the operands swapped
(cuBlasCommonArgs.h@v2.13.0:105-143), so the cuBLAS problem is
    m_c = N (out features), n_c = M (tokens), k_c = K, transa='t', transb='n'.
nvjet names print the tile as <m_c-side>x<n_c-side>, i.e. (out-features tile)
x (token tile); see `examples` for the shapes that pin this down.
"""
from __future__ import annotations

import math
import re

import numpy as np

# ---------------------------------------------------------------- hardware
NUM_SMS = 132                      # H200 SXM (sm_90)
SMEM_PER_BLOCK_OPTIN = 232448      # 227 KiB, sm_90 max dynamic smem per block
L2_BYTES = 50 * 1024 * 1024        # 50 MB L2 per task statement (H100: 50 MiB)
TORCH_WORKSPACE_BYTES = 4096 * 8 * 1024   # 32 MiB on sm_90 (CublasHandlePool.cpp@v2.13.0:181-182)
BF16 = 2

# ---------------------------------------------------------------- config space (evidence-bounded)
# WGMMA: one warpgroup issues m64nNk16 for bf16, N in multiples of 8 up to 256
# (PTX ISA wgmma shapes).  nvjet tiles therefore have one side a multiple of 64
# (warpgroups x 64) and the other a multiple of 8.  Observed sm90 nvjet tiles:
# 64x8 64x16 64x32 64x56 128x8 128x16 128x128 128x160 192x96 192x192 192x208
# 256x96 256x128 384x8 384x32 512x8 24x64 32x64 112x64 (examples below).
WG_SIDE = np.array([64, 128, 192, 256, 384, 512])          # multiple-of-64 side
OTHER_SIDE = np.arange(8, 257, 8)                           # multiple-of-8 side, 8..256
MAX_ACC_ELEMS = 256 * 160   # largest observed accumulator tile is 192x208=39936; inferred register cap
BK = 64                     # every sm90 bf16/fp16 nvjet name has 64 as the K-tile field
MAX_STAGES = 16             # largest observed stage count (64x8_64x16, 24x64_64x16)
STAGE_SMEM_BUDGET = 212992  # fitted: stages = min(16, floor(B / ((Tm+Tn)*BK*2))), 15/17 named sm90 kernels
CLUSTERS = [(1, 1), (1, 2), (2, 1), (2, 2), (4, 1), (4, 2)]  # observed in sm90 nvjet names
# cuBLASLt enum allows many more (cublasLt.h@13.1.0.3:849-903): 1..16 x 1..16 combos up to 16 CTAs.
SPLITK_CHOICES = np.array([1, 2, 3, 4, 5, 6, 8, 9, 10, 12, 16, 32])
# Split-K values the CUDALibrarySamples custom-find loop tries: {2,3,4,5,6,8,12,16,32}
# (cuBLASLt/Common/LtMatmulCustomFind.h:162); 9 added because 2609.11356 observed s=9.
REDUCTION_SCHEMES = {0: "NONE", 1: "INPLACE", 2: "COMPUTE_TYPE", 4: "OUTPUT_TYPE"}  # cublasLt.h:1910-1929


def stages_for_tile(tile_m, tile_n, budget=STAGE_SMEM_BUDGET, bk=BK, cap=MAX_STAGES):
    """Fitted max-fit stage rule (medium-low confidence; 2 named exceptions, see md)."""
    stage_bytes = (np.asarray(tile_m) + np.asarray(tile_n)) * bk * BF16
    return np.minimum(cap, budget // stage_bytes).astype(int)


def _static_tiles():
    """Enumerate (tile_out, tile_tok, wg_on_out) tuples, static (shape-independent)."""
    rows = []
    for w in WG_SIDE:
        for o in OTHER_SIDE:
            if w * o > MAX_ACC_ELEMS:
                continue
            rows.append((w, o, True))      # WGMMA-M on out-features side; layout letter 'T' (inferred)
            if o % 64 != 0 or o != w:      # mirrored orientation, WGMMA-M on token side; letter 'N'
                rows.append((o, w, False))
    a = np.array(rows, dtype=object)
    tile_out = a[:, 0].astype(int)
    tile_tok = a[:, 1].astype(int)
    wg_out = a[:, 2].astype(bool)
    # drop exact duplicates (e.g. 64x64 both orientations)
    key = tile_out * 100000 + tile_tok * 2 + wg_out
    _, idx = np.unique(key, return_index=True)
    idx.sort()
    return tile_out[idx], tile_tok[idx], wg_out[idx]


_TILE_OUT, _TILE_TOK, _WG_OUT = _static_tiles()


def candidate_configs(M, N, K, splitk=SPLITK_CHOICES, workspace=TORCH_WORKSPACE_BYTES,
                      persistent_options=(False, True)):
    """Vectorised plausible sm90 nvjet config space for y = x @ W^T.

    M, N, K: array-likes (broadcast to shape S).
    Returns dict with
      static per-candidate arrays, shape (C,):
        tile_out, tile_tok, wg_on_out, layout ('TNT'/'TNN'), stages, splitk,
        persistent, smem_bytes, coop_allowed (tile wg side >= 128)
      per-shape x candidate arrays, shape S + (C,):
        tiles (output tiles), ctas (grid CTAs, cluster rounding NOT applied),
        waves (ctas / 132), wave_eff (ctas / (ceil(waves)*132)),
        pad_eff (useful MN / tiled MN), k_iters (K-tiles per CTA),
        ws_bytes (fp32 partials for split-K out-of-place), extra_kernels
        (1 = cublasLt::splitKreduce_kernel launch), valid (bool).
      'aux' entries: non-nvjet candidate families with a per-shape plausibility flag.
    Cluster shape, raster (h/v), coopA/coopB/none and CTA swizzle do not change the
    CTA count and are reported as option lists in 'cta_scheduling_options'.
    """
    M = np.asarray(M, dtype=np.int64)
    N = np.asarray(N, dtype=np.int64)
    K = np.asarray(K, dtype=np.int64)
    M, N, K = np.broadcast_arrays(M, N, K)
    shp = M.shape

    sk = np.asarray(splitk, dtype=np.int64)
    pers = np.asarray(persistent_options, dtype=bool)
    nt, ns, npers = len(_TILE_OUT), len(sk), len(pers)
    t_out = np.repeat(_TILE_OUT, ns * npers)
    t_tok = np.repeat(_TILE_TOK, ns * npers)
    wg_out = np.repeat(_WG_OUT, ns * npers)
    s_k = np.tile(np.repeat(sk, npers), nt)
    p = np.tile(pers, nt * ns)
    stages = stages_for_tile(t_out, t_tok)
    smem = stages * (t_out + t_tok) * BK * BF16

    Mx, Nx, Kx = M[..., None], N[..., None], K[..., None]
    tiles = -(-Nx // t_out) * -(-Mx // t_tok)
    work_units = tiles * s_k
    ctas = np.where(p, np.minimum(work_units, NUM_SMS), work_units)
    waves = work_units / NUM_SMS
    wave_eff = work_units / (np.ceil(waves) * NUM_SMS)
    pad_eff = (Mx * Nx) / (tiles * t_out * t_tok)
    k_tiles = -(-Kx // BK)
    k_iters = -(-k_tiles // s_k)
    ws = np.where(s_k > 1, s_k * Mx * Nx * 4, 0)
    valid = (
        (k_iters >= 1)
        & (ws <= workspace)
        & ((s_k == 1) | (k_tiles >= 2 * s_k))          # each split gets >= 2 K-tiles (inferred)
        & (t_tok <= np.maximum(8, -(-Mx // 8) * 8) + 248)  # never a token tile > M+248 (trivially loose)
        & (stages >= 2)
    )
    extra = (s_k > 1).astype(np.int8) * np.ones(shp + (1,), dtype=np.int8)

    aligned = (K % 8 == 0) & (N % 8 == 0)   # 16-byte rows for TMA; see md 'alignment'
    aux = {
        "gemv (gemvx / gemv2T, n_c==1)": (M == 1),          # exists in libcublasLt; not observed for H200 F.linear
        "gemmSN_TN (skinny, small n_c)": (M <= 16),           # observed for strided-batched skinny on H200 only
        "sm90_xmma_gemm_bf16bf16_bf16f32_f32_tn_n (pre-nvjet / unaligned)": ~aligned | np.zeros(shp, bool),
        "cutlass_80_tensorop_bf16 (unaligned fallback)": ~aligned,
    }
    return {
        "tile_out": t_out, "tile_tok": t_tok, "wg_on_out": wg_out,
        "layout": np.where(wg_out, "TNT", "TNN"),
        "stages": stages, "splitk": s_k, "persistent": p, "smem_bytes": smem,
        "coop_allowed": np.where(wg_out, t_out, t_tok) >= 128,
        "tiles": tiles, "ctas": ctas, "waves": waves, "wave_eff": wave_eff,
        "pad_eff": pad_eff, "k_iters": k_iters, "ws_bytes": ws,
        "extra_kernels": extra, "valid": valid,
        "aux": aux,
        "cta_scheduling_options": {
            "cluster": CLUSTERS, "raster": ["h", "v"], "coop": ["", "coopA", "coopB"],
            "beta_flag": ["bz"],   # F.linear/mm passes beta=0 (Blas.cpp@v2.13.0:647)
        },
    }


def predicted_config(M, N, K):
    """Only what the evidence determines (no tile/stage/split-K choice).

    Returns dict of arrays: cuBLAS frame, API, kernel family expectation,
    workspace limit, whether a split-K path would add a reduce kernel.
    """
    M = np.asarray(M, dtype=np.int64)
    N = np.asarray(N, dtype=np.int64)
    K = np.asarray(K, dtype=np.int64)
    M, N, K = np.broadcast_arrays(M, N, K)
    aligned = (K % 8 == 0) & (N % 8 == 0)
    return {
        "api": np.full(M.shape, "cublasGemmEx(CUBLAS_GEMM_DEFAULT_TENSOR_OP, CUDA_R_32F compute)"),
        "m_c": N, "n_c": M, "k_c": K, "transa": "t", "transb": "n",
        "beta_zero": np.ones(M.shape, bool),
        "family": np.where(aligned, "nvjet_sm90_tst (expected)", "undetermined (xmma/cutlass/nvjet)"),
        "workspace_bytes": np.full(M.shape, TORCH_WORKSPACE_BYTES),
        "split_k_adds_reduce_kernel": np.ones(M.shape, bool),
        "tile": None, "stages": None, "cluster": None, "splitk": None,
        "note": "tile/stages/cluster/split-K/persistence are chosen by a closed heuristic "
                "(partly nvMatmulHeuristics-based per NVIDIA); not predictable from public evidence",
    }


def guess_config(M, N, K, prefer_tiles=None):
    """UNVALIDATED guess: among candidates, maximise wave_eff*pad_eff*kfactor.

    kfactor penalises split-K (needs reduce kernel + partial traffic) and short
    K loops. Intended only as a structured prior; see check_examples() hit rate.
    """
    c = candidate_configs(M, N, K)
    ws_pen = np.where(c["splitk"] > 1, 0.85, 1.0)
    kfac = np.minimum(1.0, c["k_iters"] / 8.0)
    big = np.minimum(1.0, (c["tile_out"] * c["tile_tok"]) / (128 * 128)) ** 0.15  # favour reuse mildly
    score = c["wave_eff"] * c["pad_eff"] * kfac * ws_pen * big * ~c["persistent"]
    score = np.where(c["valid"], score, -1.0)
    i = np.argmax(score, axis=-1)
    return {k: (c[k][i] if c[k].ndim == 1 else np.take_along_axis(c[k], i[..., None], -1)[..., 0])
            for k in ("tile_out", "tile_tok", "stages", "splitk", "layout", "ctas", "tiles")}


# ---------------------------------------------------------------- name decoding
_NAME_RE = re.compile(
    r"nvjet_(?:sm(?P<sm>\d+)_)?(?P<dt>[a-z]+)_(?P<tm>\d+)x(?P<tn>\d+)_(?P<bk>\d+)x(?P<st>\d+)_"
    r"(?P<cm>\d+)x(?P<cn>\d+)(?P<twocta>_2cta)?_(?P<rast>[hv])(?P<flags>(?:_[A-Za-z0-9]+)*?)_(?P<lay>[NT]{3})$")


def decode_nvjet_name(name):
    """Decode a sm90-grammar nvjet name. Field order from the format string in
    libcublasLt (12.9.1.4: 'nvjet_%s_%dx%d_%dx%d_%dx%d_%c_%s..._%c%c%c';
    13.1.x: 'nvjet_sm90_%s_...'). Semantics of each field: see md section 4."""
    m = _NAME_RE.match(name)
    if not m:
        return None
    flags = [f for f in m.group("flags").split("_") if f]
    return {
        "arch": m.group("sm") or "(unprefixed, cuBLAS 12.x)",
        "dtype": m.group("dt"), "tile_out": int(m.group("tm")), "tile_tok": int(m.group("tn")),
        "bk": int(m.group("bk")), "stages": int(m.group("st")),
        "cluster": (int(m.group("cm")), int(m.group("cn"))), "two_cta": bool(m.group("twocta")),
        "raster": m.group("rast"), "flags": flags, "layout": m.group("lay"),
        "splitk": "splitK" in flags, "coop": next((f for f in flags if f.startswith("coop")), ""),
    }


# ---------------------------------------------------------------- public examples
# shape = (M tokens, N out-features, K) in F.linear terms; None if not stated.
examples = [
    dict(name="nvjet_tst_64x8_64x16_4x1_v_bz_TNT", gpu="H200", dtype="bf16", shape=(1, 2048, 2048),
         api="F.linear, torch 2.8.0+cu129", t_us=6.9, src="https://github.com/pytorch/pytorch/issues/161134"),
    dict(name="nvjet_sm90_tst_64x32_64x16_1x2_h_bz_NNT", gpu="H100", dtype="bf16", shape=(64, 4096, 4096),
         api="F.linear (layout NNT: operand order differs from TN, see md)",
         src="https://github.com/NVIDIA/Megatron-LM/pull/8867"),
    dict(name="nvjet_sm90_tst_512x8_64x3_2x1_v_bz_TNT", gpu="GH200", dtype="bf16", shape=(1, 248320, 2560),
         api="LM head, CUDA 13.0, SASS HGMMA.64x8x16.F32.BF16", src="https://github.com/SamMausberg/verified-progress/pull/186"),
    dict(name="nvjet_sm90_tst_192x96_64x5_4x1_v_bz_TNT", gpu="H100 NVL", dtype="bf16", shape=None,
         api="torch.matmul; shape (96,19968,6656) is a research-agent match, unconfirmed",
         src="https://github.com/RL-Align/RL-Kernel/pull/739"),
    dict(name="nvjet_sm90_tst_64x32_64x16_2x1_v_bz_splitK_TNT", gpu="H100", dtype="bf16", shape=None,
         api="vLLM DBO test crash frame", src="https://github.com/pytorch/pytorch/issues/192057"),
    dict(name="nvjet_sm90_tst_64x8_64x16_4x2_h_bz_TNT", gpu="H100", dtype="bf16?", shape=None,
         api="Qwen2.5-0.5B o_proj", src="https://github.com/DGK1105/accelsim-llm-perf-power"),
    dict(name="nvjet_sm90_tst_128x16_64x11_4x1_v_bz_TNT", gpu="H100", dtype="bf16?", shape=None,
         api="Qwen2.5-0.5B gate/up", src="https://github.com/DGK1105/accelsim-llm-perf-power"),
    dict(name="nvjet_sm90_tst_128x8_64x12_4x1_v_bz_TNT", gpu="H100", dtype="bf16?", shape=None,
         api="Qwen2.5-0.5B gate/up decode", src="https://github.com/DGK1105/accelsim-llm-perf-power"),
    dict(name="nvjet_sm90_tst_64x16_64x16_4x1_v_bz_splitK_TNT", gpu="H100", dtype="bf16?", shape=None,
         api="Qwen2.5-0.5B down_proj, + cublasLt::splitKreduce_kernel",
         src="https://github.com/DGK1105/accelsim-llm-perf-power"),
    dict(name="nvjet_sm90_tst_64x8_64x16_4x2_h_bz_splitK_TNT", gpu="H100 SXM5", dtype="bf16", shape=None,
         api="grid (8,12,1), block 384, 164292 B smem, 168 regs",
         src="https://github.com/accel-sim/accel-sim-framework/issues/561"),
    dict(name="nvjet_sm90_tst_64x8_64x16_2x2_h_bz_TNT", gpu="H200", dtype="bf16", shape=None,
         api="DeepSeek-R1 serving, 3.9 us avg", src="https://github.com/SemiAnalysisAI/InferenceX/issues/1004"),
    dict(name="nvjet_sm90_tst_64x16_64x16_2x1_v_bz_TNT", gpu="H200", dtype="bf16", shape=None,
         api="DeepSeek-R1 serving, 3.4 us avg", src="https://github.com/SemiAnalysisAI/InferenceX/issues/1004"),
    dict(name="nvjet_tst_256x128_64x4_1x2_h_bz_coopA_NNT", gpu="H100", dtype="bf16", shape=None,
         api="JAX", src="https://github.com/NVIDIA/JAX-Toolbox/pull/2428"),
    dict(name="nvjet_tst_24x64_64x16_4x1_v_bz_bias_TNN", gpu="(unnamed, NV18)", dtype="bf16", shape=None,
         api="vLLM gpt-oss-20b TP2 (has bias)", src="https://github.com/vllm-project/vllm/issues/29181"),
    dict(name="nvjet_tst_112x64_64x9_1x2_h_bz_bias_TNN", gpu="?", dtype="bf16", shape=None,
         api="forum question", src="https://forums.developer.nvidia.com/t/what-is-this-kernel-nvjet-tst-112x64-64x9-1x2-h-bz-bias-tnn-which-cuda-api-do-i-need/346110"),
    dict(name="nvjet_sm90_tst_128x128_64x6_2x1_v_bz_TNT", gpu="?", dtype="bf16", shape=None,
         api="LoRA profile (search snippet only; page 404)", src="https://github.com/tan0210/anima-flat/issues/15"),
    dict(name="nvjet_hsh_384x8_64x4_2x1_v_bz_TNT", gpu="H100", dtype="fp16", shape=(512, 128256, 16384),
         api="TensorRT LM head; SASS HGMMA.64x8x16.F32 (axis assignment of 512 vs 128256 as reported)",
         src="https://forums.developer.nvidia.com/t/instruction-count-calculation-hgmma-64x8x16-f32/349777"),
    dict(name="nvjet_hsh_128x128_64x6_1x1_h_bz_splitK_NTN", gpu="?", dtype="fp16", shape=None,
         api="forum", src="https://forums.developer.nvidia.com/t/purpose-of-these-kernels/328273"),
    dict(name="nvjet_hsh_192x192_64x3_1x2_h_bz_coopB_NTN", gpu="?", dtype="fp16", shape=None,
         api="forum", src="https://forums.developer.nvidia.com/t/purpose-of-these-kernels/328273"),
    dict(name="nvjet_hsh_256x128_64x4_2x1_v_bz_TNN", gpu="H200", dtype="fp16", shape=None,
         api="Megatron", src="https://github.com/GindaChen/nsys-ai/issues/575"),
]

# Tile-only observations (names abbreviated in source): H100 bf16, PyTorch 2.15+cu132 cuBLASLt
# vs TensorRT, (M, N, K) -> tile_out x tile_tok, time.  https://github.com/NVIDIA/TensorRT/issues/4955
tile_only_examples = [
    dict(shape=(1224, 2560, 2048), tile=(256, 96), t_us=19.12),
    dict(shape=(1224, 2048, 2048), tile=(128, 160), t_us=16.12),
    dict(shape=(1224, 32768, 2048), tile=(192, 208), t_us=271.82),
    dict(shape=(1224, 2048, 16384), tile=(128, 160), t_us=127.55),
    dict(shape=(50, 2560, 1024), tile=(32, 64), t_us=4.59),
    dict(shape=(50, 1024, 2048), tile=(24, 64), t_us=5.46),
    dict(shape=(50, 8192, 1024), tile=(64, 56), t_us=10.75),
    dict(shape=(50, 1024, 4096), tile=None, splitk=True, t_us=7.27 + 1.85, note="nvjet split-K 7.27 us + reduce 1.85 us"),
]


def check_examples(verbose=True):
    """Validate the decode + candidate space against public examples.

    Reports: (1) every decoded tile lies in the candidate tile set,
    (2) stage-fit rule agreement, (3) CTA counts for shape-known examples,
    (4) guess_config hit rate on shape-known tiles (expected to be low)."""
    out = []
    tiles = set(zip(_TILE_OUT.tolist(), _TILE_TOK.tolist()))
    st_ok = st_n = 0
    for e in examples:
        d = decode_nvjet_name(e["name"])
        assert d is not None, e["name"]
        in_space = (d["tile_out"], d["tile_tok"]) in tiles
        st_pred = int(stages_for_tile(d["tile_out"], d["tile_tok"]))
        st_n += 1
        st_ok += st_pred == d["stages"]
        ctas = None
        if e["shape"]:
            Mt, Nt, _ = e["shape"]
            ctas = math.ceil(Nt / d["tile_out"]) * math.ceil(Mt / d["tile_tok"])
        out.append((e["name"], in_space, d["stages"], st_pred, ctas))
    hits = 0
    for e in tile_only_examples:
        if e.get("tile") is None:
            continue
        g = guess_config(*e["shape"])
        hits += (int(g["tile_out"]), int(g["tile_tok"])) == e["tile"]
    n_tile = sum(1 for e in tile_only_examples if e.get("tile"))
    if verbose:
        for r in out:
            print(f"{r[0]:52s} in_space={r[1]} stages obs={r[2]} fit={r[3]} ctas={r[4]}")
        print(f"stage rule: {st_ok}/{st_n}; guess_config tile hits: {hits}/{n_tile}")
        for e in tile_only_examples:
            if e.get("tile"):
                Mt, Nt, _ = e["shape"]
                print(e["shape"], e["tile"], "ctas=", math.ceil(Nt / e["tile"][0]) * math.ceil(Mt / e["tile"][1]),
                      "guess=", tuple(int(v) for v in (guess_config(*e["shape"])["tile_out"],
                                                       guess_config(*e["shape"])["tile_tok"])))
    return out, (st_ok, st_n), (hits, n_tile)


if __name__ == "__main__":
    check_examples()
    c = candidate_configs([1, 64, 4096], [4096, 4096, 4096], [4096, 4096, 4096])
    print("candidates per shape:", c["valid"].shape[-1], "valid:", c["valid"].sum(-1))
