"""GEMM: today's registry forms (baselines) and the invariant physics form.

phi never reads a timing: it is shape, dtype and the chip's catalog specs. theta is per
canonical family (common.GEMM_FAMILY) and nothing else.
"""
from __future__ import annotations

import numpy as np

from fit import Model

BYTES = {"bfloat16": (2, 2, 2), "fp8": (1, 1, 2), "fp8_block": (1, 1, 2)}  # A, B, C element bytes

# The tile/split space an autotuned Hopper GEMM chooses from. Generic for v1; a family's own
# space is what code analysis of its kernel configs will supply.
TILES = [(64, 64), (64, 128), (128, 64), (128, 128), (128, 256), (256, 128), (64, 256)]
SPLITS = [1, 2, 4, 8]
BK = 64


def base_phi(df, chip):
    M = df["m"].to_numpy(float); N = df["n"].to_numpy(float); K = df["k"].to_numpy(float)
    dt = df["gemm_dtype"].to_numpy()
    ab = np.array([BYTES[d][0] for d in dt]); bb = np.array([BYTES[d][1] for d in dt])
    cb = np.array([BYTES[d][2] for d in dt])
    P = np.array([chip.peak[d] for d in dt])
    A = M * K * ab; B = K * N * bb; C = M * N * cb
    blk = (dt == "fp8_block").astype(float)
    scales = blk * 4 * (M * np.ceil(K / 128) + np.ceil(N / 128) * np.ceil(K / 128))
    per = (dt == "fp8").astype(float) * 4 * (M + N)  # per-token / per-channel scales
    U = A + B + C + scales + per
    return dict(M=M, N=N, K=K, P=P, A=A, B=B, U=U, F=2 * M * N * K,
                S=float(chip.sms), BW=chip.hbm, L2=chip.l2)


class RegistryRamp(Model):
    """Today: t = t0 + max(F / (P * eps * M/(M+Mh)), U / (BW * eta))."""
    name = "B1_registry_ramp"
    names = ["log_eps", "log_mh", "log_eta", "log_t0"]
    init = [np.log(0.7), np.log(100), np.log(0.8), np.log(5e-6)]
    lo = [np.log(0.05), np.log(1), np.log(0.05), np.log(1e-7)]
    hi = [np.log(1.2), np.log(1e5), np.log(1.2), np.log(1e-3)]

    def __init__(self, chip):
        self.chip = chip

    def phi(self, df):
        return base_phi(df, self.chip)

    def eff(self, th, X):
        return np.exp(th[0]) * X["M"] / (X["M"] + np.exp(th[1]))

    def predict(self, th, X):
        tc = X["F"] / (X["P"] * self.eff(th, X))
        tm = X["U"] / (X["BW"] * np.exp(th[2]))
        return np.exp(th[3]) + np.maximum(tc, tm)


class RegistryShapeRamp(RegistryRamp):
    """Today's shape-aware variant (price.ShapeEfficiency): ramps in M, N and K."""
    name = "B2_registry_shape_ramp"
    names = RegistryRamp.names + ["log_nh", "log_kh"]
    init = RegistryRamp.init + [np.log(100), np.log(100)]
    lo = RegistryRamp.lo + [np.log(1), np.log(1)]
    hi = RegistryRamp.hi + [np.log(1e5), np.log(1e5)]

    def eff(self, th, X):
        return (np.exp(th[0]) * X["M"] / (X["M"] + np.exp(th[1])) * X["N"] / (X["N"] + np.exp(th[4]))
                * X["K"] / (X["K"] + np.exp(th[5])))


