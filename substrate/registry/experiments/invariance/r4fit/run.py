"""r4fit/run.py: the round-4 primary θ fit (PREREG3 amendment 5), end to end, dev data only.

    ~/.cache/blis-invariance/venv/bin/python substrate/registry/experiments/invariance/r4fit/run.py [--families a,b]

Steps (every intermediate is memoised under $R4FIT_WORK, default /tmp/fit):
  1. base: `blis score` (both cores, committed θ) on the dev cells of the families the layered core lowers;
     the like-for-like gate keeps the scoreable ones.
  2. reach: e2e elasticity of every θ term (layered sims at θ x e^0.1) and kernel elasticity per family.
  3. free set, by FREE_RULE (declared here before any fit).
  4. per optional term: LOFO, LOVO and kernel-S2 CV against the kernel-only θ (r11a); keep iff amendment 5.3
     (a) and (b) hold and the fitted value is inside its band (5.4).
  5. the joint fit of the kept terms on every scoreable cell + the kernel split; its CV; band check.
  6. results JSON: per term (frozen/fitted, kernel-only vs joint, band, residual, LOFO/LOVO effect), dev
     scores per family and metric (layered + joint, layered + r11a, today), floors (PREREG3 §6).
"""
from __future__ import annotations

import argparse
import hashlib
import json
import math
import os
import sys

import numpy as np

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import joint as J  # noqa: E402

# FREE_RULE (declared before any fit; maintainer guidance 2026-12-19, consistent with amendment 5):
#   a term is a candidate for e2e only if it is
#     (i)  in a class the e2e residuals can implicate: HostCPU scope (t_host, t_pyop, t_frame), a collective or
#          transfer latency (link_alpha, net_alpha, pcie_alpha), or a term no kernel family identifies
#          (no family's median |d log pred / d log θ| >= 0.05);
#     (ii) not tight on kernel rows: the families it informs do not sit within 2x their floor at S2 (K2's measure);
#     (iii) reached by the scoreable e2e cells: some (source, family, metric) median |elasticity| >= 0.02.
#   Every other term is frozen at its kernel-only (r11a) value.
IMPLICATED = {"t_host", "t_pyop", "t_frame", "link_alpha", "net_alpha", "pcie_alpha"}
KERNEL_REACH, TIGHT, E2E_REACH = 0.05, 2.0, 0.02
S2_TOL = 0.01


def kernel_reach(K, theta):
    """Per term: families informed (median |elasticity| >= KERNEL_REACH), their median S2/floor (r11a)."""
    out = os.path.join(J.WORK, "kernel_reach-" + hashlib.sha256(open(J.R11A, "rb").read()).hexdigest()[:12] + ".json")
    if os.path.exists(out):
        return json.load(open(out))
    import pandas as pd
    rec = json.load(open(J.R11A))["forms"]["waves"]
    pf = {f["family"]: f for f in rec["per_family"]}
    th = K.r11a_full(); rows = np.arange(len(K.t))
    base = np.log(K.pred(th, rows))
    res = {}
    for i, n in enumerate(K.names):
        t2 = th.copy(); t2[i] += 0.01
        e = np.abs(np.log(K.pred(t2, rows)) - base) / 0.01
        fam = pd.Series(e).groupby(K.D["family"].to_numpy()).median()
        inf = [f for f in fam.index if fam[f] >= KERNEL_REACH]
        rat = [pf[f]["S2"] / pf[f]["floor"] for f in inf if pf[f]["S2"] is not None and pf[f]["floor"]]
        res[n] = {"families": len(inf), "any_row": bool((e > 1e-9).any()),
                  "rows": [int(r) for r in np.where(e > 1e-9)[0]] if (e > 1e-9).any() else [],
                  "median_S2_over_floor": float(np.median(rat)) if rat else None}
    res["t_frame"] = {"families": 0, "any_row": False, "rows": [], "median_S2_over_floor": None}
    json.dump(res, open(out, "w"))
    return res


def e2e_reach(E, theta, cells):
    base = E.sims({})
    res = {}
    for n in theta:
        s = E.sims({n: theta[n].value * math.exp(0.1)})
        g = {}
        for c in cells:
            for m in J.METRICS:
                if base.get(c.id) and s.get(c.id) and base[c.id].get(m) and s[c.id].get(m):
                    g.setdefault(f"{c.source}/{c.model}/{m}", []).append(abs(math.log(s[c.id][m] / base[c.id][m])) / 0.1)
        res[n] = {k: float(np.median(v)) for k, v in g.items()}
    return res


