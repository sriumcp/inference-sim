"""Tier HW: one theta per chip shared by every family (GATES.md amendment 1).

  HW_in  fit on everything, score everything (the form's ceiling)
  HW_S1  leave one collection (engine/version) out, fit on the rest, score it
  HW_S2  leave one family out, fit on the others, score it with NO refit (primary)
  HW_S3  per family, the top decile of M held out; fit on all remaining rows
Usage: python run_hw.py [--tag v4] [--per-group 4000] [--max-train 30000]
"""
from __future__ import annotations

import argparse
import json
import os
import time

import numpy as np

import common
import fit as F
import gemm_hw as H

ap = argparse.ArgumentParser()
ap.add_argument("--tag", default="v4"); ap.add_argument("--sku", default="h200_sxm")
ap.add_argument("--per-group", type=int, default=4000); ap.add_argument("--max-train", type=int, default=30000)
ap.add_argument("--model", default="v5")
a = ap.parse_args()
t0 = time.time()
df = common.load(a.sku, "gemm", "gemm")
df["family"] = common.canon(df, common.GEMM_FAMILY, "gemm_dtype")
df = df.sample(frac=1, random_state=0).groupby(["family", "collection"]).head(a.per_group).reset_index(drop=True)
m = (H.HardwareGemmV5 if a.model == "v5" else H.HardwareGemm)(common.chip(a.sku))
X = m.phi(df)
t = df["t"].to_numpy()
rng = np.random.default_rng(0)


def run(train_mask, test_mask):
    tr = np.where(train_mask)[0]
    if len(tr) > a.max_train:
        tr = rng.choice(tr, a.max_train, replace=False)
    th = F.fit(m, F.take(X, tr), t[tr])
    te = np.where(test_mask)[0]
    return th, F.score(m, th, F.take(X, te), t[te]), te


res = {"HW_in": {}, "HW_S1": {}, "HW_S2": {}, "HW_S3": {}, "theta": {}}
fam = df["family"].to_numpy(); coll = df["collection"].to_numpy()

th, e, te = run(np.ones(len(df), bool), np.ones(len(df), bool))
res["theta"]["all"] = dict(zip(m.names, map(float, th)))
for f in np.unique(fam):
    res["HW_in"][f] = e[fam[te] == f]
print("in-sample done", time.time() - t0, flush=True)

s1 = {f: [] for f in np.unique(fam)}
for c in np.unique(coll):
    th, e, te = run(coll != c, coll == c)
    for f in np.unique(fam[te]):
        s1[f].append(e[fam[te] == f])
res["HW_S1"] = {f: np.concatenate(v) for f, v in s1.items() if v}
print("S1 done", time.time() - t0, flush=True)

for f in np.unique(fam):
    th, e, te = run(fam != f, fam == f)
    res["HW_S2"][f] = e
    res["theta"]["S2_without_" + f] = dict(zip(m.names, map(float, th)))
print("S2 done", time.time() - t0, flush=True)

cut = df.groupby("family")["m"].transform(lambda s: s.quantile(0.9)).to_numpy()
high = df["m"].to_numpy() > cut
th, e, te = run(~high, high)
for f in np.unique(fam):
    res["HW_S3"][f] = e[fam[te] == f]

out = {sp: ({f: {"n": int(len(v)), "median": float(np.median(v)), "p90": float(np.quantile(v, 0.9))}
             for f, v in d.items()} if sp != "theta" else d) for sp, d in res.items()}
os.makedirs(os.path.join(common.HERE, "results"), exist_ok=True)
common.dump(os.path.join(common.HERE, "results", f"gemm-{a.sku}-{a.tag}.json"), out)
b = json.load(open(os.path.join(common.HERE, "results", f"gemm-{a.sku}-v1.json")))["B2_registry_shape_ramp"]["S1"]
print(f"\n{'family':26s} {'B2 S1(refit)':>14s} " + " ".join(f"{s:>12s}" for s in ["HW_in", "HW_S1", "HW_S2", "HW_S3"]))
for f in sorted(out["HW_in"]):
    bb = b.get(f, b.get("cutlass.fp8_scaled_mm") if f == "sglkernel.fp8_scaled_mm" else None)
    bs = f"{bb['median']:.3f}/{bb['p90']:.3f}" if bb else "-"
    print(f"{f:26s} {bs:>14s} " + " ".join(
        f"{out[s][f]['median']:.3f}/{out[s][f]['p90']:.3f}" if f in out[s] else f"{'-':>12s}" for s in ["HW_in", "HW_S1", "HW_S2", "HW_S3"]))
print("theta(all):", {k: round(v, 3) for k, v in out["theta"]["all"].items()})
print(f"{time.time()-t0:.0f}s")
