#!/usr/bin/env python3
"""Round-3 integration pipeline: one command takes a tree to development scores.

    python loop.py                       # freeze the working tree, refit, rescore, e2e diagnostic set
    python loop.py --full --cycle        # every development cell; the cycle form refit too (reported)
    python loop.py --at <commit>         # freeze a commit (git worktree) instead of the working tree
    python loop.py --theta <result.json> # skip the refit (a theta-only change)
    python loop.py --self-test           # the held-out / sealed refusal test

Stages (each skipped when its content key is unchanged, each resumable):
  1 freeze    the working tree (git ls-files -co --exclude-standard, minus held-out/sealed files, plus the
              experiment's small result JSONs) copied to $CACHE/snap/<sha16 of every path + content>, or a
              git worktree at --at. Every later stage reads code only from there.
  2 refit     run_breadth.py for each theta-map (physical-safe, physical) x form (waves; cycle with --cycle),
              --stratify regimes, warm start r3b; fits resume from their checkpoints; the lowering cache
              (lowercache.py, keyed on source + rows) is shared by all of them. Selected theta: the waves map
              with the lower S2 median (median over families of the per-family S2 median); both reported.
  3 fpm       run_step.py and oracle.py on the selected theta (FPM development rows only).
  4 ir        --step-path ir: every e2e cell's step IR (run_e2e --step-pricer ir: init run, step/stepir.py,
              cached by stepir's key in $CACHE/loop/ir), concurrent with stage 3. Default --step-path hook: the
              step-cost server (run_e2e --step-pricer pipe) until the IR path covers every cell.
  5 e2e       BLIS today (baseline) on every dev cell; the step model on the diagnostic set (all dev cells
              with --full); score_dev.py against BLIS today and against the previous round (--prev).
  6 summary   results/loop-summary.md: K/S/E gate table (GATES.md amendment 7), deltas from the previous
              loop run, wall time per stage. History: $CACHE/loop/history.jsonl.
Independent stages run concurrently (blis build + baseline || refit; fpm || ir/e2e) under --max-procs.

Held-out and sealed data: the frozen tree has no cells_heldout.yaml; every Python stage runs with a guard
(sitecustomize audit hook, $CACHE/loop/guard) that refuses to open e2e held-out cells or any FPM cell but
MiniMax-M2.7 / vLLM 0.25.1; score_dev.py gets an empty held-out list (its id-overlap check was done when the
split was declared, PREREG2). Processes started with python -I (the hook server) are not covered by the
guard; they read no measured value. --self-test proves the refusal.
"""
from __future__ import annotations

import argparse
import concurrent.futures as cf
import glob
import hashlib
import json
import os
import re
import shutil
import statistics
import subprocess
import sys
import threading
import time

LIVE_EXP = os.path.dirname(os.path.abspath(__file__))
LIVE_REPO = os.path.abspath(os.path.join(LIVE_EXP, "..", "..", "..", ".."))
EXP_REL = os.path.relpath(LIVE_EXP, LIVE_REPO)
sys.path.insert(0, LIVE_EXP)
import lowercache  # noqa: E402

CACHE = lowercache.CACHE
LOOP = os.path.join(CACHE, "loop")
SNAP = os.path.join(CACHE, "snap")
PY = sys.executable
SKU = "h200_sxm"
MAPS = ["physical-safe", "physical"]
REFIT_ARGS = ["--per-family", "300", "--folds", "3", "--starts", "3", "--stratify", "regimes",
              "--init", "breadth/results/breadth-h200_sxm-r3b.json"]
KEEP_SNAPS = 6                              # frozen working-tree copies kept besides the current one
PREV_ROUND = "e2e/results/hook-dev-r2"      # the previous round's hook run (summary.json), in the frozen tree

# ---------------------------------------------------------------- held-out / sealed refusal
HELDOUT = [r"cells_heldout", r"(^|/)sealed(/|$)",
           r"/datasets/fpm/data/(?!MiniMaxAI--MiniMax-M2\.7/)(?!history/MiniMaxAI--MiniMax-M2\.7/)[^/]+/",
           r"/fpm/data/history/(?!MiniMaxAI--MiniMax-M2\.7/)",
           r"/fpm/data/MiniMaxAI--MiniMax-M2\.7/(?!h200-sxm/vllm/0\.25\.1(/|$))",
           r"/fpm/data/history/MiniMaxAI--MiniMax-M2\.7/(?!h200-sxm/vllm/0\.25\.1(/|$))",
           r"aisimulate-fpm-dataset"]
GUARD_SRC = '''import re, sys
_P = [re.compile(p) for p in %r]
def _guard(event, args):
    if event == "open" and args and isinstance(args[0], (str, bytes)):
        p = args[0].decode() if isinstance(args[0], bytes) else args[0]
        if any(r.search(p) for r in _P):
            raise PermissionError("loop.py guard: held-out / sealed data refused: " + p)
sys.addaudithook(_guard)
'''


def refused(path):
    return any(re.search(p, str(path)) for p in HELDOUT)


def guard_env():
    d = os.path.join(LOOP, "guard")
    os.makedirs(d, exist_ok=True)
    src = GUARD_SRC % (HELDOUT,)
    p = os.path.join(d, "sitecustomize.py")
    if not os.path.exists(p) or open(p).read() != src:
        open(p, "w").write(src)
    env = dict(os.environ)
    env["PYTHONPATH"] = d + (os.pathsep + env["PYTHONPATH"] if env.get("PYTHONPATH") else "")
    return env


