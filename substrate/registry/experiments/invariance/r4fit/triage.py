"""r4fit/triage.py: residual triage for round 4. It separates lowering errors from θ errors in the e2e dev
residuals and routes the lowering errors to their owners. It fits nothing that is kept: every θ shift it
estimates is a diagnostic, and the host fit (PREREG3 amendment 6) runs only after the precondition this
tool reports holds.

    ~/.cache/blis-invariance/venv/bin/python -I substrate/registry/experiments/invariance/r4fit/triage.py \
        [--h 0.1] [--work /tmp/hostid/fit] [--json OUT] [--md OUT]

Python is the analysis loop only (DESIGN_R4 R2, G1). Every simulated value comes from Go: `blis score`
runs the layered core in-process with parallel workers; a θ perturbation is a registry overlay
(joint.overlay_dir), so no rebuild happens per term.

What it computes (dev cells only; joint.dev_only refuses held-out models before any value is read):
  1. Sensitivity. For every scoreable (cell, metric) and every L1 term k, the log-log elasticity
     J = d log pred / d log θ_k by a central difference of half-width h in log θ (both one-sided
     differences are kept; a kink is flagged where they disagree).
  2. Regime. The time share s_k = sign_k J_k (sign +1 for a time per unit, -1 for a rate or an
     efficiency; throughput flips the sign). The composer is a max-plus over streams whose prices are
     linear in the host terms, so Σ_host s_k is, by Euler's identity for degree-1 homogeneous functions,
     the share of the metric that the critical host stream carries: the composer's critical-stream report
     read through the sensitivities. host-critical: host share >= 0.5; GPU-critical: <= 0.1; else mixed.
  3. Decomposition. The elasticities are collapsed onto seven directions (three host terms, compute,
     memory, latency/launch, communication). Each family is fitted alone (Huber, ridge prior per
     direction); the θ-consistent shift of a direction is the median over the families sensitive to it
     (at least two; with fewer the direction is not attributable to θ). What remains after that shift is
     lowering: ranked by cell set (family, source, version, metric) with its size, its regime and the
     direction in which the family departs from the consensus (the op or role hint).
  4. Contrasts that isolate host time (eager prefill vs graph decode, concurrency plateau vs knee,
     versions, host CPU clusters, the per-request host slope).
  5. Identifiability of the three host classes (condition number, correlations, VIF) over the
     host-critical rows plus the public host rows (e2e/host_rows/, when they land).
  6. The amendment-6 precondition.
"""
from __future__ import annotations

import argparse
import gzip
import hashlib
import json
import math
import os
import re
import subprocess
import sys

import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
os.environ.setdefault("R4FIT_WORK", "/tmp/hostid/fit")
import fastpath_guard  # noqa: E402
import joint as J  # noqa: E402

# vLLM (InferenceX, CI) metrics, then SGLang's static-batch metrics (nightly/weekly bench_one_batch).
SGL_METRICS = ["last_ttft_s", "latency_s", "output_throughput", "input_throughput"]
METRICS = list(J.METRICS) + SGL_METRICS
TPUT = "output_tput_per_gpu"
RATES = {TPUT, "output_throughput", "input_throughput"}   # rates: a longer time lowers them
HOST = ("t_host", "t_pyop", "t_frame")
# directions: name -> θ terms; a direction's time share is the sum of its terms' time shares
DIRECTIONS = {
    "t_host": ("t_host",),
    "t_pyop": ("t_pyop",),
    "t_frame": ("t_frame",),
    "compute": ("eps_bf16", "eps_fp8", "eps_tf32", "eps_cc", "eps_mma2", "sfu_rate"),
    "memory": ("eta_hbm", "bw_sm", "l2bw"),
    "latency": ("lat", "t_chain", "c_cta", "t_launch"),
    "comm": ("link_bw", "link_alpha", "nvls_bw", "comm_bw_sm", "pcie_bw", "pcie_alpha", "net_bw", "net_alpha"),
}
DIR_NAMES = list(DIRECTIONS)
# prior sd (log) of a θ error per direction, declared before the run (PREREG3 amendment 6 restates them):
# host terms are not tight on kernel rows (S2/floor 6 on 13 families, and the classes are not separable
# there) and get their whole band; compute, memory and latency are informed by 100+ kernel families each
# (r11a posterior sd <= 0.025 in log) and get 0.05; communication is informed by 5-8 families at S2/floor
# 22-29, so 0.2.
TAU = {"t_host": 0.5, "t_pyop": 0.5, "t_frame": 0.5, "compute": 0.05, "memory": 0.05, "latency": 0.05, "comm": 0.2}
SIGMA_MODEL = 0.05      # per-row model sd added in quadrature to the source floor (log)
HUBER_K = 0.5           # amendment 5.2's cutoff, on the log residual
SENSITIVE = 0.02        # a family is sensitive to a direction if its median |time share| >= this (r4fit E2E_REACH)
HOST_CRIT, GPU_CRIT = 0.5, 0.1
X_PRECONDITION = 0.05   # amendment 6 rule 6: no open lowering error above 5% in the host-critical rows
REGIME_METRICS = ("median_itl_ms", "median_ttft_ms")
# Diagnostic cells: run and differentiated, but not like-for-like, so never in the decomposition, the precondition
# or a fit (amendment 6 rule 4(a)); reported beside them (coordinator lead: MiniMax TP4 low-concurrency ITL).
DIAG = r"^ix-minimax-m2\.5-v0\.2[12]\.0-tp4-"


def sign_of(units):
    """A time per count (SI factor below 1) rises with the value: +1; a rate or a ratio falls: -1.
    The factor is the Go vocabulary's (joint.unit_si)."""
    return 1.0 if J.unit_si(units) < 1.0 else -1.0