def free_set(theta, kr, er):
    why = {}
    for n in theta:
        k = kr.get(n, {})
        cls = n in IMPLICATED or k.get("families", 0) == 0
        tight = k.get("median_S2_over_floor") is not None and k["median_S2_over_floor"] <= TIGHT
        reach = max(er.get(n, {}).values(), default=0.0)
        why[n] = {"class": cls, "kernel_tight": tight, "e2e_reach": reach, "kernel_families": k.get("families", 0),
                  "kernel_S2_over_floor": k.get("median_S2_over_floor"),
                  "candidate": bool(cls and not tight and reach >= E2E_REACH)}
    return [n for n in theta if why[n]["candidate"]], why


GRIDS = {}


class Fitter:
    def __init__(self, K, E, theta, kr, cells):
        self.K, self.E, self.theta, self.kr, self.cells = K, E, theta, kr, cells

    def problem(self, free, train, kernel_rows=None, kernel_base=None):
        rows = sorted({r for n in free for r in self.kr.get(n, {}).get("rows", [])})
        if kernel_rows is not None:
            rows = sorted(set(rows) & set(kernel_rows.tolist()))
        rows = np.array(rows, int)
        kl = (lambda th: self.K.loss(th, rows)) if len(rows) else None
        tied = {} if "t_frame" in free else {"t_frame": "t_pyop"}   # V0: frames priced at t_pyop
        p = J.Problem(free=list(free), theta=self.theta, e2e_sims=self.E.sims, cells=train, kernel_loss=kl,
                      kernel_names=self.K.names, tied=tied,
                      kernel_base=kernel_base if kernel_base is not None else self.K.r11a_full(), exact_sims=self.E.sims)
        if len(free) == 1:
            key = free[0]
            if key not in GRIDS:
                GRIDS[key] = J.GridSims(self.E, p.values, key, self.theta[key].value)
            p.e2e_sims = GRIDS[key]
        return p

    def cv(self, free, kind):
        pooled, fitted, _ = J.cross_validate(lambda tr: self.problem(free, tr), self.cells, kind)
        return pooled, fitted

    def kernel_s2(self, free, blis):
        """S2 with the free terms refitted per kernel fold (on the other folds' rows + every e2e cell)."""
        pred = np.full(len(self.K.t), np.nan); base = np.full(len(self.K.t), np.nan)
        for te, th_k in self.K.s2_folds():
            tr = np.setdiff1d(np.arange(len(self.K.t)), te)
            p = self.problem(free, self.cells, kernel_rows=tr, kernel_base=th_k)
            x, _ = J.fit(p)
            pred[te] = self.K.pred(p.full(p.values(x)), te)
            base[te] = self.K.pred(th_k, te)
        a = self.K.score(blis, {"S2": base}); b = self.K.score(blis, {"S2": pred})
        med = lambda s: float(np.median([f["S2"] for f in s["per_family"] if f["S2"] is not None]))
        return {"r11a": med(a), "variant": med(b), "delta": med(b) - med(a),
                "per_group_r11a": {g: v["S2"] for g, v in a["per_group"].items()},
                "per_group_variant": {g: v["S2"] for g, v in b["per_group"].items()}}