def install_guard():
    exec(GUARD_SRC % (HELDOUT,), {})


def self_test():
    env = guard_env()
    fpm = os.path.join(CACHE, "datasets/fpm/data")
    bad = [os.path.join(LIVE_EXP, "e2e", "cells_heldout.yaml"),
           os.path.join(fpm, "zai-org--GLM-5.3-Flash", "x.parquet"),
           os.path.join(fpm, "deepseek-ai--DeepSeek-V4.1-Flash", "x.parquet"),
           os.path.join(fpm, "history", "zai-org--GLM-5.3-Flash", "x.parquet"),
           os.path.join(fpm, "MiniMaxAI--MiniMax-M2.7", "h200-sxm", "sglang", "0.5.20", "x.parquet")]
    good = [os.path.join(fpm, "MiniMaxAI--MiniMax-M2.7", "h200-sxm", "vllm", "0.25.1", "pure-tp4", "x.parquet"),
            os.path.join(fpm, "history", "MiniMaxAI--MiniMax-M2.7", "h200-sxm", "vllm", "0.25.1", "x"),
            os.path.join(LIVE_EXP, "e2e", "cells_dev.yaml")]
    probe = ("import sys\nfor p in sys.argv[1:]:\n    try:\n        open(p)\n        print('OPENED', p)\n"
             "    except PermissionError:\n        print('REFUSED', p)\n    except OSError:\n        print('OPENED', p)\n")
    out = subprocess.run([PY, "-c", probe] + bad + good, env=env, capture_output=True, text=True).stdout.split("\n")
    got = dict(reversed(line.split(" ", 1)) for line in out if line)
    ok = all(got.get(p) == "REFUSED" for p in bad) and all(got.get(p) == "OPENED" for p in good)
    for p in bad + good:
        print(f"{got.get(p, '?'):8s} {p}")
    snaps = [s for s in glob.glob(os.path.join(SNAP, "*")) if os.path.exists(os.path.join(s, ".complete"))]  # loop's
    leaked = [f for s in snaps for f in glob.glob(os.path.join(s, "**", "cells_heldout*"), recursive=True)]
    print("frozen trees holding a held-out file:", leaked or "none")
    print("SELF-TEST", "PASS" if ok and not leaked else "FAIL")
    return 0 if ok and not leaked else 1


# ---------------------------------------------------------------- hashing / running
def sha_file(p):
    h = hashlib.sha256()
    with open(p, "rb") as f:
        for b in iter(lambda: f.read(1 << 20), b""):
            h.update(b)
    return h.hexdigest()


def sha_tree(root, pattern="**/*"):
    h = hashlib.sha256()
    for p in sorted(glob.glob(os.path.join(root, pattern), recursive=True)):
        if os.path.isfile(p):
            h.update(os.path.relpath(p, root).encode() + b"\0" + sha_file(p).encode())
    return h.hexdigest()


def digest(*parts):
    return hashlib.sha256(json.dumps(parts, sort_keys=True, default=str).encode()).hexdigest()


_LOCK = threading.Lock()
TIMES, SPANS, NOTES = {}, {}, []


def say(msg):
    with _LOCK:
        print(f"[loop {time.strftime('%H:%M:%S')}] {msg}", flush=True)


def run(name, cmd, log, cwd, env=None, ok=(0,)):
    os.makedirs(os.path.dirname(log), exist_ok=True)
    t = time.time()
    say(f"{name}: start  (log {log})")
    with open(log, "ab") as f:
        f.write(f"\n=== {time.strftime('%F %T')} {' '.join(cmd)}\n".encode())
        f.flush()
        p = subprocess.run(cmd, cwd=cwd, stdout=f, stderr=subprocess.STDOUT, env=env or guard_env())
    dt = time.time() - t
    if p.returncode not in ok:
        raise RuntimeError(f"{name} failed (exit {p.returncode}); see {log}")
    if p.returncode:
        with _LOCK:
            NOTES.append(f"{name}: some cells failed or flagged problems (exit {p.returncode}; {log})")
    say(f"{name}: done in {dt:.0f}s")
    return dt


def timed(name):
    def deco(fn):
        def w(*a, **k):    # a stage's wall = first start -> last end of its (possibly concurrent) calls
            t = time.time()
            try:
                return fn(*a, **k)
            finally:
                with _LOCK:
                    s0, _ = SPANS.get(name, (t, t))
                    SPANS[name] = (min(s0, t), time.time())
                    TIMES[name] = SPANS[name][1] - SPANS[name][0]
        return w
    return deco


# ---------------------------------------------------------------- 1 freeze
EXTRA_GLOBS = ["breadth/results/breadth-*.json", "breadth/results/bounds-*.json", "e2e/results/*/summary.json",
               "e2e/results/*.json"]