# ---------------------------------------------------------------------------------------------- pure analysis
def time_shares(Jrow, signs, metric):
    """Per-term time shares of one (cell, metric) row: sign_k * J_k, flipped for throughput."""
    flip = -1.0 if metric in RATES else 1.0
    return {k: flip * signs[k] * v for k, v in Jrow.items() if signs.get(k)}


def directions_of(shares):
    return np.array([sum(shares.get(t, 0.0) for t in DIRECTIONS[d]) for d in DIR_NAMES])


def host_share(dirs):
    tot = float(np.sum(dirs))
    if tot <= 1e-9:
        return 0.0
    return float(np.clip(np.sum(dirs[:3]) / tot, 0.0, 1.0))


def regime(h):
    return "host-critical" if h >= HOST_CRIT else ("GPU-critical" if h <= GPU_CRIT else "mixed")


def huber_ridge(X, y, w, tau, k=HUBER_K, iters=50):
    """argmin Σ w_i ρ_k(y_i - X_i δ) + Σ_j δ_j² / (2 τ_j²) by IRLS; τ_j = 0 fixes δ_j at 0."""
    n, p = X.shape
    free = np.array([t > 0 for t in tau])
    d = np.zeros(p)
    if not free.any() or n == 0:
        return d
    Xf = X[:, free]
    P = np.diag(1.0 / np.square(np.asarray(tau)[free]))
    df = np.zeros(free.sum())
    for _ in range(iters):
        r = y - Xf @ df
        u = np.where(np.abs(r) <= k, 1.0, k / np.maximum(np.abs(r), 1e-12))
        W = w * u
        A = Xf.T @ (W[:, None] * Xf) + P
        new = np.linalg.solve(A, Xf.T @ (W * y))
        if np.max(np.abs(new - df)) < 1e-10:
            df = new
            break
        df = new
    d[free] = df
    return d


def huber_location(e, w, k=HUBER_K, iters=50):
    m = float(np.average(e, weights=w))
    for _ in range(iters):
        r = e - m
        u = np.where(np.abs(r) <= k, 1.0, k / np.maximum(np.abs(r), 1e-12))
        new = float(np.sum(w * u * e) / np.sum(w * u))
        if abs(new - m) < 1e-12:
            break
        m = new
    return m


def decompose(rows, tau=TAU, sensitive=SENSITIVE):
    """rows: dicts {cell, family, source, version, metric, r (log sim/meas), D (direction time shares, len 7),
    sigma (floor sd), ...}. Returns the θ-consistent shift per direction, per-family fits, the residuals
    after the θ shift, and the cell-set groups ranked as lowering suspects."""
    fams = sorted({x["family"] for x in rows})
    taus = np.array([tau[d] for d in DIR_NAMES])
    per_family, sens = {}, {}
    for f in fams:
        rs = [x for x in rows if x["family"] == f]
        X = np.array([x["D"] for x in rs])
        y = np.array([x["r"] for x in rs])
        w = np.array([1.0 / (x["sigma"] ** 2 + SIGMA_MODEL ** 2) for x in rs])
        s = np.median(np.abs(X), axis=0)
        sens[f] = s >= sensitive
        t = np.where(sens[f], taus, 0.0)      # a family fits only the directions it is sensitive to
        per_family[f] = huber_ridge(X, y, w, t)
    consensus = np.zeros(len(DIR_NAMES))
    attributable = {}
    for j, d in enumerate(DIR_NAMES):
        vals = [per_family[f][j] for f in fams if sens[f][j]]
        attributable[d] = len(vals)
        if len(vals) >= 2 and taus[j] > 0:
            v = np.array(vals)
            # median over the sensitive families; with two, the smaller common shift if they agree in sign
            consensus[j] = float(np.median(v)) if len(v) >= 3 else (
                float(np.sign(v[0]) * min(abs(v[0]), abs(v[1]))) if v[0] * v[1] > 0 else 0.0)
    for x in rows:
        x["e"] = x["r"] - float(np.dot(x["D"], consensus))
    groups = {}
    for x in rows:
        groups.setdefault((x["family"], x["source"], x["version"], x["metric"]), []).append(x)
    suspects = []
    for g, xs in groups.items():
        e = np.array([x["e"] for x in xs])
        w = np.array([1.0 / (x["sigma"] ** 2 + SIGMA_MODEL ** 2) for x in xs])
        gamma = huber_location(e, w)
        se = (1.4826 * float(np.median(np.abs(e - np.median(e)))) / math.sqrt(len(e))) if len(e) > 2 else float("nan")
        floor = float(np.median([x["sigma"] for x in xs]))
        D = np.median(np.array([x["D"] for x in xs]), axis=0)
        dev = per_family[g[0]] - consensus
        contrib = dev * D           # where the family departs from the consensus, in residual units
        j = int(np.argmax(np.abs(contrib)))
        tot = float(np.sum(D))
        suspects.append({
            "family": g[0], "source": g[1], "version": g[2], "metric": g[3], "n": len(xs),
            "size": gamma, "se": se, "floor": floor, "sum_abs": float(np.sum(np.abs(e))),
            "host_share": host_share(D), "regime": regime(host_share(D)), "theta_total": tot,
            "hint_direction": DIR_NAMES[j] if abs(contrib[j]) > 0.01 else None,
            "hint_size": float(contrib[j]),
            "significant": bool(abs(gamma) > 2 * floor and abs(gamma) > 0.02 and
                                (math.isnan(se) or abs(gamma) > 2 * se)),
            "cells": sorted({x["cell"] for x in xs}),
        })
    suspects.sort(key=lambda s: -abs(s["size"]) * s["n"])
    return {"consensus": dict(zip(DIR_NAMES, consensus.tolist())),
            "attributable": attributable,
            "per_family": {f: dict(zip(DIR_NAMES, v.tolist())) for f, v in per_family.items()},
            "sensitive": {f: [DIR_NAMES[j] for j in range(len(DIR_NAMES)) if sens[f][j]] for f in fams},
            "suspects": suspects}


