"""Breadth pass runner: every lowered op table, one coefficient set per chip, three model forms.

Splits (all medians of |relative error| per family):
  in   : fit on everything
  S1   : 5-fold over collections (engine releases) - a family's shapes in an unseen release
  S2   : 5-fold over families, no refit - a kernel family the coefficients never saw
floor: 0.674 x per-point measurement sigma from identical-code collection pairs (GATES amend. 4)
tau  : spread of per-family offsets in a hierarchical fit (invariance diagnostic, never used to predict)

python run_breadth.py --per-family 600 --forms roofline,waves,overlap --tag b1 [--jobs N]

Every fit (form x {in, hier, S1 fold k, S2 fold k}) is written to results/ckpt-<sku>-<tag>/ as it
finishes; a rerun with the same arguments skips the fits on disk (a different sample or argument
set is refused). Progress and peak RSS go to stdout; results/<tag>.status.json records the state.
"""
from __future__ import annotations

import argparse
import gc
import glob
import hashlib
import importlib
import itertools
import json
import os
import resource
import signal
import subprocess
import sys
import time

import numpy as np
import pandas as pd
import torch

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE)); sys.path.insert(0, HERE)
import common  # noqa: E402
import launch  # noqa: E402
from fit_torch import Fitter  # noqa: E402

META = {"framework", "version", "device", "op_name", "latency", "t", "collection", "fw", "kernel_source",
        "family", "group", "table", "backend", "runtime_run_id", "collector_attempt_id"}
MAD = 1.4826
# (dir, table, kernel_source) -> reason: measured quantity is not the duration of a kernel
# sequence (a lowering module documents and cites each); scored nowhere, listed in the result.
EXCLUDED = {}


def audit_excludes():
    """(dir, table, kernel_source, collection) -> reason, from the source audit (AUDIT.md):
    entries whose measured value is not the duration of a kernel sequence."""
    out = {}
    for f in glob.glob(os.path.join(os.path.dirname(HERE), "audit", "audit_*.json")):
        for e in json.load(open(f)):
            if e.get("verdict") == "EXCLUDE":
                out[(e["dir"], e["table"], e["kernel_source"], e["collection"])] = e.get("fix") or "audit EXCLUDE"
    return out


AUDIT_EXCLUDED = audit_excludes()


def tables():
    out = {}
    for f in sorted(glob.glob(os.path.join(HERE, "lower_*.py"))):
        mod = importlib.import_module(os.path.basename(f)[:-3])
        loaders = getattr(mod, "LOADERS", {})
        for k, fn in mod.TABLES.items():
            out[k] = (os.path.basename(f)[6:-3], fn, loaders.get(k))
        EXCLUDED.update(getattr(mod, "EXCLUDE", {}))
    return out


def family_of(d, table):
    if table == "gemm":
        return common.canon(d, common.GEMM_FAMILY, "gemm_dtype").map(lambda s: "gemm/" + s)
    dt = [c for c in d.columns if c.endswith("_dtype") and c != "kv_cache_dtype"]
    lab = d["kernel_source"].astype(str)
    if dt:
        lab = lab + "/" + d[dt[0]].astype(str)
    return table + "/" + lab


def shape_key(d):
    return [c for c in d.columns if c not in META and not c.startswith("_")]


def noise_sigma(d, floor=0.005, min_pairs=20):
    """Per-row sigma of one log measurement from the closest pair of collections (noise.py, generic)."""
    key = shape_key(d)
    d = d.assign(lt=np.log(d["t"]))
    shape_med = d.groupby(["family"] + key, dropna=False)["lt"].transform("median")
    d["reg"] = np.floor(shape_med / np.log(4)).astype(int)
    best = {}
    for fam, g in d.groupby("family"):
        p = g.groupby(key + ["collection"], dropna=False)["lt"].median().unstack("collection")  # observed shapes only
        reg = g.groupby(key, dropna=False)["reg"].first().reindex(p.index)
        for a, b in itertools.combinations(p.columns, 2):
            diff = (p[a] - p[b]); ok = diff.notna()
            for r, dd in diff[ok].groupby(reg[ok]):
                if len(dd) >= min_pairs:
                    s = MAD * np.median(np.abs(dd - np.median(dd))) / np.sqrt(2)
                    best[(fam, r)] = min(best.get((fam, r), np.inf), s)
    tab = pd.Series(best, dtype=float)
    s = np.array([best.get(k, np.nan) for k in zip(d["family"], d["reg"])], float)
    has = np.isfinite(s)
    pooled = tab.groupby(level=1).median() if len(tab) else pd.Series(dtype=float)
    s = np.where(has, s, d["reg"].map(pooled).to_numpy(float))
    s = np.where(np.isfinite(s), s, float(np.nanmedian(tab)) if len(tab) else 0.03)
    return np.maximum(s, floor), has


