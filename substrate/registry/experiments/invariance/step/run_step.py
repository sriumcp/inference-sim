"""Score the step composition on the FPM DEVELOPMENT rows (GATES.md amendment 6). Fits nothing.

  python step/run_step.py [--theta ../breadth/results/breadth-h200_sxm-r1-nocomm.json] [--dists ...]
                          [--baseline]  (today's BLIS kernel via bandprobe, pure-tp4 scenario only)

Reports per (mode, workload_kind): n, median and p90 |relative error|, signed bias (median of
pred/meas - 1), the step floor from history re-measurements (1.4826 MAD / sqrt 2 of log latency,
current vs history, same cell and batch composition), and the median per-op share of the
prediction. Only MiniMax-M2.7 / vLLM 0.25.1 is read; no other FPM path is opened.
"""
from __future__ import annotations

import argparse
import json
import os
import subprocess
import sys
import tempfile

import numpy as np
import pandas as pd
import torch

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import compose as C  # noqa: E402
import launch  # noqa: E402

CACHE = os.environ.get("BLIS_INV_CACHE", os.path.expanduser("~/.cache/blis-invariance"))
DEV = os.path.join(CACHE, "datasets/fpm/data/MiniMaxAI--MiniMax-M2.7/h200-sxm/vllm/0.25.1")
HIST = os.path.join(CACHE, "datasets/fpm/data/history/MiniMaxAI--MiniMax-M2.7/h200-sxm/vllm/0.25.1")
MODES = ["pure-tp2", "pure-tp4", "tep2", "tep4", "dep2", "dep4"]
# tep4's current snapshot has two artifacts: kv-on (role primary) and kv-off (comparator), manifest.json
PRIMARY = {"tep4": "fpm/fpm_forward_perf.kv-on.parquet"}
KEY = ["workload_kind", "batch_size", "total_prefill_tokens", "total_kv_read_tokens"]
REPO = os.path.abspath(os.path.join(HERE, "..", "..", "..", "..", ".."))


def load_dev():
    out = []
    for m in MODES:
        d = pd.read_parquet(os.path.join(DEV, m, PRIMARY.get(m, "fpm/fpm_forward_perf.parquet")))
        d["mode"] = m
        out.append(d)
    return pd.concat(out, ignore_index=True)


def step_floor(cur):
    """1.4826 MAD / sqrt 2 of log(current / history) on matched (cell, batch composition)."""
    rows = []
    for m in sorted(os.listdir(HIST)):
        for snap in sorted(os.listdir(os.path.join(HIST, m))):
            h = pd.read_parquet(os.path.join(HIST, m, snap, "fpm/fpm_forward_perf.parquet"))
            c = cur[cur["mode"] == m]
            j = c.groupby(KEY).latency_ms.median().reset_index().merge(
                h.groupby(KEY).latency_ms.median().reset_index(), on=KEY, suffixes=("_c", "_h"))
            lr = np.log(j.latency_ms_c / j.latency_ms_h)
            for k, g in lr.groupby(j.workload_kind):
                rows.append(dict(mode=m, workload_kind=k, history=snap, pairs=len(g),
                                 floor=1.4826 * np.median(np.abs(g - np.median(g))) / np.sqrt(2),
                                 shift=float(np.median(g))))
    return pd.DataFrame(rows)


def score(d, pred, label):
    rel = pred / d.latency_ms.to_numpy() - 1
    a = np.abs(rel)
    t = pd.DataFrame({"mode": d["mode"], "workload_kind": d.workload_kind, "a": a, "rel": rel})
    g = t.groupby(["mode", "workload_kind"])
    r = pd.DataFrame({"n": g.size(), "med": g.a.median(), "p90": g.a.quantile(0.9), "bias": g.rel.median()})
    pooled = pd.DataFrame({"n": [len(t)], "med": [np.median(a)], "p90": [np.quantile(a, 0.9)], "bias": [np.median(rel)]},
                          index=pd.MultiIndex.from_tuples([("pooled", "all")], names=["mode", "workload_kind"]))
    r = pd.concat([r, pooled])
    r.columns = pd.MultiIndex.from_product([[label], r.columns])
    return r


