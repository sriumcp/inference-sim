"""r4fit/joint.py: the round-4 primary θ fit, PREREG3 amendment 5 (frozen at db5f05d04), dev data only.

Python is the fitting loop only (DESIGN_R4 R2). Every price comes from Go or from the round-3 kernel
evaluator the layered core's L3 is a port of:
  - e2e dev cells: `blis score --sims-only --cores layered --registry-overlay <θ>` (the layered core run
    in-process by Go, parallel workers); measured values and the like-for-like gate from `blis score`;
  - kernel rows: the round-3 waves evaluator over the r11a sample (breadth/run_breadth.py, launch.py), and
    the kernel table and S2 from `blis score --kernel` (sim/score/kernel.go).

Declared loss (amendment 5.2): Σ_families 1.0 · Σ_rows ŵ ρ(log pred/meas) over the kernel training split, ŵ the
round-3 row weights normalised to sum 1 per family; plus Σ_(source,family) 1.0 · Σ_metrics ¼ · mean_cells
ρ(log sim/meas) over the scoreable e2e dev cells; ρ Huber with cutoff 0.5. Only L1 θ terms are fitted; the
free set and the frozen set are chosen by the rule in FREE_RULE before any fit (maintainer guidance,
2026-12-19), and a fitted value outside its registry `plausible` band is rejected (amendment 5.4).

Held-out guard: every cell id passes `dev_only`, which refuses PREREG3 §3's held-out models on their engine
before any measured value is read. Nothing here reads a held-out file.
"""
from __future__ import annotations

import gzip
import hashlib
import json
import math
import os
import re
import subprocess
import sys
from dataclasses import dataclass, field

import numpy as np

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import fastpath_guard  # noqa: E402

HERE = os.path.dirname(os.path.abspath(__file__))
INV = os.path.dirname(HERE)
REPO = os.path.abspath(os.path.join(INV, *[".."] * 4))
LAYERED = os.path.join(REPO, "substrate", "registry", "coefficients", "layered")
WORK = os.environ.get("R4FIT_WORK", "/tmp/fit")
METRICS = ["median_ttft_ms", "median_itl_ms", "median_tpot_ms", "output_tput_per_gpu"]
HUBER = 0.5

# PREREG3 §3: held-out models per engine. vLLM sources: vllm-ci-perf, inferencex (both vLLM). SGLang sources:
# sglang-nightly, sglang-weekly. A cell of a held-out model on its engine is refused before anything is read.
HELDOUT = {"vllm": ("gemma-4-31b", "kimi-k2.5", "qwen3.5-397b"),
           "sglang": ("glm-5.2", "minimax-m2.5")}


def engine_of(source):
    return "sglang" if source.startswith("sglang") else "vllm"


def dev_only(cell_id, model, source):
    for m in HELDOUT[engine_of(source)]:
        if model.startswith(m) or m in cell_id:
            raise SystemExit(f"held-out guard: {cell_id} ({model}, {source}) is a held-out model on {engine_of(source)}")
    return True


def huber(r, k=HUBER):
    a = np.abs(r)
    return np.where(a <= k, 0.5 * r * r, k * (a - 0.5 * k))


# ---------------------------------------------------------------------------------------------- θ registry
_UNIT_SI = None


def unit_si(u):
    """The factor taking a value in registry unit u to SI. It comes from the Go vocabulary
    (`prcheck vocab`, vocab.Unit.ToSI), read once, so no unit is restated here."""
    global _UNIT_SI
    if _UNIT_SI is None:
        out = subprocess.run(["go", "run", "./substrate/tools/prcheck", "vocab"], cwd=REPO, check=True,
                             capture_output=True, text=True).stdout
        _UNIT_SI = json.loads(out)["unit_si"]
    if u not in _UNIT_SI:
        raise ValueError(f"unit {u!r} has no SI conversion in the Go vocabulary")
    return _UNIT_SI[u]


@dataclass
class Term:
    name: str
    value: float          # registry units
    units: str
    set: str              # the layered set (file stem) that holds it
    entry: dict           # the whole registry entry (identity kept by an overlay)
    band: tuple | None    # plausible [low, high], registry units

    @property
    def log_si(self):
        return math.log(self.value * unit_si(self.units))


V1_TFRAME = os.path.join(INV, "theta", "v1-tframe", "coefficients", "layered")