@timed("freeze")
def freeze(at):
    """-> (repo root of the frozen tree, its id)."""
    os.makedirs(SNAP, exist_ok=True)
    extras = sorted({os.path.relpath(p, LIVE_REPO) for g in EXTRA_GLOBS for p in glob.glob(os.path.join(LIVE_EXP, g))})
    extras = [p for p in extras if not refused(p)]
    if at:
        # a commit lacks the experiment's git-ignored inputs (e.g. breadth/timing_protocols.json): taken
        # from the working tree, hashed into the id
        ign = subprocess.run(["git", "ls-files", "-oi", "--exclude-standard", "-z", "--", EXP_REL], cwd=LIVE_REPO,
                             capture_output=True, check=True).stdout.decode().split("\0")
        extras = sorted(set(extras) | {p for p in ign if p and "/results/" not in p and "__pycache__" not in p
                                       and "/ckpt-" not in p and not p.endswith((".pkl", ".log", ".pyc"))
                                       and not refused(p)})
        commit = subprocess.run(["git", "rev-parse", at], cwd=LIVE_REPO, capture_output=True, text=True,
                                check=True).stdout.strip()
        h = digest("commit", commit, [(p, sha_file(os.path.join(LIVE_REPO, p))) for p in extras])[:16]
        dst = os.path.join(SNAP, h)
        if not os.path.exists(os.path.join(dst, ".complete")):
            shutil.rmtree(dst, ignore_errors=True)
            subprocess.run(["git", "worktree", "add", "--detach", dst, commit], cwd=LIVE_REPO, check=True,
                           capture_output=True)
            for f in glob.glob(os.path.join(dst, "**", "*cells_heldout*"), recursive=True):
                os.remove(f)
            for p in extras:
                os.makedirs(os.path.dirname(os.path.join(dst, p)), exist_ok=True)
                shutil.copy2(os.path.join(LIVE_REPO, p), os.path.join(dst, p))
            open(os.path.join(dst, ".complete"), "w").write(commit)
        say(f"freeze: commit {commit[:12]} -> {dst}")
        return dst, h
    ls = subprocess.run(["git", "ls-files", "-co", "--exclude-standard", "-z"], cwd=LIVE_REPO, capture_output=True,
                        check=True).stdout.decode().split("\0")
    exp_files = set()   # the experiment dir whole (it keeps git-ignored inputs, e.g. *.json), but no results/
    for d, dirs, fs in os.walk(LIVE_EXP):
        dirs[:] = [x for x in dirs if x not in ("__pycache__", "results") and not x.startswith(("ckpt-", "."))]
        for f in fs:
            if not f.endswith((".pkl", ".log", ".sqlite", ".pyc", ".tmp")) and not f.startswith("."):
                exp_files.add(os.path.relpath(os.path.join(d, f), LIVE_REPO))
    files = sorted({p for p in set(ls) | exp_files if p and os.path.isfile(os.path.join(LIVE_REPO, p))
                    and not refused(p) and not (p.startswith(EXP_REL + "/") and "/results/" in p)} | set(extras))
    shas = [(p, sha_file(os.path.join(LIVE_REPO, p))) for p in files]
    h = digest("tree", shas)[:16]
    dst = os.path.join(SNAP, h)
    if not os.path.exists(os.path.join(dst, ".complete")):
        tmp = dst + f".tmp{os.getpid()}"
        shutil.rmtree(tmp, ignore_errors=True)
        for p, s in shas:
            q = os.path.join(tmp, p)
            os.makedirs(os.path.dirname(q), exist_ok=True)
            shutil.copy2(os.path.join(LIVE_REPO, p), q)
            if sha_file(q) != s:    # an editor wrote the file while we froze: refuse a torn snapshot
                shutil.rmtree(tmp, ignore_errors=True)
                raise SystemExit(f"freeze: {p} changed while being copied; rerun")
        json.dump(dict(shas), open(os.path.join(tmp, ".manifest.json"), "w"), indent=0)
        open(os.path.join(tmp, ".complete"), "w").write(h)
        shutil.rmtree(dst, ignore_errors=True)
        os.rename(tmp, dst)
        say(f"freeze: {len(files)} files -> {dst}")
    else:
        say(f"freeze: unchanged tree, reusing {dst}")
    os.utime(dst)
    copies = sorted((d for d in glob.glob(os.path.join(SNAP, "*")) if os.path.exists(os.path.join(d, ".manifest.json"))
                     and d != dst), key=os.path.getmtime)
    for d in copies[:-KEEP_SNAPS]:     # frozen copies are content-addressed: an old one is rebuilt if needed
        shutil.rmtree(d, ignore_errors=True)
    for d in glob.glob(os.path.join(SNAP, "*.tmp*")):
        if time.time() - os.path.getmtime(d) > 3600:
            shutil.rmtree(d, ignore_errors=True)
    return dst, h


# ---------------------------------------------------------------- 2 refit
def refit_key(X, tmap, form):
    srcs = [os.path.join(X, "breadth", "run_breadth.py"), os.path.join(X, "fit_torch.py")] + \
        sorted(glob.glob(os.path.join(X, "breadth", "lower_*.py")))
    data = os.environ.get("AISIMULATE_DATA", os.path.join(
        CACHE, "aisim-src/repo/python/aisimulate/src/aisimulate_core/systems/data"))
    init = REFIT_ARGS[REFIT_ARGS.index("--init") + 1].split(",")
    return digest("refit", lowercache.sources_digest(srcs, X), sha_tree(os.path.join(X, "audit"), "audit_*.json"),
                  sha_tree(os.path.join(data, SKU)), REFIT_ARGS, tmap, form, [sha_file(os.path.join(X, p)) for p in init])