class LaunchModel:
    def __init__(self, form, chip):
        self.form, self.chip = form, chip
        self.names = launch.NAMES
        self.prior_mu = launch.PRIOR_MU
        self.prior_sd = launch.PRIOR_SD
        self.lo = self.prior_mu - 4.0
        self.hi = self.prior_mu + 4.0
        for k, (lo, hi) in launch.BOUNDS.items():
            i = self.names.index(k)
            self.lo[i], self.hi[i] = np.log(lo), np.log(hi)

    def predict(self, th, X):
        if "C" in X:   # compact structure (X_of): same values as row_time, priced once per unique launch
            return launch.row_time_compact(th, X["C"], self.chip, self.form)
        return launch.row_time(th, X["T"], self.chip, X["n"], self.form)


def subset(L, rows):
    """Launches of the given rows, rows renumbered 0..len(rows)-1."""
    m = np.full(int(L["row"].max()) + 1, -1)
    m[rows] = np.arange(len(rows))
    S = L[m[L["row"].to_numpy()] >= 0].copy()
    S["row"] = m[S["row"].to_numpy()]
    return S


def X_of(L, rows):
    return {"C": launch.compact(subset(L, rows), len(rows)), "n": len(rows), "_n": -1}


INITS = []


def fit_predict(form, chip, D, L, sig, w, train, test, starts, hier=False, log=None, X_train=None):
    f = Fitter(LaunchModel(form, chip), hierarchical=hier)
    codes = pd.factorize(D["family"].to_numpy()[train])[0]
    Xtr = X_train if X_train is not None else X_of(L, train)
    f.fit(Xtr, D["t"].to_numpy()[train], sig[train], w[train], codes, starts=starts,
          adam_steps=150, lbfgs_iter=150, inits=INITS, log=log)
    if len(test) == len(train) and len(test) and (test == train).all():
        pred = f.predict(Xtr)
    else:
        pred = f.predict(X_of(L, test)) if len(test) else np.array([])
    return f, pred


def parse_args(argv=None):
    ap = argparse.ArgumentParser()
    ap.add_argument("--sku", default="h200_sxm")
    ap.add_argument("--per-family", type=int, default=600)
    ap.add_argument("--forms", default="roofline,waves,overlap")
    ap.add_argument("--only", default="", help="comma list of lowering groups")
    ap.add_argument("--folds", type=int, default=5)
    ap.add_argument("--starts", type=int, default=2)
    ap.add_argument("--tag", default="b1")
    ap.add_argument("--init", default="", help="comma list of result JSONs whose waves theta are warm starts")
    ap.add_argument("--jobs", type=int, default=1, help="fits run in parallel processes (each fit is unchanged)")
    ap.add_argument("--worker", default="", help=argparse.SUPPRESS)   # internal: run one fit job
    return ap.parse_args(argv)


def load_inits(a):
    for pth in filter(None, a.init.split(",")):
        js = json.load(open(pth))
        if "forms" in js:                       # a runner result
            th = js["forms"]["waves"]["theta"]          # stored in log units (summarize exponentiates)
            INITS.append(np.array([th[n] for n in launch.NAMES], float))
        else:                                   # a bounds_r3 result: theta already in log units
            INITS.append(np.array([js["theta"][n] for n in launch.NAMES], float))