def per_family(sims, cells):
    out = {}
    for c in cells:
        out.setdefault(f"{c.source}/{c.model}", []).append(c)
    return {g: {**J.errors(sims, cs), "n": len(cs)} for g, cs in out.items()}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--families", default="gpt-oss-120b,minimax-m2.5,deepseek-v4-pro")
    ap.add_argument("--out", default=os.path.join(J.INV, "r4fit", "results", "fit-r4-joint.json"))
    a = ap.parse_args()
    fams = a.families.split(",")
    os.makedirs(J.WORK, exist_ok=True)
    blis = J.blis_binary()
    theta = J.load_theta()
    cells, floors = J.base_score(blis, fams)
    log = lambda *x: print(*x, file=sys.stderr, flush=True)
    log(f"scoreable layered dev cells: {len(cells)}", sorted({(c.source, c.model, c.version) for c in cells}))
    E = J.E2E(blis, theta, cells)
    K = J.Kernel()
    kr = kernel_reach(K, theta)
    pre = {n for n in theta if (n in IMPLICATED or kr.get(n, {}).get("families", 0) == 0) and not (
        kr.get(n, {}).get("median_S2_over_floor") is not None and kr[n]["median_S2_over_floor"] <= TIGHT)}
    er = e2e_reach(E, {n: theta[n] for n in theta if n in pre}, cells)
    free, why = free_set(theta, kr, er)
    log("free-set candidates:", free)
    base_sims = E.sims({})
    today = {c.id: c.today for c in cells}
    res = {"prereg": "PREREG3 amendment 5 (db5f05d04)", "cells": [c.id for c in cells], "floors": floors,
           "free_rule": {"implicated": sorted(IMPLICATED), "kernel_reach": KERNEL_REACH, "tight": TIGHT,
                         "e2e_reach": E2E_REACH}, "terms": {}, "free_candidates": free}
    for kind in ("LOFO", "LOVO"):
        res[f"{kind}_folds"] = {k: len(v) for k, v in J.folds(cells, kind).items()}
    kept = []
    for n in free:
        r = {"why": why[n], "kernel_only": theta[n].value, "band": theta[n].band}
        p = Fitter(K, E, theta, kr, cells).problem([n], cells)
        x, _ = J.fit(p)
        r["joint_alone"] = p.values(x)[n]
        r["at_grid_edge"] = bool(abs(x[0]) >= 2.0 - 1e-6)
        r["in_band"] = theta[n].band[0] <= r["joint_alone"] <= theta[n].band[1]
        for kind in ("LOFO", "LOVO"):
            folds = J.folds(cells, kind)
            if not folds or (kind == "LOFO" and len(folds) < 2):
                r[kind] = {"evaluable": False, "why": f"{len(folds)} fold(s): leaving the only e2e family out leaves no e2e training data"}
                continue
            pooled, fitted = Fitter(K, E, theta, kr, cells).cv([n], kind)
            held = [c for c in cells if c.id in pooled]
            r[kind] = {"evaluable": True, "variant": J.errors(pooled, held), "r11a": J.errors(base_sims, held),
                       "fold_values": {k: v[n] for k, v in fitted.items()}}
        r["kernel_S2"] = Fitter(K, E, theta, kr, cells).kernel_s2([n], blis)
        ev = [r[k] for k in ("LOFO", "LOVO") if r[k].get("evaluable")]
        a_ok = bool(ev) and all(e["variant"]["mean4"] < e["r11a"]["mean4"] for e in ev)
        b_ok = r["kernel_S2"]["delta"] <= S2_TOL
        r["keep"] = bool(a_ok and b_ok and r["in_band"])
        r["rule"] = {"a_cv_improves": a_ok, "b_kernel_s2": b_ok, "band": r["in_band"]}
        res["terms"][n] = r
        log(n, json.dumps({k: r[k] for k in ("joint_alone", "in_band", "rule", "keep")}))
        if r["keep"]:
            kept.append(n)
    # the joint fit of the kept terms (the primary θ); with none kept it is the kernel-only θ
    p = Fitter(K, E, theta, kr, cells).problem(kept, cells)
    x, _ = J.fit(p)
    vals = p.values(x)
    res["kept"] = kept
    res["joint_theta"] = {n: vals.get(n, theta[n].value) for n in theta}
    if kept:
        for kind in ("LOFO", "LOVO"):
            if len(J.folds(cells, kind)) >= (2 if kind == "LOFO" else 1):
                pooled, _ = Fitter(K, E, theta, kr, cells).cv(kept, kind)
                held = [c for c in cells if c.id in pooled]
                res[f"joint_{kind}"] = {"variant": J.errors(pooled, held), "r11a": J.errors(base_sims, held)}
        res["joint_kernel_S2"] = Fitter(K, E, theta, kr, cells).kernel_s2(kept, blis)
    joint_sims = E.sims({n: vals[n] for n in kept}) if kept else base_sims
    res["dev_scores"] = {"layered+joint": per_family(joint_sims, cells), "layered+r11a": per_family(base_sims, cells),
                         "today": per_family(today, cells)}
    res["all_terms"] = {n: {"frozen": n not in kept, "kernel_only": theta[n].value, "joint": res["joint_theta"][n],
                            "band": theta[n].band, "units": theta[n].units, **{k: why[n][k] for k in why[n]}}
                        for n in theta}
    res["e2e_reach"] = er
    res["harness_sha256"] = {f: hashlib.sha256(open(os.path.join(J.HERE, f), "rb").read()).hexdigest()
                             for f in ("joint.py", "run.py")}
    os.makedirs(os.path.dirname(a.out), exist_ok=True)
    json.dump(res, open(a.out, "w"), indent=1, default=float)
    log("written", a.out)


if __name__ == "__main__":
    main()