@timed("refit")
def refit(X, tmap, form, jobs, sampled=None):
    key = refit_key(X, tmap, form)
    tag = f"lp-{form}-{tmap}-{key[:10]}"
    out = os.path.join(LOOP, "refit", tag + ".json")
    log = os.path.join(LOOP, "logs", f"refit-{tag}.log")
    if os.path.exists(out):
        say(f"refit {form}/{tmap}: unchanged inputs, reusing {out}")
        if sampled:
            sampled.set()
        return out
    stop = threading.Event()

    def watch():   # signal the other refits once this one has built (and cached) its sample
        while sampled and not stop.is_set():
            if os.path.exists(log) and "sample: rows=" in open(log, errors="replace").read():
                sampled.set()
                return
            time.sleep(2)
    threading.Thread(target=watch, daemon=True).start()
    try:
        run(f"refit {form}/{tmap}", [PY, "-u", "breadth/run_breadth.py"] + REFIT_ARGS +
            ["--forms", form, "--theta-map", tmap, "--jobs", str(jobs), "--tag", tag], log, cwd=X)
    finally:
        stop.set()
        if sampled:
            sampled.set()
    os.makedirs(os.path.dirname(out), exist_ok=True)
    shutil.copy2(os.path.join(X, "breadth", "results", f"breadth-{SKU}-{tag}.json"), out + ".tmp")
    os.replace(out + ".tmp", out)
    return out


def med(xs):
    xs = [x for x in xs if x is not None and x == x]
    return statistics.median(xs) if xs else None


def kernel_stats(path, form):
    r = json.load(open(path))["forms"][form]
    fams = r["per_family"]
    groups = {}
    for g in sorted({f["group"] for f in fams}) + ["pooled"]:
        fs = [f for f in fams if g in ("pooled", f["group"])]
        groups[g] = {"families": len(fs), **{k: med([f[k] for f in fs]) for k in ("in", "S1", "S2", "bias_in", "floor")}}
    readable = [f for f in fams if "cublas" not in f["family"]]     # cuBLAS heuristic selection: closed
    k1 = {k: med([f[k] for f in readable]) for k in ("S1", "S2")}
    k2 = sum(1 for f in fams if f["S1"] is not None and f["floor"] and f["S1"] <= 2 * f["floor"])
    return {"groups": groups, "K1": k1, "K1_n": len(readable), "K1_closed": len(fams) - len(readable),
            "K2": k2, "K2_n": len(fams), "K3": r.get("at_bound", []), "tau": r.get("tau")}


# ---------------------------------------------------------------- 3 fpm
@timed("fpm")
def fpm(X, theta, other_theta):
    dev = os.path.join(CACHE, "datasets/fpm/data/MiniMaxAI--MiniMax-M2.7/h200-sxm/vllm/0.25.1")
    hist = os.path.join(CACHE, "datasets/fpm/data/history/MiniMaxAI--MiniMax-M2.7/h200-sxm/vllm/0.25.1")
    key = digest("fpm", sha_file(theta), sha_file(other_theta),
                 lowercache.sources_digest([os.path.join(X, "step", "run_step.py"), os.path.join(X, "step", "oracle.py")], X),
                 sha_tree(dev), sha_tree(hist))
    out = os.path.join(LOOP, "fpm", key[:16])
    os.makedirs(out, exist_ok=True)
    jobs = []
    if not os.path.exists(os.path.join(out, "STEP_DONE")):
        jobs.append(("fpm run_step", [PY, "step/run_step.py", "--theta", theta, "--out", out], "STEP_DONE"))
    if not os.path.exists(os.path.join(out, "ORACLE_DONE")):
        jobs.append(("fpm oracle", [PY, "step/oracle.py", "--theta", theta, "--theta2", other_theta,
                                    "--out", os.path.join(out, "oracle")], "ORACLE_DONE"))
    if not jobs:
        say(f"fpm: unchanged inputs, reusing {out}")

    def one(j):
        log = os.path.join(out, j[2].lower() + ".log")
        try:
            run(j[0], j[1], log, cwd=X)
        except RuntimeError:
            if j[2] != "ORACLE_DONE":
                raise
            # the oracle is a diagnostic: its refusal (e.g. not yet ported to the current compose) is
            # reported, not fatal, and retried on the next run
            tail = open(log, errors="replace").read().strip().splitlines()[-1:]
            with _LOCK:
                NOTES.append(f"oracle did not run: {tail[0][:200] if tail else '?'}")
            return
        open(os.path.join(out, j[2]), "w").close()
    with cf.ThreadPoolExecutor(2) as ex:
        list(ex.map(one, jobs))
    return out


def fpm_stats(out):
    import numpy as np
    import pandas as pd
    d = pd.read_parquet(glob.glob(os.path.join(out, "pred-*.parquet"))[0])
    fl = pd.read_csv(glob.glob(os.path.join(out, "floor-*.csv"))[0])
    col = "pred_uniform_random:async" if "pred_uniform_random:async" in d else \
        [c for c in d.columns if c.startswith("pred_uniform_random")][-1]
    fake = (d.kv_seed_regime == "fake_fallback") & (d.total_kv_read_tokens > 1_000_000)
    d = d[~fake].assign(rel=lambda x: x[col] / x.latency_ms - 1)
    per = {}
    for (m, k), g in d.groupby(["mode", "workload_kind"]):
        f = fl[(fl["mode"] == m) & (fl.workload_kind == k)].floor
        per[f"{m}/{k}"] = {"n": len(g), "med": float(np.median(np.abs(g.rel))), "bias": float(np.median(g.rel)),
                           "floor": 0.674 * float(np.median(f)) if len(f) else None}
    pooled = {k: {"n": int((d.workload_kind == k).sum()), "med": float(np.median(np.abs(d.rel[d.workload_kind == k]))),
                  "bias": float(np.median(d.rel[d.workload_kind == k]))} for k in ("decode", "prefill")}
    return {"variant": col[5:], "per_mode": per, "pooled": pooled}


