#!/usr/bin/env python3
"""score_dev: score the DEVELOPMENT cells (e2e/cells_dev.yaml) as PREREG2 sections 3-6 define. Experiment-only.

    python -I e2e/score_dev.py --baseline e2e/results/baseline-dev --hook e2e/results/hook-dev-r2 \
        --out e2e/results/score-dev-r2.md

Held-out stays unopened:
  * measured values are read only for record ids / (model, commit, tp, conc, isl, osl, date) keys of
    cells in cells_dev.yaml; every other row is dropped unread on load (only its id/key fields are
    compared). A dev key that also names a held-out cell aborts the run.
  * ci.vllm.ai responses are opened only for the development models' files.

Measured (PREREG2 section 4): the cell's value = the median of its rows (InferenceX same-config
repeats; vLLM CI same-commit rows). Both APIs store latencies in seconds; they are scored in ms.

Error = |sim - measured| / measured; signed bias = median of (sim/measured - 1).

Noise floor (PREREG2 section 6): sigma = 1.4826 * MAD of log(row / cell median), pooled; a perfect model's
median |rel err| is about 0.674 sigma, which is the floor reported beside each error.
  F1 (same code): Source A same-config repeats, split into repeats on one host key and repeats whose
     host keys differ or are only known to a pool (flagged "cross-host").
  F2 (neighbour spread, upper bound incl. code drift): Source A identical-args cells across releases;
     Source B the spread over the W0 commits per development model.
  Source B has no development F1; it uses Source A's F1 as the stated proxy.
"""

import argparse
import collections
import glob
import gzip
import json
import math
import os
import re
import statistics

import yaml

E2E = os.path.dirname(os.path.abspath(__file__))
CACHE = os.path.expanduser("~/.cache/blis-invariance/e2e")
METRICS = [("median_ttft_ms", "TTFT"), ("median_itl_ms", "ITL"), ("median_tpot_ms", "TPOT"),
           ("output_tput_per_gpu", "tput/GPU")]
API = {"median_ttft_ms": "median_ttft", "median_itl_ms": "median_itl", "median_tpot_ms": "median_tpot",
       "output_tput_per_gpu": "output_tput_per_gpu"}
LAT = {"median_ttft_ms", "median_itl_ms", "median_tpot_ms"}


def med(xs):
    xs = [x for x in xs if x is not None and math.isfinite(x)]
    return statistics.median(xs) if xs else None


def pct(xs, q):
    xs = sorted(x for x in xs if x is not None)
    if not xs:
        return None
    k = (len(xs) - 1) * q
    lo = math.floor(k)
    return xs[lo] + (xs[min(lo + 1, len(xs) - 1)] - xs[lo]) * (k - lo)


def sigma(res):
    res = [r for r in res if r is not None]
    if len(res) < 2:
        return None
    m = statistics.median(res)
    return 1.4826 * statistics.median(abs(r - m) for r in res)


# ----------------------------------------------------------------------------- measured values (dev only)
def ci_key(model, commit, tp, conc, isl, osl):
    return (model, commit[:12], str(tp), str(conc), str(isl), str(osl))


