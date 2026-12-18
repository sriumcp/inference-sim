"""GEMM v4: hardware-only theta (GATES.md amendments 1-3).

phi per row comes from the code-analysis lowerings in lowering/ (exact tile, stages, cluster,
persistence, grid, swap-AB, quant pass) where the kernel's selection code is readable; rows whose
kernel choice is not readable from source (cuBLAS, TRT-LLM per-tensor fp8 via cuBLASLt) get a
generic candidate space and the fastest candidate (an autotuner's choice).

theta is one vector per chip, shared by every kernel, engine and version:
  eps_bf16, eps_fp8   tensor-core efficiency of each silicon datapath vs the catalog peak
  k0                  pipeline fill/drain, in K elements per tile
  c_tile              fixed cost per output tile (prologue + epilogue), seconds
  l2bw_sm             L2 -> SM operand bandwidth per SM, bytes/s
  eta_hbm             achievable fraction of datasheet HBM bandwidth
  lat                 memory latency for Little's law (bytes in flight / latency caps bandwidth)
  p                   how compute and memory time overlap (smooth max exponent)
  t_launch            per kernel launch under graph replay, seconds
  kappa, lam          L2 residency threshold and L2/HBM bandwidth ratio for resident bytes
  eps_cc              CUDA-core FP32 efficiency (block-scale promotion work)
"""
from __future__ import annotations

import os
import sys

import numpy as np

sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "lowering"))
import deepgemm_fp8_block as LD  # noqa: E402
import inductor_fp8_quant as LQ  # noqa: E402
import sglang_trtllm_fp8 as LS  # noqa: E402
import vllm_fp8_linear as LV  # noqa: E402

from fit import Model  # noqa: E402
from gemm import BYTES, H200_TOTAL_MEMORY, copies  # noqa: E402

# H100/H200 SXM non-tensor FP32: 67 TFLOPS (NVIDIA H100 datasheet; H200 shares the GH100 die).
FP32_PEAK = 67e12
GEN_TILES = [(64, 64), (64, 128), (128, 64), (128, 128), (128, 256), (256, 128), (64, 256),
             (16, 128), (32, 128), (16, 256), (32, 256), (64, 32), (128, 32)]
GEN_SPLITS = [1, 2, 4]
GEN_STAGES = 4
OCC_THREADS = 2048  # max resident threads per SM, sm_90


def _ver(coll):
    return coll.split("/")[1]


