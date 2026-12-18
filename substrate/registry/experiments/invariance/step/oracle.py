"""Oracle composition: split each FPM development row's error into kernel pricing vs composition.

DEVELOPMENT SET ONLY (GATES.md amendments 5-7): MiniMax-M2.7 / vLLM 0.25.1 / H200, read through
run_step.load_dev(); no other FPM path is opened. Fits nothing.

For every op of the step composition (compose.py, unchanged: same ops, shapes, host terms, overlap
rule) the GPU time of each unique op shape is replaced, where AISimulate H200 measured the same
kernel source at the same or bracketing shapes, by

    G_oracle = G_step_model - G_table_model + t_measured

  t_measured     the AISimulate latency, log-log interpolated between bracketing grid shapes
                 (multi-linear in log of every interpolated axis; distance recorded as the largest
                 |ln(query / nearest grid value)| over axes)
  G_table_model  the breadth lowering of the AISimulate row at the query shape, i.e. what the model
                 predicts for the collector's own timed call (same theta, same evaluator)
  G_step_model   the same op inside the step (compose.py), GPU part only (host issue cost removed,
                 exactly as compose.price splits it)

So the kernel-pricing error at that shape (model of the collector call vs its measurement) is
removed, while every step-vs-collector difference (cold L2 vs the collector's weight-copy
protocol, uniform-random vs AISimulate 'balanced' routing, the run's FA3 split cap, the q-quant
launch, eager copies) stays model-priced and is reported as an adjustment. Ops or launches with no
measured counterpart keep the model price and are flagged (coverage < 1).

Model rows: "compose_asis" is compose.price exactly (reproduced to 1e-6, asserted). "model" fixes one
composition bug found here (uid_times fix_head): compose.lower_head keeps every non-GEMM head launch in
alt 0 only while the lm_head GEMM has alts 0..77, so the min over alts drops the sampler, embedding,
final norm, logits all_gather and block-table upload. The oracle and the decomposition use the fixed head.

Two tiers:
  strict  only exact or bracketed (interpolated) shapes.
  proxy   strict + (a) log-log extrapolation up to 2x beyond a grid edge on the token axis (m,
          num_tokens, batch, kv length, message size), (b) prefill attention with a KV prefix:
          the context table has no prefix axis (sq == sk always), so the measured/model ratio of
          the same kernel at (b, isl=sq) and (b, isl=sk) (geometric mean) is transferred to the
          step's prefix shape. Proxy entries are model-dependent and flagged as such.

Counterparts (AISimulate @8ae6b658, systems/data/h200_sxm; all graph-replayed or GPU-bound loops):
  qkv_proj, o_proj  gemm/vllm/0.25.0 gemm_perf: DeepGemmFp8BlockScaledMMKernel (M >= 32) and
                    FlashInferFp8BlockScaledMMKernel (M < 32), fp8_block, exact (n, k), axis m
  attention decode  attention/vllm/0.25.0 generation_attention_perf: vllm_flash_attn_fa3, kv fp8,
                    head_dim 128, window 0, exact (num_heads, kv heads), axes batch, step (= kv len - 1)
  attention prefill attention/vllm/0.25.0 context_attention_perf: same filters, axes batch, isl
  moe               moe/vllm/0.25.0 moe_perf: vllm_fp8moe_triton_tritonexperts (ep 1) /
                    vllm_fp8moe_flashinfer_cutlass_flashinferexperts (ep > 1), fp8_block, H 3072,
                    I 1536, E 256, topk 8, exact (moe_tp, moe_ep), distribution 'balanced', axis num_tokens
  comm (custom AR)  comm/vllm/0.24.0 custom_allreduce_perf: vLLM_custom_graph, axis message_size
                    (the eager rows are audit-EXCLUDED, host-bound)
  comm (NCCL)       comm/nccl/2.26.2 nccl_perf (nccl-tests loop): all_reduce / all_gather /
                    reduce_scatter, half, axis message_size
  lm_head           gemm/vllm/0.25.0 torch.nn.functional.linear bf16, k 3072, axes m, n
  unmeasured        fused FlashInfer allreduce+add+RMSNorm, MiniMax Lamport q/k-norm, rope, Inductor
                    add+RMSNorm, router GEMM (fp32), embedding, final norm, sampler, block-table upload,
                    host terms.

  python step/oracle.py [--theta ../breadth/results/breadth-h200_sxm-r2-light.json]
                        [--theta2 ../breadth/results/breadth-h200_sxm-r1-nocomm.json]
"""
from __future__ import annotations

import argparse
import itertools
import json
import os
import sys

import numpy as np
import pandas as pd
import torch

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import compose as C  # noqa: E402  (patches LG.copies and LM.workload for the step)
import run_step as R  # noqa: E402
import launch  # noqa: E402
import gemm as GEMM_PROTO  # noqa: E402  the collector weight-copy protocol (compose overrides it)

LA, LC, LG, LM = C.LA, C.LC, C.LG, C.LM
STEP_COPIES = LG.copies
DATA = os.path.join(os.environ.get("AISIMULATE_DATA", os.path.join(
    R.CACHE, "aisim-src/repo/python/aisimulate/src/aisimulate_core/systems/data")), "h200_sxm")