def identifiability(rows3):
    """rows3: (n, 3) host time shares (t_host, t_pyop, t_frame). Column-normalised condition number,
    pairwise correlations, VIF, and the singular vectors (what combination is and is not identified)."""
    A = np.asarray(rows3, float)
    out = {"n": int(A.shape[0])}
    if A.shape[0] < 3:
        out["status"] = "fewer than 3 rows"
        return out
    nz = np.linalg.norm(A, axis=0)
    out["column_norm"] = dict(zip(HOST, nz.tolist()))
    live = nz > 1e-9
    out["live_columns"] = [h for h, l in zip(HOST, live) if l]
    B = A[:, live] / nz[live]
    s, V = np.linalg.svd(B, full_matrices=False)[1:]
    out["singular_values"] = s.tolist()
    out["condition_number"] = float(s[0] / s[-1]) if s[-1] > 0 else float("inf")
    out["weakest_combination"] = dict(zip(out["live_columns"], V[-1].tolist()))
    if B.shape[1] >= 2:
        C = np.corrcoef(B.T)
        out["corr"] = {f"{a}/{b}": float(C[i, j]) for i, a in enumerate(out["live_columns"])
                       for j, b in enumerate(out["live_columns"]) if i < j}
        vif = {}
        for i, a in enumerate(out["live_columns"]):
            others = np.delete(B, i, axis=1)
            coef, *_ = np.linalg.lstsq(np.column_stack([others, np.ones(len(B))]), B[:, i], rcond=None)
            res = B[:, i] - np.column_stack([others, np.ones(len(B))]) @ coef
            ss = np.sum((B[:, i] - B[:, i].mean()) ** 2)
            r2 = 1 - np.sum(res ** 2) / ss if ss > 0 else 1.0
            vif[a] = float(1 / max(1 - r2, 1e-12))
        out["vif"] = vif
    return out


def implied_host_shift(pairs, min_dh=0.1):
    """pairs: (e_a, h_a, e_b, h_b). A host θ error δ predicts e_a - e_b = δ (h_a - h_b); returns the implied
    δ of each pair with |h_a - h_b| >= min_dh."""
    return [(ea - eb) / (ha - hb) for ea, ha, eb, hb in pairs if abs(ha - hb) >= min_dh]


# Published base clocks (Intel ARK) of the recorded host CPUs, GHz. PREREG3 amendment 8: host θ is in cycles at
# the key's base clock; θ of record (r11a) is the Xeon 8468 key, so another key's host prices scale by f_8468 / f_key.
BASE_GHZ = {"8468": 2.1,     # ark.intel.com/.../231735 (base 2.10, max turbo 3.80)
            "8562Y+": 2.8}   # ark.intel.com/.../237558 (base 2.80, max turbo 4.10)
REF_CPU = "8468"


def cpu_key(model):
    """The amendment-8 host-CPU key of a hardware-map CPU string, or None when no base clock is tabled."""
    for k in sorted(BASE_GHZ, key=len, reverse=True):
        if model and f"Platinum {k}" in model:
            return k
    return None


def rate_sign(metric):
    """+1 for a time metric, -1 for a rate: a host price scaled by s moves log time by +h·log s and log rate by
    -h·log s (h is the Euler host share, already sign-flipped for rates by time_shares)."""
    return -1.0 if metric in RATES else 1.0


def clock_adjust(rows, cpu_of):
    """Amendment 8: the residual a row would carry with its host terms priced at its key's base clock. A row's
    log prediction moves by h * log(f_ref / f_key) (host share h, Euler), so e and r move by that much. Rows on
    one cluster with a tabled key are adjusted; others are left as they are (and stay subject to rule 6)."""
    out = []
    for x in rows:
        cl = x.get("clusters") or []
        k = cpu_key(cpu_of.get(cl[0])) if len(cl) == 1 else None
        if k and k != REF_CPU:
            d = rate_sign(x["metric"]) * x["h"] * math.log(BASE_GHZ[REF_CPU] / BASE_GHZ[k])
            x = {**x, "e": x["e"] + d, "r": x["r"] + d, "clock_key": k}
        out.append(x)
    return out


CLOCK_BAND = 0.15   # amendment 8: the clock law holds for a key if its host ratio is within ±0.15 log of f_ref/f_key


def clock_law(rows, cpu_of, band=CLOCK_BAND):
    """Amendment 8 rule 2: per (family, cluster with a tabled non-reference key), the median over its host-critical
    rows of exp(-(r - r̃_ref)/h), where r̃_ref is the median r of the family's host-critical rows on reference-key
    clusters, against the base-clock ratio f_ref/f_key. Holds if |log(median) - log(f_ref/f_key)| <= band.
    Uses the raw residual r (not the clock-adjusted one)."""
    hc = [x for x in rows if x["h"] >= HOST_CRIT and len(x.get("clusters") or []) == 1]
    out = []
    for f in sorted({x["family"] for x in hc}):
        fam = [x for x in hc if x["family"] == f]
        ref = [rate_sign(x["metric"]) * x["r"] for x in fam if cpu_key(cpu_of.get(x["clusters"][0])) == REF_CPU]
        if not ref:
            continue
        r0 = float(np.median(ref))
        for cl in sorted({x["clusters"][0] for x in fam}):
            k = cpu_key(cpu_of.get(cl))
            if not k or k == REF_CPU:
                continue
            xs = [x for x in fam if x["clusters"][0] == cl]
            ratio = float(np.median([math.exp(-(rate_sign(x["metric"]) * x["r"] - r0) / x["h"]) for x in xs]))
            law = BASE_GHZ[REF_CPU] / BASE_GHZ[k]
            out.append({"family": f, "cluster": cl, "key": k, "n": len(xs), "ratio": ratio, "law": law,
                        "holds": bool(abs(math.log(ratio / law)) <= band)})
    return out