def load_theta(d=LAYERED, optional=V1_TFRAME):
    """The embedded layered θ (kernel-only, r11a), plus each optional term from its variant overlay with its
    value set to its V0 fallback (t_frame: frames priced at t_pyop), so the start is the kernel-only θ."""
    out = _read_sets(d)
    if optional and os.path.isdir(optional):
        for n, t in _read_sets(optional).items():
            if n not in out:
                t.value = out["t_pyop"].value if n == "t_frame" else t.value
                out[n] = t
    return out


def _read_sets(d):
    import yaml
    out = {}
    for f in sorted(os.listdir(d)):
        if not f.endswith(".yaml"):
            continue
        doc = yaml.safe_load(open(os.path.join(d, f)))
        for item in doc["coefficients"]:
            (name, e), = item.items()
            b = e.get("plausible")
            out[name] = Term(name, float(e["value"]), e["units"], doc["name"], e, tuple(b) if b else None)
    return out


def overlay_dir(theta, values):
    """A registry overlay setting each named term (registry units); keyed by content, written once."""
    import yaml
    by_set = {}
    for n, v in sorted(values.items()):
        t = theta[n]
        e = dict(t.entry); e["value"] = float(v)
        by_set.setdefault(t.set, []).append({n: e})
    blob = json.dumps(by_set, sort_keys=True, default=str).encode()
    d = os.path.join(WORK, "ov", hashlib.sha256(blob).hexdigest()[:16])
    if not os.path.isdir(d):
        os.makedirs(os.path.join(d, "coefficients", "layered"), exist_ok=True)
        for s, entries in by_set.items():
            with open(os.path.join(d, "coefficients", "layered", s + ".yaml"), "w") as f:
                yaml.safe_dump({"kind": "CoefficientSet", "name": s, "coefficients": entries}, f, sort_keys=False)
    return d


# ---------------------------------------------------------------------------------------------- e2e (Go)
R = "substrate/registry/experiments/invariance"
CELLS = {"cells_dev": f"{R}/e2e/cells_dev.yaml", "cells_r4_dev": f"{R}/e2e/cells_r4_dev.yaml"}
SERVER_LOGS = os.path.expanduser("~/.cache/blis-invariance/e2e/inferencex/serverlogs_dev")
CI_RAW = os.path.expanduser("~/.cache/blis-invariance/e2e/vllm-perf-eval/raw")


# GUARD_SHA is the commit the binary was checked to be a clean build of (blis_binary): every `blis score`
# below states it (--expect-commit) and every cell's fast-path report is held to the exemption list
# (fastpath_guard), so no fit or score is computed on a slower path, or a foreign build, unnoticed.
GUARD_SHA = None


def blis_binary():
    global GUARD_SHA
    out = os.path.join(WORK, "blis")
    subprocess.run(["go", "build", "-o", out, "."], cwd=REPO, check=True)
    GUARD_SHA = fastpath_guard.check_binary(out, REPO)
    return out


def guard_args():
    """The fast-path guard's arguments to every `blis score`: the commit the binary must be built from."""
    if GUARD_SHA is None:
        raise fastpath_guard.FastPathError("blis_binary() checks the binary before any score is run")
    return fastpath_guard.score_args(REPO, GUARD_SHA)


def ix_rows(families):
    """InferenceX dev rows {"cells": {id: rows}} from the committed round-3 dev input, the families named only."""
    out = os.path.join(WORK, "ix-rows-" + "-".join(sorted(families)) + ".json")
    if not os.path.exists(out):
        src = json.load(gzip.open(os.path.join(REPO, "sim/score/testdata/r3-dev-input.json.gz")))
        assert src["split"] == "dev", src["split"]
        cells = {}
        for c in src["cells"]:
            if c["id"].startswith("ix-") and c["model"] in families and dev_only(c["id"], c["model"], "inferencex"):
                cells[c["id"]] = c["rows"]
        json.dump({"cells": cells}, open(out, "w"))
    return out


def cell_version(cid):
    m = re.search(r"-v(\d+\.\d+\.\d+)-", cid)
    return "v" + m.group(1) if m else "ci-window"   # vLLM CI rows sit within ±300 commits of the pin


@dataclass
class Cell:
    id: str
    source: str
    model: str
    version: str
    measured: dict
    cells_file: str
    today: dict = field(default_factory=dict)
    r11a: dict = field(default_factory=dict)