CHIP = launch.Chip()
CLASSES = ["attention", "moe", "dense_gemm", "comm", "norm_rope_quant", "sampler"]
SRC = {
    "gemm": "aisimulate@8ae6b658:h200_sxm/gemm/vllm/0.25.0/gemm_perf.parquet",
    "gen": "aisimulate@8ae6b658:h200_sxm/attention/vllm/0.25.0/generation_attention_perf.parquet",
    "ctx": "aisimulate@8ae6b658:h200_sxm/attention/vllm/0.25.0/context_attention_perf.parquet",
    "moe": "aisimulate@8ae6b658:h200_sxm/moe/vllm/0.25.0/moe_perf.parquet",
    "ca": "aisimulate@8ae6b658:h200_sxm/comm/vllm/0.24.0/custom_allreduce_perf.parquet",
    "nccl": "aisimulate@8ae6b658:h200_sxm/comm/nccl/2.26.2/nccl_perf.parquet",
}
TIER_RANK = {"none": 0, "exact": 1, "interp": 2, "extrap": 3, "ratio": 4}


def klass(op, name):
    if op == "attention":
        return "attention"
    if op == "moe":
        return "moe"
    if op in ("qkv_proj", "o_proj", "router"):
        return "dense_gemm"
    if op in ("dp_comm", "dp_sync"):
        return "comm"
    if op in ("qk_norm", "rope"):
        return "norm_rope_quant"
    if op == "ar_norm":
        return "norm_rope_quant" if name.startswith("add_rmsnorm") else "comm"
    if op == "head":
        if name in ("gemm", "splitk_reduce"):
            return "dense_gemm"
        if name.startswith("nccl") or name.startswith("vllm_ca"):
            return "comm"
        if name in ("embedding_gather", "final_add_rmsnorm"):
            return "norm_rope_quant"
        return "sampler"
    raise KeyError(op)


# ------------------------------------------------------------------ measured grids
class Grid:
    """Median measured seconds per grid point, per exact key; log-log multilinear lookup."""

    def __init__(self, df, keys, axes):
        self.keys, self.axes = keys, axes
        self.pts, self.ax = {}, {}
        for k, sub in df.groupby(keys):
            k = k if isinstance(k, tuple) else (k,)
            s = sub.groupby(axes)["t"].median()
            self.pts[k] = {(i if isinstance(i, tuple) else (i,)): float(v) for i, v in s.items()}
            self.ax[k] = [np.array(sorted(set(p[j] for p in self.pts[k])), float) for j in range(len(axes))]

    def query(self, key, q, extrap=(), max_ext=2.0):
        """-> (seconds, distance, tier) or (nan, nan, 'none'). extrap: axis indices allowed to
        extrapolate (log-log, from the two outermost points) up to max_ext x beyond the edge."""
        key = key if isinstance(key, tuple) else (key,)
        if key not in self.pts:
            return np.nan, np.nan, "none"
        pts = self.pts[key]
        brk, tier, dist = [], "exact", 0.0
        for j, x in enumerate(q):
            xs = self.ax[key][j]
            x = float(x)
            d = float(np.min(np.abs(np.log(x / xs))))
            dist = max(dist, d)
            if d < 1e-12:
                v = xs[np.argmin(np.abs(np.log(x / xs)))]
                brk.append(((v, 1.0),))
                continue
            if xs[0] < x < xs[-1]:
                hi = int(np.searchsorted(xs, x)); lo = hi - 1
                tier = "interp" if tier != "extrap" else tier
            elif j in extrap and len(xs) >= 2 and (x / xs[-1] <= max_ext if x > xs[-1] else xs[0] / x <= max_ext):
                lo, hi = (len(xs) - 2, len(xs) - 1) if x > xs[-1] else (0, 1)
                tier = "extrap"
            else:
                return np.nan, dist, "none"
            w = (np.log(x) - np.log(xs[lo])) / (np.log(xs[hi]) - np.log(xs[lo]))
            brk.append(((xs[lo], 1 - w), (xs[hi], w)))
        acc = 0.0
        for corner in itertools.product(*brk):
            p = tuple(c[0] for c in corner)
            w = float(np.prod([c[1] for c in corner]))
            if w == 0:
                continue
            # exact keys are stored with the table's dtype; float axes compare by value
            v = pts.get(p)
            if v is None:
                v = pts.get(tuple(type(next(iter(pts))[i])(p[i]) for i in range(len(p))))
            if v is None:
                return np.nan, dist, "none"
            acc += w * np.log(v)
        return float(np.exp(acc)), dist, tier


def _read(rel):
    d = pd.read_parquet(os.path.join(DATA, rel))
    d = d[np.isfinite(d.latency) & (d.latency > 0)].copy()
    d["t"] = d.latency * 1e-3          # AISimulate latencies are milliseconds
    return d