def _lowered(df):
    """Per-row exact config from the lowerings; returns dict of 1-D arrays and a 'known' mask."""
    n = len(df)
    out = {k: np.full(n, np.nan) for k in
           ["BM", "BN", "BK", "stages", "tiles", "grid", "persistent", "split",
            "promo", "q_bytes", "q_grid", "q_threads", "q_vec", "q_kernels", "streams", "occ"]}
    known = np.zeros(n, bool)
    M = df["m"].to_numpy(); N = df["n"].to_numpy(); K = df["k"].to_numpy()
    ks = df["kernel_source"].to_numpy(); coll = df["collection"].to_numpy()

    def put(mask, r, swap=None, tiles=None, promo=0.0, streams=None, occ=1.0):
        if not mask.any():
            return
        idx = np.where(mask)[0]
        BM = np.asarray(r["BM"] if "BM" in r else r["block_m"], float)
        BN = np.asarray(r["BN"] if "BN" in r else r["block_n"], float)
        BK = np.asarray(r["BK"] if "BK" in r else r["block_k"], float)
        sw = np.asarray(r.get("swap_ab", 0), bool) if swap is None else swap
        km = np.where(sw, N[idx], M[idx]); kn = np.where(sw, M[idx], N[idx])
        t = np.ceil(km / BM) * np.ceil(kn / BN) if tiles is None else tiles
        g = np.asarray(r.get("grid_ctas", r.get("num_ctas")), float)
        out["BM"][idx] = BM; out["BN"][idx] = BN; out["BK"][idx] = BK
        out["stages"][idx] = np.asarray(r["stages"], float)
        out["tiles"][idx] = t; out["grid"][idx] = g
        out["persistent"][idx] = np.asarray(r.get("persistent", 0), float)
        out["split"][idx] = np.asarray(r.get("split_k", 1), float)
        out["promo"][idx] = promo
        out["streams"][idx] = 1.0 if streams is None else streams
        out["occ"][idx] = occ
        known[idx] = True

    def quant(mask, q):
        if not mask.any():
            return
        idx = np.where(mask)[0]
        rd = np.asarray(q.get("bytes_read_issued", q["bytes_read"]), float)
        rd = np.where(rd < 0, np.asarray(q["bytes_read"], float), rd)
        out["q_bytes"][idx] = rd + np.asarray(q["bytes_written"], float)
        out["q_grid"][idx] = np.asarray(q["grid_ctas"], float)
        out["q_threads"][idx] = np.asarray(q.get("block_threads", q.get("threads_per_cta", 256)), float)
        out["q_vec"][idx] = np.asarray(q.get("vec_load_bytes", 16), float)
        out["q_kernels"][idx] = np.asarray(q.get("kernels_launched", 1), float)

    for c in np.unique(coll):
        cm = coll == c
        v = _ver(c)
        for src in np.unique(ks[cm]):
            m = cm & (ks == src)
            i = np.where(m)[0]
            Mi, Ni, Ki = M[i], N[i], K[i]
            if src == "CutlassFP8ScaledMMLinearKernel":
                r = LV.cutlass_fp8_configs(Mi, Ni, Ki, v)
                put(m, r, tiles=np.asarray(r["tiles_m"], float) * np.asarray(r["tiles_n"], float))
                quant(m, LV.quant_pass(Mi, Ki, "per_token_inductor", v))
            elif src == "CutlassFp8BlockScaledMMKernel":
                r = LV.cutlass_fp8_block_configs(Mi, Ni, Ki, v)
                put(m, r, tiles=np.asarray(r["tiles_m"], float) * np.asarray(r["tiles_n"], float), promo=1.0)
                # Round 2: the collector's QuantFP8 here is forward_native under Inductor, not the
                # CUDA per_token_group_quant (lowering/inductor_fp8_quant.py group_quant_launch).
                quant(m, LQ.group_quant_launch(Mi, Ki, v))
            elif src == "FlashInferFp8BlockScaledMMKernel":
                r = LV.flashinfer_fp8_block_configs(Mi, Ni, Ki, v)
                put(m, r, tiles=np.asarray(r["tiles_m"], float) * np.asarray(r["tiles_n"], float), promo=1.0)
                quant(m, LV.quant_pass(Mi, Ki, "flashinfer_1x128", v))
            elif src in ("DeepGemmFp8BlockScaledMMKernel", "sglang_deepgemm_gemm_nt_f8f8bf16"):
                r = LD.configs(Mi, Ni, Ki, c)
                ok = np.asarray(r["valid"], bool)
                put(m & np.isin(np.arange(len(df)), i[ok]), {k: (np.asarray(v_)[ok] if np.ndim(v_) else v_)
                                                              for k, v_ in r.items()}, swap=np.zeros(ok.sum(), bool), promo=1.0)
                # Round 2 (audit/audit_dense.json): SGLang quant per version, from the code that ran:
                #   0.5.14 -> JIT v2 kernel (sglang@v0.5.14:python/sglang/srt/layers/quantization/
                #     fp8_kernel.py:543-580); 0.5.20 / 0.5.21 -> JIT per_token_group_quant with
                #     column-major TMA-aligned scales (sglang@v0.5.21:python/sglang/kernels/ops/
                #     quantization/fp8_kernel.py:488-619, identical to v0.5.20).
                if src.startswith("DeepGemm"):
                    q = LV.quant_pass(Mi, Ki, "group128", v)
                elif v == "0.5.14":
                    q = LS.quant_pass(Mi, Ki, "sgl_per_token_group128_jit_v2", v)
                else:
                    q = LS.quant_pass(Mi, Ki, "sgl_per_token_group128_colmajor", v)
                quant(m, q)
            elif src == "sglang_sgl_kernel_fp8_scaled_mm":
                put(m, LS.sgl_fp8_scaled_mm_configs(Mi, Ni, Ki, v))
                quant(m, LS.quant_pass(Mi, Ki, "sgl_per_token", v))
            elif src == "sglang_triton_w8a8_block_fp8":
                put(m, LS.sgl_triton_block_fp8_configs(Mi, Ni, Ki, v), promo=1.0)
                quant(m, LS.quant_pass(Mi, Ki, "sgl_per_token_group128", v))
            elif src == "torch_flow" and df["gemm_dtype"].to_numpy()[i[0]] in ("fp8_block",):
                fb = m & (df["gemm_dtype"].to_numpy() == "fp8_block")
                j = np.where(fb)[0]
                r = LS.trtllm_fp8_block_configs(M[j], N[j], K[j], v)
                put(fb, r, tiles=np.asarray(r["tiles"], float), promo=1.0)
                quant(fb, LS.quant_pass(M[j], K[j], "trtllm_1x128", v))
            if src == "torch_flow":
                f8 = m & (df["gemm_dtype"].to_numpy() == "fp8")
                if f8.any():
                    j = np.where(f8)[0]
                    quant(f8, LS.quant_pass(M[j], K[j], "trtllm_per_tensor_dynamic", v))
                fb = m & (df["gemm_dtype"].to_numpy() == "fp8_block")
                if fb.any() and not known[fb].all():
                    j = np.where(fb)[0]
                    r = LS.trtllm_fp8_block_configs(M[j], N[j], K[j], v)
                    put(fb, r, tiles=np.asarray(r["tiles"], float), promo=1.0)
                    quant(fb, LS.quant_pass(M[j], K[j], "trtllm_1x128", v))
    # undeterminable quant launch shapes (Inductor): one CTA per row, 256 threads, 16 B vectors
    unk = ~(out["q_grid"] > 0) & np.isfinite(out["q_bytes"])
    out["q_grid"][unk] = M[unk]; out["q_threads"][unk] = 256; out["q_vec"][unk] = 16
    for k in ["q_bytes", "q_kernels"]:
        out[k] = np.nan_to_num(out[k], nan=0.0)
    return out, known


