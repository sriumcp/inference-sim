#!/usr/bin/env python3
"""score_heldout: score the HELD-OUT cells (e2e/cells_heldout.yaml) ONCE, as PREREG2 sections 3-7 define.
Experiment-only.

    python -I e2e/score_heldout.py --baseline e2e/results/baseline-heldout-r11a \
        --hook e2e/results/hook-heldout-r11a --freeze e2e/results/freeze-heldout-r11a.json \
        --out e2e/results/score-heldout-r11a.md

It refuses to run unless the freeze record (HEAD sha, theta sha256, cells sha256, written before any
measured value is read) matches the hook run and the cells file. Measured values are read only for
held-out cells. The metric definitions, the error, the pooled statistics and the floors are
score_dev.py's (imported), so dev and held-out are scored by one implementation.

E1 (PREREG2 section 4): on held-out cells, median |err| <= 10% for each primary metric (TTFT, ITL,
output tput/GPU), separately for Source A (InferenceX) and Source B (vLLM CI); both must pass. It is
evaluated for the candidate (hook) on the cells it runs; cells it refuses (dp > 1) are reported as
not run. E2: BLIS-today (baseline) beside it on the same cells.
Source B: a same-commit pair whose values are all exactly equal is dropped as a duplicate (section 2).
Floors for held-out cells are post-hoc (section 6); Source B's own F1 comes from within-commit
re-runs of the held-out models, all H200 rows at the cells' (tp, conc, isl, osl).
"""

import argparse
import collections
import glob
import hashlib
import json
import math
import os
import statistics
import sys

import yaml

E2E = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, E2E)
import score_dev as sd  # noqa: E402
from score_dev import METRICS, API, LAT, med, pct, sigma, f, ci_key  # noqa: E402

PRIMARY = ["median_ttft_ms", "median_itl_ms", "output_tput_per_gpu"]


def sha256(p):
    return hashlib.sha256(open(p, "rb").read()).hexdigest()


def load_measured(ho, dev):
    ix_ids = {str(r) for c in ho if c["measured"]["source"] == "inferencex" for r in c["measured"]["records"]}
    dev_ids = {str(r) for c in dev if c["measured"]["source"] == "inferencex" for r in c["measured"]["records"]}
    if ix_ids & dev_ids:
        raise SystemExit(f"held-out records also dev: {sorted(ix_ids & dev_ids)[:5]}")
    ix = {}
    for fn in sorted(glob.glob(os.path.join(sd.CACHE, "inferencex/raw/history/*.json"))):
        for row in json.load(open(fn)):
            if str(row.get("id")) in ix_ids:
                ix[str(row["id"])] = {k: row["metrics"].get(v) for k, v in API.items()}
    ci_cells = [c for c in ho if c["measured"]["source"] == "vllm-ci-perf"]
    want = {}
    for c in ci_cells:
        m = c["measured"]
        want[ci_key(m["hf_model"], m["vllm_commit"], c["tp"] * c["dp"], c["concurrency"], c["isl"], c["osl"])] = \
            set(m["row_dates"])
    shapes = {k[2:] for k in want}
    ci, allrows, dups = collections.defaultdict(list), collections.defaultdict(list), []
    for hf in sorted({c["measured"]["hf_model"] for c in ci_cells}):
        fn = os.path.join(sd.CACHE, "vllm-perf-eval/raw", "perf_" + hf.replace("/", "__") + ".json")
        for row in json.load(open(fn))["rows"]:
            if row.get("model") != hf or row.get("device") != "h200":
                continue
            commit = row["image"].rsplit(":", 1)[-1].split("-")[0]
            k = ci_key(hf, commit, row["tp"], row["conc"], row["isl"], row["osl"])
            if k[2:] not in shapes:
                continue
            v = {m: float(row[a]) if row.get(a) not in (None, "") else None for m, a in API.items()}
            if any(v == x for x in allrows[k]):
                dups.append((k, row["date"]))
                continue
            allrows[k].append(v)
            if k in want and row["date"] in want[k]:
                ci[k].append(v)
    return ix, ci, allrows, dups