# ---------------------------------------------------------------- 4/5 blis, ir, e2e
@timed("blis")
def build_blis(R, prebuilt):
    if prebuilt:
        return os.path.abspath(prebuilt), sha_file(prebuilt)
    os.makedirs(os.path.join(LOOP, "bin"), exist_ok=True)
    tmp = os.path.join(LOOP, "bin", f".blis-{os.getpid()}")
    subprocess.run(["go", "build", "-buildvcs=false", "-o", tmp, "."], cwd=R, check=True)
    s = sha_file(tmp)
    dst = os.path.join(LOOP, "bin", "blis-" + s[:16])
    os.replace(tmp, dst)
    say(f"blis: {dst}")
    return dst, s


def e2e_files_key(X):
    e = os.path.join(X, "e2e")
    return [sha_file(os.path.join(e, f)) for f in ("run_e2e.py", "cells_dev.yaml", "hardware_map.json",
                                                    "derived_settings.yaml")]


def done_ids(out):
    p = os.path.join(out, "summary.json")
    if not os.path.exists(p):
        return set()
    return {r["id"] for r in json.load(open(p))["cells"]
            if "error" not in r and not ((r.get("metrics") or {}).get("problems"))}


@timed("e2e baseline")
def e2e_baseline(X, blis, bsha, ids, jobs):
    out = os.path.join(LOOP, "e2e", "baseline-" + digest("baseline", bsha, e2e_files_key(X))[:16])
    if set(ids) <= done_ids(out):
        say("e2e baseline: unchanged inputs, reusing")
        return out
    run("e2e baseline", [PY, "e2e/run_e2e.py", "--cells", "e2e/cells_dev.yaml", "--mode", "baseline",
                         "--blis", blis, "--out", out, "--jobs", str(jobs)], out + ".log", cwd=X, ok=(0, 1))
    return out


def step_key(X, bsha, theta, a):
    srcs = [os.path.join(X, "step", "stepmodel.py"), os.path.join(X, "step", "stepir.py")] + \
        sorted(glob.glob(os.path.join(X, "step", "recipes", "*.py")))
    srcs = [p for p in srcs if os.path.exists(p)]
    extra = [a.step_path]
    return digest("step", bsha, sha_file(theta), lowercache.sources_digest(srcs, X),
                  sha_tree(os.path.join(X, "..", "..", "..", "catalog", "models")), e2e_files_key(X), extra)


@timed("e2e step model")
def e2e_step(X, blis, bsha, theta, ids, level, a, jobs, hints):
    key = step_key(X, bsha, theta, a)
    out = os.path.join(LOOP, "e2e", f"{a.step_path}-" + key[:16])
    if set(ids) <= done_ids(out):
        say(f"e2e {level}: unchanged inputs, reusing")
        return out
    cmd = [PY, "e2e/run_e2e.py", "--cells", "e2e/cells_dev.yaml", "--mode", "hook", "--blis", blis, "--theta", theta,
           "--out", out, "--jobs", str(jobs), "--only", ",".join(ids), "--wall-hints"] + hints
    # step IR (run_e2e --step-pricer ir: per cell, an init run, step/stepir.py lowers it, cached by
    # stepir's own key in $CACHE/loop/ir) or the step-cost server fallback (--step-pricer pipe)
    cmd += ["--step-pricer", "ir" if a.step_path == "ir" else "pipe", "--ir-dir", os.path.join(LOOP, "ir")]
    run(f"e2e {level}", cmd, out + f".{level}.log", cwd=X, ok=(0, 1))
    if not os.path.exists(os.path.join(out, "summary.json")):
        raise RuntimeError(f"e2e {level}: run_e2e wrote no summary (crashed); see {out}.{level}.log")
    return out


@timed("score")
def score(X, base, hook, name):
    empty = os.path.join(LOOP, "guard", "no-heldout.yaml")
    open(empty, "w").write("[]\n")
    out = hook + f".score-{name}.md"
    run(f"score {name}", [PY, "e2e/score_dev.py", "--cells", "e2e/cells_dev.yaml", "--heldout-cells", empty,
                          "--baseline", base, "--hook", hook, "--out", out], out + ".log", cwd=X)
    return os.path.splitext(out)[0] + ".json"


E2E_METRICS = [("median_ttft_ms", "TTFT"), ("median_itl_ms", "ITL"), ("median_tpot_ms", "TPOT"),
               ("output_tput_per_gpu", "tput/GPU")]


def e2e_stats(score_today, score_prev, ids):
    s, p = json.load(open(score_today)), json.load(open(score_prev)) if score_prev else None
    prev_cells = {c["id"]: c for c in p["cells"]} if p else {}
    ids = set(ids)
    out = {}
    for src in ("inferencex", "vllm-ci-perf"):
        fl = s["floors"].get(src, {})
        fname = "F1 same host" if src == "inferencex" else "F1 (proxy: Source A all repeats)"
        for m, mn in E2E_METRICS:
            cs = [c for c in s["cells"] if c["id"] in ids and c["source"] == src and c["hook"] and c["n_rows"]
                  and c["hook_err"][m] is not None]
            if not cs:
                continue
            prev = [prev_cells[c["id"]]["baseline_err"][m] for c in cs
                    if c["id"] in prev_cells and prev_cells[c["id"]]["baseline_err"][m] is not None]
            sig = (fl.get(fname) or {}).get(m, [None])[0]
            out[f"{src} {mn}"] = {"n": len(cs), "med": med([abs(c["hook_err"][m]) for c in cs]),
                                  "bias": med([c["hook_err"][m] for c in cs]),
                                  "today": med([abs(c["baseline_err"][m]) for c in cs if c["baseline_err"][m] is not None]),
                                  "prev_round": med([abs(x) for x in prev]), "prev_n": len(prev),
                                  "floor": None if sig is None else 0.674 * sig}
    return out


