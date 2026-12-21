"""r4fit/theta_a9.py: PREREG3 amendment 9, the kernel-only L1 refit under physical bands on bw_sm, t_launch, c_cta.

    ~/.cache/blis-invariance/venv/bin/python -I substrate/registry/experiments/invariance/r4fit/theta_a9.py diagnose
    ~/.cache/blis-invariance/venv/bin/python -I substrate/registry/experiments/invariance/r4fit/theta_a9.py fit

Kernel rows only: the r11a sample (breadth/run_breadth.py checkpoint, identical rows, weights and sigma), priced by the
round-3 waves evaluator (breadth/launch.py) the layered core's L3 is a port of. The fit is r11a's (fit_torch.Fitter,
physical-safe map, prior mean + warm start + random starts, Adam 150 + L-BFGS 150, in / S1 / S2 folds of
run_breadth.folds_of) with the amendment-9 bands as hard bounds. Scores come from `blis score --kernel` (Go).

`fit` writes r4fit/results/theta-a9.json and the overlay theta/a9-physical/coefficients/layered/h200-r11a.yaml
(R10: the embedded r11a set is untouched; the overlay replaces entries by identity).
"""
from __future__ import annotations

import argparse
import copy
import json
import math
import os
import sys
import types

import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
INV = os.path.dirname(HERE)
sys.path[:0] = [HERE, os.path.join(INV, "breadth"), INV]

# Amendment 9 bands, registry units (bytes_per_us, us_per_launch, us_per_wave). Written before the refit.
BANDS = {"bw_sm": (30900.0, 253000.0), "t_launch": (0.25, 1.5), "c_cta": (0.2, 1.2)}
SI = {"bw_sm": 1e6, "t_launch": 1e-6, "c_cta": 1e-6}
CITES = {
    "bw_sm": "plausible band [30900, 253000] (PREREG3 amendment 9, before the refit): lower = eta*HBM/SMs with eta >= 0.85 "
             "(4.8 TB/s, NVIDIA H200 datasheet https://www.nvidia.com/en-us/data-center/h200/; Luo et al. arXiv:2402.13499 "
             "~91% achieved on H800), upper = the SM's L1/LSU port 128 B/clk/SM (Luo et al. 124-128 B/clk/SM) at 1.98 GHz",
    "t_launch": "plausible band [0.25, 1.5] (PREREG3 amendment 9, before the refit): NVIDIA, Getting Started with CUDA Graphs "
                "(https://developer.nvidia.com/blog/cuda-graphs/): 3.4 us per 2.9 us kernel in a graph = 0.5 us per kernel, "
                "x0.5..x3 for chip/driver",
    "c_cta": "plausible band [0.2, 1.2] (PREREG3 amendment 9, before the refit): CTA dispatch + one dependent DRAM load "
             "(prologue) + store drain (epilogue), ~2 DRAM round trips; Luo et al. arXiv:2402.13499 DRAM latency 478.8 clk "
             "= 0.24 us unloaded, up to 2.5x loaded",
}
TAG = "r11a-physical-safe"
CKPT = os.path.expanduser(f"~/.cache/blis-invariance/breadth/ckpt-h200_sxm-{TAG}")
R11A = os.path.join(INV, "breadth", "results", f"breadth-h200_sxm-{TAG}.json")
OUT = os.path.join(HERE, "results", "theta-a9.json")
OVERLAY = os.path.join(INV, "theta", "a9-physical", "coefficients", "layered", "h200-r11a.yaml")
LAYERED = os.path.join(INV, *[".."] * 2, "coefficients", "layered", "h200-r11a.yaml")


def banded(model, bands=BANDS):
    """Hard bounds from the bands, in the model's (reduced, log SI) coordinates; the tighter of the two wins."""
    for n, (lo, hi) in bands.items():
        q = model.names.index(n)
        model.lo[q] = max(model.lo[q], math.log(lo * SI[n]))
        model.hi[q] = min(model.hi[q], math.log(hi * SI[n]))
    return model


def in_band(theta_full, names, bands=BANDS):
    """{term: (value in registry units, inside its band)} for the banded terms of a 24-name log-SI theta."""
    return {n: (math.exp(theta_full[names.index(n)]) / SI[n],
                bands[n][0] * (1 - 1e-9) <= math.exp(theta_full[names.index(n)]) / SI[n] <= bands[n][1] * (1 + 1e-9))
            for n in bands}