def load_grids():
    g = _read("gemm/vllm/0.25.0/gemm_perf.parquet")
    a = {}
    a["gemm"] = Grid(g[g.gemm_dtype == "fp8_block"], ["kernel_source", "n", "k"], ["m"])
    a["lm_head"] = Grid(g[(g.kernel_source == "torch.nn.functional.linear") & (g.gemm_dtype == "bfloat16")], ["k"], ["m", "n"])
    for ph, f in (("gen", "generation"), ("ctx", "context")):
        d = _read(f"attention/vllm/0.25.0/{f}_attention_perf.parquet")
        d = d[(d.kernel_source == "vllm_flash_attn_fa3") & (d.head_dim == 128) & (d.window_size == 0) & (d.kv_cache_dtype == "fp8")]
        a[ph] = Grid(d, ["num_heads", "num_key_value_heads"], ["batch_size", "step"] if ph == "gen" else ["batch_size", "isl"])
    m = _read("moe/vllm/0.25.0/moe_perf.parquet")
    m = m[(m.hidden_size == C.H) & (m.inter_size == C.INTER) & (m.num_experts == C.E) & (m.topk == C.TOPK)
          & (m.moe_dtype == "fp8_block") & (m.distribution == "balanced")]
    a["moe"] = Grid(m, ["kernel_source", "moe_tp_size", "moe_ep_size"], ["num_tokens"])
    c = _read("comm/vllm/0.24.0/custom_allreduce_perf.parquet")
    a["ca"] = Grid(c[c.kernel_source == "vLLM_custom_graph"], ["num_gpus"], ["message_size"])
    n = _read("comm/nccl/2.26.2/nccl_perf.parquet")
    a["nccl"] = Grid(n[(n.nccl_dtype == "half") & (n.kernel_source == "NCCL")], ["op_name", "num_gpus"], ["message_size"])
    return a


# ------------------------------------------------------------------ model of the collector's own call
def table_time(th, L, nrows):
    if len(L) == 0:
        return np.zeros(nrows)
    return launch.row_time(th, launch.tensors(L), CHIP, nrows, "waves").numpy()


def model_gemm(th, m, n, k, ks, dtype="fp8_block"):
    gd = pd.DataFrame({"m": np.asarray(m, np.int64), "n": np.asarray(n, np.int64), "k": np.asarray(k, np.int64),
                       "gemm_dtype": dtype, "kernel_source": ks, "collection": "vllm/0.25.0", "fw": "vllm", "version": "0.25.0"})
    LG.copies = GEMM_PROTO.copies           # the collector's protocol (aisim@cbaf51b64f collect_gemm.py:263)
    try:
        L = LG.gemm(gd)
    finally:
        LG.copies = STEP_COPIES
    return table_time(th, L, len(gd))


def model_attn(th, phase, b, sq, sk, Hq, Hkv):
    n = len(b)
    df = pd.DataFrame({"batch_size": np.asarray(b, np.int64), "num_heads": np.asarray(Hq, np.int64),
                       "num_key_value_heads": np.asarray(Hkv, np.int64), "head_dim": 128, "window_size": 0,
                       "kv_cache_dtype": "fp8", "attn_dtype": "bfloat16", "beam_width": 1,
                       "kernel_source": "vllm_flash_attn_fa3", "collection": "vllm/0.25.0"})
    if phase == "gen":
        df["isl"] = 1; df["step"] = np.asarray(sk, np.int64) - 1
        L = LA.lower_generation(df)
    else:
        df["isl"] = np.asarray(sq, np.int64); df["step"] = 0
        L = LA.lower_context(df)
    return table_time(th, L, n)


def model_moe(th, T, mtp, ep, ks):
    md = pd.DataFrame({"kernel_source": ks, "version": C.MOE_VER, "moe_dtype": "fp8_block",
                       "num_tokens": np.asarray(T, np.int64), "hidden_size": C.H, "inter_size": C.INTER, "topk": C.TOPK,
                       "num_experts": C.E, "moe_tp_size": np.asarray(mtp, np.int64), "moe_ep_size": np.asarray(ep, np.int64),
                       "distribution": "balanced", "collection": "vllm/" + C.MOE_VER, "fw": "vllm"})
    return table_time(th, LM.lower_moe_table(md), len(md))


def model_ca(th, n, numel):
    df = pd.DataFrame({"num_gpus": np.asarray(n, np.int64), "message_size": np.asarray(numel, float),
                       "kernel_source": "vLLM_custom_graph", "collection": "vllm/0.24.0"})
    return table_time(th, LC.lower_custom_allreduce(df), len(df))


def model_nccl(th, op, n, numel):
    df = pd.DataFrame({"op_name": op, "num_gpus": np.asarray(n, np.int64), "message_size": np.asarray(numel, float),
                       "nccl_dtype": "half", "kernel_source": "NCCL", "collection": "nccl/2.26.2"})
    return table_time(th, LC.lower_nccl(df), len(df))