def precondition(rows, X=X_PRECONDITION, min_total=0.7, scoped=()):
    """PREREG3 amendment 6, rules 4(b)-(c), 6 and 9, on rows that carry the residual e after the triage's
    θ-consistent shift. Rule 6: within a family, host-critical rows on a minority host-CPU cluster whose
    median e differs from the majority cluster's by more than 2σ of the source floor are excluded (and
    reported). Rule 9: (a) at least two families keep host-critical rows; (b) no (family, source, version,
    metric) set of host-critical rows has a Huber-mean e above X in |log|."""
    hc = [x for x in rows if x["h"] >= HOST_CRIT and x.get("theta_total", 1.0) >= min_total]
    excluded = []
    for f in sorted({x["family"] for x in hc}):
        by = {}
        for x in hc:
            if x["family"] == f and x.get("clusters") and len(x["clusters"]) == 1:
                by.setdefault(x["clusters"][0], []).append(x)
        if len(by) < 2:
            continue
        major = max(by, key=lambda c: len(by[c]))
        m0 = float(np.median([x["e"] for x in by[major]]))
        for c, xs in by.items():
            if c == major or (f, c) in scoped:     # amendment 8: a key that passed the clock law is a scope, not an outlier
                continue
            m1 = float(np.median([x["e"] for x in xs]))
            tol = 2 * max(x["sigma"] for x in xs)
            if abs(m1 - m0) > tol:
                excluded.append({"family": f, "cluster": c, "majority": major, "n": len(xs),
                                 "median_e": m1, "majority_median_e": m0, "tol": tol})
    drop = {(e["family"], e["cluster"]) for e in excluded}
    keep = [x for x in hc if not (x.get("clusters") and len(x["clusters"]) == 1 and (x["family"], x["clusters"][0]) in drop)]
    sets = {}
    for x in keep:
        sets.setdefault((x["family"], x["source"], x["version"], x["metric"]), []).append(x)
    table = []
    for g, xs in sorted(sets.items()):
        e = np.array([x["e"] for x in xs])
        w = np.array([1.0 / (x["sigma"] ** 2 + SIGMA_MODEL ** 2) for x in xs])
        size = huber_location(e, w)
        table.append({"family": g[0], "source": g[1], "version": g[2], "metric": g[3], "n": len(xs), "size": size,
                      "open": bool(abs(size) > X), "cells": sorted({x["cell"] for x in xs})})
    fams = sorted({x["family"] for x in keep})
    a_ok = len(fams) >= 2
    b_ok = bool(table) and not any(t["open"] for t in table)
    return {"X": X, "host_critical_rows": len(hc), "kept_rows": len(keep), "families": fams,
            "cluster_excluded": excluded, "sets": table, "a_two_families": a_ok, "b_no_open_above_X": b_ok,
            "holds": bool(a_ok and b_ok)}


def diagnose(rows, dec, theta=None):
    """Classify diagnostic rows (not like-for-like) after the gated θ-consistent shift:
      - GPU lowering: host share <= 0.1, so no host term can move the metric;
      - host: the residual is reachable through the host stream. Reported are the common host scale it needs
        (e/h), and the t_frame alone it needs (e/D_frame); a needed scale outside the band, or one the other
        host-critical family (its per-family host fit) does not share, is a count (L6) error, not θ;
      - mixed otherwise (both)."""
    hf = {f: sum(v[d] for d in HOST) for f, v in dec["per_family"].items()}
    tpyop = theta["t_pyop"].value if theta else None
    for x in rows:
        x["e"] = x["r"] - float(np.dot(x["D"], [dec["consensus"][d] for d in DIR_NAMES]))
        h, D = x["h"], x["D"]
        x["regime"] = regime(h)
        x["need_host_scale"] = float(math.exp(-x["e"] / h)) if h >= 0.05 else None   # multiply all host θ by this
        fr = float(D[DIR_NAMES.index("t_frame")])
        x["frame_share"] = fr
        x["need_t_frame_us"] = (float(tpyop * math.exp(-x["e"] / fr)) if (tpyop and fr >= 0.05 and -x["e"] / fr > -50) else None)
        x["other_family_host_fit"] = hf
        x["class"] = ("GPU lowering (host not critical)" if h <= GPU_CRIT else
                      "host stream (count or θ)" if h >= HOST_CRIT else "mixed")
    return rows


# ---------------------------------------------------------------------------------------------- Go runs
def dev_ids(cells_file):
    ids = [l.split("id:")[1].strip() for l in open(os.path.join(J.REPO, cells_file)) if l.startswith("- id:")]
    out = []
    for i in ids:
        eng = "sglang" if i.startswith("r4-sgl") else "vllm"
        if any(m in i for m in J.HELDOUT[eng]):
            continue          # refused before running: no held-out value is computed or read
        out.append(i)
    return out


