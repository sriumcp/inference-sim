"""Model interface, fitting and the pre-declared splits (GATES.md), shared by every op."""
from __future__ import annotations

import numpy as np
import pandas as pd
from scipy.optimize import least_squares

from common import rel_err, sample


class Model:
    """g(phi; theta). phi is computed once per frame (never from timings); theta is fitted."""
    name = "model"
    names: list = []
    init: list = []        # in the fitted (log or linear) parameterisation
    lo: list = []
    hi: list = []

    def phi(self, df: pd.DataFrame) -> dict:
        raise NotImplementedError

    def predict(self, theta: np.ndarray, X: dict) -> np.ndarray:
        raise NotImplementedError


def take(X: dict, idx: np.ndarray) -> dict:
    return {k: (v[idx] if isinstance(v, np.ndarray) and v.ndim >= 1 and len(v) == X["_n"] else v)
            for k, v in X.items()} | {"_n": len(idx)}


def fit(model: Model, X: dict, t: np.ndarray, starts: int = 3, seed: int = 0) -> np.ndarray:
    rng = np.random.default_rng(seed)
    lo, hi, x0 = map(np.asarray, (model.lo, model.hi, model.init))
    best = None
    for s in range(starts):
        init = x0 if s == 0 else np.clip(x0 + rng.normal(0, 0.5, len(x0)), lo + 1e-9, hi - 1e-9)

        def resid(th):
            p = model.predict(th, X)
            return np.log(np.maximum(p, 1e-12) / t)
        r = least_squares(resid, init, bounds=(lo, hi), loss="soft_l1", f_scale=0.1, max_nfev=400)
        if best is None or r.cost < best.cost:
            best = r
    return best.x


def score(model, theta, X, t) -> np.ndarray:
    return rel_err(model.predict(theta, X), t)


def run_splits(models: list, df: pd.DataFrame, fam_col: str, axis_col: str, max_train: int = 25000) -> dict:
    """S1 leave-one-collection-out per family; S1b leave-one-framework-out per family;
    S2 leave-one-family-out with one pooled theta; S3 top decile of `axis_col` held out per family."""
    out = {m.name: {"S1": {}, "S1b": {}, "S2": {}, "S3": {}, "insample": {}, "theta": {}} for m in models}
    Xs = {m.name: m.phi(df) for m in models}
    for m in models:
        Xs[m.name]["_n"] = len(df)
    t = df["t"].to_numpy()
    pos = pd.Series(np.arange(len(df)), index=df.index)

    def fit_score(m, tr_idx, te_idx):
        tr_idx = sample(pd.Series(tr_idx), max_train).to_numpy()
        X = Xs[m.name]
        th = fit(m, take(X, tr_idx), t[tr_idx])
        return th, score(m, th, take(X, te_idx), t[te_idx])

    fams = sorted(df[fam_col].unique())
    for fam in fams:
        fd = df[df[fam_col] == fam]
        colls = sorted(fd["collection"].unique())
        fws = sorted(fd["fw"].unique())
        for m in models:
            # in-sample (all of the family): the ceiling the form can reach
            idx = pos[fd.index].to_numpy()
            th, e = fit_score(m, idx, idx)
            out[m.name]["insample"][fam] = e
            out[m.name]["theta"][fam] = th.tolist()
            # S1
            if len(colls) >= 2:
                errs = []
                for c in colls:
                    te = pos[fd.index[fd["collection"] == c]].to_numpy()
                    tr = pos[fd.index[fd["collection"] != c]].to_numpy()
                    errs.append(fit_score(m, tr, te)[1])
                out[m.name]["S1"][fam] = np.concatenate(errs)
            # S1b
            if len(fws) >= 2:
                errs = []
                for w in fws:
                    te = pos[fd.index[fd["fw"] == w]].to_numpy()
                    tr = pos[fd.index[fd["fw"] != w]].to_numpy()
                    errs.append(fit_score(m, tr, te)[1])
                out[m.name]["S1b"][fam] = np.concatenate(errs)
            # S3
            cut = fd[axis_col].quantile(0.9)
            te = pos[fd.index[fd[axis_col] > cut]].to_numpy()
            tr = pos[fd.index[fd[axis_col] <= cut]].to_numpy()
            if len(te) and len(tr):
                out[m.name]["S3"][fam] = fit_score(m, tr, te)[1]
    # S2: pooled theta from the other families, scored on the held-out one
    if len(fams) >= 2:
        for fam in fams:
            te = pos[df.index[df[fam_col] == fam]].to_numpy()
            tr = pos[df.index[df[fam_col] != fam]].to_numpy()
            for m in models:
                out[m.name]["S2"][fam] = fit_score(m, tr, te)[1]
    return out


def table(out: dict) -> dict:
    """Per model, split, family: n / median / p90 of held-out relative error."""
    res = {}
    for mn, splits in out.items():
        res[mn] = {}
        for sp, fams in splits.items():
            if sp == "theta":
                res[mn][sp] = fams
                continue
            res[mn][sp] = {f: {"n": int(len(e)), "median": float(np.median(e)),
                               "p90": float(np.quantile(e, 0.9))} for f, e in fams.items()}
    return res