def load_sample(a):
    """The sample: every lowered table, audit/lowering exclusions, seed-0 sampling. Returns D (rows),
    L (launches; only the columns the fit reads), sig, w."""
    frames, Ls, off = [], [], 0
    for (dname, table), (group, fn, loader) in tables().items():
        if a.only and group not in a.only.split(","):
            continue
        try:
            d = loader(a.sku) if loader else common.load(a.sku, dname, table)
        except (ValueError, KeyError) as e:
            print(f"LOAD FAILED {group}:{table}: {e!r}", file=sys.stderr)
            continue
        if "kernel_source" not in d:
            d["kernel_source"] = table
        ax = [(ks, c) for (dd, tt, ks, c) in AUDIT_EXCLUDED if dd == dname and tt == table]
        if ax:
            xm = pd.Series(list(zip(d["kernel_source"], d["collection"])), index=d.index).isin(ax)
            if xm.any():
                print(f"audit-excluded {group}:{table}: {int(xm.sum())} rows", file=sys.stderr)
                d = d[~xm]
            if len(d) == 0:
                continue
        drop = [ks for (dd, tt, ks) in EXCLUDED if dd == dname and tt == table]
        if drop:
            x = d["kernel_source"].isin(drop) | ("*" in drop)
            if x.any():
                print(f"excluded {group}:{table}: {int(x.sum())} rows ({sorted(set(drop))})", file=sys.stderr)
                d = d[~x]
            if len(d) == 0:
                continue
        if "phase" in d and table.startswith("wideep_deepep"):
            d["kernel_source"] = d["kernel_source"].astype(str) + "/" + d["phase"].astype(str)
        d["table"], d["group"] = table, group
        d["family"] = family_of(d, table)
        sig, has = noise_sigma(d)
        d["sigma"], d["sigma_measured"] = sig, has
        d = d.sample(frac=1, random_state=0).groupby(["family", "collection"]).head(
            max(a.per_family // max(d.groupby("family")["collection"].nunique().max(), 1), 50))
        d = d.reset_index(drop=True)
        try:
            L = fn(d)
        except Exception as e:  # a broken lowering is reported, never silently dropped
            print(f"LOWERING FAILED {group}:{table}: {e!r}", file=sys.stderr)
            continue
        bad = set(range(len(d))) - set(L["row"].unique())
        if bad:
            print(f"{group}:{table}: {len(bad)} rows without launches, dropped from scoring", file=sys.stderr)
            keep = np.array(sorted(set(range(len(d))) - bad))
            L = subset(L, keep); d = d.iloc[keep].reset_index(drop=True)
        L = L[["row", "alt", "stream"] + launch.USED].copy(); L["row"] += off; off += len(d)
        frames.append(d[["group", "table", "family", "collection", "t", "sigma", "sigma_measured"]]); Ls.append(L)
        print(f"loaded {group}:{table} rows={len(d)} launches={len(L)}", file=sys.stderr, flush=True)
        del d
    D = pd.concat(frames, ignore_index=True)
    L = pd.concat(Ls, ignore_index=True)
    del frames, Ls
    sig = D["sigma"].to_numpy()
    w = 1.0 / sig ** 2
    w = w / pd.Series(w).groupby(D["family"]).transform("sum").to_numpy() * len(D) / D["family"].nunique()
    return D, L, sig, w


def folds_of(D, a):
    rng = np.random.default_rng(0)
    fams = D["family"].unique(); rng.shuffle(fams)
    colls = D["collection"].unique(); rng.shuffle(colls)
    fam_fold = {f: i % a.folds for i, f in enumerate(fams)}
    col_fold = {c: i % a.folds for i, c in enumerate(colls)}
    return fams, {"S1": D["collection"].map(col_fold).to_numpy(), "S2": D["family"].map(fam_fold).to_numpy()}


def job_list(a, D):
    """Every fit of the run, longest first: (form, kind, fold)."""
    _, fold_of = folds_of(D, a)
    out = []
    for form in a.forms.split(","):
        out += [(form, "in", 0), (form, "hier", 0)]
        for split in ("S1", "S2"):
            for k in range(a.folds):
                if (fold_of[split] == k).any() and (fold_of[split] != k).any():
                    out.append((form, split, k))
    return out


def job_name(j):
    return f"{j[0]}-{j[1]}-{j[2]}"


def peak_mb(who=resource.RUSAGE_SELF):
    r = resource.getrusage(who).ru_maxrss
    return r / 2 ** 20 if sys.platform == "darwin" else r / 2 ** 10   # bytes on macOS, KiB on Linux


def fingerprint(a, D, L):
    h = hashlib.sha256()
    h.update(json.dumps({k: getattr(a, k) for k in ("sku", "per_family", "only", "folds", "starts", "init")},
                        sort_keys=True).encode())
    for x in (D["t"].to_numpy(), D["sigma"].to_numpy(), pd.factorize(D["family"])[0], L.to_numpy(np.float64)):
        h.update(np.ascontiguousarray(x).tobytes())
    for pth in filter(None, a.init.split(",")):
        h.update(open(pth, "rb").read())
    return h.hexdigest()[:16]


def ckpt_dir(a):
    return os.path.join(HERE, "results", f"ckpt-{a.sku}-{a.tag}")


def run_job(a, j, D, L, sig, w, X_all=None):
    """One fit; its result is written atomically to the checkpoint directory."""
    form, kind, k = j
    chip = launch.Chip()
    t0 = time.time()

    def log(msg):
        print(f"[{job_name(j)} {time.time() - t0:.0f}s rss {peak_mb():.0f}MB] {msg}", flush=True)
    allr = np.arange(len(D))
    rec = {}
    if kind in ("in", "hier"):
        X = X_all if X_all is not None else X_of(L, allr)
        if kind == "in":
            f, p = fit_predict(form, chip, D, L, sig, w, allr, allr, a.starts, log=log, X_train=X)
            rec = {"pred": p, "test": allr, "theta": f.theta, "laplace_sd": f.laplace_sd()}
        else:
            f, _ = fit_predict(form, chip, D, L, sig, w, allr, np.array([], int), 1, hier=True, log=log, X_train=X)
            offs, tau = f.offsets()
            rec = {"theta": f.theta, "offsets": offs, "tau": np.array(tau)}
    else:
        _, fold_of = folds_of(D, a)
        te = np.where(fold_of[kind] == k)[0]; tr = np.where(fold_of[kind] != k)[0]
        f, p = fit_predict(form, chip, D, L, sig, w, tr, te, a.starts, log=log)
        rec = {"pred": p, "test": te, "theta": f.theta}
    rec["z"] = f.z.numpy(); rec["seconds"] = np.array(time.time() - t0); rec["peak_rss_mb"] = np.array(peak_mb())
    d = ckpt_dir(a)
    tmp = os.path.join(d, f".{job_name(j)}.tmp.npz")
    np.savez(tmp, **rec)
    os.replace(tmp, os.path.join(d, job_name(j) + ".npz"))
    log(f"done, written ({rec['seconds']:.0f}s, peak rss {peak_mb():.0f}MB)")


def run_jobs(a, todo, D, L, sig, w):
    if a.jobs <= 1:
        X_all = None
        for j in todo:
            if j[1] in ("in", "hier") and X_all is None:
                X_all = X_of(L, np.arange(len(D)))
            run_job(a, j, D, L, sig, w, X_all)
            gc.collect()
        return
    # parallel: each worker reloads the cached sample and runs one fit (same code path, same result)
    argv = [sys.executable, "-u", os.path.abspath(__file__)] + [x for x in sys.argv[1:]]
    pending, running, failed = list(todo), {}, []
    while pending or running:
        while pending and len(running) < a.jobs:
            j = pending.pop(0)
            running[subprocess.Popen(argv + ["--worker", job_name(j)])] = j
        time.sleep(5)
        for pr in [p for p in running if p.poll() is not None]:
            j = running.pop(pr)
            if pr.returncode != 0:
                print(f"job {job_name(j)} exited {pr.returncode}", flush=True); failed.append(j)
    print(f"children peak rss {peak_mb(resource.RUSAGE_CHILDREN):.0f}MB", flush=True)
    if failed:
        raise RuntimeError(f"failed jobs: {[job_name(j) for j in failed]}")


def assemble(a, D, fams):
    res = {"tag": a.tag, "n_rows": len(D), "n_families": len(fams), "forms": {},
           "excluded": {"/".join(k): v for k, v in EXCLUDED.items()},
           "audit_excluded": {"/".join(k): str(v) for k, v in AUDIT_EXCLUDED.items()}}
    chip = launch.Chip()
    for form in a.forms.split(","):
        R = {}
        for f in glob.glob(os.path.join(ckpt_dir(a), f"{form}-*.npz")):
            r = np.load(f)
            R[os.path.basename(f)[len(form) + 1:-4]] = {k: r[k] for k in r.files}
        out = pd.DataFrame(index=D.index)
        p = np.full(len(D), np.nan); p[R["in-0"]["test"]] = R["in-0"]["pred"]; out["in"] = p
        for split in ("S1", "S2"):
            pr = np.full(len(D), np.nan)
            for k in range(a.folds):
                if f"{split}-{k}" in R:
                    pr[R[f"{split}-{k}"]["test"]] = R[f"{split}-{k}"]["pred"]
            out[split] = pr
        offs, tau = R["hier-0"]["offsets"], float(R["hier-0"]["tau"])
        theta = R["in-0"]["theta"]
        fam_codes = pd.factorize(D["family"].to_numpy())[1]
        err = {k: np.abs(out[k].to_numpy() / D["t"].to_numpy() - 1) for k in ("in", "S1", "S2")}
        err["bias_in"] = np.log(out["in"].to_numpy() / D["t"].to_numpy())   # signed: + = over-predicts
        tab = D.assign(**{k: v for k, v in err.items()}, floor=0.674 * D["sigma"]).groupby(["group", "family"]).agg(
            n=("t", "size"), floor=("floor", "median"), measured=("sigma_measured", "mean"),
            **{k: (k, "median") for k in ("in", "S1", "S2", "bias_in")})
        tab["offset"] = pd.Series(offs, index=fam_codes).reindex(tab.index.get_level_values(1)).to_numpy()
        m = LaunchModel(form, chip)
        at_bound = [n for n, v, lo, hi in zip(launch.NAMES, theta, m.lo, m.hi) if v <= lo + 1e-3 or v >= hi - 1e-3]
        res["forms"][form] = {
            "at_bound": at_bound,
            "theta": dict(zip(launch.NAMES, np.round(theta, 4).tolist())),
            "theta_sd": dict(zip(launch.NAMES, np.round(R["in-0"]["laplace_sd"], 4).tolist())),
            "tau": tau, "per_family": tab.reset_index().round(4).to_dict(orient="records"),
            "per_group": D.assign(**err).groupby("group")[["in", "S1", "S2"]].median().round(4).to_dict(orient="index"),
        }
        pd.set_option("display.width", 220); pd.set_option("display.max_rows", 500)
        print(f"\n=== form {form}  tau={tau:.3f}")
        print(tab.round(3).to_string())
        print("per group:", res["forms"][form]["per_group"])
        print("coefficients at a physical bound (structure missing):", at_bound or "none")
        print("theta:", {k: float(f"{np.exp(v):.4g}") for k, v in res["forms"][form]["theta"].items()})
    return res


def write_status(a, **kw):
    pth = os.path.join(HERE, "results", f"{a.tag}.status.json")
    st = json.load(open(pth)) if os.path.exists(pth) else {}
    st.update(kw, peak_rss_mb=round(peak_mb(), 1), pid=os.getpid(), time=time.strftime("%Y-%m-%d %H:%M:%S"))
    with open(pth + ".tmp", "w") as f:
        json.dump(st, f, indent=1)
    os.replace(pth + ".tmp", pth)


def main():
    a = parse_args()
    load_inits(a)
    t0 = time.time()
    d = ckpt_dir(a)
    os.makedirs(d, exist_ok=True)
    cache = os.path.join(d, "sample.pkl")
    if a.worker:   # one fit, on the sample the parent cached
        D, L, sig, w = pd.read_pickle(cache)
        j = a.worker.split("-"); run_job(a, (j[0], j[1], int(j[2])), D, L, sig, w)
        return
    if not a.worker:
        write_status(a, state="running", argv=sys.argv, started=time.strftime("%Y-%m-%d %H:%M:%S"))

        def on_signal(sig_no, _frame):
            write_status(a, state=f"killed by signal {sig_no}")
            sys.exit(128 + sig_no)
        for s_ in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
            signal.signal(s_, on_signal)
    try:
        D, L, sig, w = load_sample(a)
        print(f"sample: rows={len(D)} launches={len(L)} ({time.time() - t0:.0f}s, rss {peak_mb():.0f}MB)", flush=True)
        fp = fingerprint(a, D, L)
        man = os.path.join(d, "manifest.json")
        if os.path.exists(man) and json.load(open(man))["fingerprint"] != fp:
            raise SystemExit(f"{d} holds fits of a different sample/arguments; move it away to start over")
        json.dump({"fingerprint": fp, "argv": sys.argv}, open(man, "w"), indent=1)
        pd.to_pickle((D, L, sig, w), cache)
        fams, _ = folds_of(D, a)
        jobs = job_list(a, D)
        done = [j for j in jobs if os.path.exists(os.path.join(d, job_name(j) + ".npz"))]
        todo = [j for j in jobs if j not in done]
        print(f"fits: {len(jobs)} total, {len(done)} already on disk (skipped), {len(todo)} to run, jobs={a.jobs}",
              flush=True)
        run_jobs(a, todo, D, L, sig, w)
        del L
        gc.collect()
        res = assemble(a, D, fams)
        os.makedirs(os.path.join(HERE, "results"), exist_ok=True)
        with open(os.path.join(HERE, "results", f"breadth-{a.sku}-{a.tag}.json"), "w") as f:
            json.dump(res, f, indent=1, sort_keys=True, default=float)
        print(f"{time.time()-t0:.0f}s  peak rss {peak_mb():.0f}MB (self), "
              f"{peak_mb(resource.RUSAGE_CHILDREN):.0f}MB (largest child)", flush=True)
        write_status(a, state="ok", exit=0, seconds=round(time.time() - t0),
                     children_peak_rss_mb=round(peak_mb(resource.RUSAGE_CHILDREN), 1))
    except BaseException as e:
        if not isinstance(e, SystemExit) or e.code not in (0, None):
            write_status(a, state=f"failed: {e!r}", exit=1)
        raise


if __name__ == "__main__":
    main()