# ---------------------------------------------------------------- the diagnostic set
# Declared 2026-12-18 from the round-2 development score (e2e/results/score-dev-r2.json) and its wall
# times; development cells only. Fixed, so two loop runs compare the same cells.
DIAG_LOW_CONCURRENCY = [
    "ix-deepseek-v4-pro-v0.21.0-tp8-8192x1024-c1", "ix-deepseek-v4-pro-v0.25.1-tp8-1024x1024-c4",
    "ix-gpt-oss-120b-v0.20.2-tp1-8192x1024-c4", "ix-gpt-oss-120b-v0.22.0-tp8-1024x1024-c4",
    "ix-kimi-k2.5-v0.22.0-tp8-8192x1024-c4", "ix-minimax-m2.5-v0.22.0-tp4-8192x1024-c1",
    "ix-minimax-m2.5-v0.21.0-tp4-8192x1024-c4", "ix-minimax-m3-mxfp8-minimax-m3-tp8ep-1024x1024-c1",
    "ix-minimax-m3-mxfp8-minimax-m3-tp4ep-8192x1024-c4",
]
DIAG_WORST = [   # largest round-2 hook |err| (max of TTFT, ITL, tput/GPU) whose hook run took <= ~200 s
    "ix-minimax-m3-mxfp8-minimax-m3-tp4ep-1024x1024-c32", "ix-gpt-oss-120b-v0.22.0-tp4-1024x1024-c16",
    "ci-qwen3.5-397b-a17b-fp8-899943466f2d-tp8ep-8192x1024-c128", "ix-gpt-oss-120b-v0.22.0-tp2-8192x1024-c32",
    "ix-minimax-m3-mxfp8-minimax-m3-tp8ep-8192x1024-c32", "ci-gpt-oss-120b-f8d351340508-tp4-8192x1024-c128",
    "ci-gemma-4-31b-it-fp8-dynamic-c0e35334b8c4-tp1-8192x1024-c128",
]
# --full only (each alone would be the set's critical path): ix-deepseek-v4-pro-v0.21.0-tp8-8192x1024-c128
# (1617 s, round 2) and ix-deepseek-v4-pro-v0.21.0-tp8-8192x1024-c16 (475 s).
DIAG = DIAG_LOW_CONCURRENCY + DIAG_WORST


# ---------------------------------------------------------------- 6 summary
def pct(x, signed=False):
    return "-" if x is None else (f"{100 * x:+.1f}%" if signed else f"{100 * x:.1f}%")


def gate(ok):
    return "PASS" if ok else "FAIL"


def ids_of(st, a):
    return st.get("ids") or []