def load_measured(dev, heldout):
    ix_ids = {str(r) for c in dev if c["measured"]["source"] == "inferencex" for r in c["measured"]["records"]}
    ho_ids = {str(r) for c in heldout if c["measured"]["source"] == "inferencex" for r in c["measured"].get("records", [])}
    if ix_ids & ho_ids:
        raise SystemExit(f"dev InferenceX records also held out: {sorted(ix_ids & ho_ids)[:5]}")
    ix = {}
    for f in sorted(glob.glob(os.path.join(CACHE, "inferencex/raw/history/*.json"))):
        for row in json.load(open(f)):
            if str(row.get("id")) in ix_ids:
                ix[str(row["id"])] = {k: row["metrics"].get(v) for k, v in API.items()}
    ci_cells = [c for c in dev if c["measured"]["source"] == "vllm-ci-perf"]
    ho_hf = {c["measured"].get("hf_model") for c in heldout if c["measured"]["source"] == "vllm-ci-perf"}
    dev_hf = {c["measured"]["hf_model"] for c in ci_cells}
    if dev_hf & ho_hf:
        raise SystemExit(f"dev vLLM CI models also held out: {dev_hf & ho_hf}")
    want = {}
    for c in ci_cells:
        m = c["measured"]
        k = ci_key(m["hf_model"], m["vllm_commit"], c["tp"] * c["dp"], c["concurrency"], c["isl"], c["osl"])
        want[k] = set(m["row_dates"])
    ci = collections.defaultdict(list)
    for hf in sorted(dev_hf):
        f = os.path.join(CACHE, "vllm-perf-eval/raw", "perf_" + hf.replace("/", "__") + ".json")
        for row in json.load(open(f))["rows"]:
            if row.get("model") != hf or row.get("device") != "h200":
                continue
            commit = row["image"].rsplit(":", 1)[-1].split("-")[0]
            k = ci_key(hf, commit, row["tp"], row["conc"], row["isl"], row["osl"])
            if k in want and row["date"] in want[k]:
                ci[k].append({m: float(row[v]) if row.get(v) not in (None, "") else None for m, v in API.items()})
    return ix, ci


def measured_rows(c, ix, ci):
    """The cell's measured rows, latencies in ms."""
    m = c["measured"]
    if m["source"] == "inferencex":
        rows = [ix.get(str(r)) for r in m["records"]]
        missing = [r for r, x in zip(m["records"], rows) if x is None]
        rows = [{k: (v * 1e3 if k in LAT and v is not None else v) for k, v in x.items()} for x in rows if x]
        return rows, missing
    k = ci_key(m["hf_model"], m["vllm_commit"], c["tp"] * c["dp"], c["concurrency"], c["isl"], c["osl"])
    rows = [{kk: (v * 1e3 if kk in LAT and v is not None else v) for kk, v in x.items()} for x in ci.get(k, [])]
    return rows, ([] if rows else [k])


# ----------------------------------------------------------------------------- simulated values
def load_sim(d):
    p = os.path.join(d, "summary.json")
    if not os.path.exists(p):
        return {}
    return {r["id"]: r for r in json.load(open(p))["cells"]}


def sim_metrics(r, phase=None):
    if not r or r.get("error") or r.get("skipped") or not r.get("metrics"):
        return None
    m = r["metrics"]
    if phase:
        m = (m.get("phases") or {}).get(phase)
        if not m:
            return None
    return {k: m.get(k) for k, _ in METRICS}


# ----------------------------------------------------------------------------- floors
def strip_version(cid):
    return re.sub(r"-v\d+\.\d+\.\d+", "", cid)


def strip_commit(cid):
    return re.sub(r"-[0-9a-f]{12}-", "-", cid)