def ci_f1(allrows):
    """Source B F1 (post-hoc): within-commit re-runs of the held-out models."""
    d = {}
    for m, _ in METRICS:
        res, ng = [], 0
        for rows in allrows.values():
            vals = [r[m] for r in rows if r.get(m)]
            if len(vals) < 2:
                continue
            cm = statistics.median(vals)
            res += [math.log(v / cm) for v in vals]
            ng += 1
        d[m] = (sigma(res), len(res), ng)
    return d


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--cells", default=os.path.join(E2E, "cells_heldout.yaml"))
    ap.add_argument("--dev-cells", default=os.path.join(E2E, "cells_dev.yaml"))
    ap.add_argument("--baseline", required=True)
    ap.add_argument("--hook", required=True)
    ap.add_argument("--freeze", required=True, help="freeze record written before scoring")
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    fz = json.load(open(a.freeze))
    if fz["cells_sha256"] != sha256(a.cells):
        raise SystemExit("cells file changed since the freeze")
    th = sd.hook_theta(a.hook)
    if fz["theta_sha256"][:12] not in th:
        raise SystemExit(f"hook theta {th} is not the frozen theta {fz['theta_sha256'][:12]}")
    import run_e2e  # noqa: E402
    ho = run_e2e.load_cells(a.cells)
    dev = yaml.safe_load(open(a.dev_cells))
    for c in ho:
        c["_hosts"] = run_e2e.hosts_of(c)
    # ---- measured values are opened here, once.
    ix, ci, allrows, dups = load_measured(ho, dev)
    meas = {c["id"]: sd.measured_rows(c, ix, ci) for c in ho}
    base, hook = sd.load_sim(a.baseline), sd.load_sim(a.hook)
    fl = sd.floors(ho, meas)
    fl["vllm-ci-perf"]["F1 (post-hoc: within-commit re-runs)"] = ci_f1(allrows)
    fl["vllm-ci-perf"].pop("F1 (proxy: Source A all repeats)", None)

    cells = []
    for c in ho:
        rows, missing = meas[c["id"]]
        mv = {m: med([r.get(m) for r in rows]) for m, _ in METRICS}
        rec = {"id": c["id"], "source": c["measured"]["source"], "model": c["model"], "version": c["version"],
               "tp": c["tp"], "dp": c["dp"], "ep": bool(c.get("enable_expert_parallel")),
               "mtp": bool((c.get("settings") or {}).get("speculative") or (c.get("settings") or {}).get("speculative_config")),
               "n_rows": len(rows), "missing": missing, "measured": mv}
        for name, sims in (("baseline", base), ("hook", hook)):
            sr = sims.get(c["id"])
            sm = sd.sim_metrics(sr)
            rec[name] = sm
            if sm is None:
                rec[name + "_why"] = (sr or {}).get("skipped") or (sr or {}).get("error") or "not run"
            rec[name + "_err"] = {m: (sm[m] / mv[m] - 1) if sm and sm.get(m) and mv.get(m) else None
                                  for m, _ in METRICS}
        cells.append(rec)

    def pooled(rs, key, m):
        e = [r[key + "_err"][m] for r in rs if r[key + "_err"][m] is not None]
        return (med([abs(x) for x in e]), pct([abs(x) for x in e], 0.9), med(e), len(e))

    def cellfmt(p):
        return f"{f(p[0])} / {f(p[1])} / {f(p[2], 0)}"

    both = [r for r in cells if r["baseline"] and r["hook"] and r["n_rows"]]
    bonly = [r for r in cells if r["baseline"] and not r["hook"] and r["n_rows"]]
    L = [f"# Held-out score, round 3 (final; scored once)\n",
         "GENERATED by e2e/score_heldout.py. Experiment-only. PREREG2 sections 3-7.\n",
         f"- frozen: HEAD `{fz['head']}`, theta `{fz['theta']}` (sha256 `{fz['theta_sha256']}`), "
         f"cells sha256 `{fz['cells_sha256'][:16]}`, frozen at {fz['frozen_at']} before any measured value was read.",
         f"- baseline: BLIS as built at the same HEAD (`--mode baseline`); hook: the step model (`--exp-step-ir`), theta {th}.",
         "- err = |sim/measured - 1|; cells = median |err| / p90 |err| / signed bias (+ = sim high).",
         "- floor = 0.674 sigma, post-hoc for held-out (PREREG2 section 6).\n",
         f"Cells: {len(cells)} held-out; {len(both)} scored by both; {len(bonly)} baseline only "
         f"({collections.Counter(r['hook_why'] for r in bonly).most_common()}); "
         f"missing measured rows: {[r['id'] for r in cells if r['missing']]}; "
         f"Source B duplicate rows dropped: {len(dups)}.\n"]

    L.append("## E1 gate (candidate, median |err| <= 10% on every primary metric, per source)\n")
    L.append("| source | n | TTFT | ITL | tput/GPU | E1 |")
    L.append("|---|---|---|---|---|---|")
    verdict = {}
    for src in ("inferencex", "vllm-ci-perf"):
        rs = [r for r in both if r["source"] == src]
        ms = [pooled(rs, "hook", m)[0] for m in PRIMARY]
        ok = all(x is not None and x <= 0.10 for x in ms)
        verdict[src] = ok
        L.append(f"| {src} | {len(rs)} | " + " | ".join(f(x) for x in ms) + f" | {'PASS' if ok else 'FAIL'} |")
    L.append(f"\n**E1: {'PASS' if all(verdict.values()) else 'FAIL'}** (both sources must pass).\n")

    L.append("## E2: BLIS-today vs candidate, same cells (median |err| / p90 / bias)\n")
    L.append("| source | metric | n | baseline | hook | floor (0.674 sigma) |")
    L.append("|---|---|---|---|---|---|")
    for src in ("inferencex", "vllm-ci-perf"):
        rs = [r for r in both if r["source"] == src]
        for m, mn in METRICS:
            fls = "; ".join(f"{k} {f(None if d[m][0] is None else 0.674 * d[m][0])} (n={d[m][1]}/{d[m][2]})"
                            for k, d in fl[src].items())
            L.append(f"| {src} | {mn} | {pooled(rs, 'hook', m)[3]} | {cellfmt(pooled(rs, 'baseline', m))} | "
                     f"{cellfmt(pooled(rs, 'hook', m))} | {fls} |")
    L.append("")
    if bonly:
        L.append("## Baseline-only cells (the candidate refuses dp > 1; reported, not gated)\n")
        L.append("| source | metric | n | baseline |")
        L.append("|---|---|---|---|")
        for src in sorted({r["source"] for r in bonly}):
            for m, mn in METRICS:
                L.append(f"| {src} | {mn} | {pooled([r for r in bonly if r['source'] == src], 'baseline', m)[3]} | "
                         f"{cellfmt(pooled([r for r in bonly if r['source'] == src], 'baseline', m))} |")
        L.append("")

    def strata(title, keyf, rs):
        L.append(f"## {title} (median |err|, signed bias in brackets; baseline | hook)\n")
        L.append("| stratum | n | " + " | ".join(f"{mn} base | {mn} hook" for _, mn in METRICS) + " |")
        L.append("|---|---|" + "---|---|" * len(METRICS))
        g = collections.defaultdict(list)
        for r in rs:
            k = keyf(r)
            if k:
                g[k].append(r)
        for k, grp in sorted(g.items()):
            cols = []
            for m, _ in METRICS:
                b, h = pooled(grp, "baseline", m), pooled(grp, "hook", m)
                cols += [f"{f(b[0], 0)} ({f(b[2], 0)})", f"{f(h[0], 0)} ({f(h[2], 0)})"]
            L.append(f"| {k} | {len(grp)} | " + " | ".join(cols) + " |")
        L.append("")

    strata("Per source and model", lambda r: f"{r['source']} {r['model']}", both)
    strata("Per source and release", lambda r: f"{r['source']} {str(r['version']).split()[0]}", both)
    strata("v0.22.0-only stratum", lambda r: "v0.22.0" if str(r["version"]).startswith("0.22.0") else None, both)
    strata("MTP stratum (Source B)", lambda r: "MTP" if r["mtp"] else None, both)

    L.append("## Noise floors, held-out (post-hoc; sigma)\n")
    L.append("| source | floor | " + " | ".join(mn for _, mn in METRICS) + " |")
    L.append("|---|---|" + "---|" * len(METRICS))
    for src, d in fl.items():
        for name, dm in d.items():
            L.append(f"| {src} | {name} | " + " | ".join(
                f"{f(dm[m][0])} (n={dm[m][1]}, cells={dm[m][2]})" for m, _ in METRICS) + " |")
    L.append("")
    L.append("## Every cell (signed err, baseline / hook)\n")
    L.append("| cell | rows | TTFT | ITL | TPOT | tput/GPU |")
    L.append("|---|---|---|---|---|---|")
    for r in cells:
        if not r["baseline"]:
            L.append(f"| {r['id']} | {r['n_rows']} | {r['baseline_why']} | | | |")
            continue
        L.append(f"| {r['id']} | {r['n_rows']} | " + " | ".join(
            f"{f(r['baseline_err'][m], 0)} / {f(r['hook_err'][m], 0) if r['hook'] else 'n/a'}" for m, _ in METRICS) + " |")
    open(a.out, "w").write("\n".join(L) + "\n")
    json.dump({"freeze": fz, "e1": verdict, "cells": cells, "floors": fl},
              open(os.path.splitext(a.out)[0] + ".json", "w"), indent=1, sort_keys=True)
    print("\n".join(L[:60]))


if __name__ == "__main__":
    main()