def summarize(st, prev, a):
    L = ["# Round-3 integration pipeline (loop.py), development data only", "",
         f"Tree `{st['tree']}` ({st['frozen']}); theta `{st['theta_name']}` (selected: {st['selected']}); "
         f"step path `{a.step_path}`; e2e level `{'full' if a.full else 'diagnostic set'}`.", ""]
    k = st["kernel"][st["selected"]]
    f = st.get("fpm")
    e = st.get("e2e") or {}
    L += ["## Gates (GATES.md amendment 7)", "", "| gate | target | value | verdict | delta vs previous run |",
          "|---|---|---|---|---|"]

    def dlt(path, cur):
        try:
            v = prev
            for p in path:
                v = v[p]
            return f"{100 * (cur - v):+.1f} pp" if isinstance(cur, float) else (f"{cur - v:+d}" if isinstance(cur, int) else "")
        except (KeyError, TypeError):
            return "-"
    sel = st["selected"]
    L.append(f"| K1 S1 (code-readable families, n={k['K1_n']}; {k['K1_closed']} cuBLAS closed-heuristic apart) | <= 8% | "
             f"{pct(k['K1']['S1'])} | {gate(k['K1']['S1'] <= 0.08)} | {dlt(['kernel', sel, 'K1', 'S1'], k['K1']['S1'])} |")
    L.append(f"| K1 S2 (same families) | <= 8% | {pct(k['K1']['S2'])} | {gate(k['K1']['S2'] <= 0.08)} | "
             f"{dlt(['kernel', sel, 'K1', 'S2'], k['K1']['S2'])} |")
    L.append(f"| K2 families with S1 <= 2x floor | >= 40 | {k['K2']} of {k['K2_n']} | {gate(k['K2'] >= 40)} | "
             f"{dlt(['kernel', sel, 'K2'], k['K2'])} |")
    L.append(f"| K3 coefficients at a physical bound | none | {', '.join(k['K3']) or 'none'} | {gate(not k['K3'])} | |")
    if f:
        dec = {m: v for m, v in f["per_mode"].items() if m.endswith("/decode")}
        pre = {m: v for m, v in f["per_mode"].items() if m.endswith("/prefill")}
        wd = max(dec.items(), key=lambda kv: kv[1]["med"])
        wp = max(pre.items(), key=lambda kv: kv[1]["med"])
        L.append(f"| S1 decode, every dev mode (worst {wd[0]}) | <= 5% | {pct(wd[1]['med'])} | "
                 f"{gate(all(v['med'] <= 0.05 for v in dec.values()))} | {dlt(['fpm', 'per_mode', wd[0], 'med'], wd[1]['med'])} |")
        L.append(f"| S2 prefill, every dev mode (worst {wp[0]}) | <= 8% | {pct(wp[1]['med'])} | "
                 f"{gate(all(v['med'] <= 0.08 for v in pre.values()))} | {dlt(['fpm', 'per_mode', wp[0], 'med'], wp[1]['med'])} |")
    for name, v in e.items():
        L.append(f"| E1 {name} (dev preview; the gate is on held-out cells, n={v['n']}) | <= 10% | {pct(v['med'])} | "
                 f"{gate(v['med'] <= 0.10)} (dev) | {dlt(['e2e', name, 'med'], v['med'])} |")
    L += ["", "E2: every e2e row below shows BLIS today, the previous round and the noise floor beside the step model.", ""]
    L += ["## Kernel refit: both theta-maps (median over families of per-family medians)", "",
          "| map/form | group | families | in | S1 | S2 | bias(in) | floor |", "|---|---|---|---|---|---|---|---|"]
    for mk, ks in st["kernel"].items():
        for g, v in ks["groups"].items():
            L.append(f"| {mk}{' (selected)' if mk == sel else ''} | {g} | {v['families']} | {pct(v['in'])} | {pct(v['S1'])} | "
                     f"{pct(v['S2'])} | {pct(v['bias_in'], True)} | {pct(v['floor'])} |")
    if f:
        L += ["", f"## FPM development step ({f['variant']}, fake giant-KV rows apart)", "",
              "| mode/kind | rows | median abs err | bias | floor (0.674 sigma) |", "|---|---|---|---|---|"]
        for m, v in sorted(f["per_mode"].items()):
            L.append(f"| {m} | {v['n']} | {pct(v['med'])} | {pct(v['bias'], True)} | {pct(v['floor'])} |")
    if e:
        L += ["", f"## e2e ({'all development cells' if a.full else 'diagnostic set'})", "",
              "| source metric | cells | step model | bias | BLIS today | previous round (same cells) | floor (0.674 sigma) |",
              "|---|---|---|---|---|---|---|"]
        for name, v in e.items():
            L.append(f"| {name} | {v['n']} | {pct(v['med'])} | {pct(v['bias'], True)} | {pct(v['today'])} | "
                     f"{pct(v['prev_round'])} (n={v['prev_n']}) | {pct(v['floor'])} |")
    ec = st.get("e2e_cells")
    if ec:
        L += ["", f"e2e cells: {ec['run']} of {len(ids_of(st, a))} priced (pricer {', '.join(ec['pricer']) or '-'}); "
              f"{len(ec['not_ported'])} not yet ported to the Go step IR; {len(ec['failed'])} failed."]
        for i, why in sorted(ec["not_ported"].items()):
            L.append(f"- not ported: `{i}`: {why[:240]}")
        for i, why in sorted(ec["failed"].items()):
            L.append(f"- failed: `{i}`: {why}")
    L += ["", "## Wall time per stage (s; concurrent stages overlap)", "", "| stage | wall |", "|---|---|"]
    L += [f"| {s} | {t:.0f} |" for s, t in st["times"].items()] + [f"| **total** | **{st['wall']:.0f}** |"]
    if NOTES:
        L += ["", "Notes: " + "; ".join(NOTES)]
    return "\n".join(L) + "\n"