def base_score(blis, families):
    """One scoring run per cells file, both cores at the committed θ: the scoreable layered dev cells (the
    like-for-like gate is Go's), their measured values, today's sims and the layered sims at r11a."""
    ids_by_file = {}
    for k, f in CELLS.items():
        ids = [l.split("id:")[1].strip() for l in open(os.path.join(REPO, f)) if l.startswith("- id:")]
        ids_by_file[k] = [i for i in ids if any(fam in i for fam in families)]
    cells, floors = [], {}
    for k, ids in ids_by_file.items():
        if not ids:
            continue
        cmd = [blis, "score", "--cells", CELLS[k], "--derived", f"{R}/e2e/derived_settings.yaml",
               "--server-logs", SERVER_LOGS, "--measured", CI_RAW, "--measured", ix_rows(families),
               "--cores", "standard,layered", "--only", ",".join(ids)] + guard_args()
        doc = json.loads(subprocess.run(cmd, cwd=REPO, capture_output=True, text=True, check=True).stdout)
        assert doc["split"] == "dev"
        for s in doc["sources"]:
            floors.setdefault(s["source"], {})[k] = s["floors"]
        for c in doc["cells"]:
            dev_only(c["id"], c["model"], c["source"])
            e = (c["err"] or {}).get("layered") or {}
            if not any(v is not None for v in e.values()):
                continue   # not scoreable on the layered core (refused, or not like-for-like)
            cells.append(Cell(c["id"], c["source"], c["model"], cell_version(c["id"]), c["measured"], k,
                              (c["sims"] or {}).get("standard") or {}, (c["sims"] or {}).get("layered") or {}))
    return cells, floors


class E2E:
    """Layered sims of the scoreable cells at a θ, memoised on disk by the overlay's content."""

    def __init__(self, blis, theta, cells, jobs=0):
        self.blis, self.theta, self.cells, self.jobs = blis, theta, cells, jobs
        self.calls = 0
        # the memo is keyed by the binary and the cells as well as θ: a rebuilt core or another cell set never
        # reads an earlier run's sims
        h = hashlib.sha256(open(blis, "rb").read())
        h.update(",".join(sorted(c.id for c in cells)).encode())
        self.key = h.hexdigest()[:12]

    def sims(self, values):
        d = overlay_dir(self.theta, values) if values else None
        memo = os.path.join(d or os.path.join(WORK, "ov", "base"), f"sims-{self.key}.json")
        if os.path.exists(memo):
            return json.load(open(memo))
        self.calls += 1
        out = {}
        for k in CELLS:
            ids = [c.id for c in self.cells if c.cells_file == k]
            if not ids:
                continue
            cmd = [self.blis, "score", "--cells", CELLS[k], "--derived", f"{R}/e2e/derived_settings.yaml",
                   "--server-logs", SERVER_LOGS, "--cores", "layered", "--baseline", "layered", "--sims-only", "--only", ",".join(ids)] + guard_args()
            if self.jobs:
                cmd += ["--jobs", str(self.jobs)]
            if d:
                cmd += ["--registry-overlay", d]
            p = subprocess.run(cmd, cwd=REPO, capture_output=True, text=True)
            if p.returncode:
                raise RuntimeError(p.stderr[-3000:])
            for x in fastpath_guard.check_sims(p.stdout, REPO, GUARD_SHA):
                if x.get("core") == "layered":
                    out[x["id"]] = (x.get("sim") or {}).get("metrics")
        os.makedirs(os.path.dirname(memo), exist_ok=True)
        json.dump(out, open(memo, "w"))
        return out


def group_of(c):
    return (c.source, c.model)


def e2e_loss(sims, cells):
    """Σ over (source, family) groups, weight 1.0, ¼ per metric, mean over the group's cells of ρ(log ratio)."""
    groups = {}
    for c in cells:
        groups.setdefault(group_of(c), []).append(c)
    L = 0.0
    for g, cs in groups.items():
        for m in METRICS:
            r = [math.log(sims[c.id][m] / c.measured[m]) for c in cs
                 if sims.get(c.id) and sims[c.id].get(m) and c.measured.get(m)]
            if r:
                L += 0.25 * float(np.mean(huber(np.array(r))))
    return L