def base(blis, work, ix_rows, sgl_rows, diag=DIAG):
    """Both cores at the committed θ on every dev cell: measured values, floors, scoreability."""
    cells, floors, coverage = [], {}, []
    for k, f in J.CELLS.items():
        ids = dev_ids(f)
        out = os.path.join(work, f"base-{k}.json")
        if not os.path.exists(out):
            cmd = [blis, "score", "--cells", f, "--derived", f"{J.R}/e2e/derived_settings.yaml",
                   "--server-logs", J.SERVER_LOGS, "--measured", J.CI_RAW, "--measured", ix_rows,
                   "--cores", "standard,layered", "--only", ",".join(ids)] + J.guard_args()
            if sgl_rows and os.path.exists(sgl_rows):
                cmd += ["--measured", sgl_rows]
            p = subprocess.run(cmd, cwd=J.REPO, capture_output=True, text=True)
            if p.returncode:
                raise RuntimeError(p.stderr[-3000:])
            open(out, "w").write(p.stdout)
        doc = json.load(open(out))
        assert doc["split"] == "dev"
        for s in doc["sources"]:
            floors[s["source"]] = s["floors"]
        for c in doc["cells"]:
            J.dev_only(c["id"], c["model"], c["source"])
            e = (c["err"] or {}).get("layered") or {}
            ok = any(v is not None for v in e.values())
            ue = (c.get("ungated_err") or {}).get("layered") or {}
            if not ok and diag and re.match(diag, c["id"]) and any(v is not None for v in ue.values()):
                d = J.Cell(c["id"], c["source"], c["model"], J.cell_version(c["id"]), c["measured"], k,
                           (c["sims"] or {}).get("standard") or {}, (c["sims"] or {}).get("layered") or {})
                d.diag = True
                cells.append(d)
            std = (c["err"] or {}).get("standard") or {}
            coverage.append({"id": c["id"], "source": c["source"], "model": c["model"], "layered": ok,
                             "why": None if ok else str((c.get("why") or {}).get("layered", ""))[:200],
                             "standard_err": {m: v for m, v in std.items() if v is not None}})
            if ok:
                cells.append(J.Cell(c["id"], c["source"], c["model"], J.cell_version(c["id"]), c["measured"], k,
                                    (c["sims"] or {}).get("standard") or {}, (c["sims"] or {}).get("layered") or {}))
    return cells, floors, coverage


def floor_of(floors, source, metric):
    """PREREG3 §6: F1 where it exists, else F2; the σ in log."""
    f = floors.get(source, {})
    for key in ("F1 (same commit)", "F2 (window commits)"):
        v = (f.get(key) or {}).get(metric)
        if v and v[0] is not None:
            return float(v[0]), key.split()[0]
    return 0.0, None


def jacobian(E, theta, cells, h, skip=()):
    """Central differences of log metric in log θ, every term, at the V0-equivalent point (t_frame = t_pyop
    stated explicitly, so the frames class is its own column)."""
    tp = theta["t_pyop"].value
    at = lambda n, s: {"t_frame": tp, n: theta[n].value * math.exp(s * h)} if n != "t_frame" else {"t_frame": tp * math.exp(s * h)}
    base0 = E.sims({"t_frame": tp})
    Jm, kinks = {}, []
    for n in theta:
        if n in skip:
            for c in cells:
                for m in METRICS:
                    Jm.setdefault((c.id, m), {})[n] = 0.0
            continue
        sp, sm = E.sims(at(n, +1)), E.sims(at(n, -1))
        for c in cells:
            for m in METRICS:
                b, a, z = (base0.get(c.id) or {}).get(m), (sp.get(c.id) or {}).get(m), (sm.get(c.id) or {}).get(m)
                if not (a and b and z):
                    continue
                fwd, bwd = math.log(a / b) / h, math.log(b / z) / h
                Jm.setdefault((c.id, m), {})[n] = 0.5 * (fwd + bwd)
                if abs(fwd - bwd) > 0.25 * max(abs(fwd), abs(bwd)) + 0.02:
                    kinks.append((c.id, m, n, fwd, bwd))
    return base0, Jm, kinks


# ---------------------------------------------------------------------------------------------- report helpers
def parse_cell(cid):
    m = re.match(r"(?:r4-)?(ix|ci)-(.+?)-(v\d+\.\d+\.\d+|[0-9a-f]{12})?-?(tp\S+?)-(\d+)x(\d+)-c(\d+)$", cid)
    if not m:
        g = re.match(r"r4-sgl-\w+-.+?-(tp\S+?)-(?:mtp-)?bs(\d+)-(\d+)x(\d+)$", cid)
        return {"tp": g.group(1), "isl": int(g.group(3)), "osl": int(g.group(4)), "conc": int(g.group(2))} if g else {}
    return {"tp": m.group(4), "isl": int(m.group(5)), "osl": int(m.group(6)), "conc": int(m.group(7))}


def hardware(map_path):
    if not map_path or not os.path.exists(map_path):
        return {}, {}
    d = json.load(open(map_path))
    by = {}
    for p in d["inferencex"]["cells"]["pairs"]:
        by.setdefault(p["cell"], set()).add(p["cluster"])
    clusters = {k: v.get("cpu_model") for k, v in d["inferencex"]["clusters"].items()}
    return {k: sorted(v) for k, v in by.items()}, clusters


SHORT = {"median_ttft_ms": "TTFT", "median_itl_ms": "ITL", "median_tpot_ms": "TPOT", TPUT: "tput",
         "last_ttft_s": "sglTTFT", "latency_s": "sglLat", "output_throughput": "sglOutTput", "input_throughput": "sglInTput"}


def pct(x):
    return "—" if x is None or (isinstance(x, float) and math.isnan(x)) else f"{100 * x:+.1f}%"