# ------------------------------------------------------------------ counterparts per op
def counterparts(op, u, grids, th, Gstep, proxy):
    """-> list of (class, meas[uid], table[uid], tier[uid], dist[uid], source). NaN meas = no counterpart."""
    n = len(u)
    out = []
    ext = (0,) if proxy else ()

    def look(grid, keys, qs, ext_axes=ext):
        r = [grid.query(k, q, ext_axes) for k, q in zip(keys, qs)]
        return (np.array([x[0] for x in r]), np.array([x[1] for x in r]), np.array([x[2] for x in r], object))

    if op in ("qkv_proj", "o_proj"):
        keys = list(zip(u.kernel_source, u.n.astype(int), u.k.astype(int)))
        t, dd, tr = look(grids["gemm"], keys, [(m,) for m in u.m])
        tab = model_gemm(th, u.m, u.n, u.k, u.kernel_source.to_numpy())
        out.append(("dense_gemm", t, tab, tr, dd, SRC["gemm"] + " [" + "/".join(sorted(set(u.kernel_source))) + "]"))
    elif op == "attention":
        dec = (u.sq.to_numpy() == 1) & (u.graph.to_numpy() == 1)   # decode rows: sq 1, full graph
        t = np.full(n, np.nan); tab = np.zeros(n); dd = np.full(n, np.nan); tr = np.full(n, "none", object)
        i = np.nonzero(dec)[0]
        if len(i):
            k = list(zip(u.Hq.to_numpy()[i], u.Hkv.to_numpy()[i]))
            tt, d_, r_ = look(grids["gen"], k, list(zip(u.b.to_numpy()[i], u.sk.to_numpy()[i] - 1)), (0, 1) if proxy else ())
            t[i], dd[i], tr[i] = tt, d_, r_
            tab[i] = model_attn(th, "gen", u.b.to_numpy()[i], 1, u.sk.to_numpy()[i], u.Hq.to_numpy()[i], u.Hkv.to_numpy()[i])
        p = np.nonzero(~dec)[0]
        if len(p):
            b, sq, sk = u.b.to_numpy()[p], u.sq.to_numpy()[p], u.sk.to_numpy()[p]
            k = list(zip(u.Hq.to_numpy()[p], u.Hkv.to_numpy()[p]))
            nopre = sq == sk
            t_sk, d_sk, r_sk = look(grids["ctx"], k, list(zip(b, sk)), (1,) if proxy else ())
            m_sk = model_attn(th, "ctx", b, sk, sk, u.Hq.to_numpy()[p], u.Hkv.to_numpy()[p])
            # strict: only prefix-free prefill (sq == sk) is the table's shape
            j = p[nopre]
            t[j], dd[j], tr[j], tab[j] = t_sk[nopre], d_sk[nopre], r_sk[nopre], m_sk[nopre]
            if proxy and (~nopre).any():
                q = ~nopre
                t_sq, d_sq, r_sq = look(grids["ctx"], [x for x, f in zip(k, q) if f], list(zip(b[q], sq[q])), (1,))
                m_sq = model_attn(th, "ctx", b[q], sq[q], sq[q], u.Hq.to_numpy()[p][q], u.Hkv.to_numpy()[p][q])
                lr = np.vstack([np.log(t_sq / m_sq), np.log(t_sk[q] / m_sk[q])])
                r = np.exp(np.nanmean(lr, axis=0))
                ok = np.isfinite(r)
                jj = p[q][ok]
                # ratio transfer: G' = r * G_step  (expressed as meas = r*G_step, table = G_step)
                t[jj] = r[ok] * Gstep[jj]; tab[jj] = Gstep[jj]; tr[jj] = "ratio"
                dd[jj] = np.nanmax(np.vstack([d_sq, d_sk[q]]), axis=0)[ok]
        out.append(("attention", t, tab, tr, dd, SRC["gen"] + " | " + SRC["ctx"] + " [vllm_flash_attn_fa3, kv fp8]"))
    elif op == "moe":
        keys = list(zip(u.kernel_source, u.moe_tp_size.astype(int), u.moe_ep_size.astype(int)))
        t, dd, tr = look(grids["moe"], keys, [(x,) for x in u.num_tokens])
        tab = model_moe(th, u.num_tokens, u.moe_tp_size, u.moe_ep_size, u.kernel_source.to_numpy())
        out.append(("moe", t, tab, tr, dd, SRC["moe"] + " [distribution balanced]"))
    elif op == "ar_norm":
        T = u["T"].to_numpy(float); tp = u["tp"].to_numpy(int)
        fmax = np.where(tp == 2, 64 * 2**20, np.where(tp == 4, 2 * 2**20, 0)) / (C.H * 2)
        S = T * C.H * 2.0
        ca = (tp > 1) & (T > fmax) & (S < 8 * 2**20)
        nc = (tp > 1) & (T > fmax) & ~ca
        t = np.full(n, np.nan); tab = np.zeros(n); dd = np.full(n, np.nan); tr = np.full(n, "none", object)
        for msk, nm in ((ca, "ca"), (nc, "nccl")):
            i = np.nonzero(msk)[0]
            if not len(i):
                continue
            keys = [(x,) for x in tp[i]] if nm == "ca" else [("all_reduce", x) for x in tp[i]]
            tt, d_, r_ = look(grids[nm], keys, [(x,) for x in S[i] / 2])
            t[i], dd[i], tr[i] = tt, d_, r_
            tab[i] = model_ca(th, tp[i], S[i] / 2) if nm == "ca" else model_nccl(th, "all_reduce", tp[i], S[i] / 2)
        out.append(("comm", t, tab, tr, dd, SRC["ca"] + " [vLLM_custom_graph] | " + SRC["nccl"] + " [all_reduce]"))
    elif op == "dp_comm":
        dp = u["dp"].to_numpy(int); T = u["T"].to_numpy(float)
        for nm, S in (("all_gather", dp * T * (C.H * 2 + C.TOPK * 8)), ("reduce_scatter", dp * T * C.H * 2.0)):
            tt, d_, r_ = look(grids["nccl"], [(nm, x) for x in dp], [(x,) for x in S / 2])
            out.append(("comm", tt, model_nccl(th, nm, dp, S / 2), r_, d_, SRC["nccl"] + f" [{nm}]"))
    elif op == "dp_sync":
        dp = u["dp"].to_numpy(int)
        S = 16.0 * dp
        tt, d_, r_ = look(grids["nccl"], [("all_reduce", x) for x in dp], [(x,) for x in S / 2], ())
        if proxy:   # below the smallest message the latency floor is flat: clamp at the smallest size
            tt2, d2, r2 = look(grids["nccl"], [("all_reduce", x) for x in dp], [(256.0,) for _ in dp])
            m = ~np.isfinite(tt)
            tt[m], d_[m], r_[m] = tt2[m], np.log(256.0 / (S[m] / 2)), "extrap"
            out.append(("comm", tt, model_nccl(th, "all_reduce", dp, np.where(m, 256.0, S / 2)), r_, d_, SRC["nccl"] + " [all_reduce, smallest size]"))
        else:
            out.append(("comm", tt, model_nccl(th, "all_reduce", dp, S / 2), r_, d_, SRC["nccl"] + " [all_reduce]"))
    elif op == "head":
        T = u["T"].to_numpy(float); B = u["B"].to_numpy(float); tp = u["tp"].to_numpy(int)
        nv = C.VOCAB // tp
        tt, d_, r_ = look(grids["lm_head"], [(C.H,)] * n, list(zip(B, nv)), (0, 1) if proxy else ())
        out.append(("dense_gemm", tt, model_gemm(th, B, nv, np.full(n, C.H), np.full(n, "torch.nn.functional.linear", object),
                                                 dtype="bfloat16"), r_, d_, SRC["gemm"] + " [torch.nn.functional.linear bf16]"))
        i = np.nonzero(tp > 1)[0]
        for nm, numel in (("ca", T * C.H), ("all_gather", B * C.VOCAB)):
            t = np.full(n, np.nan); tab = np.zeros(n); dd = np.full(n, np.nan); tr = np.full(n, "none", object)
            if len(i):
                g = grids["ca"] if nm == "ca" else grids["nccl"]
                keys = [(x,) for x in tp[i]] if nm == "ca" else [("all_gather", x) for x in tp[i]]
                t[i], dd[i], tr[i] = look(g, keys, [(x,) for x in numel[i]])
                tab[i] = model_ca(th, tp[i], numel[i]) if nm == "ca" else model_nccl(th, "all_gather", tp[i], numel[i])
            out.append(("comm", t, tab, tr, dd, (SRC["ca"] if nm == "ca" else SRC["nccl"]) + f" [{nm}]"))
    return out


