"""GEMM in the launch schema, from the v4/v5 lowerings (../gemm_hw.py, ../lowering/).

Rows whose config is read from code: one alt. cuBLAS / cuBLASLt rows (selection not public,
lowering/cublas_bf16.md): one alt per legal generic candidate, min taken (autotuner stand-in).
Not yet carried over from v5: L2 residency from the protocol's weight copies, stream interleave.
"""
from __future__ import annotations

import os
import sys

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))
sys.path.insert(0, HERE)
import launch  # noqa: E402
import gemm_hw  # noqa: E402
from common import Chip as _C, chip as _chip  # noqa: E402,F401


def gemm(df):
    m = gemm_hw.HardwareGemmV5(_chip("h200_sxm"))
    X = m.phi(df)
    lo, known = gemm_hw._lowered_v5(df)
    n = X["_n"]
    valid = X["valid"]
    r, c = np.nonzero(valid)
    BM, BN, BK, nk = (X[k][r, c] for k in ("BM", "BN", "BK", "nk"))
    M = df["m"].to_numpy(float)[r]; N = df["n"].to_numpy(float)[r]
    fp8 = X["isfp8"][r, 0] > 0
    gen = ~X["known"][r]
    # work units: tiles x split (persistent CTAs loop over them; same busiest-SM count)
    SP = np.where(gen, gemm_hw.GEN_SPLITS[0], 1.0)
    tiles = np.ceil(M / BM) * np.ceil(N / BN)
    tiles = np.where(gen, tiles, lo["tiles"][r])
    split = np.where(gen, np.repeat(np.asarray([g[2] for g in
            [(bm, bn, s, ps) for bm, bn in gemm_hw.GEN_TILES for s in gemm_hw.GEN_SPLITS for ps in (0, 1)]])[None], n, 0)[r, c], np.nan_to_num(lo["split"][r], nan=1.0))
    units = tiles * split
    flops = 2 * BM * BN * BK * nk
    eb = X["eb"][r, 0]
    occ = np.where(gen, 1.0, np.nan_to_num(lo["occ"][r], nan=1.0))
    promo = np.where(gen, 0.0, np.nan_to_num(lo["promo"][r]))
    # TMA multicast: a 2x1 cluster shares the B tile between its two CTAs (halves B's L2 reads).
    # Generic (cuBLAS) candidates: nvjet names carry 2x1 / 1x2 clusters for large tiles
    # (lowering/cublas_bf16.md, medium confidence); lowered configs: cluster not yet plumbed -> 1.
    mc = np.where(gen & (BM >= 128) & (BN >= 128), 2.0, 1.0)
    main = launch.frame(r, alt=c, name="gemm", grid=units, occ=occ, units=units,
                        u_tc_bf16=np.where(fp8, 0, flops), u_tc_fp8=np.where(fp8, flops, 0),
                        u_cc=promo * 3 * BM * BN * nk,
                        hbm_bytes=X["U2"][r, c], l2_bytes=units * (BM + BN / mc) * BK * nk * eb + M * N * 2,
                        guessed=gen.astype(int), cite="lowering/*.md; generic candidates for cuBLAS(Lt)")
    parts = [main]
    sk = split > 1
    if sk.any():
        parts.append(launch.frame(r[sk], alt=c[sk], name="splitk_reduce", grid=np.ceil(M[sk] * N[sk] / 4096),
                                  occ=8, hbm_bytes=M[sk] * N[sk] * (4 * split[sk] + 2), u_cc=M[sk] * N[sk] * split[sk] / np.ceil(M[sk] * N[sk] / 4096),
                                  cite="lowering/cublas_bf16.md (splitKreduce_kernel)", guessed=1))
    qb = lo["q_bytes"][r]
    q = qb > 0
    if q.any():
        thr = np.maximum(lo["q_threads"][r][q], 32)
        parts.append(launch.frame(r[q], alt=c[q], name="act_quant", grid=np.maximum(lo["q_grid"][r][q], 1),
                                  occ=np.clip(np.floor(2048 / thr), 1, 32), hbm_bytes=qb[q],
                                  u_cc=0.0, cite="lowering/vllm_fp8_linear.md, sglang_trtllm_fp8.md"))
        extra = lo["q_kernels"][r][q] - 1
        e = extra > 0
        if e.any():
            parts.append(launch.frame(r[q][e], alt=c[q][e], name="quant_extra_launch", grid=1, cite="quant_pass kernels_launched"))
    return pd.concat(parts, ignore_index=True)


TABLES = {("gemm", "gemm"): gemm}