def load():
    import pandas as pd
    D, L, sig, w = pd.read_pickle(os.path.join(CKPT, "sample.pkl"))
    return D, L, np.asarray(sig, float), np.asarray(w, float)


def model(bands=True):
    import launch
    import run_breadth as rb
    m = rb.LaunchModel("waves", launch.Chip(), theta_map="physical-safe")
    return banded(m) if bands else m


def r11a_full():
    import launch
    th = json.load(open(R11A))["forms"]["waves"]["theta"]
    return np.array([th[n] for n in launch.NAMES])


def fit_rows(D, L, sig, w, train, test, starts=3, log=None):
    """One amendment-9 fit (run_breadth.fit_predict with banded bounds): (reduced theta, predictions on test)."""
    import pandas as pd
    import run_breadth as rb
    from fit_torch import Fitter
    m = model()
    f = Fitter(m)
    codes = pd.factorize(D["family"].to_numpy()[train])[0]
    Xtr = rb.X_of(L, train)
    f.fit(Xtr, D["t"].to_numpy()[train], sig[train], w[train], codes, starts=starts, adam_steps=150, lbfgs_iter=150,
          inits=[m.map.project(r11a_full())], log=log)
    same = len(test) == len(train) and (test == train).all()
    return f, (f.predict(Xtr) if same else f.predict(rb.X_of(L, test)))


def r11a_preds(D):
    """The r11a in / S1 / S2 predictions from its checkpoint (the comparison base)."""
    out = {}
    for k in ("in", "S1", "S2"):
        p = np.full(len(D), np.nan)
        for f in sorted(os.listdir(CKPT)):
            if f.startswith(f"waves-{k}-") and f.endswith(".npz"):
                r = np.load(os.path.join(CKPT, f))
                p[r["test"]] = r["pred"]
        out[k] = p
    return out


def score(D, preds, at_bound=()):
    import kernel_score
    return kernel_score.score(kernel_score.score_input(D, preds, None, at_bound))


def cmd_fit(a):
    import launch
    import run_breadth as rb
    D, L, sig, w = load()
    allr = np.arange(len(D))
    _, fold_of = rb.folds_of(D, types.SimpleNamespace(folds=3))
    log = (lambda s: print(s, flush=True))
    preds = {}
    f, preds["in"] = fit_rows(D, L, sig, w, allr, allr, log=log)
    m = f.m
    z = np.clip(f.theta, m.lo, m.hi)   # the fitter prices at the clamped θ (soft wall beyond the bounds)
    for split in ("S1", "S2"):
        p = np.full(len(D), np.nan)
        for k in range(3):
            te, tr = np.where(fold_of[split] == k)[0], np.where(fold_of[split] != k)[0]
            _, p[te] = fit_rows(D, L, sig, w, tr, te, log=log)
        preds[split] = p
    full = m.full(__import__("torch").as_tensor(z)).numpy()
    at_bound = [n for n, v, lo, hi in zip(m.names, z, m.lo, m.hi) if v <= lo + 1e-3 or v >= hi - 1e-3]
    s_new = score(D, preds, at_bound)
    s_old = score(D, r11a_preds(D))
    res = {"amendment": 9, "bands": BANDS, "theta": dict(zip(launch.NAMES, full.tolist())),
           "theta_r11a": dict(zip(launch.NAMES, r11a_full().tolist())), "at_bound": at_bound,
           "in_band": {k: list(v) for k, v in in_band(full, launch.NAMES).items()},
           "score": {"a9": s_new, "r11a": s_old}}
    os.makedirs(os.path.dirname(OUT), exist_ok=True)
    json.dump(res, open(OUT, "w"), indent=1, sort_keys=True, default=float)
    write_overlay(res["theta"])
    print(json.dumps({"per_group_a9": s_new.get("per_group"), "per_group_r11a": s_old.get("per_group"),
                      "at_bound": at_bound}, indent=1, default=float))


