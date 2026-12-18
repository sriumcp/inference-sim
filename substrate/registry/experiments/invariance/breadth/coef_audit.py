"""COEFFICIENTS.md support: identification and redundancy of theta (amendment 8), on the r3a sample.

  python coef_audit.py hess   [--res results/breadth-h200_sxm-r3a.json]
      Hessian of the total loss (data + prior) at the fitted waves theta, posterior covariance on the
      coordinates not at a bound, correlation matrix, eigen-decomposition, per-family Fisher shares.
  python coef_audit.py merge  VARIANT [VARIANT ...]
      Light refit (waves, 1 start warm from the r3a theta projected onto the variant, Adam 150 +
      L-BFGS 150 as Fitter.fit) of a reparametrised theta, in-sample and S2 (3 family folds, the
      fold assignment of run_breadth.main). VARIANT names are in VARIANTS below; 'base' = no change.
Reads launch.py and the lowerings; changes neither. Outputs results/coef-audit-*.json.
"""
from __future__ import annotations

import argparse
import json
import math
import os
import sys
import time

import numpy as np
import pandas as pd
import torch
import torch.autograd.forward_ad as fwAD

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE)); sys.path.insert(0, HERE)
import launch  # noqa: E402
import run_breadth as rb  # noqa: E402
from bounds_r3 import build  # noqa: E402
from fit_torch import NU, nll  # noqa: E402

torch.set_num_threads(int(os.environ.get("OMP_NUM_THREADS", "4")))
NAMES = launch.NAMES
IX = {n: i for i, n in enumerate(NAMES)}
CACHE = os.path.join(HERE, "results", "coef-audit-sample.pkl")
FULLCOUNTS = os.path.join(HERE, "results", "coef-audit-fullcounts.csv")   # rows per family in the full AISimulate tables

# A variant maps a reduced vector z to the full log-theta: ties[k] = j or (j, log offset)
# (theta_k := theta_j + offset, log space), fixed[k] = natural value (theta_k removed from the fit),
# host_drv: t_host is re-read as t_drv, the host driver cost of one launch, and the evaluator's
# eager surcharge becomes t_pyop + t_drv (an eager launch = one framework op + one driver launch).
CLK_T = 1.83e9                                   # clock implied by the datasheet tensor peaks (hopper_facts)
TIE_CLOCK = {"eps_fp8": "eps_bf16", "eps_tf32": "eps_bf16",
             "sfu_rate": ("eps_bf16", math.log(16 * 132 * CLK_T))}   # MUFU 16/SM/clk on the same SM clock
VARIANTS = {
    "base": {},
    "eps_tc": {"ties": {"eps_fp8": "eps_bf16", "eps_tf32": "eps_bf16"}},        # one tensor-pipe clock factor
    "clock": {"ties": TIE_CLOCK},                                                # + MUFU on the same clock
    "host": {"host_drv": True},
    "nvls_link": {"ties": {"nvls_bw": "link_bw"}},                               # NVLS bytes cross the same NVLink ports
    "physical": {"ties": {**TIE_CLOCK, "nvls_bw": "link_bw"}, "host_drv": True,
                 "fixed": {"pcie_bw": 64e9 * 0.85, "pcie_alpha": 2e-6}},
    "p_hard": {"fixed": {"p": 60.0}},                                            # hard max (p's upper bound)
    "p_sum": {"fixed": {"p": 1.0}},
    "p_20": {"fixed": {"p": 20.0}},                                              # near-hard max (p = 60 gives NaN gradients)                                              # sum (no overlap)
    "pcie_fixed": {"fixed": {"pcie_bw": 64e9 * 0.85, "pcie_alpha": 2e-6}},
}


def sample():
    if os.path.exists(CACHE):
        D, L, sig, w = pd.read_pickle(CACHE)
        L = L.drop(columns=[c for c in ("name", "cite") if c in L])     # strings: not read by the evaluator
        for c, v in launch.COLS.items():   # fields added to the schema after the sample was built: defaults
            if c not in L and not isinstance(v, str):                    # (n_iter = 0 -> waves pricing, unchanged)
                L[c] = v
        return D, L, sig, w
    D, L, sig, w = build(per_family=300)
    pd.to_pickle((D, L, sig, w), CACHE)
    return D, L, sig, w


