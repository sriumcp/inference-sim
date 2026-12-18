"""Linear-attention group (GDN, Mamba2, KDA) in the launch schema, H200 (sm_90, 132 SMs).

Tables: linear_attention/gdn, linear_attention/mamba2, kda/kda. One function per table; each dispatches
on (collection, kernel_source) and emits every kernel the timed call runs (main kernels plus the casts,
fills, gathers and scatters around them). Citations: repo@ref:path:line in each launch's `cite`, the full
trail and the guessed fields in LOWER_linear.md. Sections below were written as three parts (gdn, mamba2,
kda) and keep their own helper prefixes (_g_, _m2_, _kda_).
"""
from __future__ import annotations

import math
import os
import sys

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))
sys.path.insert(0, HERE)
import launch  # noqa: E402

# ------------------------------------------------------------------------------------------------
# Round 2 (audit/audit_dense.json): provenance per (collection, kernel_source). Each rule appends the
# collector@commit / engine cite that produced the rows and, where the audit found the row unverifiable
# or a structural fact the schema cannot carry (graph capture unrecorded, PDL), forces guessed=1.
# A rule's kernel_source None matches every source of that collection.
# ------------------------------------------------------------------------------------------------
_AISIM = "ai-dynamo/aisimulate@"
_AIC = "ai-dynamo/aiconfigurator@"
_GRAPH_FAIL = ("graph=1 GUESSED: benchmark_with_power(allow_graph_fail=True) falls back to eager on capture "
               "failure and the collector does not record used_cuda_graph (helper.py:219,307,403)")
_PDL_V30 = ("PDL GUESSED: Triton conv launches with launch_pdl=current_platform.is_arch_support_pdl() (True on "
            "sm_90), so back-to-back calls in the repeat_n graph overlap; no schema field")


def _r2(out, df, rules):
    col = df["collection"].astype(str).to_numpy()
    ks = df["kernel_source"].astype(str).to_numpy()
    rows = out["row"].to_numpy()
    cite = out["cite"].astype(str).to_numpy().copy()
    g = out["guessed"].to_numpy().copy()
    for c, k, txt, guess in rules:
        mrow = (col == c) if k is None else ((col == c) & (ks == k))
        m = mrow[rows]
        if not m.any():
            continue
        cite[m] = np.char.add(cite[m].astype(str), "; R2: " + txt)
        if guess:
            g[m] = 1
    out["cite"] = cite
    out["guessed"] = g
    return out


# ------------------------------------------------------------------------------------------------
# Round 3: protocol L2 residency. benchmark_with_power records ONE CUDA graph and replays it
# back-to-back with no L2 flush (aisim@8ae6b6580 python/aisimulate/collector/helper.py:309-330 capture,
# :384-393 replay loop; the graph captures the tensors of the capture call, so a randomized input
# pool is fixed at capture). Every replay therefore touches the same buffers; a call whose working set
# fits the 50 MB L2 (lowering/hopper_facts.md) is served from L2. Same rule and constant as
# lower_gemm.py:43,171 (hit = 1/(1+(wset/L2)^8)), no coefficient. wset per row: explicit per kernel
# source where the buffers are known (decode/update kernels, see callers), else the sum of the row's
# launch hbm_bytes (an upper bound: in-place state and intermediates are counted on read and write).
# ------------------------------------------------------------------------------------------------
_L2_BYTES = 50e6
_L2_CITE = ("R3 L2: no flush between replays of one captured graph (aisim@8ae6b6580 collector/helper.py:"
            "309-330,384-393); hbm x (1-hit), hit=1/(1+(wset/50MB)^8) as lower_gemm.py:171")


def _warm_l2(out, nrows, ws=None):
    rows = out["row"].to_numpy()
    hb = out["hbm_bytes"].to_numpy(float)
    alt0 = out["alt"].to_numpy() == 0
    tot = np.bincount(rows[alt0], weights=hb[alt0], minlength=nrows)
    w = tot if ws is None else np.where(np.isnan(ws), tot, ws)
    hit = 1.0 / (1.0 + (np.maximum(w, 1.0) / _L2_BYTES) ** 8)
    out["l2_bytes"] = np.maximum(out["l2_bytes"].to_numpy(float), hb)
    out["hbm_bytes"] = hb * (1.0 - hit[rows])
    out["cite"] = out["cite"].astype(str) + "; " + _L2_CITE
    return out


# occupancy.py (sm_90 port of cuda_occupancy.h, see hopper_facts.md) lives with the lowering notes.
_LOWERING_DIR = os.environ.get("LOWERING_DIR", os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "lowering"))



# ================================================================================================
# GDN: linear_attention/gdn
# ================================================================================================
# Gated DeltaNet (Qwen3.5) lowering: linear_attention/gdn table, H200 (132 SMs).
#
# Citation keys (full trail in LOWER_linear.md, "gdn"):
#   V24/V25/V30 = vllm-project/vllm@v0.24.0 / v0.25.0 / v0.30.0
#   S14/S21     = sgl-project/sglang@v0.5.14 / v0.5.21
#   T20/T29     = NVIDIA/TensorRT-LLM@v1.3.0rc20 / v1.3.0rc29
#   FI12/FI13/FI18 = flashinfer-ai/flashinfer@v0.6.12 / v0.6.13 / v0.6.18 (pins: V24 docker/versions.json
#               FLASHINFER 0.6.12, V25 0.6.13, V30 0.6.18.post1; S21 python/pyproject.toml 0.6.18;
#               T29 requirements.txt 0.6.18)
#   PT          = pytorch/pytorch@v2.11.0 aten/src/ATen/native/cuda/thread_constants.h:18-25
#               (elementwise: 128 threads x 8 elems per thread)
#   COL         = AISimulate collector @8ae6b658 collector/{vllm,sglang,trtllm}/collect_gdn.py
_C_TMMA = ("triton@v3.6.0:lib/Analysis/Utility.cpp:895-924 supportMMA v3 (M%64, N%16, warps%4) "
           "else MMAv2 (lowering/triton_mma.py)")
_G_SMS = 132
_G_C = 64.0     # chunk size of every chunked delta-rule kernel here
_G_D = 128.0    # head_k_dim == head_v_dim == 128 in every row
# FLOPs of one 64-token chunk of the chunked delta rule for one head (2 per MAC):
#   d^2 terms: W.S (new_v), Q.S (inter-chunk output), K^T.new_v (state update)  -> 3 * 2*C*d*d
#   C^2 terms: Q.K^T, K.K^T, T.K (w), T.V (u), P.new_v (intra output)           -> 5 * 2*C*C*d
_G_FD2 = 2 * _G_C * _G_D * _G_D
_G_FC2 = 2 * _G_C * _G_C * _G_D
_G_FCHUNK = 3 * _G_FD2 + 5 * _G_FC2
# CUDA-core work per chunk: triangular solve ~C^3/3 FMA, state decay d*d, K/Q gate scaling 2*C*d,
# decay matrix C*C (FMA = 2 flops); exp of the C*C decay matrix + C gates on the SFU.
_G_CCCHUNK = 2 * (_G_C ** 3 / 3 + _G_D * _G_D + 2 * _G_C * _G_D + _G_C * _G_C)
_G_SFUCHUNK = _G_C * _G_C + _G_C


def _g_cdiv(a, b):
    return np.ceil(np.asarray(a, float) / b)


def _g_np2(x):
    x = np.maximum(np.asarray(x, float), 1.0)
    return 2.0 ** np.ceil(np.log2(x))


def _g_shapes(d):
    B = d["batch_size"].to_numpy(float)
    L = d["seq_len"].to_numpy(float)
    Hk = d["num_k_heads"].to_numpy(float)
    Hv = d["num_v_heads"].to_numpy(float)
    W = d["d_conv"].to_numpy(float)
    return B, L, Hk, Hv, W, B * L


def _g_ew(idx, name, n, rbytes, wbytes, cite, guessed=0, sfu=0.0, cc=1.0):
    """ATen vectorised elementwise kernel (exp, cast, fill, clamp): 128 thr x 8 elems (PT)."""
    grid = np.maximum(_g_cdiv(n, 1024), 1)
    return launch.frame(idx, name=name, grid=grid, occ=16, u_cc=cc * 1024, u_sfu=sfu * 1024,
                        hbm_bytes=rbytes + wbytes, dep=1, guessed=guessed, cite=cite)


# ------------------------------------------------------------------ causal conv1d (prefill)
def _g_conv_triton(idx, B, L, C, W, cite, l2_extra=1.0):
    """vLLM/SGLang Triton _causal_conv1d_fwd_kernel: one program = BLOCK_M=8 tokens x BLOCK_N=256
    channels of one sequence, num_warps default 4 (128 thr), token loop serial inside the program.
    vLLM grid (sum_b ceil(L_b/8), ceil(C/256)); SGLang grid (B, ceil(maxL/8), ceil(C/256)) - same count."""
    grid = B * _g_cdiv(L, 8) * _g_cdiv(C, 256)
    T = B * L
    elem = 8 * 256
    hbm = T * C * 2 * 2 + B * C * (W - 1) * 2 + C * W * 2
    # prior-token halo re-read per program (W-1 tokens) and state reads hit L2
    l2 = hbm + grid * (W - 1) * 256 * 2 * l2_extra
    # Round 3b: the token loop `for idx_token in range(segment_len)` loads x[token] and stores out[token]
    # in every iteration (vllm@v0.30.0 causal_conv1d.py:422-444, same body at v0.24.0/v0.25.0 and in the
    # sglang copies); Triton's pipeliner only stages loads that feed tl.dot and the store to `o` may
    # alias x, so each token is one dependent global round trip, after the state-index / prior-token
    # loads (:320-338): u_gdep = 2 + min(L, BLOCK_M=8) per program (was dep=3 per launch).
    return launch.frame(idx, name="causal_conv1d_fwd_triton", grid=grid, occ=8,
                        u_cc=elem * (2 * W + 4), u_sfu=elem * 2, hbm_bytes=hbm, l2_bytes=l2,
                        u_gdep=2 + np.minimum(L, 8), guessed=0,
                        cite=cite + "; R3b serial token loop vllm@v0.30.0 causal_conv1d.py:422-444 (u_gdep 2+min(L,8))")


def _g_conv_trt(idx, B, L, C, W, cite, guessed):
    """TRT-LLM causal_conv1d_fwd_kernel: grid (batch, dim), 64 thr if L<=512 else 128; one CTA walks
    one channel's L tokens in chunks of thr*8 with a __syncthreads exchange per chunk."""
    thr = np.where(L <= 512, 64.0, 128.0)
    hbm = B * C * L * 2 * 2 + B * C * (W - 1) * 2 * 2 + C * (W + 1) * 2
    return _trt_conv_cm(idx, B, L, C, W, hbm, cite, guessed)


def _trt_conv_cm(idx, B, L, C, W, hbm, cite, guessed):
    """Round 3, shared by GDN and Mamba2 (same kernel, one structure). TRT-LLM causal_conv1d_fwd_kernel
    (T20/T29 CC:60-220): grid (batch, dim) (:292/:293), 64 thr if L <= 512 else 128 (dispatch);
    vec path iff L % 8 == 0 (:286/:287, batch mode). Per CTA, from code: thread 0 loads the x tail and
    stores conv_states (:138/:139) before it reaches the weight __ldg (:162) and the chunk loop (:167),
    whose first __syncthreads waits for it -> 1 dependent trip, then 1 per chunk of thr*8 tokens (no
    prefetch across chunks): u_gdep = 1 + n_chunks. Per chunk the vec path has 3 __syncthreads
    (:187,:194,:213) + the shuffle exchange; the non-vec path adds the pre-load __syncthreads (:178)
    and the WARP_TRANSPOSE BlockLoad/BlockStore smem rounds: u_chain = n_chunks * (4 | 7).
    smem = (vec ? 0 : BlockLoad/Store temp thr*16) + exchange thr*16 B (traits :30-38); regs not
    compiled (64 guessed) -> occupancy.py."""
    thr = np.where(L <= 512, 64.0, 128.0)
    vec = np.mod(L, 8) == 0
    nch = _g_cdiv(L, thr * 8)
    occ = _m2_occ(thr, 64, np.where(vec, thr * 16, thr * 32))
    return launch.frame(idx, name="causal_conv1d_fwd_cuda", grid=B * C, occ=occ,
                        u_cc=L * (2 * W + 4), u_sfu=L * 2, hbm_bytes=hbm, u_gdep=1 + nch,
                        u_chain=nch * np.where(vec, 4.0, 7.0), graph=1, guessed=guessed,
                        cite=cite + "; R3 per-CTA chain T20 CC:138,162,167-213 (u_gdep 1+nch, u_chain), "
                        "occ occupancy.py (regs 64 guessed)")