class Invariant(Model):
    """Physics form over an autotuned config space.

    For each (tile BMxBN, split-K s): CTAs = ceil(M/BM) ceil(N/BN) s, waves = ceil(CTAs/S).
      compute  = waves * 2*BM*BN*ceil(K/s) / (P/S * eps) * (1 + a/I_tile) * (1 + K0/ceil(K/s))
                 (padding and wave quantisation are in waves and the padded tile; I_tile is
                 the tile's operand reuse BM*BN/(BM+BN))
      memory   = (U + split-K partials + mu * L2-missed reuse) / (BW * eta * min(1, CTAs/(rho*S)))
      time     = (compute^p + memory^p)^(1/p)
    The kernel is taken to be the fastest config (an autotuner's choice), plus a launch floor t0.
    """
    name = "INV_physics"
    names = ["log_eps", "log_a", "log_k0", "log_eta", "log_rho", "p", "log_t0", "log_mu"]
    init = [np.log(0.8), np.log(8), np.log(64), np.log(0.8), np.log(0.5), 3.0, np.log(4e-6), np.log(0.5)]
    lo = [np.log(0.05), np.log(0.01), np.log(1), np.log(0.05), np.log(0.02), 1.0, np.log(1e-7), np.log(1e-3)]
    hi = [np.log(1.5), np.log(500), np.log(1e4), np.log(1.2), np.log(4), 12.0, np.log(1e-3), np.log(10)]

    def __init__(self, chip):
        self.chip = chip

    def phi(self, df):
        X = base_phi(df, self.chip)
        M, N, K, S = X["M"][:, None], X["N"][:, None], X["K"][:, None], X["S"]
        cfg = [(bm, bn, s) for bm, bn in TILES for s in SPLITS]
        BM = np.array([c[0] for c in cfg], float)[None]; BN = np.array([c[1] for c in cfg], float)[None]
        SP = np.array([c[2] for c in cfg], float)[None]
        tm, tn = np.ceil(M / BM), np.ceil(N / BN)
        ctas = tm * tn * SP
        kc = np.ceil(K / SP)
        valid = (SP == 1) | (kc >= BK)  # a split must leave at least one k-block per CTA
        X["waves"] = np.ceil(ctas / S)
        X["cta_flops"] = 2 * BM * BN * kc
        X["itile"] = (BM * BN / (BM + BN)) * np.ones_like(M)
        X["kc"] = kc
        X["ctas"] = ctas
        part = np.where(SP > 1, 2 * SP * M * N * 4, 0.0)
        A, B = X["A"][:, None], X["B"][:, None]
        raw = A * tn + B * tm
        miss = np.clip(1 - X["L2"] / (A + B), 0, 1)
        X["bytes"] = X["U"][:, None] + part
        X["extra"] = miss * np.maximum(raw - (A + B), 0)
        X["valid"] = valid
        return X

    def predict(self, th, X):
        eps, a, k0, eta, rho, p, t0, mu = (np.exp(th[0]), np.exp(th[1]), np.exp(th[2]), np.exp(th[3]),
                                           np.exp(th[4]), th[5], np.exp(th[6]), np.exp(th[7]))
        psm = X["P"][:, None] / X["S"]
        tc = X["waves"] * X["cta_flops"] / (psm * eps) * (1 + a / X["itile"]) * (1 + k0 / X["kc"])
        conc = np.minimum(1.0, X["ctas"] / (rho * X["S"]))
        tmm = (X["bytes"] + mu * X["extra"]) / (X["BW"] * eta * conc)
        m = np.maximum(tc, tmm)
        t = m * ((tc / m) ** p + (tmm / m) ** p) ** (1 / p)
        t = np.where(X["valid"], t, np.inf)
        return t0 + t.min(axis=1)


# ------------------------------------------------------------------------------------- v2
# Features added after v1, each from the collectors' code (FEATURES.md), never from a timing.
TILES_V2 = TILES + [(16, 128), (32, 128), (16, 256), (32, 256), (64, 32), (128, 32)]  # swap-AB small-M tiles
H200_TOTAL_MEMORY = 150109880320
L2_DEVICE_BYTES = 52428800  # cudaDevAttrL2CacheSize on H100/H200 (lowering/hopper_facts.yaml:68)  # torch total_memory, catalog h200.yaml MemoryGiB