class Reduced:
    """theta_full = A z + b (log space) for one variant; prior/bounds of the kept coordinates."""

    def __init__(self, var, base):
        ties, fixed = var.get("ties", {}), var.get("fixed", {})
        self.keep = [n for n in NAMES if n not in ties and n not in fixed]
        P, Q = len(NAMES), len(self.keep)
        A = np.zeros((P, Q)); b = np.zeros(P)
        for q, n in enumerate(self.keep):
            A[IX[n], q] = 1.0
        for k, j in ties.items():
            j, off = (j, 0.0) if isinstance(j, str) else j
            A[IX[k], self.keep.index(j)] = 1.0; b[IX[k]] = off
        for k, v in fixed.items():
            b[IX[k]] = math.log(v)
        self.A, self.b = torch.as_tensor(A), torch.as_tensor(b)
        ki = [IX[n] for n in self.keep]
        self.mu, self.sd = base.prior_mu[ki], base.prior_sd[ki]
        lo, hi = np.array(base.lo), np.array(base.hi)
        self.lo, self.hi = lo[ki].copy(), hi[ki].copy()
        for k, j in ties.items():          # a tie takes the intersection of both bounds
            j, off = (j, 0.0) if isinstance(j, str) else j
            q = self.keep.index(j)
            self.lo[q] = max(self.lo[q], lo[IX[k]] - off); self.hi[q] = min(self.hi[q], hi[IX[k]] - off)
        self.host_drv = var.get("host_drv", False)
        if self.host_drv:                  # t_drv prior: ~3 us host driver launch (BLOG_G order), sd 0.7
            q = self.keep.index("t_host"); self.mu[q] = math.log(3e-6); self.sd[q] = 0.7
        self.base = base

    def full(self, z):
        th = self.A @ z + self.b
        if self.host_drv:                  # t_host(evaluator) = t_pyop + t_drv
            h, py = IX["t_host"], IX["t_pyop"]
            th = torch.cat([th[:h], torch.logaddexp(th[h], th[py]).reshape(1), th[h + 1:]])
        return th

    def project(self, th_full):
        z = np.array([th_full[IX[n]] for n in self.keep], float)
        if self.host_drv:                  # start t_drv = t_host - t_pyop (natural units), floor 0.5 us
            q = self.keep.index("t_host")
            z[q] = math.log(max(math.exp(th_full[IX["t_host"]]) - math.exp(th_full[IX["t_pyop"]]), 5e-7))
        return np.clip(z, self.lo, self.hi)


def loss_terms(m, z, X, logt, sg, wt):
    lo, hi = torch.as_tensor(m.lo), torch.as_tensor(m.hi)
    zc = torch.minimum(torch.maximum(z, lo), hi)
    lp = torch.log(torch.clamp(m.base.predict(m.full(zc), X), min=1e-12))
    data = (wt * nll((lp - logt) / sg)).sum()
    prior = 0.5 * (((z - torch.as_tensor(m.mu)) / torch.as_tensor(m.sd)) ** 2).sum()
    wall = 1e3 * ((z - zc) ** 2).sum()
    return data, prior, wall, lp


def fit(m, z0, X, logt, sg, wt):
    z = torch.tensor(z0, requires_grad=True)
    f = lambda: sum(loss_terms(m, z, X, logt, sg, wt)[:3])
    opt = torch.optim.Adam([z], lr=0.01)
    for _ in range(150):
        opt.zero_grad(); L = f(); L.backward(); opt.step()
    za = z.detach().clone()
    opt = torch.optim.LBFGS([z], max_iter=150, line_search_fn="strong_wolfe")

    def closure():
        opt.zero_grad(); L = f(); L.backward(); return L
    try:
        opt.step(closure)
    except RuntimeError:
        pass
    if not torch.isfinite(z).all() or not math.isfinite(float(f())):
        with torch.no_grad():
            z.copy_(za)
    return z.detach()


def r3a_theta(path):
    """Log theta from a runner result (forms.waves.theta, log), a bounds_r3 result (theta, log) or
    coef-audit-merge.json ('base' entry, natural units)."""
    js = json.load(open(path))
    if "forms" in js:
        th = js["forms"]["waves"]["theta"]
    elif "base" in js:
        return np.log([js["base"]["theta"][n] for n in NAMES])
    else:
        th = js["theta"]
    return np.array([th[n] for n in NAMES], float)


