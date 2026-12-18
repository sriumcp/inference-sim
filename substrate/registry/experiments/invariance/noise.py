"""Measurement-noise model (ITERATIONS.md, "noise floor").

Two collections of a family measure the same code only when nothing in the timed path changed
between them. Across such pairs the spread of log(t_a / t_b) is pure measurement noise (x sqrt 2).
We do not know a priori which pairs are identical, so per (family, region) we take the SMALLEST
robust spread over all collection pairs: an upper bound on the noise, tight when one pair is
identical (e.g. vLLM 0.30/0.31 cuBLAS 1.8%, CUTLASS fp8 0.24/0.25 1.2%). Everything above it is
code or protocol difference that phi must explain. Families with one collection use the pooled
estimate. Returns per-row sigma of log t for one measurement.
"""
from __future__ import annotations

import itertools

import numpy as np
import pandas as pd

MAD = 1.4826


def regions(df):
    lm = np.clip(np.floor(np.log2(df["m"].to_numpy(float)) / 2), 0, 8)
    lf = np.clip(np.floor(np.log2(2.0 * df["m"] * df["n"] * df["k"]) / 4), 0, 12)
    return pd.Series((lm * 100 + lf).astype(int), index=df.index)


def sigma(df, key=("m", "n", "k"), floor=0.005, min_pairs=30):
    d = df.assign(lt=np.log(df["t"]), reg=regions(df))
    best = {}
    for fam, g in d.groupby("family"):
        p = g.pivot_table(index=list(key), columns="collection", values="lt")
        reg = g.drop_duplicates(list(key)).set_index(list(key))["reg"].reindex(p.index)
        for a, b in itertools.combinations(p.columns, 2):
            diff = (p[a] - p[b])
            ok = diff.notna()
            for r, dd in diff[ok].groupby(reg[ok]):
                if len(dd) < min_pairs:
                    continue
                s = MAD * np.median(np.abs(dd - np.median(dd))) / np.sqrt(2)
                best[(fam, r)] = min(best.get((fam, r), np.inf), s)
    tab = pd.Series(best)
    pooled = tab.groupby(level=1).median() if len(tab) else pd.Series(dtype=float)
    keys = list(zip(d["family"], d["reg"]))
    s = np.array([best.get(k, np.nan) for k in keys], float)
    s = np.where(np.isfinite(s), s, d["reg"].map(pooled).to_numpy(float))
    s = np.where(np.isfinite(s), s, float(np.nanmedian(tab)) if len(tab) else 0.02)
    return np.maximum(s, floor)


def weights(df, s):
    """Inverse-variance weights, then each family scaled to the same total (S2 rewards new kernels)."""
    w = 1.0 / s ** 2
    tot = pd.Series(w, index=df.index).groupby(df["family"]).transform("sum").to_numpy()
    return w / tot * len(df) / df["family"].nunique()
