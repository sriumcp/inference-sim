"""Run one op's experiment: python run.py gemm [--sku h200_sxm] [--tag v1]."""
from __future__ import annotations

import argparse
import os
import time

import numpy as np

import common
import fit as F


def gemm(sku):  # returns every model; --models picks
    import gemm as G
    df = common.load(sku, "gemm", "gemm")
    df["family"] = common.canon(df, common.GEMM_FAMILY, "gemm_dtype")
    ch = common.chip(sku)
    models = {"B1": G.RegistryRamp(ch), "B2": G.RegistryShapeRamp(ch), "v1": G.Invariant(ch), "v2": G.InvariantV2(ch), "v3": G.InvariantV3(ch)}
    return df, models, "m"


OPS = {"gemm": gemm}

if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("op"); ap.add_argument("--sku", default="h200_sxm"); ap.add_argument("--tag", default="v1")
    ap.add_argument("--max-train", type=int, default=25000)
    ap.add_argument("--per-group", type=int, default=8000)
    ap.add_argument("--models", default="B1,B2,v1")
    a = ap.parse_args()
    t0 = time.time()
    df, allm, axis = OPS[a.op](a.sku)
    models = [allm[k] for k in a.models.split(",")]
    # Stratified, seeded subsample per (family, collection): every split is scored on the same
    # points for every model, and a held-out group of a few thousand points is ample for a
    # median and a p90.
    df = (df
            .sample(frac=1, random_state=0).groupby(["family", "collection"]).head(a.per_group)
            .reset_index(drop=True))
    print(f"{a.op}: {len(df)} rows, families {df['family'].value_counts().to_dict()}", flush=True)
    out = F.run_splits(models, df, "family", axis, a.max_train)
    res = F.table(out)
    os.makedirs(os.path.join(common.HERE, "results"), exist_ok=True)
    common.dump(os.path.join(common.HERE, "results", f"{a.op}-{a.sku}-{a.tag}.json"), res)
    for sp in ["insample", "S1", "S1b", "S2", "S3"]:
        print(f"\n== {sp}  (median / p90 rel. error)")
        fams = sorted({f for m in res for f in res[m][sp]})
        for f in fams:
            row = "  ".join(f"{m[:12]:>12} {res[m][sp][f]['median']:.3f}/{res[m][sp][f]['p90']:.3f}"
                            for m in res if f in res[m][sp])
            print(f"  {f:26s} {row}")
    print(f"\n{time.time()-t0:.0f}s")