def merge(a):
    D, L, sig, w = sample()
    base = rb.LaunchModel("waves", launch.Chip())
    th0 = r3a_theta(a.res)
    rng = np.random.default_rng(0)
    fams = D["family"].unique(); rng.shuffle(fams)
    fold = D["family"].map({f: i % 3 for i, f in enumerate(fams)}).to_numpy()
    path = os.path.join(HERE, "results", "coef-audit-merge.json")
    out = json.load(open(path)) if os.path.exists(path) else {}
    allr = np.arange(len(D))
    for v in a.variants:
        t0 = time.time()
        m = Reduced(VARIANTS[v], base)
        z0 = m.project(th0)
        names = ["t_drv" if (m.host_drv and n == "t_host") else n for n in m.keep]

        def run(tr, te):
            Xtr = rb.X_of(L, tr)
            g = lambda r: torch.as_tensor(r)
            z = fit(m, z0, Xtr, g(np.log(D["t"].to_numpy()[tr])), g(sig[tr]), g(w[tr]))
            Xte = rb.X_of(L, te)
            with torch.no_grad():
                d, p, _, lp = loss_terms(m, z, Xte, g(np.log(D["t"].to_numpy()[te])), g(sig[te]), g(w[te]))
            return z, float(d), float(p), np.exp(lp.numpy())
        z, d, p, pin = run(allr, allr)
        s2 = np.full(len(D), np.nan)
        for k in range(3):
            te = np.where(fold == k)[0]; tr = np.where(fold != k)[0]
            s2[te] = run(tr, te)[3]
        e_in = np.abs(pin / D["t"].to_numpy() - 1); e_s2 = np.abs(s2 / D["t"].to_numpy() - 1)
        fam = pd.DataFrame({"f": D["family"], "in": e_in, "s2": e_s2}).groupby("f").median()
        thf = m.full(torch.as_tensor(np.clip(z.numpy(), m.lo, m.hi))).numpy()
        out[v] = {"n_free": len(m.keep), "loss_data": round(d, 2), "loss_prior": round(p, 2),
                  "loss_total": round(d + p, 2),
                  "in_row_median": float(np.median(e_in)), "s2_row_median": float(np.median(e_s2)),
                  "in_family_median": float(fam["in"].median()), "s2_family_median": float(fam["s2"].median()),
                  "s2_family_p90": float(fam["s2"].quantile(0.9)),
                  "theta": {n: float(f"{math.exp(x):.4g}") for n, x in zip(NAMES, thf)},
                  "free": {n: float(f"{math.exp(x):.4g}") for n, x in zip(names, np.clip(z.numpy(), m.lo, m.hi))}}
        print(v, {k: out[v][k] for k in list(out[v])[:-2]}, f"({time.time()-t0:.0f}s)", flush=True)
        json.dump(out, open(path, "w"), indent=1)


