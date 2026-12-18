"""Round-3 diagnostic: which families pull coefficients to their bounds (GATES amendment 7, K3).

Rebuilds the r2-light sample exactly as run_breadth.main does (same tables, audit/lowering
exclusions, seed 0 sampling, --per-family 300), evaluates the waves-form loss at the fitted theta
of a results JSON and computes, in the fitted (log) parameterisation:
  g_f       per-family gradient of the loss (Student-t NLL, noise weights, family-normalised)
  H         Hessian of the total loss (data + prior) on the coordinates not at a bound
  infl_f    -H^-1 g_f: first-order change of theta caused by including family f
            (theta* - theta*_{-f}); for a coordinate at a bound: push_f = -g_f (> 0 = pushes up)
  fisher_f  family share of the Gauss-Newton information on eps_bf16 / eps_tf32
Then optionally refits without given families (waves, 1 start, as run_breadth.fit_predict).

  python bounds_r3.py analyze  [--res results/breadth-h200_sxm-r2-light.json]
  python bounds_r3.py launches [FAMILY ...] [--coef eps_bf16,p]   (push split by launch name)
  python bounds_r3.py refit FAMILY [FAMILY ...]   (FAMILY = exact family label, A+B drops both; ALL = baseline)
  python bounds_r3.py warm KEY     (refit all data warm-started from a stored theta)
  python bounds_r3.py losses   (full-data loss at every refit theta: basin check)
Output: results/bounds-r3.json (analyze), results/bounds-r3-refit.json (refit, merged).
"""
from __future__ import annotations

import argparse
import json
import os
import sys
import time

import numpy as np
import pandas as pd
import torch
import torch.autograd.forward_ad as fwAD

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE)); sys.path.insert(0, HERE)
import common  # noqa: E402
import launch  # noqa: E402
import run_breadth as rb  # noqa: E402
from fit_torch import NU, nll  # noqa: E402

torch.set_num_threads(int(os.environ.get("OMP_NUM_THREADS", "4")))
TARGETS = ["eps_bf16", "eps_tf32", "eps_mma2", "p"]