# ------------------------------------------------------------------ per-uid step times (compose.price, split by class)
def uid_times(th, op, L, fix_head=True):
    """Per unique shape: best alt (min series time, as compose.price), its host part and its GPU part per class.

    fix_head: compose.lower_head puts the lm_head GEMM's cuBLAS candidates in alts 0..77 but every other
    head launch (embedding, embedding AR, final norm, logits all_gather, sampler, block-table upload) in
    alt 0 only, so compose.price's min over alts picks a GEMM-only alt and drops them. With fix_head the
    alt-0-only launches are common to every alt (only the GEMM candidates compete). fix_head=False is
    compose.price exactly (used for the as-is model and the reproduction check)."""
    T = launch.tensors(L)
    t = launch.launch_time(th, T, CHIP, "waves").numpy()
    e = {n: float(torch.exp(th[i])) for i, n in enumerate(launch.NAMES)}
    h = ((1 - L["graph"].to_numpy(float)) * e["t_host"] + L["host_ops"].to_numpy(float) * e["t_pyop"])
    row = L["row"].to_numpy(); alt = L["alt"].to_numpy()
    nu = int(row.max()) + 1; na = int(alt.max()) + 1
    common = np.zeros(len(L), bool)
    if fix_head and op == "head":
        common = ~L["name"].isin(["gemm", "splitk_reduce"]).to_numpy()
    k = row * na + alt
    acc = np.bincount(k[~common], t[~common], nu * na)
    pres = np.bincount(k[~common], None, nu * na) > 0
    acc = np.where(pres, acc, np.inf).reshape(nu, na)
    if common.any():
        acc = acc + np.bincount(row[common], t[common], nu)[:, None]
    best = acc.argmin(1)
    keep = common | (alt == best[row])
    rows = row[keep]
    host = np.bincount(rows, h[keep], nu)
    cls = np.array([klass(op, x) for x in L["name"].to_numpy()[keep]])
    G = {c: np.bincount(rows, (t - h)[keep] * (cls == c), nu) for c in CLASSES}
    return host, G


def model_asis(th, d, ops, launches):
    """compose.price exactly as run_step's headline (async host segments, compose.host_terms)."""
    t, *_ = C.price(th, ops, launches, len(d), overlap=True, host=C.host_terms(d, th))
    return t.numpy()


def _compose_total(G, H, S, ht):
    """compose.price's async rule: decode max(G, H + chain, update) + S; prefill max(H, G) + S + serial."""
    dec = ht["chain"] > 0
    return np.where(dec, np.maximum(np.maximum(G, H + ht["chain"]), ht["update"]) + S, np.maximum(H, G) + S + ht["serial"])