def floors(dev, meas):
    """{source: {floor name: {metric: (sigma, n residuals, n groups)}}}"""
    out = collections.defaultdict(dict)
    hosts = {}
    for c in dev:
        hk = [h["host_key"] for h in c.get("_hosts", [])]
        hosts[c["id"]] = hk
    # F1, Source A: repeats inside a cell.
    for tag, keep in (("F1 same host", lambda hk: len(set(hk)) == 1 and "|" not in hk[0]),
                      ("F1 cross-host (flagged)", lambda hk: not (len(set(hk)) == 1 and "|" not in hk[0])),
                      ("F1 all repeats", lambda hk: True)):
        d = {}
        for m, _ in METRICS:
            res, ng = [], 0
            for c in dev:
                rows = meas[c["id"]][0]
                if c["measured"]["source"] != "inferencex" or len(rows) < 2 or not keep(hosts[c["id"]]):
                    continue
                vals = [r[m] for r in rows if r.get(m)]
                if len(vals) < 2:
                    continue
                cm = statistics.median(vals)
                res += [math.log(v / cm) for v in vals]
                ng += 1
            d[m] = (sigma(res), len(res), ng)
        out["inferencex"][tag] = d
    # F2: neighbour groups (Source A identical args across releases; Source B across W0 commits).
    for src, keyf in (("inferencex", strip_version), ("vllm-ci-perf", strip_commit)):
        groups = collections.defaultdict(list)
        for c in dev:
            if c["measured"]["source"] != src or not meas[c["id"]][0]:
                continue
            sk = json.dumps({k: v for k, v in (c.get("settings") or {}).items() if k != "block_size"}, sort_keys=True)
            groups[(keyf(c["id"]), sk)].append(c)
        d = {}
        for m, _ in METRICS:
            res, ng = [], 0
            for g in groups.values():
                vals = [med([r.get(m) for r in meas[c["id"]][0]]) for c in g]
                vals = [v for v in vals if v]
                if len(set(c["version"] for c in g)) < 2 or len(vals) < 2:
                    continue
                gm = statistics.median(vals)
                res += [math.log(v / gm) for v in vals]
                ng += 1
            d[m] = (sigma(res), len(res), ng)
        out[src]["F2 neighbours"] = d
    out["vllm-ci-perf"]["F1 (proxy: Source A all repeats)"] = out["inferencex"]["F1 all repeats"]
    return out


# ----------------------------------------------------------------------------- report
def hook_theta(d):
    """The theta file the hook run lowered its IRs with (the IR's own record), or '?'."""
    try:
        for r in json.load(open(os.path.join(d, "summary.json")))["cells"]:
            for ir in (r.get("step_ir") or {}).values():
                g = json.load(open(ir)).get("generator") or {}
                return f"{os.path.basename(g.get('theta', '?'))} (sha256 {str(g.get('theta_sha256'))[:12]})"
    except (OSError, ValueError, KeyError):
        pass
    return "?"