def _g_conv_update_triton(idx, B, C, W, cite):
    """_causal_conv1d_update_kernel: grid (batch, ceil(dim/256)), 4 warps; in-place on x."""
    grid = B * _g_cdiv(C, 256)
    hbm = B * C * 2 * 2 + B * C * (W - 1) * 2 * 2 + C * W * 2
    # Round 3: the latency path is per program (u_gdep), not per launch: state-index load (V24
    # causal_conv1d.py:810) -> state columns + x (:856-915, addresses depend on the index) ->
    # debug_barrier, second index load (:916-922) -> state store (:933) -> weight loads issue only
    # after that store in program order (:945-952) -> compute -> out store (:1066): 4 dependent trips.
    return launch.frame(idx, name="causal_conv1d_update_triton", grid=grid, occ=8,
                        u_cc=256 * (2 * W + 4), u_sfu=256 * 2, hbm_bytes=hbm, u_gdep=4,
                        cite=cite + "; R3 chain V24 causal_conv1d.py:810,856-933,945-952,1066 (u_gdep 4)")


def _g_conv_update_trt(idx, B, C, W, cite, guessed):
    """causal_conv1d_update_kernel_sl1: grid (batch, ceil(dim/128)), 128 thr (T CC:545-560,587)."""
    grid = B * _g_cdiv(C, 128)
    hbm = B * C * 2 * 2 + B * C * (W - 1) * 2 * 2 + C * (W + 1) * 2
    return launch.frame(idx, name="causal_conv1d_update_cuda", grid=grid, occ=16,
                        u_cc=128 * (2 * W + 4), u_sfu=128 * 2, hbm_bytes=hbm, dep=2,
                        guessed=guessed, cite=cite)


# ------------------------------------------------------------------ FlashInfer SM90 GDN prefill
def _g_fi_io(B, L, Hk, Hv, state_bytes=4):
    T = B * L
    hbm = T * (2 * Hk + 2 * Hv) * _G_D * 2 + T * Hv * 4 * 2 + B * Hv * _G_D * _G_D * state_bytes * 2
    l2 = hbm + T * 2 * Hk * _G_D * 2 * np.maximum(Hv / Hk - 1, 0)
    return hbm, l2


def _g_fi_fused(idx, B, L, Hk, Hv, name, cite):
    """One CTA per (sequence, v-head), 512 thr (1 load WG + 2 state-MMA WG + 1 aux WG), occ 1,
    walks the sequence in 64-token chunks (FI12/FI13 flat_tile_scheduler.hpp:74-110 IndividualTileScheduler,
    grid.x = num_seqs*num_v_heads; prefill_kernel_delta_rule_sm90.cuh TileShape 64x64x128,
    flat_kernel_tma_warpspecialized_delta_rule.hpp MinBlocksPerMultiprocessor=1;
    FI18 delta_rule_dsl/delta_rule_sm90.py:50 grid (num_seqs*num_sab_heads), :1915 block 512)."""
    nch = _g_cdiv(L, _G_C)
    grid = B * Hv
    hbm, l2 = _g_fi_io(B, L, Hk, Hv)
    # Round 3: per 64-token block the two state-MMA warpgroups run five dependent GEMM batches, each
    # closed by warpgroup_wait<0> (q@kv, s@k, new_v, qk@v, kv update), turn-ordered between the two
    # WGs by OrderedMathBarriers (FI12 flat/hopper/collective/flat_collective_tma_warpspecialized_
    # delta_rule.hpp:905-1006; FI18 delta_rule_dsl/delta_rule_sm90.py:845,867,903,925,972): the state
    # recurrence makes them a chain, u_chain = 5 per block. The inverse/decay CUDA-core work runs in
    # the separate aux warpgroup while the math WGs issue MMAs (hpp:1189-1290): ilp = 2.
    return launch.frame(idx, name=name, grid=grid, occ=1, u_tc_bf16=nch * _G_FCHUNK,
                        u_cc=nch * _G_CCCHUNK, u_sfu=nch * _G_SFUCHUNK, hbm_bytes=hbm, l2_bytes=l2,
                        dep=2, u_chain=5 * nch, ilp=2.0,
                        cite=cite + "; R3 5 wait<0> per block (FI12 hpp:905-1006, FI18 delta_rule_sm90.py:845-972), "
                        "aux WG concurrent (ilp 2)")


