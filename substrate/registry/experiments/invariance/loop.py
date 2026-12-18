#!/usr/bin/env python3
"""The development loop in one command: kernel refit -> FPM step scoring -> e2e diagnostic subset
[-> full e2e development], every stage skipped when its inputs are unchanged (content hashes).

    python loop.py --theta auto            # refit if lowering/data/fit code changed, then score
    python loop.py --theta breadth/results/breadth-h200_sxm-r3b.json --full

Stages and what their key hashes (sha256 of content, never mtimes):
  refit     run_breadth.py + fit_torch.py + every lower_*.py, their import closures and data files
            (lowercache.sources_digest), the audit exclusions, every AISimulate table under the sku,
            the refit arguments and the warm-start files. --theta auto only.
  step      the theta file, run_step.py's closure (compose.py and the lowerings), the FPM
            development files (MiniMax-M2.7 / vLLM 0.25.1, current + history).
  blis      `go build` of the repo; the binary's sha256 is the key the e2e stages use.
  baseline  BLIS as built on every development cell (blis sha, run_e2e.py, the dev cells file).
  hook      BLIS + step/stepmodel.py --serve (blis sha, theta, stepmodel's closure, recipes,
            catalog models, run_e2e.py, the dev cells file); DIAG first, then (--full) every cell.
            Both levels share one output directory, so the full run reuses the subset's cells.
Independent stages run concurrently (blis -> baseline beside refit -> step; step beside hook).
Large outputs go to $BLIS_INV_CACHE/loop (outside OneDrive); the refit's result JSON (small) goes to
breadth/results/ as run_breadth always wrote it; loop-summary.json/md (the tables) go to results/.

Held-out and sealed data are never opened by this script: it names only e2e/cells_dev.yaml and
run_step.py's development rows. score_dev.py reads e2e/cells_heldout.yaml for ids/keys only, to
refuse an overlap (its own guard); no held-out measured value is read.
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
import time

EXP = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, EXP)
import lowercache  # noqa: E402

REPO = lowercache.REPO
CACHE = lowercache.CACHE
LOOP = os.path.join(CACHE, "loop")
PY = sys.executable
SKU = "h200_sxm"
CELLS = os.path.join(EXP, "e2e", "cells_dev.yaml")
REFIT_ARGS = ["--per-family", "300", "--forms", "waves", "--folds", "3", "--starts", "3",
              "--init", "breadth/results/breadth-h200_sxm-r2-light.json,breadth/results/bounds-r3-warm.json,"
                        "breadth/results/breadth-h200_sxm-r3a.json"]

# The e2e diagnostic subset (declared 2026-12-18 from the round-2 development score, e2e/results/
# score-dev-r2.json, and its wall times; development cells only). Fixed: it does not follow the
# current errors, so two loop runs are always compared on the same cells.
DIAG_LOW_CONCURRENCY = [   # c <= 4, one or two per model: the step model nearly alone, little queueing
    "ix-deepseek-v4-pro-v0.21.0-tp8-8192x1024-c1",
    "ix-deepseek-v4-pro-v0.25.1-tp8-1024x1024-c4",
    "ix-gpt-oss-120b-v0.20.2-tp1-8192x1024-c4",
    "ix-gpt-oss-120b-v0.22.0-tp8-1024x1024-c4",
    "ix-kimi-k2.5-v0.22.0-tp8-8192x1024-c4",
    "ix-minimax-m2.5-v0.22.0-tp4-8192x1024-c1",
    "ix-minimax-m2.5-v0.21.0-tp4-8192x1024-c4",
    "ix-minimax-m3-mxfp8-minimax-m3-tp8ep-1024x1024-c1",
    "ix-minimax-m3-mxfp8-minimax-m3-tp4ep-8192x1024-c4",
]
DIAG_WORST = [   # largest round-2 hook |err| (max of TTFT, ITL, tput/GPU) whose hook run took <= ~140 s
    "ix-minimax-m3-mxfp8-minimax-m3-tp4ep-1024x1024-c32",
    "ix-gpt-oss-120b-v0.22.0-tp4-1024x1024-c16",
    "ci-qwen3.5-397b-a17b-fp8-899943466f2d-tp8ep-8192x1024-c128",
    "ix-gpt-oss-120b-v0.22.0-tp2-8192x1024-c32",
    "ix-minimax-m3-mxfp8-minimax-m3-tp8ep-8192x1024-c32",
    "ci-gpt-oss-120b-f8d351340508-tp4-8192x1024-c128",
    "ci-gemma-4-31b-it-fp8-dynamic-c0e35334b8c4-tp1-8192x1024-c128",   # the one gemma (Source B) cell kind
]
# Left to --full (each alone would be the subset's critical path): ix-deepseek-v4-pro-v0.21.0-tp8-
# 8192x1024-c128 (worst cell of round 2; 1617 s hook run in round 2) and ix-deepseek-v4-pro-v0.21.0-
# tp8-8192x1024-c16 (475 s on 2026-12-18, 3x the next slowest subset cell); deepseek-v4-pro stays in
# the subset through its c1 and c4 cells.
DIAG = DIAG_LOW_CONCURRENCY + DIAG_WORST
WALL_HINTS = [os.path.join(EXP, "e2e", "results", "hook-dev-r2", "summary.json")]


# ---------------------------------------------------------------- hashing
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


# ---------------------------------------------------------------- running
LOCK_PRINT = __import__("threading").Lock()


def say(msg):
    with LOCK_PRINT:
        print(f"[loop {time.strftime('%H:%M:%S')}] {msg}", flush=True)


def run(name, cmd, log, cwd=EXP, env=None):
    os.makedirs(os.path.dirname(log), exist_ok=True)
    t = time.time()
    say(f"{name}: start ({os.path.relpath(log, CACHE)})")
    with open(log, "wb") as f:
        p = subprocess.run(cmd, cwd=cwd, stdout=f, stderr=subprocess.STDOUT, env=env)
    dt = time.time() - t
    if p.returncode != 0:
        raise RuntimeError(f"{name} failed (exit {p.returncode}); see {log}")
    say(f"{name}: done in {dt:.0f}s")
    return dt


TIMES = {}
UNSTABLE = []   # stages whose inputs changed while they ran (results shown, never reused)


# ---------------------------------------------------------------- stages
def stage_refit(a):
    srcs = [os.path.join(EXP, "breadth", "run_breadth.py"), os.path.join(EXP, "fit_torch.py")] + \
        sorted(glob.glob(os.path.join(EXP, "breadth", "lower_*.py")))
    data = os.environ.get("AISIMULATE_DATA", os.path.join(
        CACHE, "aisim-src/repo/python/aisimulate/src/aisimulate_core/systems/data"))
    init = [p for p in REFIT_ARGS[REFIT_ARGS.index("--init") + 1].split(",") if p]

    def keyf():
        return digest("refit", lowercache.sources_digest(srcs), sha_tree(os.path.join(EXP, "audit"), "audit_*.json"),
                      sha_tree(os.path.join(data, SKU)), REFIT_ARGS, [sha_file(os.path.join(EXP, p)) for p in init])
    key = keyf()
    tag = "loop-" + key[:10]
    out = os.path.join(EXP, "breadth", "results", f"breadth-{SKU}-{tag}.json")
    mark = os.path.join(LOOP, "refit", tag + ".key")
    if os.path.exists(out) and os.path.exists(mark) and open(mark).read() == key:
        say(f"refit: unchanged inputs, reusing {os.path.relpath(out, EXP)}")
        TIMES["refit"] = 0.0
        return out
    TIMES["refit"] = run("refit", [PY, "-u", "breadth/run_breadth.py"] + REFIT_ARGS + ["--jobs", str(a.refit_jobs),
                                                                                   "--tag", tag],
                         os.path.join(LOOP, "logs", f"refit-{tag}.log"))
    if keyf() == key:
        os.makedirs(os.path.dirname(mark), exist_ok=True)
        open(mark, "w").write(key)
    else:
        UNSTABLE.append("refit")
        say("refit: WARNING its inputs changed while it ran; the result is used now but never reused")
    return out


def stage_step(theta):
    dev = os.path.join(CACHE, "datasets/fpm/data/MiniMaxAI--MiniMax-M2.7/h200-sxm/vllm/0.25.1")
    hist = os.path.join(CACHE, "datasets/fpm/data/history/MiniMaxAI--MiniMax-M2.7/h200-sxm/vllm/0.25.1")
    def keyf():
        return digest("step", sha_file(theta), lowercache.sources_digest([os.path.join(EXP, "step", "run_step.py")]),
                      sha_tree(dev), sha_tree(hist))
    key = keyf()
    out = os.path.join(LOOP, "step", key[:16])
    if os.path.exists(os.path.join(out, "DONE")):
        say(f"step: unchanged inputs, reusing {os.path.relpath(out, CACHE)}")
        TIMES["step"] = 0.0
    else:
        os.makedirs(out, exist_ok=True)
        TIMES["step"] = run("step", [PY, "step/run_step.py", "--theta", theta, "--out", out],
                            os.path.join(out, "run_step.log"))
        if keyf() == key:
            open(os.path.join(out, "DONE"), "w").close()
        else:
            UNSTABLE.append("step")
            say("step: WARNING its inputs changed while it ran; the result is used now but never reused")
    return out


def stage_blis(prebuilt=None):
    if prebuilt:   # --blis: a given binary; its sha256 is the key
        TIMES["blis"] = 0.0
        return os.path.abspath(prebuilt), sha_file(prebuilt)
    os.makedirs(os.path.join(LOOP, "bin"), exist_ok=True)
    tmp = os.path.join(LOOP, "bin", f".blis-{os.getpid()}")
    t = time.time()
    subprocess.run(["go", "build", "-buildvcs=false", "-o", tmp, "."], cwd=REPO, check=True)
    s = sha_file(tmp)
    dst = os.path.join(LOOP, "bin", "blis-" + s[:16])
    os.replace(tmp, dst)
    TIMES["blis"] = time.time() - t
    say(f"blis: built {os.path.relpath(dst, CACHE)} in {TIMES['blis']:.0f}s")
    return dst, s


def e2e_common_key():
    e2e = os.path.join(EXP, "e2e")
    return [sha_file(os.path.join(e2e, "run_e2e.py")), sha_file(CELLS),
            sha_file(os.path.join(e2e, "hardware_map.json")), sha_file(os.path.join(e2e, "derived_settings.yaml"))]


def summary_has(out, ids):
    p = os.path.join(out, "summary.json")
    if not os.path.exists(p):
        return False
    got = {r["id"]: r for r in json.load(open(p))["cells"]}
    return all(i in got and "error" not in got[i] for i in ids)


def stage_baseline(a, blis, bsha, ids):
    out = os.path.join(LOOP, "e2e", "baseline-" + digest("baseline", bsha, e2e_common_key())[:16])
    if summary_has(out, ids):
        say("baseline: unchanged inputs, reusing")
        TIMES["baseline"] = 0.0
        return out
    TIMES["baseline"] = run("baseline", [PY, "e2e/run_e2e.py", "--cells", CELLS, "--mode", "baseline", "--blis", blis,
                                         "--out", out, "--jobs", str(a.e2e_jobs)],
                            os.path.join(out + ".log"))
    return out


def hook_key(bsha, theta):
    step = os.path.join(EXP, "step")
    srcs = [os.path.join(step, "stepmodel.py")] + sorted(glob.glob(os.path.join(step, "recipes", "*.py")))
    cat = os.environ.get("BLIS_CATALOG", os.path.join(REPO, "substrate", "catalog"))
    return digest("hook", bsha, sha_file(theta), lowercache.sources_digest(srcs), sha_tree(os.path.join(cat, "models")),
                  e2e_common_key())


def stage_hook(a, blis, bsha, theta, ids, level, hints):
    out = os.path.join(LOOP, "e2e", "hook-" + hook_key(bsha, theta)[:16])
    if summary_has(out, ids):
        say(f"hook {level}: unchanged inputs, reusing")
        TIMES["hook " + level] = 0.0
        return out
    cmd = [PY, "e2e/run_e2e.py", "--cells", CELLS, "--mode", "hook", "--blis", blis, "--theta", theta,
           "--out", out, "--jobs", str(a.e2e_jobs), "--only", ",".join(ids), "--wall-hints"] + hints
    if a.hook_cmd:
        cmd += ["--hook-cmd", a.hook_cmd]
    TIMES["hook " + level] = run(f"hook {level}", cmd, out + f".{level}.log")
    if hook_key(bsha, theta)[:16] != os.path.basename(out)[5:]:
        # step model sources changed while the cells ran: score this run, but move it aside so no
        # later run reuses cells whose code its key does not name
        UNSTABLE.append("hook " + level)
        stale = out + ".stale-" + time.strftime("%Y%m%d%H%M%S")
        os.rename(out, stale)
        say(f"hook {level}: WARNING step-model sources changed while it ran; moved to {stale}")
        return stale
    return out


def stage_score(base, hook, level):
    out = os.path.join(hook + f".score-{level}.md")
    run(f"score {level}", [PY, "-I", "e2e/score_dev.py", "--cells", CELLS, "--baseline", base, "--hook", hook,
                           "--out", out], out + ".log")
    return os.path.splitext(out)[0] + ".json"


# ---------------------------------------------------------------- tables
def med(xs):
    xs = [x for x in xs if x is not None]
    return statistics.median(xs) if xs else None


def fmt(x, pct=True):
    return "-" if x is None else (f"{100 * x:+.1f}%" if pct == "signed" else f"{100 * x:.1f}%" if pct else f"{x}")


def table(title, head, rows):
    w = [max(len(str(r[i])) for r in [head] + rows) for i in range(len(head))]
    line = lambda r: "  ".join(str(c).ljust(w[i]) if i == 0 else str(c).rjust(w[i]) for i, c in enumerate(r))
    return "\n".join([f"== {title}", line(head)] + [line(r) for r in rows])


def kernel_table(res_path):
    r = json.load(open(res_path))["forms"]["waves"]
    fams = r["per_family"]
    rows = []
    for g in sorted({f["group"] for f in fams}) + ["pooled"]:
        fs = [f for f in fams if g in ("pooled", f["group"])]
        rows.append([g, len(fs), fmt(med([f["in"] for f in fs])), fmt(med([f["S1"] for f in fs])),
                     fmt(med([f["S2"] for f in fs])), fmt(med([f["bias_in"] for f in fs]), "signed"),
                     fmt(med([f["floor"] for f in fs]))])
    return table(f"kernel ({os.path.basename(res_path)}; per-family medians, then median over families)",
                 ["group", "families", "in", "S1", "S2", "bias(in, log)", "floor"], rows)


def step_table(out):
    import numpy as np
    import pandas as pd
    p = glob.glob(os.path.join(out, "pred-*.parquet"))[0]
    fl = pd.read_csv(glob.glob(os.path.join(out, "floor-*.csv"))[0])
    d = pd.read_parquet(p)
    col = "pred_uniform_random:async" if "pred_uniform_random:async" in d else \
        [c for c in d.columns if c.startswith("pred_uniform_random")][-1]
    fake = (d.kv_seed_regime == "fake_fallback") & (d.total_kv_read_tokens > 1_000_000)
    d = d[~fake]
    rel = d[col] / d.latency_ms - 1
    rows = []
    for k in ["decode", "prefill", "pooled"]:
        m = np.ones(len(d), bool) if k == "pooled" else (d.workload_kind == k).to_numpy()
        f = fl.floor if k == "pooled" else fl.floor[fl.workload_kind == k]
        rows.append([k, int(m.sum()), fmt(float(np.median(np.abs(rel[m])))), fmt(float(np.median(rel[m])), "signed"),
                     fmt(0.674 * float(np.median(f)) if len(f) else None)])
    return table(f"FPM step, development rows ({col[5:]}, fake giant-KV rows apart)",
                 ["workload", "rows", "median |rel err|", "bias", "floor (0.674 sigma)"], rows)


def e2e_table(score_json, ids, level):
    s = json.load(open(score_json))
    cells = [c for c in s["cells"] if c["id"] in set(ids) and c["hook"] and c["n_rows"]]
    rows = []
    for src in ("inferencex", "vllm-ci-perf"):
        fl = s["floors"].get(src, {})
        fname = "F1 same host" if src == "inferencex" else "F1 (proxy: Source A all repeats)"
        for m, mn in (("median_ttft_ms", "TTFT"), ("median_itl_ms", "ITL"), ("median_tpot_ms", "TPOT"),
                      ("output_tput_per_gpu", "tput/GPU")):
            cs = [c for c in cells if c["source"] == src and c["hook_err"][m] is not None]
            if not cs:
                continue
            sig = (fl.get(fname) or {}).get(m, [None])[0]
            rows.append([f"{src} {mn}", len(cs), fmt(med([abs(c["hook_err"][m]) for c in cs])),
                         fmt(med([c["hook_err"][m] for c in cs]), "signed"),
                         fmt(med([abs(c["baseline_err"][m]) for c in cs if c["baseline_err"][m] is not None])),
                         fmt(None if sig is None else 0.674 * sig)])
    return table(f"e2e {level} (development cells scored by hook and baseline: {len(cells)} of {len(ids)} run)",
                 ["source metric", "cells", "median |rel err|", "bias", "BLIS today", "floor (0.674 sigma)"], rows)


# ---------------------------------------------------------------- main
def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--theta", default="auto", help="'auto' (refit when its inputs changed) or a breadth result JSON")
    ap.add_argument("--full", action="store_true", help="after the diagnostic subset, every development cell")
    ap.add_argument("--no-e2e", dest="no_e2e", action="store_true", help="kernel + FPM levels only")
    ap.add_argument("--refit-jobs", dest="refit_jobs", type=int, default=3,
                    help="fit processes (no fit changes with it; 3 measured faster than 8: torch threads contend)")
    ap.add_argument("--e2e-jobs", dest="e2e_jobs", type=int, default=max(1, (os.cpu_count() or 2) // 3),
                    help="cells at once (run_e2e default; 9 measured no faster than 6 on 18 cores: same results)")
    ap.add_argument("--blis", help="a built blis binary (default: go build the repo)")
    ap.add_argument("--hook-cmd", dest="hook_cmd", help="passed to run_e2e.py (default: stepmodel.py --serve)")
    a = ap.parse_args()
    for p in [CELLS] + ([a.theta] if a.theta != "auto" else []):
        if re.search(r"heldout|sealed", p, re.I):
            raise SystemExit(f"loop.py runs development data only: {p}")
    import yaml
    dev_ids = [c["id"] for c in yaml.safe_load(open(CELLS))]
    unknown = [i for i in DIAG if i not in dev_ids]
    if unknown:
        raise SystemExit(f"DIAG names cells not in {CELLS}: {unknown}")
    t0 = time.time()
    hints = WALL_HINTS + sorted(glob.glob(os.path.join(LOOP, "e2e", "hook-*", "summary.json")))
    with cf.ThreadPoolExecutor(4) as ex:
        f_blis = ex.submit(stage_blis, a.blis) if not a.no_e2e else None
        f_base = ex.submit(lambda: stage_baseline(a, *f_blis.result(), dev_ids)) if f_blis else None
        theta = os.path.abspath(a.theta) if a.theta != "auto" else stage_refit(a)
        f_step = ex.submit(stage_step, theta)
        if f_blis:
            blis, bsha = f_blis.result()
            hook = stage_hook(a, blis, bsha, theta, DIAG, "diag", hints)
            base = f_base.result()
            sj_diag = stage_score(base, hook, "diag")
            if a.full:
                stage_hook(a, blis, bsha, theta, dev_ids, "full", hints)
                sj_full = stage_score(base, hook, "full")
        step_out = f_step.result()
    th_doc = json.load(open(theta))
    tabs = [kernel_table(theta)] if "per_family" in th_doc.get("forms", {}).get("waves", {}) else []
    tabs.append(step_table(step_out))
    if f_blis:
        tabs.append(e2e_table(sj_diag, DIAG, "diagnostic subset"))
        if a.full:
            tabs.append(e2e_table(sj_full, dev_ids, "full development"))
    wall = time.time() - t0
    stages = "  ".join(f"{k} {v:.0f}s" for k, v in TIMES.items())
    if UNSTABLE:
        stages += f"\nWARNING inputs changed during: {UNSTABLE} (another editor); rerun for a clean key"
    text = "\n\n".join(tabs) + f"\n\ntheta: {os.path.relpath(theta, EXP)}\nstage wall: {stages}  total {wall:.0f}s\n"
    print("\n" + text)
    os.makedirs(os.path.join(EXP, "results"), exist_ok=True)
    with open(os.path.join(EXP, "results", "loop-summary.md"), "w") as f:
        f.write("GENERATED by loop.py (development data only).\n\n```\n" + text + "```\n")
    json.dump({"theta": os.path.relpath(theta, EXP), "stage_wall_s": TIMES, "total_wall_s": wall,
               "step_out": step_out, "diag": DIAG, "full": a.full},
              open(os.path.join(EXP, "results", "loop-summary.json"), "w"), indent=1)


if __name__ == "__main__":
    main()