def f(x, p=1):
    return "-" if x is None else f"{100 * x:.{p}f}%"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--cells", default=os.path.join(E2E, "cells_dev.yaml"))
    ap.add_argument("--heldout-cells", default=os.path.join(E2E, "cells_heldout.yaml"),
                    help="read for ids/keys only, to refuse any overlap")
    ap.add_argument("--baseline", default=os.path.join(E2E, "results", "baseline-dev"))
    ap.add_argument("--hook", default=os.path.join(E2E, "results", "hook-dev-r2"))
    ap.add_argument("--out", default=os.path.join(E2E, "results", "score-dev-r2.md"))
    ap.add_argument("--json", help="per-cell scores as JSON (default: <out>.json)")
    a = ap.parse_args()
    import sys
    sys.path.insert(0, E2E)
    import run_e2e  # noqa: E402  the cells' derived settings and host keys, as the runner sees them
    dev = run_e2e.load_cells(a.cells)
    heldout = yaml.safe_load(open(a.heldout_cells))
    for c in dev:
        c["_hosts"] = run_e2e.hosts_of(c)
    ix, ci = load_measured(dev, heldout)
    meas = {c["id"]: measured_rows(c, ix, ci) for c in dev}
    base, hook = load_sim(a.baseline), load_sim(a.hook)
    fl = floors(dev, meas)

    cells = []
    for c in dev:
        rows, missing = meas[c["id"]]
        mv = {m: med([r.get(m) for r in rows]) for m, _ in METRICS}
        rec = {"id": c["id"], "source": c["measured"]["source"], "model": c["model"], "version": c["version"],
               "tp": c["tp"], "dp": c["dp"], "ep": bool(c.get("enable_expert_parallel")),
               "hosts": sorted({h["host_key"] for h in c["_hosts"]}), "n_rows": len(rows), "missing": missing,
               "measured": mv}
        for name, sims in (("baseline", base), ("hook", hook)):
            sr = sims.get(c["id"])
            sm = sim_metrics(sr)
            rec[name] = sm
            if sm is None:
                rec[name + "_why"] = (sr or {}).get("skipped") or (sr or {}).get("error") or "not run"
            rec[name + "_err"] = {m: (sm[m] / mv[m] - 1) if sm and sm.get(m) and mv.get(m) else None
                                  for m, _ in METRICS}
            if rec["source"] == "vllm-ci-perf":     # diagnostic: repetition 1 alone (cold cache)
                s1 = sim_metrics(sr, "main1")
                rec[name + "_rep1_err"] = {m: (s1[m] / mv[m] - 1) if s1 and s1.get(m) and mv.get(m) else None
                                           for m, _ in METRICS}
        cells.append(rec)

    L = []
    L.append(f"# Development score ({os.path.basename(a.hook.rstrip('/'))})\n")
    L.append("GENERATED by e2e/score_dev.py. Experiment-only. Development cells only; held-out measured values were not opened.\n")
    L.append(f"- baseline: BLIS as built (`--mode baseline`, {os.path.relpath(a.baseline, E2E)}).")
    L.append(f"- hook: the step model on BLIS's pure-Go step path (`--exp-step-ir`, IR v2) ({os.path.relpath(a.hook, E2E)}), "
             f"theta {hook_theta(a.hook)}.")
    L.append("- err = |sim/measured - 1|; bias = median of (sim/measured - 1), signed (+ = sim high).")
    L.append("- floor = 0.674 sigma, sigma = 1.4826 MAD of log(row / cell median) (PREREG2 section 6).\n")
    both = [r for r in cells if r["baseline"] and r["hook"] and r["n_rows"]]
    bonly = [r for r in cells if r["baseline"] and not r["hook"] and r["n_rows"]]
    nos = [r for r in cells if not r["baseline"]]
    L.append(f"Cells: {len(dev)} development; {len(both)} scored by both; {len(bonly)} baseline only "
             f"({collections.Counter(r['hook_why'] for r in bonly).most_common()}); {len(nos)} not run "
             f"({collections.Counter(r['baseline_why'] for r in nos).most_common()}). "
             f"Cells with missing measured rows: {[r['id'] for r in cells if r['missing']]}.\n")

    def pooled(rs, key, m):
        e = [r[key + "_err"][m] for r in rs if r[key + "_err"][m] is not None]
        return (med([abs(x) for x in e]), pct([abs(x) for x in e], 0.9), med(e), len(e))

    def floor_cell(src, m):
        parts = []
        for name, d in fl[src].items():
            s, n, ng = d[m]
            parts.append(f"{name} {f(None if s is None else 0.674 * s)} (n={n}/{ng})")
        return "; ".join(parts)

    L.append("## Headline: pooled over cells scored by both (median |err| / p90 |err| / signed bias)\n")
    L.append("| source | metric | n | baseline | hook | floor (0.674 sigma) |")
    L.append("|---|---|---|---|---|---|")
    for src in ("inferencex", "vllm-ci-perf"):
        rs = [r for r in both if r["source"] == src]
        for m, mn in METRICS:
            b, h = pooled(rs, "baseline", m), pooled(rs, "hook", m)
            L.append(f"| {src} | {mn} | {b[3]} | {f(b[0])} / {f(b[1])} / {f(b[2], 0)} | "
                     f"{f(h[0])} / {f(h[1])} / {f(h[2], 0)} | {floor_cell(src, m)} |")
    rs = [r for r in both if r["source"] == "vllm-ci-perf"]
    for m, mn in METRICS:
        b, h = pooled(rs, "baseline_rep1", m), pooled(rs, "hook_rep1", m)
        L.append(f"| vllm-ci-perf, rep 1 only (diagnostic) | {mn} | {b[3]} | {f(b[0])} / {f(b[1])} / {f(b[2], 0)} | "
                 f"{f(h[0])} / {f(h[1])} / {f(h[2], 0)} | as above |")
    L.append("")
    if bonly:
        L.append("## Baseline-only cells (no hook result: the hook refuses dp > 1)\n")
        L.append("| source | metric | n | baseline |")
        L.append("|---|---|---|---|")
        for src in sorted({r["source"] for r in bonly}):
            for m, mn in METRICS:
                b = pooled([r for r in bonly if r["source"] == src], "baseline", m)
                L.append(f"| {src} | {mn} | {b[3]} | {f(b[0])} / {f(b[1])} / {f(b[2], 0)} |")
        L.append("")

    L.append("## Per source and model (median |err|, signed bias in brackets)\n")
    L.append("| source | model | n | " + " | ".join(f"{mn} base | {mn} hook" for _, mn in METRICS) + " |")
    L.append("|---|---|---|" + "---|---|" * len(METRICS))
    groups = collections.defaultdict(list)
    for r in both:
        groups[(r["source"], r["model"])].append(r)
    for (src, model), rs in sorted(groups.items()):
        cols = []
        for m, _ in METRICS:
            b, h = pooled(rs, "baseline", m), pooled(rs, "hook", m)
            cols += [f"{f(b[0], 0)} ({f(b[2], 0)})", f"{f(h[0], 0)} ({f(h[2], 0)})"]
        L.append(f"| {src} | {model} | {len(rs)} | " + " | ".join(cols) + " |")
    L.append("")

    L.append("## Per source and release (median |err|, hook)\n")
    L.append("| source | version | n | " + " | ".join(mn for _, mn in METRICS) + " |")
    L.append("|---|---|---|" + "---|" * len(METRICS))
    groups = collections.defaultdict(list)
    for r in both:
        groups[(r["source"], str(r["version"]).split()[0])].append(r)
    for (src, v), rs in sorted(groups.items()):
        L.append(f"| {src} | {v} | {len(rs)} | " + " | ".join(f(pooled(rs, 'hook', m)[0], 0) for m, _ in METRICS) + " |")
    L.append("")

    L.append("## Noise floors (sigma; 0.674 sigma is a perfect model's median |err|)\n")
    L.append("| source | floor | " + " | ".join(mn for _, mn in METRICS) + " |")
    L.append("|---|---|" + "---|" * len(METRICS))
    for src, d in fl.items():
        for name, dm in d.items():
            L.append(f"| {src} | {name} | " + " | ".join(
                f"{f(dm[m][0])} (n={dm[m][1]}, cells={dm[m][2]})" for m, _ in METRICS) + " |")
    L.append("\nF1 same host: every repeat of the cell ran on one named cluster. Cross-host (flagged): the repeats' "
             "host keys differ or are known only to a pool. F2 is an upper bound (it includes code drift).\n")

    L.append("## Worst cells (hook, by max |err| over the primary metrics TTFT, ITL, tput/GPU)\n")
    L.append("| cell | hosts | TTFT b / h | ITL b / h | TPOT b / h | tput/GPU b / h |")
    L.append("|---|---|---|---|---|---|")
    prim = ["median_ttft_ms", "median_itl_ms", "output_tput_per_gpu"]
    worst = sorted(both, key=lambda r: -max(abs(r["hook_err"][m] or 0) for m in prim))[:15]
    for r in worst:
        L.append(f"| {r['id']} | {','.join(r['hosts'])} | " + " | ".join(
            f"{f(r['baseline_err'][m], 0)} / {f(r['hook_err'][m], 0)}" for m, _ in METRICS) + " |")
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
    jp = a.json or os.path.splitext(a.out)[0] + ".json"
    json.dump({"cells": cells, "floors": fl}, open(jp, "w"), indent=1, sort_keys=True)
    print("\n".join(L[:40]))


if __name__ == "__main__":
    main()