def errors(sims, cells):
    """Per metric: the pooled median |rel err| (PREREG3 §4.2) over the cells, and the mean of the four."""
    out = {}
    for m in METRICS:
        e = [abs(sims[c.id][m] / c.measured[m] - 1) for c in cells
             if sims.get(c.id) and sims[c.id].get(m) and c.measured.get(m)]
        out[m] = float(np.median(e)) if e else None
    v = [x for x in out.values() if x is not None]
    out["mean4"] = float(np.mean(v)) if v else None
    return out


# ---------------------------------------------------------------------------------------------- kernel rows
CKPT = os.path.expanduser("~/.cache/blis-invariance/breadth/ckpt-h200_sxm-r11a-physical-safe")
R11A = os.path.join(INV, "breadth", "results", "breadth-h200_sxm-r11a-physical-safe.json")


class Kernel:
    """The kernel training split (the r11a sample) priced by the round-3 waves evaluator at a full log-SI θ."""

    def __init__(self, ckpt=CKPT):
        sys.path[:0] = [os.path.join(INV, "breadth"), INV]
        import pandas as pd
        import run_breadth as rb
        import launch
        self.rb, self.launch = rb, launch
        self.D, self.L, _, w = pd.read_pickle(os.path.join(ckpt, "sample.pkl"))
        fam = self.D["family"].to_numpy()
        self.fam_codes, self.fams = pd.factorize(fam)
        self.wn = w / np.bincount(self.fam_codes, weights=w)[self.fam_codes]    # sum 1 per family
        self.t = self.D["t"].to_numpy()
        self.names = list(launch.NAMES)
        self.model = rb.LaunchModel("waves", launch.Chip(), theta_map="")
        self.ckpt = ckpt
        self._X = {}

    def X(self, rows):
        key = (len(rows), int(rows[0]) if len(rows) else -1, int(rows.sum()))
        if key not in self._X:
            self._X[key] = self.rb.X_of(self.L, rows)
        return self._X[key]

    def pred(self, th_full, rows):
        import torch
        return self.model.predict(torch.as_tensor(np.asarray(th_full, float)), self.X(rows)).numpy()

    def r11a_full(self):
        rec = json.load(open(R11A))["forms"]["waves"]["theta"]
        return np.array([rec[n] for n in self.names])

    def s2_folds(self):
        """The r11a S2 folds: (test rows, the fold's full log θ) — the physical-safe map expanded."""
        import torch
        m = self.rb.LaunchModel("waves", self.launch.Chip(), theta_map="physical-safe")
        out = []
        k = 0
        while os.path.exists(os.path.join(self.ckpt, f"waves-S2-{k}.npz")):
            r = np.load(os.path.join(self.ckpt, f"waves-S2-{k}.npz"))
            out.append((r["test"], m.full(torch.as_tensor(r["theta"])).numpy()))
            k += 1
        return out

    def loss(self, th_full, rows=None):
        """Σ_families Σ_rows ŵ ρ(log pred/meas) over rows (default all)."""
        rows = np.arange(len(self.t)) if rows is None else rows
        r = np.log(self.pred(th_full, rows) / self.t[rows])
        return float(np.sum(self.wn[rows] * huber(r)))

    def score(self, blis, preds):
        sys.path.insert(0, os.path.join(INV, "breadth"))
        import kernel_score
        nan = np.full(len(self.t), np.nan)
        doc = kernel_score.score_input(self.D, {"in": preds.get("in", nan), "S1": nan, "S2": preds.get("S2", nan)})
        return kernel_score.score(doc, blis=blis)


# ---------------------------------------------------------------------------------------------- the fit
@dataclass
class Problem:
    """A fit of the free terms F (log space, relative to their kernel-only start)."""
    free: list
    theta: dict                    # name -> Term (registry values = the kernel-only start)
    e2e_sims: object               # callable: {name: registry value} -> {cell: metrics}
    cells: list                    # training e2e cells
    kernel_loss: object = None     # callable: full log-SI θ -> loss (None: F does not reach kernel rows)
    kernel_names: list = None
    tied: dict = field(default_factory=dict)   # name -> name it is tied to (V0: t_frame = t_pyop)
    kernel_base: object = None     # full log-SI θ the free terms overwrite (default: the registry values)
    exact_sims: object = None      # the sims scored after a fit (default e2e_sims); e2e_sims may be a surrogate

    def values(self, x):
        v = {n: self.theta[n].value * math.exp(xi) for n, xi in zip(self.free, x)}
        for a, b in self.tied.items():
            v[a] = v.get(b, self.theta[b].value)
        return v

    def full(self, v):
        th = (np.array(self.kernel_base, float) if self.kernel_base is not None
              else np.array([self.theta[n].log_si for n in self.kernel_names]))
        for n, val in v.items():
            if n in self.kernel_names:
                th[self.kernel_names.index(n)] = math.log(val * unit_si(self.theta[n].units))
        return th

    def __call__(self, x):
        v = self.values(x)
        L = e2e_loss(self.e2e_sims(v), self.cells) if self.cells else 0.0
        if self.kernel_loss is not None:
            L += self.kernel_loss(self.full(v))
        return L