def copies(df):
    """How many weight copies one timed replay cycles through, and whether they share the input.

    Cites at the collector commit that produced each collection (audit/audit_dense.json):
    vLLM -- 1 for fp8_block, else 6, one shared x: aisim@cbaf51b64f:python/aisimulate/collector/
      vllm/collect_gemm.py:263 (0.25.0), aisim@ee219cc60e:...:262 (0.30.0), aisim@bf65f5b0e:...:351
      (0.31.0, hash-verified stand-in for 572c7ba30e); aic@d5bad971c:collector/vllm/collect_gemm.py (0.24.0).
    SGLang -- 45% memory budget, 1..6, own x/out: aic@e23be5a79:collector/sglang/collect_gemm.py:294-298
      (0.5.14), aisim@5c0f54a55b:python/aisimulate/collector/sglang/collect_gemm.py:404-408 (0.5.21).
      sglang/0.5.20 ran collect_gemm_0520.py, whose persistent bytes differ (Round 2):
      fp8_block adds N*K + M*K + 4N + 4M, fp8 adds nothing (aisim@bf65f5b0e:python/aisimulate/
      collector/sglang/collect_gemm_0520.py:216-228).
    TRT-LLM -- max(1, min(5, ceil(L2 / weight bytes))) with L2 = cudaDeviceGetAttribute(
      cudaDevAttrL2CacheSize) (aic@dec5f4cd2:collector/trtllm/collect_gemm.py:54-62,177-179 for rc20;
      aisim@3c6b058f2f:python/aisimulate/collector/trtllm/collect_gemm.py:182-184 for rc29) =
      52428800 B on H100/H200 (lowering/hopper_facts.yaml:68).
    """
    M = df["m"].to_numpy(float); N = df["n"].to_numpy(float); K = df["k"].to_numpy(float)
    dt = df["gemm_dtype"].to_numpy(); fw = df["fw"].to_numpy()
    c = np.ones(len(df)); shared = np.zeros(len(df), bool)
    v = fw == "vllm"
    c[v] = np.where(dt[v] == "fp8_block", 1, 6); shared[v] = True
    s = fw == "sglang"
    pers = M * K * 2 + M * N * 2
    pers = pers + np.select([dt == "bfloat16", dt == "fp8", dt == "fp8_block"],
                            [N * K * 2, N * K + M * K + N * 4 + M * 4,
                             N * K + np.ceil(N / 128) * np.ceil(K / 128) * 4], 0)
    # sglang/0.5.20: collect_gemm_0520.py@bf65f5b0e:216-222 (fp8_block persistent N*K+M*K+4N+4M,
    # fp8 has no branch there -> nothing added)
    s20 = (fw == "sglang") & (df["collection"].to_numpy() == "sglang/0.5.20")
    pers20 = M * K * 2 + M * N * 2 + np.select([dt == "bfloat16", dt == "fp8_block"],
                                               [N * K * 2, N * K + M * K + N * 4 + M * 4], 0)
    pers = np.where(s20, pers20, pers)
    trans = np.where(dt == "bfloat16", 0, N * K * 4)
    trans = np.where(s20 & (dt == "fp8"), 0, trans)
    budget = H200_TOTAL_MEMORY * 0.45
    cs = np.where(pers + trans >= budget, 1, np.clip((budget - trans) // np.maximum(pers, 1), 1, 6))
    c[s] = cs[s]
    t = fw == "trtllm"
    wb = N * K * np.where(dt == "bfloat16", 2, 1)
    c[t] = np.clip(np.ceil(L2_DEVICE_BYTES / wb[t]), 1, 5); shared[t] = True
    return c, shared


class InvariantV2(Invariant):
    """v1 plus: the activation-quantisation pass of fp8 rows; the L2 residency the collection
    protocol creates (copies cycled per replay); swap-AB small-M tiles; and how strictly the
    kernel quantises waves (omega: 1 = full waves, 0 = persistent / stream-K)."""
    name = "INV_v2"
    names = Invariant.names + ["log_tq", "log_kappa", "log_lambda", "omega"]
    init = Invariant.init + [np.log(3e-6), np.log(0.8), np.log(2.5), 0.7]
    lo = Invariant.lo + [np.log(1e-7), np.log(0.1), np.log(1.0), 0.0]
    hi = Invariant.hi + [np.log(1e-4), np.log(2.0), np.log(10.0), 1.0]

    def phi(self, df):
        X = base_phi(df, self.chip)
        M, N, K, S = X["M"][:, None], X["N"][:, None], X["K"][:, None], X["S"]
        cfg = [(bm, bn, s) for bm, bn in TILES_V2 for s in SPLITS]
        BM = np.array([c[0] for c in cfg], float)[None]; BN = np.array([c[1] for c in cfg], float)[None]
        SP = np.array([c[2] for c in cfg], float)[None]
        tm, tn = np.ceil(M / BM), np.ceil(N / BN)
        ctas = tm * tn * SP
        kc = np.ceil(K / SP)
        X["valid"] = (SP == 1) | (kc >= BK)
        X["wceil"] = np.ceil(ctas / S); X["wfrac"] = ctas / S
        X["cta_flops"] = 2 * BM * BN * kc
        X["itile"] = (BM * BN / (BM + BN)) * np.ones_like(M)
        X["kc"] = kc; X["ctas"] = ctas
        A, B = X["A"][:, None], X["B"][:, None]
        X["bytes"] = X["U"][:, None] + np.where(SP > 1, 2 * SP * M * N * 4, 0.0)
        X["extra"] = np.clip(1 - X["L2"] / (A + B), 0, 1) * np.maximum(A * tn + B * tm - (A + B), 0)
        # quantisation pre-pass: read bf16 activations, write fp8 + scales
        dt = df["gemm_dtype"].to_numpy()
        q = dt != "bfloat16"
        Mv, Kv = X["M"], X["K"]
        scales = np.where(dt == "fp8_block", 4 * Mv * np.ceil(Kv / 128), 4 * Mv)
        X["qbytes"] = np.where(q, 3 * Mv * Kv + scales, 0.0)
        X["qctas"] = np.maximum(np.ceil(Mv * Kv / 4096), 1)
        X["isq"] = q.astype(float)
        # protocol L2 residency: the bytes one replay cycles through, against L2
        c, shared = copies(df)
        X["wset"] = c * X["B"] + np.where(shared, 1, c) * (X["A"] + X["M"] * X["N"] * 2)
        return X

    def predict(self, th, X):
        eps, a, k0, eta, rho, p, t0, mu = (np.exp(th[0]), np.exp(th[1]), np.exp(th[2]), np.exp(th[3]),
                                           np.exp(th[4]), th[5], np.exp(th[6]), np.exp(th[7]))
        tq, kappa, lam, om = np.exp(th[8]), np.exp(th[9]), np.exp(th[10]), th[11]
        S = X["S"]
        hit = 1.0 / (1.0 + (X["wset"] / (kappa * X["L2"])) ** 8)       # fraction served from L2
        bw = X["BW"] * eta / (1 - hit + hit / lam)                       # blended bandwidth
        waves = om * X["wceil"] + (1 - om) * X["wfrac"]
        psm = X["P"][:, None] / S
        tc = waves * X["cta_flops"] / (psm * eps) * (1 + a / X["itile"]) * (1 + k0 / X["kc"])
        conc = np.minimum(1.0, X["ctas"] / (rho * S))
        tmm = (X["bytes"] + mu * X["extra"]) / (bw[:, None] * conc)
        m = np.maximum(tc, tmm)
        t = m * ((tc / m) ** p + (tmm / m) ** p) ** (1 / p)
        t = np.where(X["valid"], t, np.inf).min(axis=1)
        qconc = np.minimum(1.0, X["qctas"] / (rho * S))
        tquant = X["isq"] * (tq + X["qbytes"] / (X["BW"] * eta * qconc))
        return t0 + tquant + t


# ------------------------------------------------------------------------------------- v3
# Code-analysis features (FEATURES.md, "GEMM v3"):
#  * The activation-quantisation pass is its own kernel with its own code identity. vLLM rewrote
#    csrc/quantization/w8a8/fp8 between v0.25.0 and v0.30.0 (758 changed lines) while the CUTLASS
#    sm90 fp8 dispatch did not change, so the quant term is keyed by that identity (qid), and the
#    GEMM's theta is not.
#  * vLLM's CUTLASS sm90 fp8 kernel is chosen by a fixed table
#    (csrc/libtorch_stable/quantization/w8a8/cutlass/c3x/scaled_mm_sm90_fp8_dispatch.cuh @ v0.30.0,
#    cutlass_gemm_sm90_fp8_dispatch); the table gives the exact tile, so no search is needed.
def quant_id(df):
    """0 = the older quant code, 1 = the newer, per framework (only vLLM is resolved so far)."""
    ver = df["collection"].str.split("/").str[1]
    newer = (df["fw"] == "vllm") & ver.isin(["0.30.0", "0.31.0"])
    return newer.to_numpy().astype(int)


def vllm_cutlass_fp8_tile(M, N, K):
    """(BM, BN) along the problem's own m and n, from the dispatch table (swap-AB configs
    transposed back)."""
    BM = np.select([M <= 16, (M <= 64) & (N <= 1280), M <= 64, M <= 128, (M >= 8192) & (K >= 6144)],
                   [16, 16, 64, 64, 256], 128)
    BN = np.select([M <= 16, M <= 64, M <= 128], [64, 64, 128], 128)
    return BM.astype(float), BN.astype(float)


class InvariantV3(InvariantV2):
    name = "INV_v3"
    names = InvariantV2.names + ["log_tq1", "log_etaq0", "log_etaq1"]
    init = InvariantV2.init + [np.log(3e-6), np.log(0.5), np.log(0.5)]
    lo = InvariantV2.lo + [np.log(1e-7), np.log(0.02), np.log(0.02)]
    hi = InvariantV2.hi + [np.log(1e-4), np.log(1.2), np.log(1.2)]

    def phi(self, df):
        X = super().phi(df)
        X["qid"] = quant_id(df)
        fixed = (df["kernel_source"] == "CutlassFP8ScaledMMLinearKernel").to_numpy()
        if fixed.any():
            M, N, K, S = X["M"], X["N"], X["K"], X["S"]
            BM, BN = vllm_cutlass_fp8_tile(M, N, K)
            ctas = np.ceil(M / BM) * np.ceil(N / BN)
            # Put the table's config in slot 0 and mark every other slot invalid for these rows.
            for key, val in [("wceil", np.ceil(ctas / S)), ("wfrac", ctas / S),
                             ("cta_flops", 2 * BM * BN * K), ("itile", BM * BN / (BM + BN)),
                             ("kc", K), ("ctas", ctas), ("bytes", X["U"]), ("extra", 0 * M)]:
                X[key][fixed, 0] = val[fixed]
            X["valid"] = np.broadcast_to(X["valid"], X["wceil"].shape).copy()
            X["valid"][fixed, :] = False
            X["valid"][fixed, 0] = True
        return X

    def predict(self, th, X):
        base = th[:12].copy()
        # the quant term is computed here with per-identity parameters, so zero it in v2's form
        t_noq = InvariantV2.predict(self, np.concatenate([base[:8], [np.log(1e-12)], base[9:12]]), {**X, "isq": 0 * X["isq"]})
        eta, rho = np.exp(th[3]), np.exp(th[4])
        tq = np.where(X["qid"] == 1, np.exp(th[12]), np.exp(th[8]))
        etaq = np.where(X["qid"] == 1, np.exp(th[14]), np.exp(th[13]))
        qconc = np.minimum(1.0, X["qctas"] / (rho * X["S"]))
        return t_noq + X["isq"] * (tq + X["qbytes"] / (X["BW"] * etaq * qconc))