def theta_from(path, form="waves"):
    th = json.load(open(path))["forms"][form]["theta"]
    return torch.as_tensor([th[n] for n in launch.NAMES])


def baseline(d):
    """Today's BLIS kernel (bandprobe, Overlap edge), rebuilt from the current tree, one scenario per
    dev mode (step/scenarios/m27-h200-<mode>-fpm.yaml, engine settings from the cell's resolved
    config). Rows are per-rank coordinates (every DP rank runs the point): bandprobe gets the
    per-rank batch; decode: batch,0,ctx; prefill: batch,new/req,kv/req (balanced partition mean)."""
    exe = os.path.join(tempfile.gettempdir(), "bandprobe-step")
    subprocess.run(["go", "build", "-buildvcs=false", "-o", exe, "./engines/vllm/kerneltests/cmd/bandprobe"], cwd=REPO, check=True)
    p = np.full(len(d), np.nan)
    refused = {}
    for m in MODES:
        sel = np.nonzero((d["mode"] == m).to_numpy())[0]
        x = d.iloc[sel]
        dec = (x.workload_kind == "decode").to_numpy()
        B = x.batch_size.to_numpy()
        pre = np.where(dec, 0, np.round(x.total_prefill_tokens / B)).astype(int)
        ctx = np.round(x.total_kv_read_tokens / B).astype(int)
        inp = "\n".join(f"{b},{q},{c}" for b, q, c in zip(B, pre, ctx)) + "\n"
        r = subprocess.run([exe, "-scenario", f"m27-h200-{m}-fpm.yaml", "-testdata", os.path.join(HERE, "scenarios")],
                           input=inp, capture_output=True, text=True)
        if r.returncode != 0:
            refused[m] = r.stderr.strip()[-300:]
            continue
        o = pd.read_csv(pd.io.common.StringIO(r.stdout))
        if len(o) != len(sel):
            refused[m] = f"{len(sel) - len(o)} rows dropped"
            continue
        p[sel] = o.overlap_us.to_numpy() / 1e3
    return p, refused


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--theta", default=os.path.join(HERE, "..", "breadth", "results", "breadth-h200_sxm-r1-nocomm.json"))
    ap.add_argument("--dists", default="uniform_random,balanced,power_law_1.2",
                    help="first = the pre-declared routing (collector: salted random prompt ids, real-text KV chains);"
                         " the rest are sensitivity only")
    ap.add_argument("--baseline", action="store_true")
    ap.add_argument("--out", default=os.path.join(HERE, "results"))
    a = ap.parse_args()
    pd.set_option("display.width", 250); pd.set_option("display.max_columns", 40)
    d = load_dev()
    th = theta_from(a.theta)
    host = C.host_serial(d, th) if hasattr(C, "host_serial") else None
    hterms = C.host_terms(d, th) if hasattr(C, "host_terms") else None
    tabs, preds = [], {}
    dists = a.dists.split(",")
    for dist in dists:
        ops, L, g = C.compose(d, dist=dist)
        C.self_check(L)
        if dist == dists[0]:
            variants = [("sum", False, None), ("overlap", True, None)]
            if host is not None:
                variants.append(("overlap+host", True, host))
            if hterms is not None:
                variants.append(("async", True, "async"))
        else:
            variants = [("async", True, "async") if hterms is not None else ("overlap", True, None)]
        for name, ov, hs in variants:
            if isinstance(hs, str):
                t, per, Hs, Gs = C.price(th, ops, L, len(d), overlap=ov, host=hterms)
            else:
                t, per, Hs, Gs = C.price(th, ops, L, len(d), overlap=ov, host_serial=hs)
            lab = f"{dist}:{name}"
            preds[lab] = t.numpy() * 1e3
            tabs.append(score(d, preds[lab], lab))
            if dist == dists[0] and name == variants[-1][0]:
                sh = pd.DataFrame({k: v.numpy() / t.numpy() for k, v in per.items()})
                sh["host_bound"] = (Hs > Gs).numpy().astype(float)
                sh[["mode", "workload_kind"]] = d[["mode", "workload_kind"]].to_numpy()
                shares = sh.groupby(["mode", "workload_kind"]).median().round(3)
                shares["host_bound"] = sh.groupby(["mode", "workload_kind"]).host_bound.mean().round(3)
                nl = {op: int(len(x)) for op, x in L.items()}
    if a.baseline:
        bp, refused = baseline(d)
        m = np.isfinite(bp)
        tabs.append(score(d[m], bp[m], "blis_baseline"))
        preds["blis_baseline"] = bp
        print("BLIS refused:", refused or "none")
    res = pd.concat(tabs, axis=1)
    fl = step_floor(d)
    print("theta:", os.path.relpath(a.theta, HERE), " launches per op (unique shapes):", nl)
    print("\n== |rel err| per (mode, workload_kind); bias = median(pred/meas - 1)")
    print(res.round(3).to_string())
    print("\n== step floor (current vs history re-measurement)")
    print(fl.round(4).to_string(index=False))
    print("\n== median share of predicted step per op (first dist)")
    print(shares.to_string())
    # error by kv_seed_regime for the first dist
    dist0 = [k for k in preds if k.startswith(dists[0])][-1]
    rel = preds[dist0] / d.latency_ms.to_numpy() - 1
    giant = (d.workload_kind == "decode") & (d.total_kv_read_tokens > 1_000_000)
    k = pd.DataFrame({"mode": d["mode"], "regime": d.kv_seed_regime + np.where(giant, "/giant>1M", ""), "a": np.abs(rel), "rel": rel})
    print("\n== by kv_seed_regime (", dist0, ")")
    print(k.groupby(["mode", "regime"]).agg(n=("a", "size"), med=("a", "median"), bias=("rel", "median")).round(3).to_string())
    # Headline: the pre-declared variant beside BLIS, fake-injected giant-KV decode rows (total KV
    # > DYN_BENCH_GIANT_KV_THRESHOLD 1e6, median-of-repeats protocol, is_2d975ac5:4689-4697,
    # 5866-5946) scored separately: their excess over real_kv rows of equal size is linear in total
    # KV and not explained by any lowered GPU or host work (unexplained, kept in the error budget)
    fg = ((d.kv_seed_regime == "fake_fallback") & (d.total_kv_read_tokens > 1_000_000)).to_numpy()
    head = [k for k in preds if k.startswith(dists[0]) and k.endswith(":async")] or [dist0]
    cols = head[:1] + (["blis_baseline"] if "blis_baseline" in preds else [])
    out = []
    for lab in cols:
        p_ = preds[lab]
        out.append(score(d[~fg], p_[~fg], lab + " (excl. fake giant)"))
        out.append(score(d[fg], p_[fg], lab + " (fake giant only)"))
    print("\n== headline: pre-declared routing (", dists[0], ") vs BLIS; fake giant-KV rows apart")
    print(pd.concat(out, axis=1).round(3).to_string())
    os.makedirs(a.out, exist_ok=True)
    tag = os.path.splitext(os.path.basename(a.theta))[0]
    res.to_csv(os.path.join(a.out, f"step-{tag}.csv"))
    fl.to_csv(os.path.join(a.out, f"floor-{tag}.csv"), index=False)
    pd.DataFrame({"mode": d["mode"], "workload_kind": d.workload_kind, "batch_size": d.batch_size,
                  "total_prefill_tokens": d.total_prefill_tokens, "total_kv_read_tokens": d.total_kv_read_tokens,
                  "kv_seed_regime": d.kv_seed_regime, "latency_ms": d.latency_ms,
                  **{f"pred_{k}": v for k, v in preds.items()}}).to_parquet(os.path.join(a.out, f"pred-{tag}.parquet"))


if __name__ == "__main__":
    main()