# ---------------------------------------------------------------- main
def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--at", help="freeze this commit (git worktree) instead of the working tree")
    ap.add_argument("--tree", help="reuse this frozen tree ($CACHE/snap/<id>) instead of freezing")
    ap.add_argument("--theta", help="a breadth result JSON: skip the refit (a theta-only change)")
    ap.add_argument("--cycle", action="store_true", help="also refit the cycle form (reported; waves feeds the step model)")
    ap.add_argument("--full", action="store_true", help="every development cell (default: the diagnostic set)")
    ap.add_argument("--no-e2e", dest="no_e2e", action="store_true")
    ap.add_argument("--step-path", dest="step_path", choices=["hook", "ir"], default="hook",
                    help="hook: stepmodel.py --serve prices every step (default until the IR path is complete); "
                         "ir: step/stepir.py lowers each cell to a step IR that BLIS evaluates (--exp-step-ir)")
    ap.add_argument("--prev", default=PREV_ROUND, help="previous round's hook run (summary.json dir), frozen-tree relative")
    ap.add_argument("--blis", help="a built blis binary (default: go build the frozen tree)")
    ap.add_argument("--max-procs", dest="max_procs", type=int, default=max(4, (os.cpu_count() or 4) * 2 // 3),
                    help="cap on concurrent worker processes (fits + BLIS cells + scorers)")
    ap.add_argument("--self-test", dest="self_test", action="store_true", help="held-out / sealed refusal test")
    a = ap.parse_args()
    if a.self_test:
        return self_test()
    install_guard()
    t0 = time.time()
    for attempt in range(5):   # an editor writing mid-copy: wait and refreeze
        try:
            if a.tree:   # an existing frozen tree (e.g. to rescore one tree with another theta)
                R, tree = os.path.join(SNAP, a.tree), a.tree
                if not os.path.exists(os.path.join(R, ".complete")):
                    raise SystemExit(f"--tree {a.tree}: no complete frozen tree at {R}")
                break
            R, tree = freeze(a.at)
            break
        except SystemExit as e:
            if attempt == 4 or "changed while being copied" not in str(e):
                raise
            say(f"{e}; retrying in 20 s")
            time.sleep(20)
    X = os.path.join(R, EXP_REL)
    os.environ["PYTHONDONTWRITEBYTECODE"] = "1"
    cap = a.max_procs
    forms = ["waves"] + (["cycle"] if a.cycle else [])
    runs = [(m, f) for f in forms for m in MAPS] if not a.theta else []
    fit_jobs = max(1, min(3, (cap - (cap // 3 if not a.no_e2e else 0)) // max(1, len(runs))))
    e2e_jobs = max(1, cap // 3) if runs else max(1, cap - 2)
    hints = [os.path.join(X, PREV_ROUND, "summary.json")] + sorted(glob.glob(os.path.join(LOOP, "e2e", "*-*", "summary.json")))
    dev_ids = [c["id"] for c in __import__("yaml").safe_load(open(os.path.join(X, "e2e", "cells_dev.yaml")))]
    missing = [i for i in DIAG if i not in dev_ids]
    if missing:
        raise SystemExit(f"DIAG names cells not in cells_dev.yaml: {missing}")
    ids = dev_ids if a.full else DIAG
    st = {"tree": tree, "frozen": R, "kernel": {}, "time": time.strftime("%F %T"), "ids": ids, "step_path": a.step_path}
    with cf.ThreadPoolExecutor(8) as ex:
        f_blis = ex.submit(build_blis, R, a.blis) if not a.no_e2e else None
        f_base = ex.submit(lambda: e2e_baseline(X, *f_blis.result(), dev_ids, max(1, cap // 3))) if f_blis else None
        sampled = threading.Event()   # later refits start once the first has lowered (they then hit the cache)

        def one_refit(i_r):
            i, r = i_r
            if i:
                sampled.wait(1800)
            return refit(X, r[0], r[1], fit_jobs, sampled if i == 0 else None)
        res = dict(zip(runs, ex.map(one_refit, enumerate(runs)))) if runs else {}
        for (m, f_), p in res.items():
            st["kernel"][f"{f_}/{m}"] = kernel_stats(p, f_)
        if a.theta:
            theta = os.path.abspath(a.theta)
            form = "waves" if "waves" in json.load(open(theta))["forms"] else next(iter(json.load(open(theta))["forms"]))
            st["kernel"]["given"] = kernel_stats(theta, form)
            st["selected"], other = "given", theta
        else:
            waves = {m: res[(m, "waves")] for m in MAPS}
            best = min(MAPS, key=lambda m: st["kernel"][f"waves/{m}"]["groups"]["pooled"]["S2"])
            st["selected"], theta = f"waves/{best}", waves[best]
            other = waves[[m for m in MAPS if m != best][0]]
        st["theta_name"] = os.path.basename(theta)
        say(f"theta: {st['selected']} {theta}")
        f_fpm = ex.submit(fpm, X, theta, other)
        if f_blis:
            blis, bsha = f_blis.result()
            hook = e2e_step(X, blis, bsha, theta, ids, "full" if a.full else "diag", a, max(1, cap - 2), hints)
            base = f_base.result()
            s_today = score(X, base, hook, "today")
            prev_dir = os.path.join(X, a.prev)
            s_prev = score(X, prev_dir, hook, "prev") if os.path.exists(os.path.join(prev_dir, "summary.json")) else None
            if not s_prev:
                NOTES.append(f"no previous round at {a.prev}")
            st["e2e"] = e2e_stats(s_today, s_prev, ids)
            cells = json.load(open(os.path.join(hook, "summary.json")))["cells"]
            st["e2e_cells"] = {"run": sum(1 for r in cells if r["id"] in ids and r.get("metrics")),
                               "not_ported": {r["id"]: r["not_ported"] for r in cells if r["id"] in ids and r.get("not_ported")},
                               "failed": {r["id"]: str(r.get("error"))[:200] for r in cells if r["id"] in ids and r.get("error")},
                               "pricer": sorted({p for r in cells if r["id"] in ids for p in (r.get("step_pricer") or {}).values()})}
        st["fpm"] = fpm_stats(f_fpm.result())
        st["fpm_dir"] = f_fpm.result()
    st["wall"] = time.time() - t0
    st["times"] = dict(TIMES)
    hist = os.path.join(LOOP, "history.jsonl")
    prev = None
    if os.path.exists(hist):
        lines = [json.loads(x) for x in open(hist) if x.strip()]
        prev = next((x for x in reversed(lines) if x.get("full") == a.full and x.get("step_path", "hook") == a.step_path), None)
    st["full"] = a.full
    md = summarize(st, prev, a)
    os.makedirs(os.path.join(LOOP, "runs"), exist_ok=True)
    open(os.path.join(LOOP, "runs", time.strftime("%Y%m%d-%H%M%S") + ".md"), "w").write(md)
    os.makedirs(os.path.join(LIVE_EXP, "results"), exist_ok=True)
    open(os.path.join(LIVE_EXP, "results", "loop-summary.md"), "w").write(md)
    with open(hist, "a") as fh:
        fh.write(json.dumps(st, default=float) + "\n")
    print("\n" + md)
    return 0


if __name__ == "__main__":
    sys.exit(main())