def hess(a):
    t0 = time.time()
    D, L, sig, w = sample()
    m = rb.LaunchModel("waves", launch.Chip(), a.theta_map or "")
    NAMES = m.names
    lo, hi = np.asarray(m.lo), np.asarray(m.hi)
    js = json.load(open(a.res))["forms"]["waves"]
    th = np.clip(np.array([js["theta_reduced"][n] for n in NAMES]) if m.map else r3a_theta(a.res), lo, hi)
    free = ~((th <= lo + 1e-3) | (th >= hi - 1e-3))
    T = launch.tensors(L); n = len(D); P = len(NAMES)
    logt = torch.as_tensor(np.log(D["t"].to_numpy())); sg = torch.as_tensor(sig); wt = torch.as_tensor(w)
    mu, sd = torch.as_tensor(m.prior_mu), torch.as_tensor(m.prior_sd)
    lp_of = lambda t: torch.log(torch.clamp(m.predict(t, {"T": T, "n": n}), min=1e-12))
    th0 = torch.as_tensor(th)
    J = np.zeros((n, P))
    for k in range(P):
        with fwAD.dual_level():
            tg = torch.zeros(P); tg[k] = 1.0
            J[:, k] = fwAD.unpack_dual(lp_of(fwAD.make_dual(th0, tg))).tangent.numpy()
    print(f"jacobian {time.time()-t0:.0f}s, non-finite entries {int((~np.isfinite(J)).sum())}", file=sys.stderr, flush=True)
    total = lambda t: (wt * nll((lp_of(t) - logt) / sg)).sum() + 0.5 * (((t - mu) / sd) ** 2).sum()
    H = torch.autograd.functional.hessian(total, th0).numpy()
    print(f"hessian {time.time()-t0:.0f}s", file=sys.stderr, flush=True)
    Hd = H - np.diag(1 / sd.numpy() ** 2)                     # data part only
    F = np.where(free)[0]; fn = [NAMES[i] for i in F]
    C = np.linalg.inv(H[np.ix_(F, F)])
    s = np.sqrt(np.diag(C)); R = C / np.outer(s, s)
    ev, V = np.linalg.eigh(H[np.ix_(F, F)])
    evd, Vd = np.linalg.eigh(Hd[np.ix_(F, F)])
    fis = pd.DataFrame((w * (NU + 1) / (NU + 3) / sig ** 2)[:, None] * J ** 2, columns=NAMES).groupby(D["family"].to_numpy()).sum()
    grp = D.groupby("family")["group"].first()
    fsh = fis / fis.sum()
    out = {"res": a.res, "theta": {n: float(f"{math.exp(x):.4g}") for n, x in zip(NAMES, th)},
           "at_bound": [NAMES[i] for i in np.where(~free)[0]],
           "post_sd_log": dict(zip(fn, s.round(4).tolist())),
           "prior_sd_log": dict(zip(NAMES, m.prior_sd.round(3).tolist())),
           "data_info_diag": dict(zip(NAMES, np.diag(Hd).round(3).tolist())),
           "sd_ratio_post_over_prior": {n: round(float(s[q] / m.prior_sd[NAMES.index(n)]), 3) for q, n in enumerate(fn)},
           "corr_pairs_gt_0.5": sorted([[fn[i], fn[j], round(float(R[i, j]), 3)] for i in range(len(F)) for j in range(i)
                                        if abs(R[i, j]) > 0.5], key=lambda x: -abs(x[2])),
           "eig_total": [{"eig": float(ev[q]), "vec": {fn[i]: round(float(V[i, q]), 3) for i in np.argsort(-abs(V[:, q]))[:5]}}
                         for q in range(len(F))],
           "eig_data": [{"eig": float(evd[q]), "vec": {fn[i]: round(float(Vd[i, q]), 3) for i in np.argsort(-abs(Vd[:, q]))[:5]}}
                        for q in range(6)],
           "fisher_top": {n: [[f, grp[f], round(float(fsh.loc[f, n]), 3)] for f in fsh[n].sort_values(ascending=False).index[:4]]
                          for n in NAMES},
           "fisher_by_group": {n: fis[n].groupby(grp.reindex(fis.index)).sum().div(fis[n].sum()).round(3).to_dict() for n in NAMES},
           "corr": {"names": fn, "R": R.round(3).tolist()}}
    # ---- what would separate the weak directions (expected information, no timing needed)
    # (a) per-family Gauss-Newton matrices with per-row weights (fit weight w, and raw 1/sigma^2)
    fam = D["family"].to_numpy(); ufam = pd.unique(fam)
    gn = (NU + 1) / (NU + 3)
    Ff = {f: (gn * (w / sig ** 2)[fam == f, None] * J[fam == f]).T @ J[fam == f] for f in ufam}
    Fr = {f: (gn / sig[fam == f, None] ** 2 * J[fam == f]).T @ J[fam == f] for f in ufam}
    full = pd.read_csv(FULLCOUNTS) if os.path.exists(FULLCOUNTS) else None
    scale = {f: 1.0 for f in ufam}
    if full is not None:
        nf = full.groupby("family")["n_full"].sum(); ns = pd.Series(fam).value_counts()
        scale = {f: float(max(nf.get(f, ns[f]), ns[f]) / ns[f]) for f in ufam}
    Fcur = sum(Fr.values()); Ffull = sum(Fr[f] * scale[f] for f in ufam)
    Fi = np.ix_(F, F)
    dirs = {}
    # weak directions: eigenvectors of the prior-whitened DATA Hessian S Hd S (S = prior sd); an eigenvalue
    # < 1 means the data say less than the prior along it. Reported in log-theta units (unit vectors).
    Sd = np.diag(m.prior_sd[F]); Hw = Sd @ Hd[Fi] @ Sd
    evw, Vw = np.linalg.eigh((Hw + Hw.T) / 2)
    for q in range(min(10, len(F))):
        v = Sd @ Vw[:, q]; v = v / np.linalg.norm(v)
        infos = {f: float(v @ Ff[f][Fi] @ v) for f in ufam}
        tot = sum(infos.values())
        tops = sorted(((x, f) for f, x in infos.items()), reverse=True)[:4]
        dirs[f"w{q}"] = {"eig_whitened_data": float(evw[q]), "data_info": tot,
                         "post_sd_along": float(np.sqrt(v @ C @ v)),
                         "vec": {fn[i]: round(float(v[i]), 3) for i in np.argsort(-abs(v))[:5]},
                         "top_families": [[f, grp[f], round(x / max(tot, 1e-30), 3)] for x, f in tops] if tot > 1e-9 else [],
                         "gain_all_aisimulate_rows_rawweights": round(float(v @ Ffull[Fi] @ v / max(v @ Fcur[Fi] @ v, 1e-30)), 2)
                         if tot > 1e-9 else None}
    out["weak_directions"] = dirs
    # (b) published microbenchmarks as priors: sd in log units around the cited value
    MB = {"f_tc": 0.08, "lat": 0.15, "eps_mma2": 0.08, "sfu_rate": 0.05, "l2bw": 0.2, "eta_hbm": 0.05, "link_bw": 0.1,
          "t_chain": 0.5, "eps_bf16": 0.08, "eps_fp8": 0.08, "eps_tf32": 0.08, "comm_bw_sm": 0.3}
    add = np.array([1 / MB[n] ** 2 if n in MB else 0.0 for n in fn])
    C2 = np.linalg.inv(H[Fi] + np.diag(add)); s2 = np.sqrt(np.diag(C2)); R2 = C2 / np.outer(s2, s2)
    out["with_microbench_priors"] = {"sd_shrink": {n: round(float(s2[q] / s[q]), 3) for q, n in enumerate(fn)},
                                     "corr_pairs_gt_0.8": [[fn[i], fn[j], round(float(R2[i, j]), 3)] for i in range(len(F))
                                                           for j in range(i) if abs(R2[i, j]) > 0.8]}
    # (c) family-cluster sandwich covariance H^-1 (sum_f g_f g_f^T) H^-1: the spread theta would show if the families
    # were redrawn (model misfit included), unlike the Laplace sd which assumes the model is right.
    with torch.no_grad():
        r = ((lp_of(th0) - logt) / sg).numpy()
    psi = w * (NU + 1) * r / (NU + r * r) / sig
    G = pd.DataFrame(psi[:, None] * J, columns=NAMES).groupby(fam).sum().to_numpy()[:, F]
    Cs = C @ (G.T @ G) @ C; ss = np.sqrt(np.clip(np.diag(Cs), 1e-30, None)); Rs = Cs / np.outer(ss, ss)
    evs, Vs = np.linalg.eigh(Cs); evs, Vs = evs[::-1], Vs[:, ::-1]      # largest robust variance first
    out["sandwich"] = {"sd_log": dict(zip(fn, ss.round(4).tolist())),
                       "corr_pairs_gt_0.8": sorted([[fn[i], fn[j], round(float(Rs[i, j]), 3)] for i in range(len(F))
                                                    for j in range(i) if abs(Rs[i, j]) > 0.8], key=lambda x: -abs(x[2])),
                       "corr_pairs_0.5_0.8": sorted([[fn[i], fn[j], round(float(Rs[i, j]), 3)] for i in range(len(F))
                                                     for j in range(i) if 0.5 < abs(Rs[i, j]) <= 0.8], key=lambda x: -abs(x[2])),
                       "sloppy": [{"sd_along": float(np.sqrt(max(evs[q], 0.0))),
                                   "vec": {fn[i]: round(float(Vs[i, q]), 3) for i in np.argsort(-abs(Vs[:, q]))[:5]}}
                                  for q in range(10)],
                       "corr": Rs.round(3).tolist()}
    json.dump(out, open(os.path.join(HERE, "results", "coef-audit-hess%s.json" % ("-" + a.theta_map if a.theta_map else "")), "w"), indent=1, default=float)
    print(json.dumps({k: out[k] for k in ("theta", "at_bound", "sd_ratio_post_over_prior", "corr_pairs_gt_0.5")}, indent=0))
    for e in out["eig_total"][:6]:
        print("eig", round(e["eig"], 3), e["vec"])
    print(f"{time.time()-t0:.0f}s", file=sys.stderr)


if __name__ == "__main__":
    ap = argparse.ArgumentParser()
    ap.add_argument("mode", choices=["hess", "merge", "sample"])
    ap.add_argument("variants", nargs="*")
    ap.add_argument("--theta-map", dest="theta_map", default="")
    ap.add_argument("--res", default=os.path.join(HERE, "results", "breadth-h200_sxm-r3a.json"))
    a = ap.parse_args()
    {"hess": hess, "merge": merge, "sample": lambda a: sample()}[a.mode](a)