def run(th, d, ops, launches, us, grids, proxy, fix_head=False):
    n = len(d)
    e = {nm: float(torch.exp(th[i])) for i, nm in enumerate(launch.NAMES)}
    Hs = np.zeros(n); Ss = np.zeros(n); Sm = np.zeros(n); So = np.zeros(n); cov = np.zeros(n)
    Gm = {c: np.zeros(n) for c in CLASSES}; Go = {c: np.zeros(n) for c in CLASSES}
    flags = []
    for op, L in launches.items():
        if not len(L):
            continue
        host, G = uid_times(th, op, L, fix_head)
        Gtot = sum(G.values())
        o = ops[ops.op == op]
        rows = o.fpm_row.to_numpy(); uid = o.uid.to_numpy(); rep = o.rep.to_numpy()
        Gor = {c: G[c].copy() for c in CLASSES}
        parts = counterparts(op, us[op], grids, th, Gtot, proxy)
        tabsum = {c: np.zeros(len(Gtot)) for c in CLASSES}
        tball = {c: np.zeros(len(Gtot)) for c in CLASSES}
        anyok = {c: np.zeros(len(Gtot), bool) for c in CLASSES}
        for c, meas, tab, tr, dist, src in parts:
            ok_ = np.isfinite(meas)
            tabsum[c] += np.where(ok_ & (tr != "ratio"), tab, 0.0)
            tball[c] += np.where(ok_, tab, 0.0)
            anyok[c] |= ok_
        # model-priced (unmeasured) GPU time per uid: classes with no counterpart keep all of it; matched
        # classes keep only what the step adds beyond the collector's call (extra launches etc.)
        unc = sum(np.where(anyok[c], np.maximum(G[c] - tball[c], 0.0), G[c]) for c in CLASSES)
        for c, meas, tab, tr, dist, src in parts:
            ok = np.isfinite(meas)
            Gor[c] = Gor[c] + np.where(ok, meas - tab, 0.0)
            pr = ok & (tr != "ratio")
            flags.append(dict(op=op, cls=c, source=src, uids=len(meas), matched=int(ok.sum()),
                              exact=int((tr == "exact").sum()), interp=int((tr == "interp").sum()),
                              extrap=int((tr == "extrap").sum()), ratio=int((tr == "ratio").sum()),
                              dist_med=float(np.nanmedian(dist[ok])) if ok.any() else np.nan,
                              dist_max=float(np.nanmax(dist[ok])) if ok.any() else np.nan,
                              meas_over_model_med=float(np.median(meas[ok] / tab[ok])) if ok.any() else np.nan,
                              # step-vs-collector structure, model-priced (cold L2, routing, split cap, extra launches)
                              step_over_table_med=float(np.median(G[c][pr] / tabsum[c][pr])) if pr.any() else np.nan))
        clipped = sum(int((Gor[c] < 0).sum()) for c in CLASSES)
        if clipped:
            print(f"warning: {op}: {clipped} oracle class times clipped at 0", file=sys.stderr)
        for c in CLASSES:
            Gor[c] = np.maximum(Gor[c], 0.0)
        if op in C.SERIAL_OPS:
            # host-blocking op (compose.SERIAL_OPS): its host and GPU time add in series, outside max(H, G)
            Ss += np.bincount(rows, rep * host[uid], n)
            Sm += np.bincount(rows, rep * Gtot[uid], n)
            So += np.bincount(rows, rep * sum(Gor.values())[uid], n)
        else:
            Hs += np.bincount(rows, rep * host[uid], n)
            for c in CLASSES:
                Gm[c] += np.bincount(rows, rep * G[c][uid], n)
                Go[c] += np.bincount(rows, rep * Gor[c][uid], n)
        cov += np.bincount(rows, rep * unc[uid], n)
    Hs = Hs + ops.attrs["graph_replays"] * e["t_host"]
    if "eager_pyops" in ops.attrs:   # compose.eager_host_counts: Python host work of eager regions
        Hs = Hs + ops.attrs["eager_pyops"] * e["t_pyop"] + ops.attrs["eager_extra_launches"] * e["t_host"]
    ht = {k: v.numpy() for k, v in C.host_terms(d, th).items()}
    hser = ht["chain"] + ht["update"] + ht["serial"]
    Gm_t = sum(Gm.values()); Go_t = sum(Go.values())
    # compose.lower_head now repeats the non-GEMM head launches in every alt (the head-alt bug is fixed
    # in compose.py), so fix_head defaults to False; the host rule is compose.price's async form
    pm = _compose_total(Gm_t, Hs, Ss + Sm, ht)
    po = _compose_total(Go_t, Hs, Ss + So, ht)
    cov = 1.0 - cov / np.maximum(Go_t + So, 1e-30)   # measured-backed share of the oracle GPU time
    return dict(pm=pm, po=po, Gm=Gm, Go=Go, H=Hs, cov=np.clip(cov, 0.0, 1.0), host_serial=hser,
                Sm=Ss + Sm, So=Ss + So), pd.DataFrame(flags)