def _g_cp_chunk_len(maxL, H, T, B, sms=_G_SMS):
    """FI18 varlen_helper.py:109-170 choose_cp_chunk_len_host (SM90, HBM device, ratio 1/1)."""
    out = np.empty(len(maxL))
    for i, (ml, h, t, b) in enumerate(zip(maxL, H, T, B)):
        ml, h, t, b = int(ml), int(h), int(t), int(b)
        approx = -(-t // 512) * h
        if approx * 2 < sms * 1:
            sq = ml * 64
            c = math.isqrt(sq)
            if c * c < sq:
                c += 1
            out[i] = max(64, -(-c // 64) * 64)
            continue
        target = max(1, sms // h)
        rem_len, rem_seqs = max(0, t - ml), max(0, b - 1)

        def bound(cl):
            m = min(rem_seqs, rem_len)
            return -(-ml // cl) + m + (rem_len - m) // cl
        lo, hi = 1, max(1, -(-ml // 512))
        while lo < hi:
            mid = (lo + hi) // 2
            if bound(mid * 512) <= target:
                hi = mid
            else:
                lo = mid + 1
        out[i] = lo * 512
    return out


def _g_fi18(idx, B, L, Hk, Hv, cite_pre):
    """FI18 chunk_gated_delta_rule SM90: CP pipeline when B*Hv*2 < 132 (gdn_prefill.py:359-365,
    varlen_helper.py:90-106 HBM threshold 1/2), else the fused DSL kernel (one CTA per seq x head)."""
    cp = B * Hv * 2 < _G_SMS
    parts = []
    nc = ~cp
    if nc.any():
        parts.append(_g_fi_fused(idx[nc], B[nc], L[nc], Hk[nc], Hv[nc], "fi18_delta_rule_sm90",
                                 cite_pre + " FI18:delta_rule_dsl/delta_rule_sm90.py:50,1915"))
    if cp.any():
        i = idx[cp]; b, l, hk, hv = B[cp], L[cp], Hk[cp], Hv[cp]
        T = b * l
        Ccp = _g_cp_chunk_len(l, hv, T, b)
        ncp = _g_cdiv(l, Ccp)                 # CP chunks per sequence
        nblk = _g_cdiv(l, 64)                 # 64-token blocks per sequence
        bpc = Ccp / 64                        # blocks per CP chunk
        F = "FI18:delta_rule_dsl/delta_rule_cp_sm90.py"
        st = hv * _G_D * _G_D * 4
        # 1. T precompute: grid (H*ceil(maxL/64), B), 128 thr; K.K^T + (I+A)^-1 per 64-block
        parts.append(launch.frame(i, name="cp_t_precompute", grid=hv * nblk * b, occ=4,
                                  u_tc_bf16=_G_FC2 + 2 * 64 ** 3 / 3, u_cc=2 * 64 ** 3 / 3 / 4,
                                  u_sfu=64 * 64,
                                  hbm_bytes=T * hk * _G_D * 2 + T * hv * 4 + T * hv * 64 * 4,
                                  l2_bytes=T * hv * _G_D * 2 + T * hv * 4 + T * hv * 64 * 4,
                                  guessed=1, cite=F + ":279-281 grid (H*max_t_blocks, B), block 128"))
        # 2. MN precompute: grid (H*nCP, B), 384 thr; per 64-block W,U + transfer M and local state N
        f_blk = 2 * _G_FC2 + 2 * (2 * _G_D * _G_D * 64) + 2 * (2 * _G_D ** 3)
        parts.append(launch.frame(i, name="cp_mn_precompute", grid=hv * ncp * b, occ=1,
                                  u_tc_bf16=bpc * f_blk, u_sfu=bpc * 64,
                                  hbm_bytes=T * (hk + hv) * _G_D * 2 + T * hv * 64 * 4 + T * hv * 4
                                  + b * ncp * st * 2,
                                  guessed=1, cite=F + ":1315-1317 grid (H*max_cp_chunks, B), block 384"))
        # 3. fixup: serial over CP chunks, state <- M.state + N; row_ctas by head count (:2731-2737)
        rows = np.where(hv <= 8, 32.0, np.where(hv <= 16, 16.0, 2.0))
        simt = hv <= 16
        f_fix = ncp * 2 * _G_D ** 3 / rows
        parts.append(launch.frame(i, name="cp_fixup", grid=b * hv * rows, occ=np.where(simt, 8, 2),
                                  u_tc_tf32=np.where(simt, 0, f_fix), u_cc=np.where(simt, f_fix, 0),
                                  hbm_bytes=b * ncp * st * 3 + b * st * 2, dep=ncp,
                                  guessed=1, cite=F + ":2132,2502,2614-2620,2731-2737 grid B*H*row_ctas"))
        # 4. prefill from fixed state: grid (H*nCP, B), 512 thr; chunked algorithm minus K.K^T/inverse
        hbm, l2 = _g_fi_io(b, l, hk, hv)
        parts.append(launch.frame(i, name="cp_prefill", grid=hv * ncp * b, occ=1,
                                  u_tc_bf16=bpc * (_G_FCHUNK - _G_FC2), u_cc=bpc * (_G_CCCHUNK - 2 * 64 ** 3 / 3),
                                  u_sfu=bpc * _G_SFUCHUNK,
                                  hbm_bytes=hbm + T * hv * 64 * 4 + b * ncp * st,
                                  l2_bytes=l2 + T * hv * 64 * 4 + b * ncp * st, dep=2,
                                  guessed=1, cite=F + ":3595-3596 grid (H*max_cp_chunks, B), block 512"))
    return pd.concat(parts, ignore_index=True)


# ------------------------------------------------------------------ FLA Triton chunked chain
def _g_fla_chain(idx, B, L, Hk, Hv, ver):
    """FLA chunk_gated_delta_rule forward. ver 's14' = SGLang 0.5.14 (packed varlen, fused kkt+solve,
    l2norm in kernel, indexed initial state); 'rc20' = TRT-LLM rc20 (batched, classic kkt/solve_tril,
    no l2norm, no initial state). BV of fwd_h / chunk_o autotuned in rc20 -> two alts."""
    T = B * L
    nch = _g_cdiv(L, 64)
    NT = B * nch
    r = Hv / Hk
    D = _G_D
    out = []
    if ver == "s14":
        S = "S14:python/sglang/srt/layers/attention/fla/"
        for nm in ("q", "k"):   # chunk.py:107-109 l2norm_fwd(q), l2norm_fwd(k); l2norm.py:90-109 BT=16, 8 warps
            out.append(launch.frame(idx, name="l2norm_" + nm, grid=_g_cdiv(T * Hk, 16), occ=8,
                                    u_cc=16 * D * 4, u_sfu=16, hbm_bytes=T * Hk * D * 2 * 2,
                                    cite=S + "l2norm.py:90-109 grid ceil(T*H/16), 8 warps"))
        out.append(launch.frame(idx, name="chunk_local_cumsum", grid=NT * Hv, occ=8, u_cc=64 * 2,
                                hbm_bytes=T * Hv * 4 * 2, dep=1, cite=S + "cumsum.py:176-197 grid (NT, B*H), 8 warps"))
        out.append(_g_ew(idx, "zeros_A", T * Hv * 64, 0, T * Hv * 64 * 2, S + "chunk_fwd.py:395 torch.zeros A"))
        # Round 1: every dot is a 16 x 16 sub-chunk tile (BC=16) -> MMAv2 (M % 64 != 0,
        # lowering/triton_mma.py); the forward substitution is 4 register-resident loops of
        # 14 steps, each two dependent tl.sum reductions (chunk_fwd.py:240-259) -> 112 serial
        # rounds; the block merge is 8 dependent tf32 16x16x16 dots (2 k8 steps each, :270-302).
        out.append(launch.frame(idx, name="kkt_solve_fused", grid=NT * Hv, occ=4,
                                u_tc_bf16=10 * 2 * 16 * 16 * D, u_tc_tf32=12 * 2 * 16 ** 3,
                                u_cc=4 * 16 * 16 * 16 * 2, u_sfu=64 * 64, mma_v2=1.0,
                                u_chain=4 * 14 * 2 + 8 * 2,
                                hbm_bytes=T * Hk * D * 2 + T * Hv * 4 * 2 + T * Hv * 64 * 2,
                                l2_bytes=T * Hv * D * 2 + T * Hv * 4 * 2 + T * Hv * 64 * 2, dep=2,
                                guessed=1, cite=S + "chunk_fwd.py:30-40 autotune BK{32,64} x warps{1,2,4}, :396 grid (NT, B*H); "
                                "forward substitution :240-259; merge :270-302; " + _C_TMMA))
        bvs = [(32, 64, 0)]
        h_cite = S + "chunk_delta_h.py:24-26,43-47 BV=32, 4 warps, 2 stages; :328-331 grid (cdiv(V,BV), N*H)"
        o_cite = S + "chunk_o.py:138-172 BT=min(64,max(16,np2(T))), BK=128, BV=64, 4 warps; o=zeros_like"
        T_for_bt = T
        state_rw = B * Hv * D * D * 4 * 2   # indexed initial state read + in-place final write
    else:
        S = "T20:tensorrt_llm/_torch/modules/fla/"
        out.append(launch.frame(idx, name="chunk_local_cumsum", grid=NT * Hv, occ=8, u_cc=64 * 2,
                                hbm_bytes=T * Hv * (2 + 4), dep=1, cite=S + "cumsum.py:176-195 grid (NT, B*H), 8 warps"))
        out.append(launch.frame(idx, name="chunk_scaled_dot_kkt", grid=NT * Hv, occ=2,
                                u_tc_bf16=_G_FC2, u_cc=64 * 64 * 2, u_sfu=64 * 64,
                                hbm_bytes=T * Hk * D * 2 + T * Hv * (2 + 4) + T * Hv * 64 * 4,
                                l2_bytes=T * Hv * D * 2 + T * Hv * (2 + 4) + T * Hv * 64 * 4,
                                cite=S + "chunk_scaled_dot_kkt.py:122-141 A fp32, grid (NT, B*H), 8 warps"))
        # Round 1: the 15-step forward substitution (solve_tril.py:59-61) is 1 warp at occ 16, so the
        # per-step loads of 16 resident CTAs overlap; the evaluator multiplies u_gdep by resident
        # CTAs, so it stays a per-launch chain (dep=16) as in the breadth pass.
        out.append(launch.frame(idx, name="solve_tril_16x16", grid=B * _g_cdiv(L, 16) * Hv, occ=16,
                                u_cc=2 * 16 ** 3 / 3, hbm_bytes=T * Hv * 16 * 4 * 2, dep=16,
                                cite=S + "solve_tril.py:25-61,384-403 grid (cdiv(T,16), B*H), 1 warp"))
        out.append(launch.frame(idx, name="merge_16x16_to_64x64", grid=NT * Hv, occ=8,
                                u_tc_tf32=12 * 2 * 16 ** 3, mma_v2=1.0, u_chain=8 * 2,
                                hbm_bytes=T * Hv * 64 * 4 + T * Hv * 16 * 4 + T * Hv * 64 * 2,
                                cite=S + "solve_tril.py:408-424 grid (cdiv(T,64), B*H), 4 warps"))
        bvs = [(32, 64, 0), (64, 128, 1)]
        h_cite = S + "chunk_delta_h.py:26-33 autotune BV{32,64} (key H,K,V,BT: first shape wins), :289 grid (cdiv(V,BV), N*H)"
        o_cite = S + "chunk_o.py:20-33 autotune BK,BV{64,128}; :136 BT=min(64,max(16,np2(T)))"
        T_for_bt = L
        state_rw = 0.0
    # recompute_w_u: u = A.(v*beta), w = A.(k*beta*exp(g))
    out.append(launch.frame(idx, name="recompute_w_u", grid=NT * Hv, occ=4, u_tc_bf16=2 * _G_FC2,
                            u_cc=64 * D * 2 * 2, u_sfu=64,
                            hbm_bytes=T * Hv * 64 * 2 + T * Hk * D * 2 + T * Hv * D * 2 + T * Hv * 8
                            + T * Hv * D * 2 * 2,
                            l2_bytes=T * Hv * 64 * 2 + T * Hv * D * 2 * 2 + T * Hv * 8 + T * Hv * D * 2 * 2,
                            cite=S + "wy_fast.py:122-151 BK=BV=64, grid (NT, B*H), 4 warps, 3 stages"))
    bt_o = np.minimum(64, np.maximum(16, _g_np2(T_for_bt)))
    NT_o = B * _g_cdiv(L, bt_o)
    common = pd.concat(out, ignore_index=True)
    out = []
    for BVh, BVo, alt in bvs:
        c = common.copy()
        c["alt"] = alt   # launches before fwd_h run in every alternative
        out.append(c)
        nvb = D / BVh
        h_bytes = NT * Hv * D * D * 2
        # Round 1: dots are 64 x BV (M=64, N=BV in {32,64}, 4 warps) -> MMAv3. The state h is a
        # chunk recurrence carried in registers (chunk_delta_h.py:144-272 @S14, :127-218 @T20):
        # per chunk, wait on W.h, v_new -> smem as the next dot's operand, wait on K^T.v_new,
        # h -> bf16 smem operand for the next chunk = 4 serial rounds per chunk.
        out.append(launch.frame(idx, alt=alt, name="chunk_fwd_h", grid=nvb * B * Hv, occ=4,
                                u_tc_bf16=nch * 4 * 64 * D * BVh, u_cc=nch * (D * BVh * 2 + 64 * BVh * 2),
                                u_sfu=nch * 64, u_chain=4 * nch,
                                hbm_bytes=T * Hk * D * 2 + T * Hv * D * 2 * 3 + T * Hv * 4 + h_bytes + state_rw,
                                l2_bytes=nvb * (T * Hv * D * 2 * 2 + T * Hv * 4) + T * Hv * D * 2 * 2 + h_bytes + state_rw,
                                guessed=int(ver != "s14"), cite=h_cite))
        if ver == "s14":
            out.append(_g_ew(idx, "zeros_o", T * Hv * D, 0, T * Hv * D * 2, S + "chunk_o.py:146 torch.zeros_like(v)"))
        nvo = D / BVo
        out.append(launch.frame(idx, alt=alt, name="chunk_fwd_o", grid=nvo * NT_o * Hv, occ=4,
                                mma_v2=np.where(bt_o % 64 == 0, 0.0, 1.0),   # BT < 64 -> M % 64 != 0
                                u_tc_bf16=2 * bt_o * D * BVo + 2 * bt_o * bt_o * D + 2 * bt_o * bt_o * BVo,
                                u_cc=bt_o * bt_o * 4, u_sfu=bt_o * bt_o,
                                hbm_bytes=T * Hk * D * 2 * 2 + T * Hv * D * 2 * 2 + T * Hv * 4 + NT * Hv * D * D * 2,
                                l2_bytes=nvo * T * Hv * D * 2 * 2 + T * Hv * D * 2 * 2 + T * Hv * 4 + NT * Hv * D * D * 2,
                                guessed=int(ver != "s14"), cite=o_cite))
    return pd.concat(out, ignore_index=True)


# ------------------------------------------------------------------ recurrent decode kernels
def _g_packed_decode(idx, B, Hk, Hv, cite):
    """fused_recurrent_gated_delta_rule_packed_decode: BK=128, BV=min(np2(V),32)=32, num_warps=1,
    num_stages=3, grid (V/BV, B*HV). fp32 state tile BV x K = 16 KiB in registers per 32-thread CTA."""
    D = _G_D
    grid = (D / 32) * B * Hv
    hbm = B * Hv * D * D * 4 * 2 + B * (2 * Hk + Hv) * D * 2 + B * Hv * D * 2 + B * Hv * 2 * 2
    l2 = hbm + grid * 2 * D * 2   # each V-block re-reads its q,k head
    return launch.frame(idx, name="fused_recurrent_packed_decode", grid=grid, occ=8,
                        u_cc=32 * D * 8 + 2 * D * 4, u_sfu=6, hbm_bytes=hbm, l2_bytes=l2, dep=3,
                        guessed=0, cite=cite)


def _g_recurrent_rc20(idx, B, Hk, Hv):
    """T20 fla/fused_recurrent.py:134-170 fused_recurrent_gated_delta_rule_fwd: BK=128, BV=min(np2(V),8)=8,
    1 warp, grid (NK=1, NV=16, N*HV); state read bf16 (collector), final_state written fp32 (:143)."""
    D = _G_D
    grid = (D / 8) * B * Hv
    hbm = B * Hv * D * D * (2 + 4) + B * (2 * Hk + Hv) * D * 2 + B * Hv * D * 2 + B * Hv * 2 * 2
    l2 = hbm + grid * 2 * D * 2
    return launch.frame(idx, name="fused_recurrent_fwd", grid=grid, occ=16,
                        u_cc=8 * D * 8, u_sfu=2, hbm_bytes=hbm, l2_bytes=l2, dep=2,
                        cite="T20:tensorrt_llm/_torch/modules/fla/fused_recurrent.py:134-170 grid (1, V/8, N*HV), 1 warp")


def _g_fi_decode_bf16(idx, B, Hk, Hv):
    """FI18 gdn_kernels/gdn_decode_bf16_state.py gated_delta_rule (T=1): wide_vec t1 kernel when
    B*HV >= 512 (tile_v 64) / >= 1024 (tile_v 128) (:2785-2791, :2911-2935), else the MTP ILP4 kernel
    with tile_v 16 when B*HV <= 128, else the largest of {128,64,32} giving >= 4*SMs CTAs (:2860-2900).
    128 threads per CTA; grid = B*HV*(128/tile_v); bf16 state read+write in place."""
    D = _G_D
    wu = B * Hv
    tv = np.where(wu >= 1024, 128.0, np.where(wu >= 512, 64.0, np.nan))
    mtp_tv = np.where(wu <= 128, 16.0,
                      np.where(wu * 1 >= 4 * _G_SMS, 128.0, np.where(wu * 2 >= 4 * _G_SMS, 64.0, 32.0)))
    tv = np.where(np.isnan(tv), mtp_tv, tv)
    grid = wu * (D / tv)
    hbm = wu * D * D * 2 * 2 + B * (2 * Hk + Hv) * D * 2 + wu * D * 2 + wu * 2 * 2
    l2 = hbm + grid * 2 * D * 2
    return launch.frame(idx, name="fi_gdn_decode_bf16_state", grid=grid, occ=np.where(tv == 16, 8, 4),
                        u_cc=tv * D * 8 + 2 * D * 4, u_sfu=6, hbm_bytes=hbm, l2_bytes=l2, dep=2,
                        guessed=1, cite="FI18:flashinfer/gdn_kernels/gdn_decode_bf16_state.py:100-113,2785-2935")


def _g_fused_qkvzba_conv_update(idx, B, Hk, Hv, W):
    """S21 kernels/ops/attention/triton_gdn_fused_proj.py:612-662: unpack QKVZ/BA + indexed conv update,
    grid (batch, ceil(qkv_dim/256)), 8 warps."""
    D = _G_D
    C = (2 * Hk + Hv) * D
    grid = B * _g_cdiv(C, 256)
    hbm = B * (C + Hv * D) * 2 + B * Hv * 2 * 2 + B * C * (W - 1) * 2 * 2 + C * W * 2 \
        + B * C * 2 + B * Hv * D * 2 + B * Hv * 2 * 2
    # Round 3: num_warps=8 (:661) -> 256 threads, thread limit 2048/256 = 8 CTAs/SM (registers not
    # compiled: one element per thread, so the thread limit binds unless > 32 regs; occ stays guessed).
    # Per-program chain (no noalias on Triton pointers, so loads stay behind earlier stores): x and
    # state-slot index (:402,408) -> state taps (:427, address from the slot) -> mixed_qkv store
    # (:456) -> shifted-state reload (:464) -> state stores (:469,474) -> z load (:482) -> z store
    # (:489) -> b/a loads (:492,497) -> stores (:504-505): 4 dependent trips.
    return launch.frame(idx, name="fused_qkvzba_conv1d_update", grid=grid, occ=8,
                        u_cc=256 * (2 * W + 4), u_sfu=256 * 2, hbm_bytes=hbm, u_gdep=4, guessed=1,
                        cite="S21:python/sglang/kernels/ops/attention/triton_gdn_fused_proj.py:612-662; R3 "
                        "num_warps=8 :661 -> occ 8 (thread limit; regs guessed), chain :402-505 (u_gdep 4)")


# ------------------------------------------------------------------ table entry
def gdn(df):
    parts = []
    col = df["collection"].to_numpy()
    ks = df["kernel_source"].to_numpy()
    B, L, Hk, Hv, W, T = _g_shapes(df)
    D = _G_D
    Cqkv = (2 * Hk + Hv) * D
    Ck = Hk * D
    fw = np.array([c.split("/")[0] for c in col])
    ver = np.array([c.split("/")[1] for c in col])

    def sel(m):
        i = np.nonzero(m)[0]
        return i, B[i], L[i], Hk[i], Hv[i], W[i]

    # ---- causal_conv1d_fn
    m = (ks == "causal_conv1d_fn") & (fw == "vllm")
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        parts.append(_g_conv_triton(i, b, l, (2 * hk + hv) * D, w,
                                    "V24:vllm/model_executor/layers/mamba/ops/causal_conv1d.py:576,651-655,739-743 "
                                    "BLOCK_M=8 BLOCK_N=256 num_stages=2; COL vllm:collect_gdn.py:203-262 packed QKV, metadata path"))
    m = (ks == "causal_conv1d_fn") & (fw == "sglang")
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        parts.append(_g_conv_triton(i, b, l, (2 * hk + hv) * D, w,
                                    "S14:python/sglang/srt/layers/attention/mamba/causal_conv1d.py:74-88 Triton when "
                                    "x.stride(-1)!=1 and seq_lens_cpu; causal_conv1d_triton.py:506-554 grid (B, ceil(maxL/8), "
                                    "ceil(dim/256)), BLOCK_M=8 BLOCK_N=256"))
    m = (ks == "causal_conv1d_fn") & (fw == "trtllm")
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        g = (ver[i] == "1.3.0rc29").astype(int)
        parts.append(_g_conv_trt(i, b, l, hk * D, w,
                                 "T20:cpp/tensorrt_llm/kernels/causalConv1d/causalConv1d.cu:280-306,313-333 grid (batch, dim), "
                                 "64/128 thr; COL trtllm:collect_gdn.py:154-213 key channels only, (B,C,L) layout", g))
    # ---- causal_conv1d_update
    m = (ks == "causal_conv1d_update") & (fw != "trtllm")
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        parts.append(_g_conv_update_triton(i, b, (2 * hk + hv) * D, w,
                                           "V24:vllm/model_executor/layers/mamba/ops/causal_conv1d.py:1187-1236 grid (batch, "
                                           "cdiv(dim,256)); S14 causal_conv1d_triton.py same kernel family"))
    m = (ks == "causal_conv1d_update") & (fw == "trtllm")
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        g = (ver[i] == "1.3.0rc29").astype(int)
        parts.append(_g_conv_update_trt(i, b, hk * D, w,
                                        "T20:cpp/tensorrt_llm/kernels/causalConv1d/causalConv1d.cu:545-560,587; COL key "
                                        "channels only (data: rc20/rc29 flat in num_v_heads)", g))
    m = ks == "fused_qkvzba_causal_conv1d_update_contiguous"
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        parts.append(_g_fused_qkvzba_conv_update(i, b, hk, hv, w))
    # ---- prefill scans
    m = (ks == "chunk_gated_delta_rule_flashinfer") & (fw == "vllm")
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        v = ver[i]
        c = "V24:vllm/model_executor/layers/mamba/gdn/qwen_gdn_linear_attn.py:251-289 fi_chunk_gated_delta_rule"
        parts.append(_g_ew(i, "exp_g", b * l * hv, b * l * hv * 4, b * l * hv * 4, c + " torch.exp(g)", sfu=1))
        parts.append(_g_ew(i, "cu_seqlens_to_int64", b + 1, (b + 1) * 4, (b + 1) * 8,
                           "FI12:flashinfer/gdn_prefill.py:340 / V30 qwen_gdn_linear_attn.py:218-219 .to(int64)"))
        old = v != "0.30.0"
        if old.any():
            parts.append(_g_fi_fused(i[old], b[old], l[old], hk[old], hv[old], "fi_delta_rule_sm90_cutlass",
                                     "FI12/FI13:include/flashinfer/flat/hopper/kernel/flat_tile_scheduler.hpp:74-110, "
                                     "flat/prefill/prefill_kernel_delta_rule_sm90.cuh TileShape<64,64,128> Cooperative"))
        if (~old).any():
            parts.append(_g_fi18(i[~old], b[~old], l[~old], hk[~old], hv[~old], "V30 -> FI18 gdn_prefill.py:355-365"))
    m = ks == "flashinfer_chunk_gated_delta_rule"   # SGLang 0.5.21 FlashInferGDNKernel.extend
    if m.any():
        # Round 2: the collector (aisim@5c0f54a55b collect_gdn.py:366-394) precomputes cu_seqlens.to(int64),
        # state_indices.to(int64) and the fp32 state gather OUTSIDE run_gdn_scan (:373-376); g and beta are
        # already fp32 (:298-301) and the state pool is fp32 (:282-289), so .to(float32) is a no-op. Timed:
        # qkv_prepare (l2norm q,k), exp(g), FI18 chunk, index_copy_ of the output state.
        i, b, l, hk, hv, w = sel(m)
        t = b * l
        c = "S21:python/sglang/srt/layers/attention/linear/kernels/gdn_flashinfer.py:465-577"
        cc = _AISIM + "5c0f54a55b:python/aisimulate/collector/sglang/collect_gdn.py"
        for nm in ("q", "k"):
            parts.append(_g_l2norm(i, t, hk, nm, cc + ":379 qkv_prepare = gdn_prefill_qkv_prepare_fwd -> l2norm_fwd"))
        parts.append(_g_ew(i, "exp_g", t * hv, t * hv * 4, t * hv * 4, cc + ":384 torch.exp(g fp32)", sfu=1))
        parts.append(_g_fi18(i, b, l, hk, hv, c + "; " + cc + ":380-392"))
        parts.append(_g_ew(i, "state_index_copy", b * hv * D * D, b * hv * D * D * 4, b * hv * D * D * 4,
                           cc + ":393 recurrent_state.index_copy_(0, rows, out_state) (fp32 -> fp32, no cast)"))
    m = (ks == "chunk_gated_delta_rule_flashinfer") & (fw == "trtllm")
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        t = b * l
        # Round 2: collector aisim@3c6b058f2f trtllm/collect_gdn.py:274-375 calls gdn_mixer.chunk_gated_delta_rule
        # (:785-814) -> fla/flashinfer_chunk.py (T29 gdn_mixer.py:68-84) with separate contiguous q/k/v (so the
        # :98-100 .contiguous() are no-ops), fp32 g (:289), bf16 beta, bf16 state, no l2norm (default False).
        c = ("T29:tensorrt_llm/_torch/modules/fla/flashinfer_chunk.py chunk_gated_delta_rule; "
             + _AISIM + "3c6b058f2f:python/aisimulate/collector/trtllm/collect_gdn.py:274-375")
        parts.append(_g_ew(i, "exp_g", t * hv, t * hv * 4, t * hv * 4, c + " flashinfer_chunk.py:106", sfu=1))
        parts.append(_g_ew(i, "beta_bf16_to_fp32", t * hv, t * hv * 2, t * hv * 4,
                           "T29:tensorrt_llm/_torch/modules/fla/flashinfer_chunk.py:110 beta.squeeze(0).to(float32) "
                           "(collector beta bf16: input_pool dtype, collect_gdn.py:276-288)"))
        parts.append(_g_tri(i, "gather_cast_vk_to_fp32", b * hv * D * D, 2, 4, c + " fused_state_io.py"))
        parts.append(_g_fi18(i, b, l, hk, hv, c + " flashinfer_chunk.py:170"))
        parts.append(_g_tri(i, "cast_scatter_fp32_vk_to_vk", b * hv * D * D, 4, 2, c + " flashinfer_chunk.py:219 fused_state_io.py"))
    m = (ks == "chunk_gated_delta_rule") & (fw == "sglang")
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        parts.append(_g_fla_chain(i, b, l, hk, hv, "s14"))
    m = (ks == "chunk_gated_delta_rule") & (fw == "trtllm")
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        parts.append(_g_fla_chain(i, b, l, hk, hv, "rc20"))
    # ---- decode recurrences
    m = ks == "fused_recurrent_gated_delta_rule_packed_decode"
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        parts.append(_g_packed_decode(i, b, hk, hv,
                                      "V24:vllm/model_executor/layers/fla/ops/fused_recurrent.py:432-450 BV=32, 1 warp, "
                                      "grid (NV, B*HV); S14/S21 fla/fused_recurrent.py:361-374 identical"))
    m = ks == "fused_recurrent_gated_delta_rule"
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        parts.append(_g_recurrent_rc20(i, b, hk, hv))
    m = ks == "fused_sigmoid_gating_delta_rule_update_flashinfer"
    if m.any():
        i, b, l, hk, hv, w = sel(m)
        parts.append(_g_fi_decode_bf16(i, b, hk, hv))
    out = pd.concat(parts, ignore_index=True)
    # Round 3: protocol L2 residency; unique working sets of the single-kernel decode/update calls
    # from the collectors' allocations (vLLM aisim@cbaf51b64f collect_gdn.py:466-478 state pool B+1,
    # :525-541; SGLang aisim@5c0f54a55b :661-708; in-place state counted once), others generic.
    ws = np.full(len(df), np.nan)
    Vd = Hv * D
    m = (ks == "causal_conv1d_update") & (fw != "trtllm")
    ws[m] = (B * Cqkv * 2 + (B + 1) * (W - 1) * Cqkv * 2 + Cqkv * W * 2)[m]
    m = ks == "fused_qkvzba_causal_conv1d_update_contiguous"
    ws[m] = (B * (Cqkv + Vd) * 2 + B * 2 * Hv * 2 + B * Cqkv * (W - 1) * 2 + Cqkv * W * 2
             + B * Cqkv * 2 + B * Vd * 2 + B * Hv * 2 * 2)[m]
    m = ks == "fused_recurrent_gated_delta_rule_packed_decode"
    ws[m] = ((B + 1) * Hv * D * D * 4 + B * Cqkv * 2 + B * Vd * 2 + B * Hv * 2 * 2)[m]
    m = (ks == "causal_conv1d_update") & (fw == "trtllm")
    ws[m] = (B * Ck * 2 + B * Ck * (W - 1) * 2 + Ck * (W + 1) * 2)[m]
    m = ks == "fused_sigmoid_gating_delta_rule_update_flashinfer"
    ws[m] = (B * Hv * D * D * 2 + B * (2 * Hk + Hv) * D * 2 + B * Vd * 2)[m]
    out = _warm_l2(out, len(df), ws)
    return _r2(out, df, _R2_GDN)


_V30_COL = _AISIM + "ee219cc60e:python/aisimulate/collector/vllm/collect_gdn.py"
_S21_COL = _AISIM + "5c0f54a55b:python/aisimulate/collector/sglang/collect_gdn.py"
_T29_COL = _AISIM + "3c6b058f2f:python/aisimulate/collector/trtllm/collect_gdn.py"
_R2_GDN = [
    # vLLM 0.24.0: collection_meta collector_ref 'unknown', collector_hash not reproduced at any public commit
    ("vllm/0.24.0", None, "UNVERIFIABLE collector (meta ref 'unknown', hash not reproduced); closest merged state "
     + _AIC + "9b71d8d12:collector/vllm/collect_gdn.py; kernels checked at vllm@v0.24.0 / flashinfer@v0.6.12", 1),
    ("vllm/0.25.0", None, "COL " + _AISIM + "cbaf51b64f:python/aisimulate/collector/vllm/collect_gdn.py:266,388,490,579 "
     "(benchmark sites); engine vllm@v0.25.0 (runtime vllm@dd10e03f95, v0.25.0rc3+1)", 0),
    ("vllm/0.30.0", "causal_conv1d_fn", "COL " + _V30_COL + ":265 ; " + _PDL_V30
     + " (vllm@v0.30.0:vllm/model_executor/layers/mamba/ops/causal_conv1d.py:62-87,757)", 1),
    ("vllm/0.30.0", "causal_conv1d_update", "COL " + _V30_COL + ":492 ; " + _PDL_V30
     + " (vllm@v0.30.0:vllm/model_executor/layers/mamba/ops/causal_conv1d.py:1275)", 1),
    ("vllm/0.30.0", "chunk_gated_delta_rule_flashinfer", "COL " + _V30_COL + ":390", 0),
    ("vllm/0.30.0", "fused_recurrent_gated_delta_rule_packed_decode", "COL " + _V30_COL + ":581", 0),
    # SGLang 0.5.14: collector_ref 5a1834df28 absent from public refs, hash not reproduced
    ("sglang/0.5.14", None, "UNVERIFIABLE collector (ref 5a1834df28 not public, collector_hash not reproduced)", 1),
    ("sglang/0.5.14", "causal_conv1d_update", "S14 kernel is sglang@v0.5.14:python/sglang/srt/layers/attention/mamba/"
     "causal_conv1d_triton.py:575,991-1092 (_causal_conv1d_update_kernel, grid (batch, cdiv(dim,BLOCK_N)))", 1),
    ("sglang/0.5.21", "causal_conv1d_fn", "COL " + _S21_COL + ":317-343 (seq_lens_cpu passed, x=mixed_qkv.T); "
     "dispatch sglang@v0.5.21:python/sglang/srt/layers/attention/mamba/causal_conv1d.py:84-101 Triton when "
     "x.stride(-1)!=1 and seq_lens_cpu", 0),
    ("sglang/0.5.21", "fused_recurrent_gated_delta_rule_packed_decode", "COL " + _S21_COL + ":772-799", 0),
    ("sglang/0.5.21", "fused_qkvzba_causal_conv1d_update_contiguous", "call form COL " + _S21_COL
     + ":700-760 fused_conv lane (gdn_backend.py:668-760 in place); only occupancy guessed", 0),
    ("trtllm/1.3.0rc20", None, "COL " + _AIC + "dec5f4cd2:collector/trtllm/collect_gdn.py; " + _GRAPH_FAIL, 1),
    ("trtllm/1.3.0rc29", "causal_conv1d_fn", "call form COL " + _T29_COL + ":158,296-327 (key channels, (B,C,L)); "
     + _GRAPH_FAIL, 1),
    ("trtllm/1.3.0rc29", "causal_conv1d_update", "call form COL " + _T29_COL + ":158,551-571 (repeat_n=1 graph lane); " + _GRAPH_FAIL, 1),
    ("trtllm/1.3.0rc29", "chunk_gated_delta_rule_flashinfer", _GRAPH_FAIL, 1),
    ("trtllm/1.3.0rc29", "fused_sigmoid_gating_delta_rule_update_flashinfer", "call form COL " + _T29_COL
     + ":392-466 _bench_serving_decode_entry; " + _GRAPH_FAIL, 1),
]


def _g_l2norm(i, t, h, nm, cite):
    """FLA l2norm_fwd (D<=512 branch): grid ceil(rows/16), BT=16, 8 warps; one rsqrt per row."""
    return launch.frame(i, name="l2norm_" + nm, grid=_g_cdiv(t * h, 16), occ=8, u_cc=16 * _G_D * 4, u_sfu=16,
                        hbm_bytes=t * h * _G_D * 2 * 2, guessed=1, cite=cite)


def _g_tri(i, name, n, rb, wb, cite):
    """Small Triton gather/scatter + cast over the state (block size not read: guessed 1024 elems/CTA)."""
    return launch.frame(i, name=name, grid=np.maximum(_g_cdiv(n, 1024), 1), occ=8, u_cc=1024,
                        hbm_bytes=n * (rb + wb), dep=2, guessed=1, cite=cite)


# ================================================================================================
# Mamba2: linear_attention/mamba2
# ================================================================================================
# Mamba2 (TRT-LLM PyTorch backend) lowering: linear_attention/mamba2 table, H200.
#
# Citations (see _linear_mamba2.md for the full trail):
#   T20 = NVIDIA/TensorRT-LLM@v1.3.0rc20, T29 = @v1.3.0rc29
#   CC  = cpp/tensorrt_llm/kernels/causalConv1d/causalConv1d.cu
#   SSD = tensorrt_llm/_torch/modules/mamba/ssd_*.py
#   FI  = flashinfer-ai/flashinfer@v0.6.18 include/flashinfer/mamba/kernel_selective_state_update_stp.cuh
#   COL = AISimulate collector/trtllm/collect_mamba2.py (benchmark_with_power, CUDA graph, repeat_n=1)
_M2_HERE = _LOWERING_DIR


def _m2_occ(threads, regs, smem):
    if _M2_HERE not in sys.path:
        sys.path.insert(0, _M2_HERE)
    import occupancy  # noqa: E402
    r = occupancy.max_active_blocks_per_sm(np.asarray(threads), np.asarray(regs), dynamic_smem=np.asarray(smem))
    return np.maximum(np.asarray(r["blocks"], float), 1.0)


def _m2_cdiv(a, b):
    return -(-np.asarray(a) // b)


def _m2_shapes(d):
    B = d["batch_size"].to_numpy(float)
    L = d["seq_len"].to_numpy(float)
    H = d["nheads"].to_numpy(float)
    P = d["head_dim"].to_numpy(float)
    N = d["d_state"].to_numpy(float)
    G = d["n_groups"].to_numpy(float)
    Q = d["chunk_size"].to_numpy(float)
    W = d["d_conv"].to_numpy(float)
    dim = H * P + 2 * G * N  # conv_dim, COL: d_inner + 2*n_groups*d_state
    return B, L, H, P, N, G, Q, W, dim


# ------------------------------------------------------------------ causal conv1d (prefill)
def _m2_conv_channel_major(d, idx, ver):
    """causal_conv1d_fwd_kernel, channel-major batch mode (rc20 collector: x (B, dim, L) contiguous,
    bias, conv_states, no cache indices / has_initial_state; aic@dec5f4cd2 collect_mamba2.py:197,312-323).
    Round 3: one shared structure with the GDN TRT conv (_trt_conv_cm)."""
    B, L, H, P, N, G, Q, W, dim = _m2_shapes(d)
    cite = ("T20:CC:292,317-332" if ver == "rc20" else "T29:CC:293,314-335") + " grid(batch,dim), 64/128 thr"
    hbm = B * dim * L * 2 * 2 + B * dim * (W - 1) * 2 * 2 + dim * (W + 1) * 2
    return _trt_conv_cm(idx, B, L, dim, W, hbm, cite, 0)


# Round 3d: per element-token issue count of causal_conv1d_channellast_fwd_kernel (TensorRT-LLM@v1.3.0rc29
# cpp/tensorrt_llm/kernels/causalConv1d/causalConv1d.cu), vectorised kE = 8, width 4, SiLU mode 1 (the default,
# :402-406): bf16->f32 unpack 1 (:743-748), bias + 4 FFMA (:752-760), __expf = FMUL + MUFU.EX2 (1 + MUFU),
# 1 + e FADD 1, __frcp_rn "expands to ~10 instructions" (:404-406: MUFU.RCP + 9), v * r FMUL 1 (:427), f32->bf16
# pack 0.5 (:765-768, two lanes per F2FP), sliding-window carry 3 MOV per kU = 4 tokens = 0.75 (:772-780; the
# token loop is not unrolled, nfull is a runtime bound) -> 18.25 ALU + 2 MUFU issue slots = 20.25 instructions.
# The kernel is issue-bound (1 warp instruction per SMSP per clock = 128 lane-instructions/SM/clk), and one
# lane-instruction is 2 FP32-op units (chip.fp32 = 128 lanes x FMA 2), so 40.5 units; was 2W+4 = 12 (FMA only).
M2_TM_ISSUE_UNITS = 2.0 * 20.25


def _m2_conv_token_major(d, idx):
    """causal_conv1d_channellast_fwd_kernel: grid (nC, nL, batch), 128 thr, 8 ch/thread,
    kL = 64 if nC*ceil(seqlen/64)*batch >= 1024 else 32 (T29:CC:851-852,904). Varlen 2D call
    (aisim@6260c770d7 collect_mamba2.py:146-178: x_tm.t(), cu_seqlens, cache_indices,
    has_initial_state=False, out=): seqlen = total tokens T, so nL = ceil(T/kL) per batch entry and
    the CTAs past their own sequence exit after reading query_start_loc (T29:CC:509,547).
    Round 3 (from code):
      occ 4: the kernel's own note "ptxas spends 127 registers per thread ... caps residency at
        4 blocks/SM" (T29:CC:477-483), no smem.
      per-CTA dependent trips: query_start_loc / cache_index (:509,515) -> x tail for the
        conv_states publish (chunk 0, :611) or the halo (other chunks) -> one per kU=4 token
        iteration (:727, loads not hoisted across iterations) -> one per tail token (:782).
        Exiting CTAs: 1 trip. u_gdep = mean over all CTAs (each SM serves its CTAs' lifetimes at
        occ in flight); per-unit work = mean over all CTAs."""
    B, L, H, P, N, G, Q, W, dim = _m2_shapes(d)
    T = B * L
    nC = _m2_cdiv(dim, 128 * 8)
    kL = np.where(nC * _m2_cdiv(T, 64) * B >= 1024, 64.0, 32.0)
    nL = _m2_cdiv(T, kL)
    grid = nC * nL * B
    nact = _m2_cdiv(L, kL)                        # working chunks per sequence
    seg_last = L - (nact - 1) * kL
    def chain(seg):
        return 2 + np.floor(seg / 4) + np.mod(seg, 4)
    ch_act = ((nact - 1) * chain(kL) + chain(seg_last)) / nact
    f_act = np.minimum(nact / nL, 1.0)
    u_gdep = f_act * ch_act + (1 - f_act) * 1.0
    tot_elems = T * dim
    per = tot_elems / grid
    return launch.frame(idx, name="causal_conv1d_channellast_fwd", grid=grid, occ=4.0,
                        u_cc=per * M2_TM_ISSUE_UNITS, u_sfu=per * 2,
                        hbm_bytes=tot_elems * 2 * 2 + B * dim * (W - 1) * 2 * 2 + dim * (W + 1) * 2,
                        l2_bytes=tot_elems * 2 * 2 * (1 + (W - 1) / kL) + B * dim * (W - 1) * 4,
                        u_gdep=u_gdep, graph=1, guessed=0,
                        cite="T29:CC:842-915 grid(nC,nL,batch); R3 occ 4 from T29:CC:477-483 (127 regs), "
                        "per-CTA chain :509-782 (u_gdep), exits :547")


# ------------------------------------------------------------------ decode
def _m2_conv_update(d, idx, ver):
    """causal_conv1d_update_kernel_sl1: grid (batch, ceil(dim/128)), 128 thr, one channel/thread."""
    B, L, H, P, N, G, Q, W, dim = _m2_shapes(d)
    grid = B * _m2_cdiv(dim, 128)
    occ = _m2_occ(128, 32, 0)
    cite = ("T20:CC:548,587" if ver == "rc20" else "T29:CC:1165-1177,1204") + " grid(batch,dim/128) sl1 path"
    per = 128.0
    return launch.frame(idx, name="causal_conv1d_update_sl1", grid=grid, occ=occ,
                        u_cc=per * (2 * W + 4), u_sfu=per * 2,
                        hbm_bytes=B * dim * (1 + 2 * (W - 1) + 1) * 2 + dim * (W + 1) * 2,
                        dep=1, graph=1, cite=cite)


def _m2_ssu_fi(d, idx):
    """FlashInfer selective_state_update on sm_90 (FI:1203-1300): batch*nheads < 2*132 -> simple
    tiled kernel grid (B, H, ceil(P/4)), 128 thr; else producer/consumer 'vertical' kernel
    grid (B, H), 160 thr, 3 TMA stages of 16 rows x dstate."""
    B, L, H, P, N, G, Q, W, dim = _m2_shapes(d)
    st = 2.0  # ssm_state bf16 in the collector (COL: ssm_state dtype=dtype)
    small = B * H < 2 * 132
    rows = np.where(small, 4.0, P)
    grid = np.where(small, B * H * _m2_cdiv(P, 4), B * H)
    thr = np.where(small, 128.0, 160.0)
    smem = np.where(small, (2 * 4 + 2 * N) * 2 + 4 * 4, 3 * 16 * N * st + (2 * P + 2 * N) * 2 + 4 * P + 64)
    occ = _m2_occ(thr, 64, smem)
    io = B * (2 * H * P + 2 * G * N + H * P) * 2 + B * H * P * 2  # x, dt(tied hdim), B, C, out
    return launch.frame(idx, name="selective_state_update", grid=grid, occ=occ,
                        u_cc=rows * N * 6, u_sfu=rows * 2,
                        hbm_bytes=B * H * P * N * st * 2 + io,
                        l2_bytes=B * H * P * N * st * 2 + io + B * H * 2 * N * 2,
                        dep=np.where(small, 2.0, 2.0), graph=1, guessed=0,
                        cite="FI@v0.6.18:kernel_selective_state_update_stp.cuh:1203-1300 (sm90 auto)")


# ------------------------------------------------------------------ SSD chain (Triton)
def _m2_ssd(d, idx):
    """mamba_chunk_scan_combined, Triton path on sm_90 (FlashInfer SSD gated on SM100,
    T29:ssd_combined.py:474): 5 launches, ssd_combined.py:334-394. Autotuned tiles: one
    representative config per kernel (guessed=1)."""
    B, L, H, P, N, G, Q, W, dim = _m2_shapes(d)
    nch = _m2_cdiv(L, Q)
    rem = L - (nch - 1) * Q  # last chunk length
    T = B * L
    out = []
    # 1. _chunk_cumsum_fwd_kernel grid (B, nch, cdiv(H, BH)); BH autotuned (1..64) -> 8
    BH = 8.0
    g1 = B * nch * _m2_cdiv(H, BH)
    out.append(launch.frame(idx, name="ssd_chunk_cumsum", grid=g1, occ=_m2_occ(128, 64, 0),
                            u_cc=BH * Q * 8, u_sfu=BH * Q * 3,
                            hbm_bytes=T * H * 2 + 2 * B * H * nch * Q * 4, dep=1, graph=1, guessed=1,
                            cite="T29:ssd_chunk_state.py:28-38,648-651"))
    # 2. _chunk_state_fwd_kernel grid (cdiv(P,BM)*cdiv(N,BN), B*nch, H); cfg 64x64x64 s2 w4
    BM, BN, BK = 64.0, 64.0, 64.0
    tiles2 = _m2_cdiv(P, BM) * _m2_cdiv(N, BN)
    g2 = tiles2 * B * nch * H
    ksum = (nch - 1) * Q + _m2_cdiv(rem, BK) * BK  # K loop over chunk_size_limit (ssd_chunk_state.py:320)
    u2 = 2 * BM * BN * ksum / nch
    occ_tc = _m2_occ(128, 128, 2 * (BM * BK + BK * BN) * 2)
    out.append(launch.frame(idx, name="ssd_chunk_state", grid=g2, occ=occ_tc, u_tc_bf16=u2,
                            u_cc=BN * ksum / nch * 3, u_sfu=ksum / nch,  # decay*dt scaling of the BK x BN B-tile per k step
                            hbm_bytes=T * H * P * 2 + T * G * N * 2 + 2 * B * H * nch * Q * 4 + B * nch * H * P * N * 4,
                            l2_bytes=T * H * P * 2 * _m2_cdiv(N, BN) + T * H * N * 2 * _m2_cdiv(P, BM)
                            + 2 * B * H * nch * Q * 4 * tiles2 + B * nch * H * P * N * 4,
                            graph=1, guessed=1, cite="T29:ssd_chunk_state.py:129-234,711-716"))
    # 3. _state_passing_fwd_kernel grid (cdiv(P*N, BS), B, H); serial loop over chunks; BS -> 512
    BS = 512.0
    g3 = _m2_cdiv(P * N, BS) * B * H
    out.append(launch.frame(idx, name="ssd_state_passing", grid=g3, occ=_m2_occ(128, 64, 0),
                            u_cc=BS * nch * 3, u_sfu=nch,
                            hbm_bytes=B * nch * H * P * N * (4 + 2) + B * H * P * N * 4 + B * H * nch * Q * 4 / Q,
                            dep=nch + 1, graph=1, guessed=1,
                            cite="T29:ssd_state_passing.py:24-33,220 (loop ssd_state_passing.py:114)"))
    # 4. _bmm_chunk_fwd_kernel (C B^T per group) grid (cdiv(Q,BM)*cdiv(Q,BN), B, nch*G); full tiles
    tiles4 = _m2_cdiv(Q, BM) * _m2_cdiv(Q, BN)
    g4 = tiles4 * B * nch * G
    out.append(launch.frame(idx, name="ssd_bmm_chunk", grid=g4, occ=occ_tc,
                            u_tc_bf16=2 * BM * BN * _m2_cdiv(N, BK) * BK,
                            hbm_bytes=2 * T * G * N * 2 + B * nch * G * Q * Q * 4,
                            l2_bytes=2 * T * G * N * 2 * _m2_cdiv(Q, BM) + B * nch * G * Q * Q * 4,
                            graph=1, guessed=1, cite="T29:ssd_bmm.py:24-110,262-267 (causal=False)"))
    # 5. _chunk_scan_fwd_kernel grid (cdiv(Q,BM)*cdiv(P,BN), B*nch, H); IS_CAUSAL
    mt = _m2_cdiv(Q, BM)
    tiles5 = mt * _m2_cdiv(P, BN)
    g5 = tiles5 * B * nch * H
    # off-diagonal C.prev_states: full BM x BN x dstate per tile; diagonal cb.x: K_MAX=min((m+1)BM, lim)
    def kmax_sum(lim):
        s = np.zeros_like(lim)
        for m in range(int(np.max(mt))):
            on = m < mt
            s = s + np.where(on, _m2_cdiv(np.minimum((m + 1) * BM, lim), BK) * BK, 0)
        return s
    kfull = kmax_sum(Q)
    klast = kmax_sum(rem)
    kdiag = ((nch - 1) * kfull + klast) / nch / mt  # mean per m-tile
    u5 = 2 * BM * BN * (_m2_cdiv(N, BK) * BK + kdiag)
    out.append(launch.frame(idx, name="ssd_chunk_scan", grid=g5, occ=occ_tc, u_tc_bf16=u5,
                            u_cc=BM * kdiag * 4, u_sfu=BM * kdiag,  # exp(dA_m-dA_k)*dt_k on the BM x BK cb tile
                            hbm_bytes=B * nch * G * Q * Q * 4 + T * H * P * 2 * 2 + T * G * N * 2
                            + 2 * B * H * nch * Q * 4 + B * nch * H * P * N * 2,
                            l2_bytes=B * nch * G * Q * Q * 4 * (H / G) * _m2_cdiv(P, BN) + T * H * P * 2 * (1 + mt)
                            + T * G * N * 2 * (H / G) * _m2_cdiv(P, BN) + B * nch * H * P * N * 2 * mt,
                            graph=1, guessed=1, cite="T29:ssd_chunk_scan.py:250,532-561,675-680"))
    return pd.concat(out, ignore_index=True)


def mamba2(df):
    df = df.reset_index(drop=True)
    parts = []
    ks = df["kernel_source"].astype(str).to_numpy()
    col = df["collection"].astype(str).to_numpy()
    ver = np.where(np.char.find(col.astype(str), "rc20") >= 0, "rc20", "rc29")
    for (k, v), sub in df.groupby([ks, ver]):
        idx = sub.index.to_numpy()
        d = df.loc[idx]
        if k == "causal_conv1d_fn":
            parts.append(_m2_conv_channel_major(d, idx, v))
        elif k == "causal_conv1d_fn_token_major":
            parts.append(_m2_conv_token_major(d, idx))
        elif k == "causal_conv1d_update":
            parts.append(_m2_conv_update(d, idx, v))
        elif k == "selective_state_update_flashinfer":
            parts.append(_m2_ssu_fi(d, idx))
        elif k == "mamba_chunk_scan_combined":
            parts.append(_m2_ssd(d, idx))
        else:
            raise KeyError(f"mamba2: unknown kernel_source {k}")
    out = _warm_l2(pd.concat(parts, ignore_index=True), len(df))   # Round 3: protocol L2 residency
    return _r2(out, df, _R2_M2)


_M2_COL29 = _AISIM + "6260c770d7:python/aisimulate/collector/trtllm/collect_mamba2.py"
_R2_M2 = [
    ("trtllm/1.3.0rc20", None, "COL " + _AIC + "dec5f4cd2:collector/trtllm/collect_mamba2.py:231,282,332,388,518 "
     "(allow_graph_fail=True); " + _GRAPH_FAIL, 1),
    # rc29 collector: benchmark_with_power default allow_graph_fail=False (:293-294), so graph=1 is certain.
    ("trtllm/1.3.0rc29", "causal_conv1d_fn_token_major", "varlen token-major layout confirmed by COL " + _M2_COL29
     + ":146-178 (_prefill_conv_token_major_inputs); only regs guessed", 0),
    ("trtllm/1.3.0rc29", "causal_conv1d_update", "COL " + _M2_COL29 + ":700-724", 0),
    ("trtllm/1.3.0rc29", "selective_state_update_flashinfer", "tie-hdim dt/A/D call form confirmed by COL "
     + _M2_COL29 + ":222-236,647-650", 0),
    ("trtllm/1.3.0rc29", "mamba_chunk_scan_combined", "COL " + _M2_COL29 + ":383-432; autotune picks stay guessed", 0),
]


# ================================================================================================
# KDA: kda/kda
# ================================================================================================
# KDA (Kimi Delta Attention) table kda/kda in the launch schema (breadth pass).
#
# Section to paste into lower_linear.py; every helper is prefixed _kda_. Needs `launch` (breadth dir)
# and numpy/pandas imported by the host module. Citations: _linear_kda.md (repo@ref:file:line).
#
# Sources per collection (collector state that produced each collection, then the engine code):
#   sglang/0.5.16      Kimi-K3, AISimulate collector @40bc989a9 sglang/collect_kda.py (kimi-k3 branch build
#                      "0.5.16"); kernels: sglang v0.5.16 (fla/kda.py, causal_conv1d_triton.py,
#                      fla/fused_recurrent.py, fla/fused_sigmoid_gating_recurrent.py), kda_fused_decode from
#                      v0.5.17 jit csrc (first tag carrying it; the kimi-k3 branch is not a tag).
#   sglang/0.5.20      GLM-5.3-Flash, collector @71650b7c8 (== collector_ref 572c7ba per meta); sglang v0.5.20.
#   vllm/0.1.dev19262  Kimi-K3 preview build (commit b6bbf29dd not public); collector @40bc989a9; kernels read
#                      at vLLM v0.27.0 (first tag with vllm/models/kimi_k3, 2026-08-10; collection 2026-08-01),
#                      FlashKDA @a3e42bbb (v0.27.0 cmake/external_projects/flashkda.cmake GIT_TAG).
#   vllm/0.31.0        GLM-5.3-Flash, collector @71650b7c8; vLLM v0.31.0, FlashKDA @17a037d9.
_KDA_D = 128.0
_KDA_GUESS_OCC_TRITON = 2.0   # heavy Triton tensor-core kernels: occupancy not read from code (regs/smem unknown)


def _kda_occ_thr(threads):
    """Thread-limited residency for light kernels (sm_90: 2048 thr/SM, 32 CTAs/SM)."""
    return float(min(32, 2048 // int(threads)))


def _kda_f(rows, **kw):
    return launch.frame(rows, **kw)


# ----------------------------------------------------------------------------------- building blocks
def _kda_conv_fwd(r, B, L, C, w_bytes, read_state, graph, cite, guessed=0, name="causal_conv1d_fwd"):
    """Triton _causal_conv1d_fwd_kernel: one program = BLOCK_M=8 tokens x BLOCK_N=256 channels,
    4 warps (Triton default). grid = sum_seq ceil(L/8) x ceil(C/256)."""
    T = B * L
    grid = B * np.ceil(L / 8.0) * np.ceil(C / 256.0)
    elems = T * C
    per = elems / grid
    hbm = 2 * elems * 2 + C * 4 * w_bytes + B * C * 3 * 2 * (1 + read_state)
    l2 = hbm + elems * 2 * (3.0 / 8.0)          # 3-token halo re-read per 8-token block
    # Round 3b: same kernel as _g_conv_triton: one dependent load per token of the program's 8-token
    # block plus the prologue (vllm@v0.30.0 causal_conv1d.py:422-444): u_gdep = 2 + min(L, 8).
    return _kda_f(r, name=name, grid=grid, occ=_kda_occ_thr(128), u_cc=per * (4 * 2 + 6), u_sfu=per * 2,
                  hbm_bytes=hbm, l2_bytes=l2, graph=graph, guessed=guessed, u_gdep=2 + np.minimum(L, 8),
                  cite=cite + "; R3b serial token loop vllm@v0.30.0 causal_conv1d.py:422-444")


def _kda_conv_update(r, B, S, C, state_w, w_bytes, graph, cite, guessed=0):
    """Triton _causal_conv1d_update_kernel: grid (batch, ceil(C/256)), BLOCK_N=256, 4 warps;
    each program walks its S tokens."""
    grid = B * np.ceil(C / 256.0)
    elems = B * S * C
    per = elems / grid
    hbm = 2 * elems * 2 + B * C * state_w * 2 * 2 + C * 4 * w_bytes
    return _kda_f(r, name="causal_conv1d_update", grid=grid, occ=_kda_occ_thr(128), u_cc=per * 14,
                  u_sfu=per * 2, hbm_bytes=hbm, graph=graph, guessed=guessed, cite=cite)


def _kda_ew(r, name, n, bytes_, graph, cite, block=1024.0, threads=128, cc=2.0, sfu=0.0, guessed=0):
    grid = np.maximum(np.ceil(n / block), 1.0)
    return _kda_f(r, name=name, grid=grid, occ=_kda_occ_thr(threads), u_cc=block * cc, u_sfu=block * sfu,
                  hbm_bytes=bytes_, graph=graph, guessed=guessed, cite=cite)


def _kda_flashkda(r, B, L, H, new, graph, cite):
    """FlashKDA fwd: beta [B,T,H]->[H,T] transpose copy, K1 prepare (grid total_tiles x H, 128 thr,
    CHUNK=16), K2 recurrence (grid H x N; @17a037 V-split grid 2H x N when 2HN <= 2*SMs)."""
    D = _KDA_D
    C = 16.0
    T = B * L
    tiles_real = B * np.ceil(L / C)
    tiles_grid = np.ceil(T / C) + B                         # varlen upper bound (flash_kda.cpp)
    out = [_kda_ew(r, "flashkda_beta_transpose", T * H, T * H * 2 * 2, graph, cite + " (beta transpose)")]
    # K1: per real tile-head: QK^T, KK^T (16x16x128 each), 16x16 inverse, gate/decay elementwise
    g1 = tiles_grid * H
    f = tiles_real * H / g1                                 # fraction of CTAs with a real tile
    ws = tiles_real * H * (3 * C * D * 2 + D * 4 + 2 * C * C * 2)
    hbm1 = 3 * T * H * D * 2 + T * H * 2 + H * D * 4 + ws
    # Round 3: K1 __launch_bounds__(128, 8) (FlashKDA@a3e42bbb/17a037d9 csrc/smxx/fwd_kernel1.cuh:92/93):
    # ptxas caps registers for 8 resident CTAs; SharedStorageK1 (:35-72, ~25 KB) does not bind -> occ 8.
    out.append(_kda_f(r, name="flashkda_k1_prepare", grid=g1, occ=8.0,
                      u_tc_bf16=f * 2 * 2 * C * C * D, u_cc=f * (2 * C ** 3 / 3 + 20 * C * D),
                      u_sfu=f * 5 * C * D, hbm_bytes=hbm1, graph=graph, guessed=1, cite=cite + " (K1; occ guessed)"))
    # K2: serial over ceil(L/16) chunks per (seq, head[, v-half])
    nch = np.ceil(L / C)
    vsplit = (2 * H * B <= 2 * 132) if new else np.zeros_like(B, dtype=bool)
    VD = np.where(vsplit, 64.0, 128.0)
    g2 = H * B * (D / VD)
    tc = nch * (3 * 2 * C * D * VD + 2 * 2 * C * C * VD)
    cc = nch * 2 * D * VD
    st = B * H * D * D * 4 * 2                              # fp32 state in + out
    rd_ws = tiles_real * H * (3 * C * D * 2 + D * 4 + 2 * C * C * 2)
    hbm2 = 2 * T * H * D * 2 + T * H * 2 + rd_ws + st
    l2 = hbm2 + np.where(vsplit, rd_ws, 0.0)
    occ2 = np.where(vsplit, 3.0, 2.0)
    # Round 3: K2 issues warp-level SM80 mma.sync (MMA_Atom<SM80_16x8x16_F32BF16BF16F32_TN>,
    # fwd_kernel2.cuh:578-580 @17a037d9, :413 @a3e42bbb) -> mma_v2 = 1. Per 16-token chunk the state
    # recurrence is a chain of dependent k-steps (Round 1 convention, one per dependent MMA k-step):
    # phase 1 q@S, k@S over K_BLOCKS = D/16 = 8 k-steps into one accumulator (:636-668), phase 3
    # INV@u (k=16, 1), phase 4 out += Mqk@U (1), phase 5 S += k_restored^T @ U (k=CHUNK=16, 1; :771+)
    # -> u_chain = 11 per chunk; the next chunk's phase 1 needs the updated S.
    out.append(_kda_f(r, name="flashkda_k2_recurrence", grid=g2, occ=occ2, u_tc_bf16=tc, u_cc=cc,
                      u_sfu=nch * D, hbm_bytes=hbm2, l2_bytes=l2, graph=graph, mma_v2=1.0, u_mchain=11 * nch,
                      cite=cite + " (K2; occ from SharedStorageK2 size estimate; R3 SM80 mma.sync "
                      "fwd_kernel2.cuh:578-580 -> mma_v2 1, chain 11/chunk :636-790)"))
    return out


def _kda_fla_chunk(r, B, L, H, graph, cite, safe_gate, contig_copies, beta_raw):
    """sglang FLA chunk_kda (BT=64, BC=16, K=V=128): [q,k,v contiguous copies] [beta float+sigmoid]
    l2norm(q), l2norm(k), kda_gate_chunk_cumsum, intra (token_parallel | sub_chunk) unless small grid,
    memset, inter_solve_fused, [recompute_w_u], chunk_delta_h (BV=32), chunk_gla_fwd_o_gk."""
    D = _KDA_D
    BT = 64.0
    T = B * L
    P = H * D
    NT = B * np.ceil(L / BT)
    small = (NT * H) <= 256
    big = ~small
    out = []
    if contig_copies:
        for nm in ("q", "k", "v"):
            out.append(_kda_ew(r, f"contiguous_{nm}", T * P, T * P * 4, graph, cite + " (.contiguous of conv_out view)"))
    if beta_raw:
        out.append(_kda_ew(r, "beta_float", T * H, T * H * 6, graph, cite + " (beta.float())"))
        out.append(_kda_ew(r, "beta_sigmoid", T * H, T * H * 8, graph, cite + " (.sigmoid())", sfu=2.0))
    for nm in ("q", "k"):
        out.append(_kda_f(r, name=f"l2norm_{nm}", grid=np.ceil(T * H / 16.0), occ=_kda_occ_thr(256),
                          u_cc=16 * D * 4, u_sfu=16, hbm_bytes=T * P * 4, graph=graph, cite=cite + " (l2norm_fwd)"))
    # gate activation + chunk-local cumsum, autotuned BS (guess 64)
    out.append(_kda_f(r, name="kda_gate_chunk_cumsum", grid=2 * NT * H, occ=8.0, u_cc=BT * 64 * 10,
                      u_sfu=BT * 64 * 3, hbm_bytes=T * P * (2 + 4), graph=graph, guessed=1,
                      cite=cite + " (kda_gate_chunk_cumsum; BS autotuned)"))
    rb = r[big]
    if len(rb):
        Tb, Pb, Hb, NTb = T[big], P[big], H[big], NT[big]
        if safe_gate:
            out.append(_kda_f(rb, name="intra_sub_chunk", grid=NTb * 4 * Hb, occ=_KDA_GUESS_OCC_TRITON,
                              u_tc_bf16=2 * 2 * 16 * 16 * D, u_sfu=16 * D * 2, u_cc=16 * D * 4,
                              hbm_bytes=Tb * Pb * (2 + 2 + 4) + Tb * Hb * 16 * (2 + 4), graph=graph, guessed=1,
                              cite=cite + " (chunk_kda_fwd_kernel_intra_sub_chunk)"))
        else:
            pairs = 8.5 * 4                                  # BH=4 (autotuned) x avg 8.5 in-subchunk partners
            out.append(_kda_f(rb, name="intra_token_parallel", grid=Tb * np.ceil(Hb / 4.0), occ=8.0,
                              u_cc=pairs * D * 4, u_sfu=pairs * D,
                              hbm_bytes=Tb * Pb * (2 + 2 + 4) + Tb * Hb * 16 * (2 + 4),
                              l2_bytes=Tb * Pb * (2 + 2 + 4) * 9.5, graph=graph, guessed=1,
                              cite=cite + " (chunk_kda_fwd_intra_token_parallel; BH autotuned)"))
        out.append(_kda_ew(rb, "memset_Akk", Tb * Hb * BT, Tb * Hb * BT * 2, graph, cite + " (torch.zeros Akk)"))
        out.append(_kda_f(rb, name="inter_solve_fused", grid=NTb * Hb, occ=_KDA_GUESS_OCC_TRITON,
                          u_tc_bf16=6 * 2 * 2 * 16 * 16 * D + 2 * BT ** 3 / 3, u_sfu=BT * D * 2, u_cc=BT * D * 4,
                          hbm_bytes=Tb * Pb * (2 + 2 + 4) + Tb * Hb * (16 * 4 + BT * 2 * 2), graph=graph, guessed=1,
                          cite=cite + " (chunk_kda_fwd_kernel_inter_solve_fused)"))
        out.append(_kda_f(rb, name="recompute_w_u", grid=NTb * Hb, occ=_KDA_GUESS_OCC_TRITON,
                          u_tc_bf16=2 * 2 * BT * BT * D, u_sfu=BT * D, u_cc=BT * D * 4,
                          hbm_bytes=Tb * Pb * (2 + 2 + 4) + Tb * Hb * BT * 2 + 3 * Tb * Pb * 2, graph=graph, guessed=1,
                          cite=cite + " (recompute_w_u_fwd)"))
    rs = r[small]
    if len(rs):
        Ts, Ps, Hs, NTs = T[small], P[small], H[small], NT[small]
        out.append(_kda_ew(rs, "memset_Aqk", Ts * Hs * BT, Ts * Hs * BT * 2, graph, cite + " (torch.zeros Aqk)"))
        out.append(_kda_f(rs, name="inter_solve_fused(diag+recompute)", grid=NTs * Hs, occ=_KDA_GUESS_OCC_TRITON,
                          u_tc_bf16=10 * 2 * 2 * 16 * 16 * D + 2 * BT ** 3 / 3 + 2 * 2 * BT * BT * D,
                          u_sfu=BT * D * 3, u_cc=BT * D * 8,
                          hbm_bytes=Ts * Ps * (2 + 2 + 2 + 4) + Ts * Hs * BT * 2 + 3 * Ts * Ps * 2, graph=graph,
                          guessed=1, cite=cite + " (inter_solve_fused, fuse_diagonal+fuse_recompute)"))
    # chunk_gated_delta_rule_fwd_h: grid (V/BV=4, N*H), BV=32, serial over chunks of a sequence
    nch = np.ceil(L / BT)
    BV = 32.0
    hb = NT * H * D * D * 2 + T * P * 2 + B * H * D * D * 4 * 2
    rd = 3 * T * P * 2 + T * P * 4
    # Round 3: same kernel as GDN S14 chunk_fwd_h (Round 1): the state h is carried in registers across
    # the sequence's chunks (sglang@v0.5.16 / v0.5.20 kernels/ops/attention/fla/chunk_delta_h.py:144-272 /
    # :167-328: W.h dots -> v_new -> gate -> K^T.v_new -> h), 4 serial rounds per chunk: u_chain = 4*nch,
    # as in _g_fla_chain.
    out.append(_kda_f(r, name="chunk_delta_h", grid=(D / BV) * B * H, occ=_KDA_GUESS_OCC_TRITON,
                      u_chain=4 * nch,
                      u_tc_bf16=nch * 2 * 2 * BT * D * BV, u_cc=nch * D * BV * 2, u_sfu=nch * D,
                      hbm_bytes=hb + rd, l2_bytes=hb + rd + 3 * (2 * T * P * 2 + T * P * 4), graph=graph,
                      cite=cite + " (chunk_gated_delta_rule_fwd_kernel_h_blockdim64, BV=SGLANG_GDN_CHUNK_H_BV=32; "
                      "R3 u_chain 4/chunk, chunk_delta_h.py:144-272 @v0.5.16, :167-328 @v0.5.20)"))
    # chunk_gla_fwd_o_gk: grid (V/BV, NT, B*H), BV autotuned (guess 64)
    BVo = 64.0
    hbo = T * P * (2 + 4 + 2 + 2) + NT * H * D * D * 2 + T * H * BT * 2
    out.append(_kda_f(r, name="chunk_gla_fwd_o_gk", grid=(D / BVo) * NT * H, occ=_KDA_GUESS_OCC_TRITON,
                      u_tc_bf16=2 * BT * D * BVo + 2 * BT * BT * BVo, u_sfu=BT * D, u_cc=BT * D * 2,
                      hbm_bytes=hbo, l2_bytes=hbo + T * P * (2 + 4) + NT * H * D * D * 2, graph=graph, guessed=1,
                      cite=cite + " (chunk_gla_fwd_kernel_o; BK/BV autotuned)"))
    return out


def _kda_recurrent(r, name, B, S, H, BV, threads, state_rw_per_tok, gate, graph, cite, guessed=0):
    """FLA-style per-(seq, head, V-block) recurrence: each program keeps a [BV, K] fp32 state slice and
    walks S tokens serially. state_rw_per_tok: 1 -> writes the state slice per token (spec checkpoints)."""
    D = _KDA_D
    grid = (D / BV) * B * H
    per_tok_cc = 4 * 2 * BV * D + (8 * D if gate else 0)
    sl = BV * D * 4
    st = B * H * D * D * 4 * (1 + np.where(state_rw_per_tok, S, 1))
    io = B * S * H * (3 * D * 2 + D * 2 + (D * 2 if gate else 0) + 2) + B * S * H * D * 2
    l2 = st + io * (D / BV)                                  # q/k/g re-read by every V-block
    return _kda_f(r, name=name, grid=grid, occ=_kda_occ_thr(threads), u_cc=S * per_tok_cc,
                  u_sfu=S * (D + 4), hbm_bytes=st + io, l2_bytes=l2, graph=graph, guessed=guessed, cite=cite)


def _kda_fused_decode(r, name, B, H, graph, cite):
    """CUDA fused conv-update + KDA recurrence + gated RMSNorm, grid (B, H), 256 threads,
    __launch_bounds__(256, 2); state streamed in 4 chunks of 32 V-rows (cp.async double buffer)."""
    D = _KDA_D
    st = B * H * D * D * 4 * 2
    io = B * H * (3 * D * 2 * (1 + 3 * 2) + D * 2 * 3 + 2) + 3 * H * D * 4 * 4
    return _kda_f(r, name=name, grid=B * H, occ=2.0, u_cc=4 * 2 * D * D + 3 * D * 14 + D * 10,
                  u_sfu=3 * D * 2 + D * 2, hbm_bytes=st + io, graph=graph, cite=cite)


# ----------------------------------------------------------------------------------- the table
_KDA_C = {
    "sg16": "sglang@v0.5.16",
    "sg20": "sglang@v0.5.20",
    "v27": "vllm@v0.27.0 (proxy for 0.1.dev19262+gb6bbf29dd)",
    "v31": "vllm@v0.31.0",
}


def kda(df):
    B = df["batch_size"].to_numpy(float)
    L = df["seq_len"].to_numpy(float)
    H = df["num_v_heads"].to_numpy(float)
    P = H * _KDA_D
    col = df["collection"].astype(str).to_numpy()
    ks = df["kernel_source"].astype(str).to_numpy()
    ph = df["phase"].astype(str).to_numpy()
    idx = np.arange(len(df))
    parts = []

    def sel(c, k, p=None):
        m = (col == c) & (ks == k)
        if p is not None:
            m &= (ph == p)
        return m

    # ---------------- context: causal conv
    m = sel("sglang/0.5.16", "causal_conv1d_fn_qkv3")
    for _ in range(3):
        parts.append(_kda_conv_fwd(idx[m], B[m], L[m], P[m], 2, 0, 1,
                                   _KDA_C["sg16"] + ":python/sglang/kernels/ops/mamba/causal_conv1d_triton.py:443,506-554"))
    m = sel("vllm/0.1.dev19262", "causal_conv1d_fn_qkv3")
    cv = _KDA_C["v27"] + ":vllm/model_executor/layers/mamba/ops/causal_conv1d.py:558-700 (metadata=None path)"
    for _ in range(3):
        r = idx[m]
        parts.append(_kda_ew(r, "query_start_loc.diff", B[m], B[m] * 8, 0, cv, guessed=1))
        parts.append(_kda_f(r, name="D2H seqlens (sync)", grid=1, dep=2, hbm_bytes=B[m] * 4, graph=0, guessed=1, cite=cv))
        parts.append(_kda_ew(r, "full batch_ptr", 1024, 4096, 0, cv, guessed=1))
        parts.append(_kda_ew(r, "full token_chunk_offset_ptr", 1024, 4096, 0, cv, guessed=1))
        parts.append(_kda_f(r, name="H2D batch_ptr copy_", grid=1, dep=2, hbm_bytes=B[m] * np.ceil(L[m] / 8) * 4,
                            graph=0, guessed=1, cite=cv))
        parts.append(_kda_f(r, name="H2D chunk_offset copy_", grid=1, dep=2, hbm_bytes=B[m] * np.ceil(L[m] / 8) * 4,
                            graph=0, guessed=1, cite=cv))
        parts.append(_kda_conv_fwd(r, B[m], L[m], P[m], 4, 0, 0, cv))
    m = sel("sglang/0.5.20", "causal_conv1d_fn")
    parts.append(_kda_conv_fwd(idx[m], B[m], L[m], 3 * P[m], 4, 1, 1,
                               _KDA_C["sg20"] + ":python/sglang/kernels/ops/mamba/causal_conv1d_triton.py:454,517-565"))
    m = sel("vllm/0.31.0", "causal_conv1d_fn")
    parts.append(_kda_conv_fwd(idx[m], B[m], L[m], 3 * P[m], 4, 1, 1,
                               _KDA_C["v31"] + ":vllm/model_executor/layers/mamba/ops/causal_conv1d.py:481-756 (metadata path)"))

    # ---------------- context: prefill core
    m = sel("sglang/0.5.16", "chunk_kda")
    parts += _kda_fla_chunk(idx[m], B[m], L[m], H[m], 1, _KDA_C["sg16"] + ":python/sglang/kernels/ops/attention/fla/kda.py:1032-1179",
                            safe_gate=False, contig_copies=False, beta_raw=False)
    m = sel("sglang/0.5.20", "chunk_kda")
    parts += _kda_fla_chunk(idx[m], B[m], L[m], H[m], 1, _KDA_C["sg20"] + ":python/sglang/kernels/ops/attention/fla/kda.py:1083-1240",
                            safe_gate=True, contig_copies=True, beta_raw=True)
    m = sel("vllm/0.1.dev19262", "flashkda_fwd")
    parts += _kda_flashkda(idx[m], B[m], L[m], H[m], False, 1,
                           "FlashKDA@a3e42bbb:csrc/smxx/fwd_launch.cu:144-204; " + _KDA_C["v27"] + ":vllm/models/kimi_k3/nvidia/kda.py:179-227")
    m = sel("vllm/0.31.0", "flashkda_fwd")
    r = idx[m]
    row = H[m] * _KDA_D * _KDA_D
    gcite = _KDA_C["v31"] + ":vllm/model_executor/layers/mamba/ops/{gather_initial_states,scatter_states}.py"
    parts.append(_kda_f(r, name="gather_initial_states", grid=np.ceil(row / 1024) * B[m], occ=_kda_occ_thr(256),
                        u_cc=1024, hbm_bytes=B[m] * row * 4 * 2, graph=1, cite=gcite))
    # Round 2: q/k/v are reshape views of conv_out.split(proj) (row stride 3P, collect_kda.py@de7e99297:1007), so
    # q.contiguous(), k.contiguous(), v.contiguous() inside run_prefill_core (:1020-1022) each launch an ATen
    # non-contiguous copy: 128 threads x 8 bf16 per thread (pytorch@v2.13.0:aten/src/ATen/native/cuda/
    # CUDALoops.cuh:678-680), reading and writing T*P bf16. g1/initial_state/cu .contiguous() are no-ops.
    ccol = _AISIM + "de7e99297:python/aisimulate/collector/vllm/collect_kda.py"
    for nm in ("q", "k", "v"):
        parts.append(_kda_ew(r, nm + ".contiguous()", B[m] * L[m] * P[m], 2 * B[m] * L[m] * P[m] * 2, 1,
                             ccol + ":1007,1020-1022; pytorch@v2.13.0:aten/src/ATen/native/cuda/CUDALoops.cuh:678-680"))
    parts += _kda_flashkda(r, B[m], L[m], H[m], True, 1,
                           "FlashKDA@17a037d9:csrc/smxx/fwd_launch.cu:150-270,flash_kda.cpp:150-160")
    parts.append(_kda_f(r, name="scatter_states", grid=np.ceil(row / 1024) * B[m], occ=_kda_occ_thr(256),
                        u_cc=1024, hbm_bytes=B[m] * row * 4 * 2, graph=1, cite=gcite))

    # ---------------- decode / verify: conv update
    m = sel("sglang/0.5.16", "causal_conv1d_update", "generation")
    parts.append(_kda_conv_update(idx[m], B[m], 1.0, 3 * P[m], 3, 2, 1,
                                  _KDA_C["sg16"] + ":python/sglang/kernels/ops/mamba/causal_conv1d_triton.py:991-1200"))
    m = sel("sglang/0.5.16", "causal_conv1d_update", "verify")   # B*S rows as length-1 sequences
    parts.append(_kda_conv_update(idx[m], B[m] * L[m], 1.0, 3 * P[m], 3, 2, 1,
                                  _KDA_C["sg16"] + ":python/sglang/kernels/ops/mamba/causal_conv1d_triton.py:991-1200 (token_state_indices)"))
    m = sel("sglang/0.5.20", "causal_conv1d_update")
    parts.append(_kda_conv_update(idx[m], B[m], 1.0, 3 * P[m], 3, 4, 1,
                                  _KDA_C["sg20"] + ":python/sglang/kernels/ops/mamba/causal_conv1d_triton.py:1000-1209"))
    m = sel("vllm/0.1.dev19262", "causal_conv1d_update", "generation")
    parts.append(_kda_conv_update(idx[m], B[m], 1.0, 3 * P[m], 3, 4, 1,
                                  _KDA_C["v27"] + ":vllm/model_executor/layers/mamba/ops/causal_conv1d.py:1096-1280"))
    m = sel("vllm/0.1.dev19262", "causal_conv1d_update", "verify")
    parts.append(_kda_conv_update(idx[m], B[m], L[m], 3 * P[m], 3 + L[m], 4, 1,
                                  _KDA_C["v27"] + ":vllm/model_executor/layers/mamba/ops/causal_conv1d.py:1096-1280 (IS_SPEC_DECODING)"))
    m = sel("vllm/0.31.0", "causal_conv1d_update")
    parts.append(_kda_conv_update(idx[m], B[m], 1.0, 3 * P[m], 3, 4, 1,
                                  _KDA_C["v31"] + ":vllm/model_executor/layers/mamba/ops/causal_conv1d.py:1096-1280"))

    # ---------------- decode / verify: recurrence
    m = sel("sglang/0.5.16", "fused_recurrent_kda_packed_decode")
    parts.append(_kda_recurrent(idx[m], "fused_recurrent_kda_packed_decode", B[m], 1.0, H[m], 32.0, 32, False, True, 1,
                                _KDA_C["sg16"] + ":python/sglang/kernels/ops/attention/fla/fused_recurrent.py:500-660"))
    m = sel("sglang/0.5.16", "fused_sigmoid_gating_delta_rule_update")
    parts.append(_kda_recurrent(idx[m], "fused_sigmoid_gating_delta_rule_update(verify)", B[m], L[m], H[m], 32.0, 32, True, True, 1,
                                _KDA_C["sg16"] + ":python/sglang/kernels/ops/attention/fla/fused_sigmoid_gating_recurrent.py:241-366"))
    m = sel("sglang/0.5.20", "fused_sigmoid_gating_delta_rule_update")
    parts.append(_kda_recurrent(idx[m], "fused_sigmoid_gating_delta_rule_update", B[m], 1.0, H[m], 32.0, 32, False, True, 1,
                                _KDA_C["sg20"] + ":python/sglang/kernels/ops/attention/fla/fused_sigmoid_gating_recurrent.py:349-528"))
    m = sel("sglang/0.5.16", "kda_fused_decode")
    parts.append(_kda_fused_decode(idx[m], "kda_fused_decode", B[m], H[m], 1,
                                   "sglang@v0.5.17:python/sglang/kernels/jit/csrc/attention/kda_fused_decode.cuh:138-146,395,1023"))
    m = sel("vllm/0.1.dev19262", "fused_kda_decode")
    parts.append(_kda_fused_decode(idx[m], "fused_kda_decode", B[m], H[m], 1,
                                   _KDA_C["v27"] + ":csrc/libtorch_stable/kimi_k3/fused_kda_decode_kernel.cu:16-24,274,741-742"))
    m = sel("vllm/0.1.dev19262", "fused_recurrent_kda_packed_decode")
    parts.append(_kda_recurrent(idx[m], "fused_recurrent_kda_packed_decode", B[m], 1.0, H[m], 32.0, 128, False, True, 1,
                                _KDA_C["v27"] + ":vllm/models/kimi_k3/nvidia/ops/third_party/kda/fused_recurrent.py:638-670"))
    m = sel("vllm/0.1.dev19262", "fused_recurrent_kda")
    hs = H[m] * B[m]
    bv = np.where(hs <= 48, 4.0, np.where(hs <= 96, 8.0, np.where(hs <= 192, 16.0, 8.0)))
    parts.append(_kda_recurrent(idx[m], "fused_recurrent_kda(verify)", B[m], L[m], H[m], bv, 32, True, True, 1,
                                _KDA_C["v27"] + ":vllm/models/kimi_k3/nvidia/ops/third_party/kda/fused_recurrent.py:373-423"))
    m = sel("vllm/0.31.0", "fused_recurrent_kda")
    parts.append(_kda_recurrent(idx[m], "fused_recurrent_gated_delta_rule_fwd(kda)", B[m], 1.0, H[m], 8.0, 32, False, True, 1,
                                _KDA_C["v31"] + ":vllm/models/glm5next/nvidia/ops/third_party/kda/kernels.py:59-99"))

    parts = [p for p in parts if len(p)]
    out = pd.concat(parts, ignore_index=True)
    # Round 2: the vLLM 0.31.0 gather/scatter state kernels also launch with PDL (no schema field)
    v31 = (col == "vllm/0.31.0")[out["row"].to_numpy()] & out["name"].isin(["gather_initial_states", "scatter_states"]).to_numpy()
    out.loc[v31, "guessed"] = 1
    out.loc[v31, "cite"] = out.loc[v31, "cite"].astype(str) + ("; R2: PDL GUESSED: vllm@v0.31.0:vllm/model_executor/"
                                                              "layers/mamba/ops/gather_initial_states.py:81, scatter_states.py:104 "
                                                              "launch_pdl=is_arch_support_pdl()")
    out = _warm_l2(out, len(df))   # Round 3: protocol L2 residency (generic working set)
    return _r2(out, df, _R2_KDA)


_R2_KDA = [
    ("sglang/0.5.16", None, "UNVERIFIABLE engine: kimi-k3 branch build (image 4b8a7542) not public; collector is "
     + _AIC + "72b6c0eeb8:collector/sglang/collect_kda.py (meta collector_ref; line numbers differ from aisim@40bc989a9)", 1),
    ("vllm/0.1.dev19262", None, "UNVERIFIABLE engine: preview commit b6bbf29dd and its FlashKDA/torch pins not public "
     "(vllm@v0.27.0 is a proxy); conv_qkv3 eager host floor has no schema field", 1),
    ("sglang/0.5.20", None, "COL " + _AISIM + "de7e99297:python/aisimulate/collector/sglang/collect_kda.py "
     "(pr/514; collector_hash of meta ref 572c7ba30e reproduced); conv and chunk_kda repeat_n=1 (:1078,:1124)", 0),
    ("vllm/0.31.0", None, "COL " + _AISIM + "de7e99297:python/aisimulate/collector/vllm/collect_kda.py (pr/514; "
     "collector_hash of meta ref 572c7ba30e reproduced)", 0),
    ("vllm/0.31.0", "causal_conv1d_fn", _PDL_V30 + " (vllm@v0.31.0:vllm/model_executor/layers/mamba/ops/"
     "causal_conv1d.py:757; repeat_n=10 at collect_kda.py:994)", 1),
    ("vllm/0.31.0", "causal_conv1d_update", _PDL_V30 + " (vllm@v0.31.0:vllm/model_executor/layers/mamba/ops/"
     "causal_conv1d.py:1275; repeat_n=10 at collect_kda.py:1154)", 1),
]


TABLES = {
    ("linear_attention", "gdn"): gdn,
    ("linear_attention", "mamba2"): mamba2,
    ("kda", "kda"): kda,
}