def contrasts(rows):
    """The host-isolating contrasts the dev data has (residual e after the θ-consistent shift)."""
    by = {}
    for x in rows:
        by.setdefault(x["cell"], {})[x["metric"]] = x
    out = {}
    # (1) TTFT (prefill-carrying) vs ITL (decode) in the same cell
    pairs = {}
    for cid, ms in by.items():
        if "median_ttft_ms" in ms and "median_itl_ms" in ms:
            a, b = ms["median_ttft_ms"], ms["median_itl_ms"]
            pairs.setdefault(a["family"], []).append((a["e"], a["h"], b["e"], b["h"]))
    out["ttft_vs_itl"] = {f: {"pairs": len(p), "dh_median": float(np.median([q[1] - q[3] for q in p])),
                              "de_median": float(np.median([q[0] - q[2] for q in p])),
                              "implied": implied_host_shift(p)} for f, p in pairs.items()}
    # (2) ITL along concurrency within a series (family, source, version, tp, isl)
    ser = {}
    for x in rows:
        if x["metric"] == "median_itl_ms" and x.get("conc"):
            ser.setdefault((x["family"], x["source"], x["version"], x.get("tp"), x.get("isl")), []).append(x)
    out["itl_concurrency"] = []
    for k, xs in sorted(ser.items(), key=lambda kv: str(kv[0])):
        if len(xs) < 2:
            continue
        xs.sort(key=lambda x: x["conc"])
        lo, hi = xs[0], xs[-1]
        out["itl_concurrency"].append({"series": "/".join(str(v) for v in k), "concs": [x["conc"] for x in xs],
                                       "h": [round(x["h"], 3) for x in xs], "e": [round(x["e"], 4) for x in xs],
                                       "r": [round(x["r"], 4) for x in xs],
                                       "implied": implied_host_shift([(lo["e"], lo["h"], hi["e"], hi["h"])])})
    # (3) the same config across engine versions
    cfg = {}
    for x in rows:
        if x.get("conc"):
            cfg.setdefault((x["family"], x.get("tp"), x.get("isl"), x["conc"], x["metric"]), []).append(x)
    out["versions"] = []
    for k, xs in sorted(cfg.items(), key=lambda kv: str(kv[0])):
        vs = {x["version"] for x in xs}
        if len(vs) >= 2:
            out["versions"].append({"config": "/".join(str(v) for v in k),
                                    "by_version": {x["version"]: [round(x["e"], 4), round(x["h"], 3)] for x in xs}})
    # (4) host CPU cluster: the same (family, metric) on different clusters
    cl = {}
    for x in rows:
        c = x.get("clusters")
        if c and len(c) == 1:
            cl.setdefault((x["family"], x["metric"]), {}).setdefault(c[0], []).append((x["e"], x["h"]))
    out["clusters"] = {f"{k[0]}/{SHORT[k[1]]}": {c: {"n": len(v), "e_median": float(np.median([a for a, _ in v])),
                                                     "h_median": float(np.median([b for _, b in v]))}
                                                 for c, v in d.items()} for k, d in cl.items() if len(d) >= 2}
    return out


def host_row_price(counts, t_host, t_pyop, t_frame):
    """An eager step's host time (ms) from its L6 counts, in waves.go's form (hostOps + (1 - Graph) t_host
    with Graph 0): launches t_host + (ops + views) t_pyop + frames t_frame. A diagnostic band check of the
    public host rows; it scores no cell (cells are scored by blis)."""
    return (counts["launches"] * t_host + (counts["ops"] + counts["views"]) * t_pyop + counts["frames"] * t_frame) / 1e3


def host_rows_check(doc, t_host, t_pyop, t_frame=None):
    """Price each usable public host row at θ (t_frame None = V0, tied to t_pyop) and report what separates
    a price error from a count error:
      - err: log(pred/meas) at θ;
      - need_t_frame: the t_frame that closes the row with t_host and t_pyop held (a frames price);
      - pairs of rows with equal frames (same model and code, different batch) give a frames-free contrast:
        Δmeas against Δpred = Δlaunches t_host + Δ(ops+views) t_pyop. It tests t_host/t_pyop alone, so a
        frames-priced over-prediction that survives a matching contrast is in the frames class.
      - rows with a clock give ms x GHz (cycles), the 1/clock law."""
    tf = t_pyop if t_frame is None else t_frame
    rows, out = [r for r in doc["rows"] if r.get("usable")], {"rows": [], "frames_free": [], "cycles": []}
    for r in rows:
        m = r["measured"]
        meas = m.get("step_ms") or m.get("span_ms") or m.get("prefill_ms_median_of_20")
        c = r["counts"]
        pred = host_row_price(c, t_host, t_pyop, tf)
        rest = host_row_price({**c, "frames": 0}, t_host, t_pyop, 0.0)
        out["rows"].append({"id": r["id"], "cpu": r.get("host_cpu"), "clock_ghz": r.get("host_clock_ghz"),
                            "meas_ms": meas, "pred_ms": pred, "err": math.log(pred / meas),
                            "frame_share": c["frames"] * tf / 1e3 / pred,
                            "need_t_frame": (meas - rest) * 1e3 / c["frames"] if c["frames"] else None,
                            "launch_error": (r.get("launch_check") or {}).get("error")})
        if r.get("host_clock_ghz"):
            out["cycles"].append({"id": r["id"], "ghz": r["host_clock_ghz"], "mcycles": meas * r["host_clock_ghz"]})
    for i, a in enumerate(rows):
        for b in rows[i + 1:]:
            if (a["model"], a.get("host_cpu"), a["counts"]["frames"]) != (b["model"], b.get("host_cpu"), b["counts"]["frames"]):
                continue
            if a.get("host_clock_ghz") or b.get("host_clock_ghz"):
                continue
            ma, mb = (x["measured"].get("step_ms") for x in (a, b))
            if not (ma and mb):
                continue
            dp = host_row_price(b["counts"], t_host, t_pyop, 0.0) - host_row_price(a["counts"], t_host, t_pyop, 0.0)
            out["frames_free"].append({"pair": [a["id"], b["id"]], "d_meas_ms": mb - ma, "d_pred_ms": dp,
                                       "ratio": (mb - ma) / dp if dp else None})
    return out