def write_overlay(theta_full):
    """The A9 set as a registry overlay: every term of h200-r11a with its A9 value (registry units); the three banded
    entries carry the amendment-9 band and citation."""
    import yaml
    from joint import unit_si
    doc = yaml.safe_load(open(LAYERED))
    out = []
    for item in doc["coefficients"]:
        (n, e), = item.items()
        e = copy.deepcopy(e)
        if n in theta_full and e.get("fitted"):
            e["value"] = float(math.exp(theta_full[n]) / unit_si(e["units"]))
            e["rationale"] = (f"PREREG3 amendment 9 kernel-only refit (r4fit/theta_a9.py, r4fit/results/theta-a9.json): "
                              f"exp(theta) with theta = {theta_full[n]:.4f} (log, SI).")
            src = [s for s in e.get("sources", []) if s.get("role") != "primary"]
            src.append({"kind": "measured_case", "role": "primary",
                        "cite": "substrate/registry/experiments/invariance/r4fit/results/theta-a9.json: the amendment-9 "
                                "refit over the r11a sample (34,964 H200 kernel rows, 179 families)"})
            if n in BANDS:
                e["plausible"] = list(BANDS[n])
                src = [s for s in src if not str(s.get("cite", "")).startswith("plausible band")]
                src.insert(0, {"kind": "publication", "role": "supporting", "cite": CITES[n]})
            e["sources"] = src
        out.append({n: e})
    os.makedirs(os.path.dirname(OVERLAY), exist_ok=True)
    with open(OVERLAY, "w") as f:
        f.write("# PREREG3 amendment 9: the kernel-only layered θ refit with physical bands on bw_sm, t_launch and c_cta\n"
                "# (EXPERIMENTAL; not part of the embedded registry). Select it with\n"
                "#   --registry-overlay substrate/registry/experiments/invariance/theta/a9-physical\n"
                "# Written by r4fit/theta_a9.py fit; the embedded h200-r11a set is untouched (R10).\n")
        yaml.safe_dump({"kind": "CoefficientSet", "name": doc["name"], "coefficients": out}, f, sort_keys=False,
                       allow_unicode=True, width=200)


def cmd_diagnose(a):
    """The amendment-9 diagnosis: bw_sm profile at the L1 port, and the launch-floor gradient split by rep_k."""
    import pandas as pd
    import torch
    import run_breadth as rb
    from fit_torch import nll
    D, L, sig, w = load()
    m = model(bands=False)
    z0 = np.load(os.path.join(CKPT, "waves-in-0.npz"))["theta"]
    X = rb.X_of(L, np.arange(len(D)))
    logt = torch.as_tensor(np.log(D["t"].to_numpy()))
    st, wt = torch.as_tensor(sig), torch.as_tensor(w)
    mu, sd = torch.as_tensor(m.prior_mu), torch.as_tensor(m.prior_sd)

    def loss_rows(z):
        return wt * nll((torch.log(torch.clamp(m.predict(z, X), min=1e-12)) - logt) / st)

    def loss(z):
        return loss_rows(z).sum() + 0.5 * (((z - mu) / sd) ** 2).sum()
    zt = torch.tensor(z0, requires_grad=True)
    L0 = loss(zt); L0.backward()
    g = zt.grad.numpy()
    ib = m.names.index("bw_sm")
    fix = math.log(253e9)
    free = [i for i in range(len(z0)) if i != ib]
    zf = torch.tensor(z0[free], requires_grad=True)

    def full(v):
        z = torch.as_tensor(z0).clone(); z[free] = v; z[ib] = fix; return z
    opt = torch.optim.LBFGS([zf], max_iter=200, line_search_fn="strong_wolfe")

    def cl():
        opt.zero_grad(); x = loss(full(zf)); x.backward(); return x
    opt.step(cl)
    z1 = full(zf.detach())
    rep = L.groupby("row")["rep_k"].first().to_numpy()
    out = {"loss_r11a": float(L0), "bw_sm_at_l1_port_dloss": float(loss(z1) - L0),
           "max_other_move_log": float(np.max(np.abs((z1.numpy() - z0)[free]))), "grad_total": dict(zip(m.names, g.round(3)))}
    for n in ("t_launch", "c_cta"):
        i = m.names.index(n); eps = 1e-4
        zp = torch.as_tensor(z0).clone(); zp[i] += eps
        with torch.no_grad():
            d = (loss_rows(zp) - loss_rows(torch.as_tensor(z0))).numpy() / eps
        out[f"{n}_grad_rep1"], out[f"{n}_grad_rep_gt1"] = float(d[rep == 1].sum()), float(d[rep > 1].sum())
    print(json.dumps(out, indent=1, default=float))


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("cmd", choices=["fit", "diagnose", "overlay"])
    a = ap.parse_args()
    {"fit": cmd_fit, "diagnose": cmd_diagnose,
     "overlay": lambda _: write_overlay(json.load(open(OUT))["theta"])}[a.cmd](a)