def bins(d):
    dec = (d.workload_kind == "decode").to_numpy()
    x = np.where(dec, d.batch_size, d.total_prefill_tokens)
    eb_d = [0, 8, 32, 128, 512, 1024]
    eb_p = [0, 256, 1024, 2048, 4096, 8192]
    lab = np.empty(len(d), object)
    for m, eb, nm in ((dec, eb_d, "B"), (~dec, eb_p, "P")):
        idx = np.digitize(x[m], eb[1:-1], right=True)
        lab[m] = [f"{nm}{eb[i] + 1}-{eb[i + 1]}" for i in idx]
    return lab


def main():
    if not hasattr(C, "_lower_op"):
        raise SystemExit("oracle.py: not ported to the recipe-driven compose.py (step/shared.py, the vLLM 0.25.1 recipe "
                         "ops); its counterpart tables key on the round-3 compose op set (git show f05327cd6:"
                         "substrate/registry/experiments/invariance/step/compose.py)")
    ap = argparse.ArgumentParser()
    ap.add_argument("--theta", default=os.path.join(HERE, "..", "breadth", "results", "breadth-h200_sxm-r2-light.json"))
    ap.add_argument("--theta2", default=os.path.join(HERE, "..", "breadth", "results", "breadth-h200_sxm-r1-nocomm.json"))
    ap.add_argument("--out", default=os.path.join(HERE, "results"))
    a = ap.parse_args()
    pd.set_option("display.width", 250); pd.set_option("display.max_columns", 60); pd.set_option("display.max_rows", 500)
    d = R.load_dev().reset_index(drop=True)
    us = {}
    orig = C._lower_op

    def capture(op, u, fn, dist):
        us[op] = u.reset_index(drop=True)
        return orig(op, u, fn, dist)
    C._lower_op = capture
    ops, launches, g = C.compose(d, dist="uniform_random")
    C._lower_op = orig
    grids = load_grids()
    giant = ((d.kv_seed_regime == "fake_fallback") & (d.total_kv_read_tokens > 1_000_000)).to_numpy()
    meas = d.latency_ms.to_numpy() * 1e-3
    res = {}
    for tag, path in (("r2", a.theta), ("r1", a.theta2)):
        th = R.theta_from(path)
        # sanity: the model composition here is compose.price's
        ref = model_asis(th, d, ops, launches)
        chk = run(th, d, ops, launches, us, grids, False, fix_head=False)[0]["pm"]
        dev = np.max(np.abs(chk / ref - 1))
        assert dev < 1e-6, f"model composition differs from compose.price by {dev}"
        for tier, proxy in (("strict", False), ("proxy", True)):
            r, fl = run(th, d, ops, launches, us, grids, proxy)
            r["asis"] = ref
            res[(tag, tier)] = (r, fl)
    lab = bins(d)
    keep = ~giant
    base = pd.DataFrame({"mode": d["mode"], "kind": d.workload_kind, "bin": lab})

    def err_table(tag, pooled_bins=False):
        rows = []
        bb = base.assign(bin="P0-all") if pooled_bins else base
        for (m, k, b), ix in bb[keep].groupby(["mode", "kind", "bin"]).groups.items():
            ix = np.asarray(ix)
            mm = meas[ix]
            row = dict(mode=m, kind=k, bin=b, n=len(ix))
            for name, key in (("compose_asis", ("strict", "asis")), ("model", ("strict", "pm")), ("oracle_strict", ("strict", "po")), ("oracle_proxy", ("proxy", "po"))):
                p = res[(tag, key[0])][0][key[1]][ix]
                rel = p / mm - 1
                row[name + "_med"] = np.median(np.abs(rel)); row[name + "_bias"] = np.median(rel)
            row["cov_strict"] = np.median(res[(tag, "strict")][0]["cov"][ix])
            row["cov_proxy"] = np.median(res[(tag, "proxy")][0]["cov"][ix])
            rows.append(row)
        return pd.DataFrame(rows).sort_values(["kind", "mode", "bin"], key=lambda s: s.map(_binkey) if s.name == "bin" else s)

    def decomp(tag, tier):
        r = res[(tag, tier)][0]
        rows = []
        for (m, k, b), ix in base[keep].groupby(["mode", "kind", "bin"]).groups.items():
            ix = np.asarray(ix)
            row = dict(mode=m, kind=k, bin=b, n=len(ix))
            for c in CLASSES:
                row[c] = np.mean((r["Gm"][c][ix] - r["Go"][c][ix]) / meas[ix])
            row["serial"] = np.mean((r["Sm"][ix] - r["So"][ix]) / meas[ix])
            row["sum"] = sum(row[c] for c in CLASSES) + row["serial"]
            row["head_alt_bug"] = np.mean((r["asis"][ix] - r["pm"][ix]) / meas[ix])
            row["model_bias_mean"] = np.mean(r["pm"][ix] / meas[ix] - 1)
            row["oracle_bias_mean"] = np.mean(r["po"][ix] / meas[ix] - 1)
            row["host_bound"] = np.mean(r["H"][ix] > sum(r["Go"].values())[ix])
            rows.append(row)
        return pd.DataFrame(rows).sort_values(["kind", "mode", "bin"], key=lambda s: s.map(_binkey) if s.name == "bin" else s)

    def shares(tag, tier):
        r = res[(tag, tier)][0]
        rows = []
        for (m, k, b), ix in base[keep].groupby(["mode", "kind", "bin"]).groups.items():
            ix = np.asarray(ix)
            row = dict(mode=m, kind=k, bin=b)
            for c in CLASSES:
                row[c] = np.mean(r["Go"][c][ix] / meas[ix])
            row["serial"] = np.mean(r["So"][ix] / meas[ix]); row["host_serial"] = np.mean(r["host_serial"][ix] / meas[ix])
            row["H_issue"] = np.mean(r["H"][ix] / meas[ix])
            rows.append(row)
        return pd.DataFrame(rows).sort_values(["kind", "mode", "bin"], key=lambda s: s.map(_binkey) if s.name == "bin" else s)

    def theta_shift(kind="decode"):
        """model per-class GPU time, r2 minus r1, as a fraction of measured (same composition)."""
        r2, r1 = res[("r2", "strict")][0], res[("r1", "strict")][0]
        o2, o1 = res[("r2", "proxy")][0], res[("r1", "proxy")][0]
        rows = []
        for (m, k, b), ix in base[keep].groupby(["mode", "kind", "bin"]).groups.items():
            ix = np.asarray(ix)
            row = dict(mode=m, kind=k, bin=b)
            for c in CLASSES:
                row[c] = np.mean((r2["Gm"][c][ix] - r1["Gm"][c][ix]) / meas[ix])
            row["host"] = np.mean((r2["H"][ix] + r2["host_serial"][ix] - r1["H"][ix] - r1["host_serial"][ix]) / meas[ix])
            row["r1_asis_bias"] = np.median(r1["asis"][ix] / meas[ix] - 1); row["r2_asis_bias"] = np.median(r2["asis"][ix] / meas[ix] - 1)
            row["r1_bias"] = np.median(r1["pm"][ix] / meas[ix] - 1); row["r2_bias"] = np.median(r2["pm"][ix] / meas[ix] - 1)
            row["oracle_r1_bias"] = np.median(o1["po"][ix] / meas[ix] - 1); row["oracle_r2_bias"] = np.median(o2["po"][ix] / meas[ix] - 1)
            rows.append(row)
        return pd.DataFrame(rows).sort_values(["kind", "mode", "bin"], key=lambda s: s.map(_binkey) if s.name == "bin" else s)

    os.makedirs(a.out, exist_ok=True)
    out = {}
    print("== counterparts (r2 theta, proxy tier; strict = exact + interp only)")
    fl = res[("r2", "proxy")][1].groupby(["op", "cls", "source"], sort=False).sum(numeric_only=True)
    med = ["dist_med", "dist_max", "meas_over_model_med", "step_over_table_med"]
    fl[med] = res[("r2", "proxy")][1].groupby(["op", "cls", "source"], sort=False)[med].median()
    print(fl.round(3).to_string())
    out["counterparts"] = fl.reset_index()
    for tag in ("r2", "r1"):
        ea = err_table(tag, pooled_bins=True)
        out[f"errors_{tag}_by_mode"] = ea
        print(f"\n== error per (mode, kind), all bins, theta {tag}")
        print(ea.round(3).to_string(index=False))
        et = err_table(tag)
        out[f"errors_{tag}"] = et
        print(f"\n== error per (mode, kind, bin), theta {tag}: median |rel err| and median signed bias; coverage = measured share of oracle GPU time")
        print(et.round(3).to_string(index=False))
    for tier in ("strict", "proxy"):
        dc = decomp("r2", tier)
        out[f"decomp_r2_{tier}"] = dc
        print(f"\n== decomposition (r2 theta, {tier}): mean (modelled - oracle) GPU time per class / measured latency")
        print(dc.round(3).to_string(index=False))
    sh = shares("r2", "proxy")
    out["shares_r2_proxy"] = sh
    print("\n== oracle (proxy) time per class / measured latency (where the step goes)")
    print(sh.round(3).to_string(index=False))
    ts = theta_shift()
    out["theta_shift"] = ts
    print("\n== r2 minus r1 theta: modelled per-class time / measured latency; biases (median)")
    print(ts.round(3).to_string(index=False))
    # fake giant-KV rows, apart
    gi = np.nonzero(giant)[0]
    if len(gi):
        print("\n== fake giant-KV decode rows (apart):", len(gi), "model bias", round(float(np.median(res[("r2", "strict")][0]["pm"][gi] / meas[gi] - 1)), 3),
              "oracle proxy bias", round(float(np.median(res[("r2", "proxy")][0]["po"][gi] / meas[gi] - 1)), 3))
    for k, v in out.items():
        v.to_csv(os.path.join(a.out, f"oracle-{k}.csv"), index=False)
    # pooled
    for tag in ("r2", "r1"):
        for tier, key in (("compose_asis", ("strict", "asis")), ("model", ("strict", "pm")), ("oracle_strict", ("strict", "po")), ("oracle_proxy", ("proxy", "po"))):
            p = res[(tag, key[0])][0][key[1]]
            rel = p[keep] / meas[keep] - 1
            print(f"pooled {tag} {tier}: med |err| {np.median(np.abs(rel)):.3f}  bias {np.median(rel):+.3f}")


def _binkey(s):
    return int(str(s)[1:].split("-")[0])


if __name__ == "__main__":
    main()