class HardwareGemm(Model):
    name = "HW_v4"
    names = ["log_eps_bf16", "log_eps_fp8", "log_k0", "log_c_tile", "log_l2bw_sm", "log_eta",
             "log_lat", "p", "log_t_launch", "log_kappa", "log_lam", "log_eps_cc"]
    init = [np.log(0.75), np.log(0.7), np.log(256), np.log(2e-7), np.log(60e9), np.log(0.85),
            np.log(8e-7), 3.0, np.log(3e-6), np.log(0.8), np.log(2.5), np.log(0.5)]
    lo = [np.log(0.1), np.log(0.1), np.log(1), np.log(1e-9), np.log(5e9), np.log(0.2),
          np.log(5e-8), 1.0, np.log(1e-7), np.log(0.1), np.log(1.0), np.log(0.02)]
    hi = [np.log(1.3), np.log(1.3), np.log(1e5), np.log(1e-5), np.log(1e12), np.log(1.2),
          np.log(1e-5), 12.0, np.log(3e-5), np.log(2.0), np.log(10.0), np.log(2.0)]

    def __init__(self, chip):
        self.chip = chip

    def phi(self, df):
        ch = self.chip
        n = len(df)
        M = df["m"].to_numpy(float); N = df["n"].to_numpy(float); K = df["k"].to_numpy(float)
        dt = df["gemm_dtype"].to_numpy()
        eb = np.array([BYTES[d][0] for d in dt], float)
        lo, known = _lowered(df)
        # generic candidate space for rows whose kernel choice is not readable from code
        gen = [(bm, bn, s, ps) for bm, bn in GEN_TILES for s in GEN_SPLITS for ps in (0, 1)]
        C = len(gen)
        A = lambda v: np.repeat(np.asarray(v, float)[None], n, 0)  # noqa: E731
        BM = A([g[0] for g in gen]); BN = A([g[1] for g in gen]); BK = np.full((n, C), 64.0)
        SP = A([g[2] for g in gen]); PS = A([g[3] for g in gen]); ST = np.full((n, C), GEN_STAGES)
        tiles = np.ceil(M[:, None] / BM) * np.ceil(N[:, None] / BN)
        grid = np.where(PS > 0, np.minimum(tiles * SP, ch.sms), tiles * SP)
        valid = (SP == 1) | (np.ceil(K[:, None] / SP) >= 2 * BK)
        promo = np.zeros((n, C))
        # lowered rows: slot 0 is the exact config; every other slot invalid
        kidx = np.where(known)[0]
        for key, arr in [("BM", BM), ("BN", BN), ("BK", BK), ("stages", ST), ("tiles", tiles),
                         ("grid", grid), ("persistent", PS), ("split", SP), ("promo", promo)]:
            arr[kidx, 0] = lo[key][kidx]
        valid[kidx, :] = False; valid[kidx, 0] = True
        Kc = np.ceil(K[:, None] / SP)
        nk = np.ceil(Kc / BK)
        work = tiles * SP
        tpc = np.where(PS > 0, np.ceil(work / np.maximum(grid, 1)), np.ceil(work / ch.sms))
        active = np.minimum(np.where(PS > 0, grid, work), ch.sms)
        U = (M * K + K * N) * eb + M * N * 2
        U = U + (dt == "fp8_block") * 4 * (M * np.ceil(K / 128) + np.ceil(N / 128) * np.ceil(K / 128))
        U2 = U[:, None] + np.where(SP > 1, 2 * SP * M[:, None] * N[:, None] * 4, 0.0)
        c, shared = copies(df)
        wset = c * K * N * eb + np.where(shared, 1, c) * (M * K * eb + M * N * 2)
        P = np.array([ch.peak[d] for d in dt]) / ch.sms
        q_active = np.minimum(lo["q_grid"], ch.sms * np.maximum(np.floor(OCC_THREADS / np.maximum(lo["q_threads"], 1)), 1))
        return dict(_n=n, valid=valid, tpc=tpc, active=active, BM=BM, BN=BN, BK=BK, nk=nk, ST=ST,
                    promo=promo, eb=eb[:, None], U2=U2, wset=wset, P=P[:, None],
                    isfp8=(dt != "bfloat16").astype(float)[:, None],
                    q_bytes=lo["q_bytes"], q_inflight=q_active * lo["q_threads"] * lo["q_vec"],
                    q_k=lo["q_kernels"], BW=ch.hbm, L2=ch.l2, known=known)

    def predict(self, th, X):
        e = np.exp
        eps = np.where(X["isfp8"] > 0, e(th[1]), e(th[0]))
        k0, ct, l2, eta, lat, p, tl, kap, lam, ecc = (e(th[2]), e(th[3]), e(th[4]), e(th[5]), e(th[6]),
                                                      th[7], e(th[8]), e(th[9]), e(th[10]), e(th[11]))
        BM, BN, BK, nk = X["BM"], X["BN"], X["BK"], X["nk"]
        comp = 2 * BM * BN * BK * nk / (X["P"] * eps) * (1 + k0 / (nk * BK))
        comp = comp + X["promo"] * 2 * BM * BN * nk / (FP32_PEAK / 132 * ecc)
        opnd = (BM + BN) * BK * nk * X["eb"] / l2
        m = np.maximum(comp, opnd)
        per_tile = m * ((comp / m) ** p + (opnd / m) ** p) ** (1 / p) + ct
        t_sm = X["tpc"] * per_tile
        hit = 1.0 / (1.0 + (X["wset"] / (kap * X["L2"])) ** 8)
        bw = X["BW"] * eta / (1 - hit + hit / lam)
        inflight = X["active"] * X["ST"] * BK * (BM + BN) * X["eb"]
        bw_eff = np.minimum(bw[:, None], inflight / lat)
        t_hbm = X["U2"] / bw_eff
        m2 = np.maximum(t_sm, t_hbm)
        t = m2 * ((t_sm / m2) ** p + (t_hbm / m2) ** p) ** (1 / p)
        t = np.where(X["valid"], t, np.inf).min(axis=1)
        q = X["q_bytes"] / np.minimum(X["BW"] * eta, np.maximum(X["q_inflight"], 1) / lat)
        return tl * (1 + X["q_k"]) + t + np.where(X["q_bytes"] > 0, q, 0.0)