def build(sku="h200_sxm", per_family=300):
    """Identical to run_breadth.main's loading loop (no --only), returning D, L, sig, w."""
    frames, Ls, off = [], [], 0
    for (dname, table), (group, fn, loader) in rb.tables().items():
        try:
            d = loader(sku) if loader else common.load(sku, dname, table)
        except (ValueError, KeyError):
            continue
        if "kernel_source" not in d:
            d["kernel_source"] = table
        ax = [(ks, c) for (dd, tt, ks, c) in rb.AUDIT_EXCLUDED if dd == dname and tt == table]
        if ax:
            xm = pd.Series(list(zip(d["kernel_source"], d["collection"])), index=d.index).isin(ax)
            if xm.any():
                d = d[~xm]
            if len(d) == 0:
                continue
        drop = [ks for (dd, tt, ks) in rb.EXCLUDED if dd == dname and tt == table]
        if drop:
            x = d["kernel_source"].isin(drop) | ("*" in drop)
            if x.any():
                d = d[~x]
            if len(d) == 0:
                continue
        if "phase" in d and table.startswith("wideep_deepep"):
            d["kernel_source"] = d["kernel_source"].astype(str) + "/" + d["phase"].astype(str)
        d["table"], d["group"] = table, group
        d["family"] = rb.family_of(d, table)
        sig, has = rb.noise_sigma(d)
        d["sigma"], d["sigma_measured"] = sig, has
        d = d.sample(frac=1, random_state=0).groupby(["family", "collection"]).head(
            max(per_family // max(d.groupby("family")["collection"].nunique().max(), 1), 50))
        d = d.reset_index(drop=True)
        try:
            L = fn(d)
        except Exception as e:  # mirrors run_breadth: reported, never silently dropped
            print(f"LOWERING FAILED {group}:{table}: {e!r}", file=sys.stderr)
            continue
        bad = set(range(len(d))) - set(L["row"].unique())
        if bad:
            keep = np.array(sorted(set(range(len(d))) - bad))
            L = rb.subset(L, keep); d = d.iloc[keep].reset_index(drop=True)
        L = L.copy(); L["row"] += off; off += len(d)
        frames.append(d[["group", "table", "family", "collection", "t", "sigma", "sigma_measured"]]); Ls.append(L)
    D = pd.concat(frames, ignore_index=True)
    L = pd.concat(Ls, ignore_index=True)
    sig = D["sigma"].to_numpy()
    w = 1.0 / sig ** 2
    w = w / pd.Series(w).groupby(D["family"]).transform("sum").to_numpy() * len(D) / D["family"].nunique()
    return D, L, sig, w


def analyze(a):
    t0 = time.time()
    D, L, sig, w = build(per_family=a.per_family)
    res = json.load(open(a.res))
    if a.refit_key:   # analyse at a theta stored by refit/warm instead of the results JSON
        res = {"forms": {"waves": {"theta": json.load(open(os.path.join(HERE, "results", "bounds-r3-refit.json")))[a.refit_key]}}}
    th_json = np.array([res["forms"]["waves"]["theta"][n] for n in launch.NAMES])
    m = rb.LaunchModel("waves", launch.Chip())
    lo, hi = np.asarray(m.lo), np.asarray(m.hi)
    thc = np.clip(th_json, lo, hi)
    at_lo, at_hi = thc <= lo + 1e-3, thc >= hi - 1e-3
    free = ~(at_lo | at_hi)
    names = launch.NAMES; P = len(names)
    T = launch.tensors(L); n = len(D)
    logt = torch.as_tensor(np.log(D["t"].to_numpy())); sg = torch.as_tensor(sig); wt = torch.as_tensor(w)
    mu, sd = torch.as_tensor(m.prior_mu), torch.as_tensor(m.prior_sd)
    print(f"built n={n} families={D.family.nunique()} launches={len(L)} ({time.time()-t0:.0f}s)", file=sys.stderr)

    def lp_of(th):
        return torch.log(torch.clamp(m.predict(th, {"T": T, "n": n}), min=1e-12))

    th0 = torch.as_tensor(thc)
    # Jacobian d lp_i / d theta_k by forward-mode AD (one forward per coefficient)
    J = np.zeros((n, P))
    with torch.no_grad():
        lp0 = lp_of(th0)
    for k in range(P):
        with fwAD.dual_level():
            tang = torch.zeros(P); tang[k] = 1.0
            out = lp_of(fwAD.make_dual(th0, tang))
            J[:, k] = fwAD.unpack_dual(out).tangent.numpy()
    print(f"jacobian ({time.time()-t0:.0f}s)", file=sys.stderr)
    r = ((lp0 - logt) / sg).numpy()
    psi = w * (NU + 1) * r / (NU + r * r) / sig                      # d(w nll)/d lp
    G = psi[:, None] * J                                             # per-row gradient
    fam = D["family"].to_numpy()
    gf = pd.DataFrame(G, columns=names).groupby(fam).sum()
    g_prior = ((th0 - mu) / sd ** 2).numpy()
    g_tot = gf.sum().to_numpy() + g_prior
    # exact Hessian of the total loss (data + prior), clamp-free at the clamped point
    def total(th):
        lp = lp_of(th)
        rr = (lp - logt) / sg
        return (wt * nll(rr)).sum() + 0.5 * (((th - mu) / sd) ** 2).sum()
    H = torch.autograd.functional.hessian(total, th0).numpy()
    print(f"hessian ({time.time()-t0:.0f}s)", file=sys.stderr)
    F = np.where(free)[0]
    Hff = H[np.ix_(F, F)]
    evals = np.linalg.eigvalsh(Hff)
    Hinv = np.linalg.pinv(Hff, rcond=1e-12)
    infl = pd.DataFrame(0.0, index=gf.index, columns=names)
    infl.iloc[:, F] = -(gf.to_numpy()[:, F] @ Hinv.T)
    # Fisher (Gauss-Newton, expected Student-t information) share on each coefficient
    fis = pd.DataFrame((w * (NU + 1) / (NU + 3) / sig ** 2)[:, None] * J ** 2, columns=names).groupby(fam).sum()
    fshare = fis / fis.sum()
    # elasticity: median d lp / d log eps (-1 = time scales fully with 1/eps)
    el = pd.DataFrame(J, columns=names).groupby(fam).median()
    bias = pd.Series(lp0.numpy() - logt.numpy()).groupby(fam).median()
    grp = D.groupby("family")["group"].first()

    out = {"res": a.res, "n_rows": n, "theta": dict(zip(names, thc.round(4).tolist())),
           "at_bound": [names[i] for i in np.where(~free)[0]],
           "g_total_data_plus_prior": dict(zip(names, g_tot.round(3).tolist())),
           "g_prior": dict(zip(names, g_prior.round(3).tolist())),
           "H_diag": dict(zip(names, np.diag(H).round(3).tolist())),
           "H_free_eig_min_max": [float(evals.min()), float(evals.max())], "targets": {}, "shifted": {}}
    pd.set_option("display.width", 220); pd.set_option("display.max_colwidth", 80)

    def table(k, col, frame, extra=()):
        s = frame[k].sort_values(ascending=False)
        rows = []
        for f in list(s.index[:a.top]) + list(s.index[-a.top:][::-1]):
            rows.append({"family": f, "group": grp[f], col: float(frame.loc[f, k]),
                         "fisher_share": float(fshare.loc[f, k]), "elasticity": float(el.loc[f, k]),
                         "bias_in": float(bias[f]), "n": int((fam == f).sum())})
        return rows

    for k in TARGETS:
        i = names.index(k)
        if free[i]:
            frame = infl; col = "influence_log"
            note = "influence of including f on log " + k + " (+ = pushes up)"
        else:
            frame = -gf; col = "push"
            note = "-g_f on log %s (+ = pushes up); data total %.3f, prior %.3f, H_kk %.1f" % (
                k, -gf[k].sum(), -g_prior[i], H[i, i])
        out["targets"][k] = {"free": bool(free[i]), "note": note, "top_up_then_down": table(k, col, frame)}
        print(f"\n### {k}: {note}")
        print(pd.DataFrame(out["targets"][k]["top_up_then_down"]).round(4).to_string(index=False))
        tot = frame[k]
        print("by group:", tot.groupby(grp.reindex(tot.index)).sum().round(3).to_dict())
    if a.shifted:
        r1 = json.load(open(a.shifted))["forms"]["waves"]["theta"]
        shift = {nm: res["forms"]["waves"]["theta"][nm] - r1[nm] for nm in names}
        for k in sorted(shift, key=lambda s: -abs(shift[s]))[: a.nshift]:
            i = names.index(k)
            if not free[i]:
                continue
            out["shifted"][k] = {"shift_log_r1_to_r2": round(shift[k], 3),
                                 "top_up_then_down": table(k, "influence_log", infl)}
            print(f"\n### shifted {k}: r1->r2 {shift[k]:+.3f} log")
            print(pd.DataFrame(out["shifted"][k]["top_up_then_down"]).round(4).to_string(index=False))
    # bf16/tf32 identification: families with the most information, and their elasticity
    out["bf16_tf32_identification"] = {}
    for k in ("eps_bf16", "eps_tf32"):
        s = fshare[k].sort_values(ascending=False).head(a.top)
        out["bf16_tf32_identification"][k] = [
            {"family": f, "fisher_share": float(v), "elasticity": float(el.loc[f, k]), "push": float(-gf.loc[f, k]),
             "bias_in": float(bias[f])} for f, v in s.items()]
        print(f"\n### information on {k}")
        print(pd.DataFrame(out["bf16_tf32_identification"][k]).round(4).to_string(index=False))
    full = pd.DataFrame({"group": grp, "bias_in": bias}).join(infl.add_prefix("infl_")).join((-gf).add_prefix("push_"))
    out["per_family"] = full.reset_index().rename(columns={"index": "family"}).round(5).to_dict(orient="records")
    with open(os.path.join(HERE, "results", "bounds-r3%s.json" % ("-warm" if a.refit_key else "")), "w") as f:
        json.dump(out, f, indent=1, default=float)
    print(f"{time.time()-t0:.0f}s", file=sys.stderr)


def launches(a):
    """Per launch name inside the given families: its share of the family's push on each target
    (push_launch = -sum_rows psi_row * d t_launch/d log theta_k / t_row; launches in series add)."""
    D, L, sig, w = build(per_family=a.per_family)
    res = json.load(open(a.res))
    m = rb.LaunchModel("waves", launch.Chip())
    th = torch.as_tensor(np.clip([res["forms"]["waves"]["theta"][n] for n in launch.NAMES], m.lo, m.hi))
    T = launch.tensors(L); n = len(D)
    with torch.no_grad():
        trow = m.predict(th, {"T": T, "n": n}).numpy()
    r = (np.log(trow) - np.log(D["t"].to_numpy())) / sig
    psi = w * (NU + 1) * r / (NU + r * r) / sig
    out = {}
    for k in a.coef.split(","):
        i = launch.NAMES.index(k)
        with fwAD.dual_level():
            tang = torch.zeros(len(th)); tang[i] = 1.0
            tl = launch.launch_time(fwAD.make_dual(th, tang), T, launch.Chip(), "waves")
            dt = fwAD.unpack_dual(tl).tangent.numpy(); t_l = fwAD.unpack_dual(tl).primal.numpy()
        rows = L["row"].to_numpy()
        # alt choice: only launches of the row's chosen (min) alt count
        alt_t = pd.DataFrame({"row": rows, "alt": L["alt"].to_numpy(), "t": t_l}).groupby(["row", "alt"])["t"].sum()
        best = alt_t.groupby(level=0).idxmin().map(lambda x: x[1])
        chosen = L["alt"].to_numpy() == best.reindex(rows).to_numpy()
        fam = D["family"].to_numpy()[rows]
        contrib = -psi[rows] * dt / trow[rows] * chosen
        tc_bound = (L["u_tc_bf16"] + L["u_tc_tf32"] + L["u_tc_fp8"]).to_numpy() > 0
        df = pd.DataFrame({"family": fam, "name": L["name"].to_numpy(), "push": contrib,
                           "tshare": t_l / trow[rows] * chosen, "tc": tc_bound})
        sel = df[df.family.isin(a.families)] if a.families else df
        g = sel.groupby(["family", "name"]).agg(push=("push", "sum"), tshare=("tshare", "mean"), tc=("tc", "max"))
        g = g[g.push.abs() > 1e-6].sort_values("push", key=np.abs, ascending=False)
        out[k] = g.reset_index().round(4).to_dict(orient="records")
        pd.set_option("display.width", 250); pd.set_option("display.max_colwidth", 70)
        print(f"\n### {k} push by launch"); print(g.head(a.top * 3).round(4).to_string())
    path = os.path.join(HERE, "results", "bounds-r3-launches.json")
    json.dump(out, open(path, "w"), indent=1, default=float)


def refit(a):
    t0 = time.time()
    D, L, sig, w = build(per_family=a.per_family)
    chip = launch.Chip()
    path = os.path.join(HERE, "results", "bounds-r3-refit.json")
    out = json.load(open(path)) if os.path.exists(path) else {}
    for f in a.families:
        drop = [] if f == "ALL" else f.split("+")   # "A+B" drops several families jointly
        unknown = set(drop) - set(D["family"])
        if unknown:
            raise SystemExit(f"unknown family {sorted(unknown)}")
        keep = np.where(~D["family"].isin(drop).to_numpy())[0]
        fit, _ = rb.fit_predict("waves", chip, D, L, sig, w, keep, np.array([], int), 1)
        out[f] = dict(zip(launch.NAMES, np.round(fit.theta, 4).tolist()))
        print(f, {k: round(float(np.exp(out[f][k])), 4) for k in TARGETS}, f"({time.time()-t0:.0f}s)", flush=True)
        with open(path, "w") as fh:
            json.dump(out, fh, indent=1)



def losses(a):
    """Full-data loss (all families, prior included) at every theta in bounds-r3-refit.json:
    tells whether a leave-out refit found a better basin than the baseline fit."""
    from fit_torch import Fitter
    D, L, sig, w = build(per_family=a.per_family)
    f = Fitter(rb.LaunchModel("waves", launch.Chip()))
    X = rb.X_of(L, np.arange(len(D)))
    logt = torch.as_tensor(np.log(D["t"].to_numpy()))
    codes = torch.as_tensor(pd.factorize(D["family"])[0])
    path = os.path.join(HERE, "results", "bounds-r3-refit.json")
    out = {}
    for k, th in json.load(open(path)).items():
        z = torch.as_tensor([th[n] for n in launch.NAMES])
        with torch.no_grad():
            out[k] = float(f.loss(z, {"T": X["T"], "n": X["n"]}, logt, torch.as_tensor(sig),
                                  torch.as_tensor(w), codes, 1))
        print(f"{out[k]:12.2f}  {k}")
    json.dump(out, open(os.path.join(HERE, "results", "bounds-r3-losses.json"), "w"), indent=1)


def warm(a):
    """Refit on ALL families, warm-started from a theta in bounds-r3-refit.json (key = a.families[0]),
    same optimiser as Fitter.fit (Adam 150 + L-BFGS 150). Stored as 'warm:<key>'."""
    from fit_torch import Fitter
    D, L, sig, w = build(per_family=a.per_family)
    f = Fitter(rb.LaunchModel("waves", launch.Chip()))
    X = {"T": rb.X_of(L, np.arange(len(D)))["T"], "n": len(D)}
    logt = torch.as_tensor(np.log(D["t"].to_numpy())); sg = torch.as_tensor(sig); wt = torch.as_tensor(w)
    codes = torch.as_tensor(pd.factorize(D["family"])[0])
    path = os.path.join(HERE, "results", "bounds-r3-refit.json")
    R = json.load(open(path)); key = a.families[0]
    z = torch.tensor([R[key][n] for n in launch.NAMES], requires_grad=True)
    lossf = lambda: f.loss(z, X, logt, sg, wt, codes, 1)
    opt = torch.optim.Adam([z], lr=0.01)
    for _ in range(150):
        opt.zero_grad(); Lz = lossf(); Lz.backward(); opt.step()
    opt = torch.optim.LBFGS([z], max_iter=150, line_search_fn="strong_wolfe")
    def closure():
        opt.zero_grad(); Lz = lossf(); Lz.backward(); return Lz
    opt.step(closure)
    th = z.detach().numpy()
    R["warm:" + key] = dict(zip(launch.NAMES, np.round(th, 4).tolist()))
    json.dump(R, open(path, "w"), indent=1)
    print(f"loss {float(lossf()):.2f}", {k: round(float(np.exp(R['warm:' + key][k])), 4) for k in launch.NAMES})

if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("mode", choices=["analyze", "refit", "launches", "losses", "warm"])
    ap.add_argument("families", nargs="*")
    ap.add_argument("--res", default=os.path.join(HERE, "results", "breadth-h200_sxm-r2-light.json"))
    ap.add_argument("--shifted", default=os.path.join(HERE, "results", "breadth-h200_sxm-r1-nocomm.json"))
    ap.add_argument("--per-family", type=int, default=300)
    ap.add_argument("--top", type=int, default=8)
    ap.add_argument("--nshift", type=int, default=10)
    ap.add_argument("--coef", default="eps_bf16,eps_mma2,p")
    ap.add_argument("--refit-key", default="", help="analyze at this theta of bounds-r3-refit.json")
    a = ap.parse_args()
    {"analyze": analyze, "refit": refit, "launches": launches, "losses": losses, "warm": warm}[a.mode](a)