def summarize(path):
    res = json.load(open(path))
    rows = res["rows_detail"]
    for x in rows:
        x["D"] = np.array(x["D"])
    dec = res["decomposition"]
    P = print
    P(f"cells {res['cells']}, rows {res['rows']}, h {res['h']}, V0 tie {res['v0_tie_max_abs_log']:.1e}, kinks {len(res['kinks'])}")
    P("\n## consensus (θ-consistent shift, log) / families attributable")
    for d in DIR_NAMES:
        P(f"| {d} | {dec['consensus'][d]:+.3f} | {dec['attributable'][d]} |")
    P("\n## per-family direction fits")
    for f, v in dec["per_family"].items():
        P(f"| {f} | " + " | ".join(f"{v[d]:+.3f}" for d in DIR_NAMES) + f" | sens: {','.join(dec['sensitive'][f])}")
    P("\n## regimes per family/metric (median host share; count by regime)")
    reg = {}
    for x in rows:
        reg.setdefault((x["family"], x["source"], SHORT[x["metric"]]), []).append(x)
    for k, xs in sorted(reg.items()):
        hs = [x["h"] for x in xs]
        cnt = {r: sum(1 for x in xs if regime(x["h"]) == r) for r in ("host-critical", "mixed", "GPU-critical")}
        P(f"| {' / '.join(k)} | {len(xs)} | {np.median(hs):.3f} | {max(hs):.3f} | {cnt['host-critical']} | {cnt['mixed']} | {cnt['GPU-critical']} | {np.median([x['theta_total'] for x in xs]):.2f} | {pct(float(np.median([x['r'] for x in xs])))} |")
    P("\n## direction time shares, median per family/metric")
    for k, xs in sorted(reg.items()):
        D = np.median(np.array([x["D"] for x in xs]), axis=0)
        P(f"| {' / '.join(k)} | " + " | ".join(f"{v:.3f}" for v in D) + " |")
    P("\n## suspects (ranked by |size| x n)")
    for s in dec["suspects"][:40]:
        P(f"| {s['family']} | {s['source']} | {s['version']} | {SHORT[s['metric']]} | {s['n']} | {pct(s['size'])} | {pct(s['se'])} | {s['regime']} ({s['host_share']:.2f}) | {s['hint_direction']} ({pct(s['hint_size'])}) | {'yes' if s['significant'] else 'no'} |")
    c = contrasts(rows)
    P("\n## contrast TTFT vs ITL")
    for f, v in c["ttft_vs_itl"].items():
        imp = v["implied"]
        P(f"| {f} | {v['pairs']} | {v['dh_median']:+.3f} | {pct(v['de_median'])} | {len(imp)} | {('%+.2f' % np.median(imp)) if imp else '—'} |")
    P("\n## contrast ITL along concurrency")
    for v in c["itl_concurrency"]:
        P(f"| {v['series']} | {v['concs']} | {v['h']} | {[pct(e) for e in v['e']]} | {['%+.2f' % i for i in v['implied']]} |")
    P("\n## contrast versions")
    for v in c["versions"]:
        P(f"| {v['config']} | " + "; ".join(f"{k}: {pct(e)} (h {h})" for k, (e, h) in sorted(v["by_version"].items())) + " |")
    P("\n## contrast clusters")
    for k, v in c["clusters"].items():
        P(f"| {k} | " + "; ".join(f"{cc}: n {d['n']} e {pct(d['e_median'])} h {d['h_median']:.2f}" for cc, d in v.items()) + " |")
    P("\n## diagnostic rows (not like-for-like; not in the decomposition)")
    for x in res.get("diag_rows", []):
        D = x["D"]
        P(f"| {x['cell']} | {SHORT[x['metric']]} | {pct(x['r'])} | {pct(x['e'])} | {x['h']:.2f} | {x['class']} | "
          f"host {D[0]:.3f}/{D[1]:.3f}/{D[2]:.3f} gpu {D[3]:.3f}/{D[4]:.3f}/{D[5]:.3f}/{D[6]:.3f} | "
          f"scale {x['need_host_scale'] if x['need_host_scale'] is None else round(x['need_host_scale'], 3)} | "
          f"t_frame {x['need_t_frame_us'] if x['need_t_frame_us'] is None else round(x['need_t_frame_us'], 3)} |")
    P("\n## identifiability")
    P(json.dumps(res["identifiability"], indent=1))
    P("\n## precondition")
    pc = res["precondition"]
    P(json.dumps({k: v for k, v in pc.items() if k != "sets"}, indent=1))
    for t in pc["sets"]:
        P(f"| {t['family']} | {t['source']} | {t['version']} | {SHORT[t['metric']]} | {t['n']} | {pct(t['size'])} | {'OPEN' if t['open'] else 'ok'} |")
    P("\n## coverage")
    cov = {}
    for x in res["coverage"]:
        cov.setdefault((x["source"], x["model"], x["layered"], (x["why"] or "")[:110]), 0)
        cov[(x["source"], x["model"], x["layered"], (x["why"] or "")[:110])] += 1
    for k, n in sorted(cov.items()):
        P(f"| {k[0]} | {k[1]} | {n} | {'scoreable' if k[2] else k[3]} |")