# ------------------------------------------------------------------------------------- v5
# Kernel structure from the code (no new coefficients):
#  * streams: independent tensor-core instruction streams per CTA. A ping-pong kernel's two
#    consumer warpgroups and DeepGEMM's BLOCK_M/64 math warpgroups each run their own
#    wgmma -> wait -> promote loop (DeepGEMM sm90_fp8_gemm_1d2d.cuh:308-345), so one's CUDA-core
#    promotion overlaps another's MMA; a cooperative kernel's warpgroups run in lockstep (1).
#  * occ: resident CTAs per SM (shared-memory limited; persistent kernels are launch-bounded to 1).
#  * per-CTA scheduling cost (theta c_cta, hardware) charged per wave of CTAs, for GEMM and quant.
SMEM_PER_SM = 228 * 1024  # hopper_facts.yaml (CUDA C++ Programming Guide, cc 9.0)


def _streams_vllm(sched, BM):
    return np.select([sched == 1, sched == 4, (sched == 5) | (sched == 6)], [2, 2, np.maximum(BM // 64, 1)], 1).astype(float)


def _streams_s(sched, BM):
    return np.select([sched == 1, sched == 4], [2, np.maximum(BM // 64, 1)], 1).astype(float)


_orig_lowered = _lowered


def _lowered_v5(df):
    out, known = _orig_lowered(df)
    M = df["m"].to_numpy(); N = df["n"].to_numpy(); K = df["k"].to_numpy()
    ks = df["kernel_source"].to_numpy(); coll = df["collection"].to_numpy(); dt = df["gemm_dtype"].to_numpy()
    for c in np.unique(coll):
        v = c.split("/")[1]
        for src in np.unique(ks[coll == c]):
            i = np.where((coll == c) & (ks == src))[0]
            Mi, Ni, Ki = M[i], N[i], K[i]
            if src == "CutlassFP8ScaledMMLinearKernel":
                r = LV.cutlass_fp8_configs(Mi, Ni, Ki, v); out["streams"][i] = _streams_vllm(np.asarray(r["schedule"]), np.asarray(r["BM"]))
            elif src == "CutlassFp8BlockScaledMMKernel":
                r = LV.cutlass_fp8_block_configs(Mi, Ni, Ki, v); out["streams"][i] = _streams_vllm(np.asarray(r["schedule"]), np.asarray(r["BM"]))
            elif src == "FlashInferFp8BlockScaledMMKernel":
                r = LV.flashinfer_fp8_block_configs(Mi, Ni, Ki, v); out["streams"][i] = _streams_vllm(np.asarray(r["schedule"]), np.asarray(r["BM"]))
            elif src in ("DeepGemmFp8BlockScaledMMKernel", "sglang_deepgemm_gemm_nt_f8f8bf16"):
                r = LD.configs(Mi, Ni, Ki, c)
                out["streams"][i] = np.asarray(r["num_math_threads"], float) / 128
            elif src == "sglang_sgl_kernel_fp8_scaled_mm":
                r = LS.sgl_fp8_scaled_mm_configs(Mi, Ni, Ki, v); out["streams"][i] = _streams_s(np.asarray(r["schedule"]), np.asarray(r["BM"]))
            elif src == "sglang_triton_w8a8_block_fp8":
                r = LS.sgl_triton_block_fp8_configs(Mi, Ni, Ki, v)
                smem = np.asarray(r["stages"]) * (np.asarray(r["BM"]) + np.asarray(r["BN"])) * np.asarray(r["BK"])
                out["occ"][i] = np.clip(SMEM_PER_SM // (smem + 1024), 1, 16)
            elif src == "torch_flow":
                fb = i[dt[i] == "fp8_block"]
                if len(fb):
                    r = LS.trtllm_fp8_block_configs(M[fb], N[fb], K[fb], v)
                    out["streams"][fb] = _streams_s(np.asarray(r["schedule"]), np.asarray(r["BM"]))
    return out, known


class HardwareGemmV5(HardwareGemm):
    name = "HW_v5"
    names = HardwareGemm.names + ["log_c_cta"]
    init = HardwareGemm.init[:11] + [np.log(0.5)] + [np.log(5e-8)]
    lo = HardwareGemm.lo[:11] + [np.log(0.02)] + [np.log(1e-10)]
    hi = HardwareGemm.hi[:11] + [np.log(1.0)] + [np.log(5e-6)]

    def phi(self, df):
        global _lowered
        _lowered, saved = _lowered_v5, _lowered
        try:
            X = super().phi(df)
            lo, known = _lowered_v5(df)
        finally:
            _lowered = saved
        n = len(df)
        C = X["BM"].shape[1]
        streams = np.full((n, C), 2.0); occ = np.ones((n, C))   # generic: ping-pong-like, 1 CTA/SM
        kidx = np.where(known)[0]
        streams[kidx, 0] = lo["streams"][kidx]; occ[kidx, 0] = lo["occ"][kidx]
        X["streams"], X["occ"] = streams, occ
        # waves of CTAs and busiest-SM tile count, now occupancy-aware
        work = np.ceil(X["tpc"])  # placeholder overwritten below
        X["q_waves"] = np.ceil(np.maximum(lo["q_grid"], 0) / (self.chip.sms * np.maximum(np.floor(OCC_THREADS / np.maximum(lo["q_threads"], 1)), 1)))
        return X

    def predict(self, th, X):
        e = np.exp
        eps = np.where(X["isfp8"] > 0, e(th[1]), e(th[0]))
        k0, ct, l2, eta, lat, p, tl, kap, lam, ecc, ccta = (e(th[2]), e(th[3]), e(th[4]), e(th[5]), e(th[6]),
                                                             th[7], e(th[8]), e(th[9]), e(th[10]), e(th[11]), e(th[12]))
        BM, BN, BK, nk = X["BM"], X["BN"], X["BK"], X["nk"]
        S = 132.0
        tc = 2 * BM * BN * BK * nk / (X["P"] * eps) * (1 + k0 / (nk * BK))
        pr = X["promo"] * 3 * BM * BN * nk / (FP32_PEAK / S * ecc)
        nil = X["streams"] * X["occ"]
        comp = np.maximum(tc * X["occ"], (tc + pr) * X["occ"] / nil)   # per tile-slot group on one SM
        comp = comp / X["occ"]                                          # per tile
        opnd = (BM + BN) * BK * nk * X["eb"] / l2
        m = np.maximum(comp, opnd)
        per_tile = m * ((comp / m) ** p + (opnd / m) ** p) ** (1 / p) + ct
        t_sm = X["tpc"] * per_tile
        hit = 1.0 / (1.0 + (X["wset"] / (kap * X["L2"])) ** 8)
        bw = X["BW"] * eta / (1 - hit + hit / lam)
        t_hbm = X["U2"] / bw[:, None]
        m2 = np.maximum(t_sm, t_hbm)
        t = m2 * ((t_sm / m2) ** p + (t_hbm / m2) ** p) ** (1 / p)
        t = t + ccta * np.ceil(X["tpc"] / X["occ"])
        t = np.where(X["valid"], t, np.inf).min(axis=1)
        q = X["q_bytes"] / np.minimum(X["BW"] * eta, np.maximum(X["q_inflight"], 1) / lat)
        q = np.where(X["q_bytes"] > 0, q + ccta * X["q_waves"], 0.0)
        return tl * (1 + X["q_k"]) + t + q