def fit(p, span=2.0, maxfev=80):
    """Minimise p over log offsets in [-span, span] per term: Brent for one term, Nelder-Mead otherwise.
    With no e2e training cell and no kernel reach the terms are unidentified: the start is returned."""
    from scipy.optimize import minimize, minimize_scalar
    if not p.free:
        return np.zeros(0), p(np.zeros(0))
    if not p.cells and p.kernel_loss is None:
        return np.zeros(len(p.free)), p(np.zeros(len(p.free)))
    if len(p.free) == 1:
        r = minimize_scalar(lambda a: p(np.array([a])), bounds=(-span, span), method="bounded",
                            options={"xatol": 5e-3, "maxiter": maxfev})
        return np.array([r.x]), float(r.fun)
    r = minimize(lambda x: p(np.clip(x, -span, span)), np.zeros(len(p.free)), method="Nelder-Mead",
                 options={"xatol": 2e-3, "fatol": 1e-7, "maxfev": maxfev * len(p.free), "initial_simplex":
                          np.vstack([np.zeros(len(p.free)), 0.3 * np.eye(len(p.free))])})
    return np.clip(r.x, -span, span), float(r.fun)


def folds(cells, kind):
    """LOFO: one fold per e2e family. LOVO: one fold per (family, version), families with ≥ 2 versions."""
    out = {}
    if kind == "LOFO":
        for c in cells:
            out.setdefault(c.model, []).append(c)
    else:
        vers = {}
        for c in cells:
            vers.setdefault(c.model, set()).add(c.version)
        for c in cells:
            if len(vers[c.model]) >= 2:
                out.setdefault(f"{c.model}@{c.version}", []).append(c)
    return out


def cross_validate(make_problem, cells, kind):
    """For each fold: fit on every cell not in the fold, predict the fold. Returns the pooled held-out sims,
    each fold's fitted values, and the cells each fold trained on (for the no-leak test)."""
    pooled, fitted, trained = {}, {}, {}
    for name, test in folds(cells, kind).items():
        tid = {c.id for c in test}
        train = [c for c in cells if c.id not in tid]
        p = make_problem(train)
        x, _ = fit(p)
        v = p.values(x)
        s = (p.exact_sims or p.e2e_sims)(v)
        for c in test:
            pooled[c.id] = s.get(c.id)
        fitted[name], trained[name] = v, [c.id for c in train]
    return pooled, fitted, trained


class GridSims:
    """A one-term surrogate of E2E.sims: the layered sims on a fixed grid of log offsets of the term (the grid is
    fixed by the span, not by the fit's history, so every fold reads the same Go runs), interpolated linearly in
    log metric between nodes. Fits use it; every reported score is re-run exactly (Problem.exact_sims)."""

    def __init__(self, E, problem_values, term, start, span=2.0, nodes=13):
        self.term, self.start = term, start
        self.grid = np.linspace(-span, span, nodes)
        self.at = [E.sims(problem_values(np.array([g]))) for g in self.grid]

    def __call__(self, values):
        x = math.log(values[self.term] / self.start)
        i = int(np.clip(np.searchsorted(self.grid, x) - 1, 0, len(self.grid) - 2))
        f = (x - self.grid[i]) / (self.grid[i + 1] - self.grid[i])
        a, b = self.at[i], self.at[i + 1]
        out = {}
        for cid in a:
            if not a[cid] or not b.get(cid):
                out[cid] = None
                continue
            out[cid] = {m: math.exp((1 - f) * math.log(a[cid][m]) + f * math.log(b[cid][m]))
                        for m in METRICS if a[cid].get(m) and b[cid].get(m)}
        return out