def main():
    if len(sys.argv) == 3 and sys.argv[1] == "--summarize":
        return summarize(sys.argv[2])
    ap = argparse.ArgumentParser()
    ap.add_argument("--h", type=float, default=0.1)
    ap.add_argument("--json", default=os.path.join(J.INV, "r4fit", "results", "triage-r4.json.gz"))
    ap.add_argument("--sgl-rows", default="/tmp/w5/sgl-rows.json")
    ap.add_argument("--hardware-map", default=os.path.join(J.INV, "e2e", "hardware_map.json"))
    ap.add_argument("--ldflags", default="", help="go -ldflags for an experiment build (e.g. the MarlinStripes switch)")
    ap.add_argument("--no-build", action="store_true", help="reuse WORK/blis (keeps the sims memo valid across a docs-only commit)")
    ap.add_argument("--skip-terms", default="", help="terms not differentiated (their J is 0: no row reaches them)")
    a = ap.parse_args()
    log = lambda *x: print(*x, file=sys.stderr, flush=True)
    work = J.WORK
    os.makedirs(work, exist_ok=True)
    blis = os.path.join(work, "blis")
    if not (a.no_build and os.path.exists(blis)):
        subprocess.run(["go", "build", *(["-ldflags", a.ldflags] if a.ldflags else []), "-o", blis, "."], cwd=J.REPO, check=True)
    J.GUARD_SHA = fastpath_guard.check_binary(blis, J.REPO)   # a clean build of HEAD, held by every blis score below
    theta = J.load_theta()
    ix = J.ix_rows(["gpt-oss-120b", "minimax-m2.5", "deepseek-v4-pro", "minimax-m3-mxfp8"])
    cells, floors, coverage = base(blis, work, ix, a.sgl_rows)
    log(f"scoreable layered dev cells: {len(cells)}")
    E = J.E2E(blis, theta, cells)
    v0 = E.sims({})
    skip = {t for t in a.skip_terms.split(",") if t}
    b0, Jm, kinks = jacobian(E, theta, cells, a.h, skip)
    tie = max((abs(math.log(b0[c.id][m] / v0[c.id][m])) for c in cells for m in METRICS
               if (b0.get(c.id) or {}).get(m) and (v0.get(c.id) or {}).get(m)), default=0.0)
    log(f"V0 vs t_frame=t_pyop overlay: max |log diff| {tie:.2e}; kinks {len(kinks)}")
    signs = {n: (0.0 if n == "p" else sign_of(t.units)) for n, t in theta.items()}
    hw, cpu = hardware(a.hardware_map)
    rows = []
    for c in cells:
        for m in METRICS:
            if (c.id, m) not in Jm or not c.measured.get(m) or not (v0.get(c.id) or {}).get(m):
                continue
            sh = time_shares(Jm[(c.id, m)], signs, m)
            D = directions_of(sh)
            sig, fk = floor_of(floors, c.source, m)
            rows.append({"cell": c.id, "family": c.model, "source": c.source, "version": c.version, "metric": m,
                         "r": math.log(v0[c.id][m] / c.measured[m]), "D": D, "sigma": sig, "floor_kind": fk,
                         "J": Jm[(c.id, m)], "h": host_share(D), "theta_total": float(np.sum(D)),
                         "clusters": hw.get(c.id), "diag": bool(getattr(c, "diag", False)), **parse_cell(c.id)})
    diag_rows = [x for x in rows if x["diag"]]
    rows = [x for x in rows if not x["diag"]]
    dec = decompose(rows)
    diagnose(diag_rows, dec, theta)
    res = {"h": a.h, "ldflags": a.ldflags, "skipped_terms": sorted(skip), "cells": len(cells), "rows": len(rows), "v0_tie_max_abs_log": tie,
           "kinks": [list(k) for k in kinks], "floors": floors, "coverage": coverage, "cpu": cpu,
           "decomposition": {k: v for k, v in dec.items()}, "theta": {n: t.value for n, t in theta.items()},
           "binary_sha256": hashlib.sha256(open(blis, "rb").read()).hexdigest(),
           "rows_detail": [{k: (v.tolist() if isinstance(v, np.ndarray) else v) for k, v in x.items()} for x in rows],
           "diag_rows": [{k: (v.tolist() if isinstance(v, np.ndarray) else v) for k, v in x.items()} for x in diag_rows]}
    res["identifiability"] = {
        "host_critical": identifiability([x["D"][:3] for x in rows if x["h"] >= HOST_CRIT]),
        "mixed_or_host": identifiability([x["D"][:3] for x in rows if x["h"] > GPU_CRIT]),
        "all": identifiability([x["D"][:3] for x in rows]),
        "public_host_rows": sorted(os.listdir(os.path.join(J.INV, "e2e", "host_rows")))
        if os.path.isdir(os.path.join(J.INV, "e2e", "host_rows")) else None}
    res["precondition"] = precondition(rows)                                   # amendment 6 rule 6 as written
    law = clock_law(rows, cpu)                                               # amendment 8: cycles at base clock
    res["clock_law"] = law
    res["precondition_clock"] = precondition(clock_adjust(rows, cpu), scoped={(x["family"], x["cluster"]) for x in law if x["holds"]})
    os.makedirs(os.path.dirname(a.json), exist_ok=True)
    with (gzip.GzipFile(a.json, "wb", mtime=0) if a.json.endswith(".gz") else open(a.json, "wb")) as g:
        g.write(json.dumps(res, indent=1, default=float).encode())
    log("written", a.json)


if __name__ == "__main__":
    main()
