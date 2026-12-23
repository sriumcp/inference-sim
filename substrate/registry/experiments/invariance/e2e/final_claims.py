#!/usr/bin/env python3
"""Decide claims W1-W3 and AA1-AA3 (PREREG4.md, amendments W and AA) from the output of open_sealed.py.

usage: final_claims.py CELLS.yaml CHECK_TTFT,ITL,TPOT,TPUT CHANGE.jsonl OPENED.json [OPENED.json ...]
CHECK_... are the settings-check medians in percent (W3). CHANGE.jsonl supplies the reused H200 measurement of each cell.
Labels in OPENED.json: std, ais, chg, fam; a claim whose label is absent is skipped. On set N (amendment BB) W3 reads as N1, W1 as N2. Intervals: 10,000 resamples of configurations, seed 0, 95%.
"""
import collections, json, sys, yaml
import numpy as np
cells, check, change, *opened = sys.argv[1:]
C = {c["id"]: c for c in yaml.safe_load(open(cells))}
K = ("median_ttft_ms", "median_itl_ms", "median_tpot_ms", "output_tput_per_gpu")
check = dict(zip(K, map(float, check.split(","))))
R = [r for f in opened for r in json.load(open(f))]
OUT = {i for i in C if "sglang-deepseek-r1" in i and "tp1dp4ep" in i}  # not the same run, see amendment AA
E = collections.defaultdict(dict)
for r in R:
    if "err" in r and r["id"] not in OUT: E[r["sims"]][r["id"]] = r["err"]
def burst(c):
    a = [x.split("=")[1] for x in (c.get("server_args") or {}).get("argv", []) if x.startswith("--stream-interval=")]
    return int((c.get("settings") or {}).get("stream_interval", a[0] if a else 1)) > 1
for i, e in E["ais"].items():
    if burst(C[i]): e.pop("median_itl_ms", None)
for l in open(change):  # reuse: H200 measurement / this cell's measurement = (1 + error of change) * reuse / change
    d = json.loads(l); i = d["id"]
    if i not in E["chg"]: continue
    if not d["itl_comparable"]: E["chg"][i].pop("median_itl_ms", None)
    E["reuse"][i] = {k: (1 + v) * d["reuse"][k] / d["sim"]["metrics"][k] - 1 for k, v in E["chg"][i].items()}
rng = np.random.default_rng(0)
def pair(a, b, k, ids=None):
    ids = [i for i in (ids or E[a]) if k in E[a].get(i, {}) and k in E[b].get(i, {})]
    x, y = (100 * np.abs([E[s][i][k] for i in ids]) for s in (a, b))
    j = rng.integers(len(ids), size=(10000, len(ids)))
    return len(ids), np.median(x), np.median(y), np.percentile(np.median(x[j], 1) - np.median(y[j], 1), [2.5, 97.5])
med = lambda s, k, ids: float(np.median([100 * abs(E[s][i][k]) for i in ids if k in E[s].get(i, {})]))
def versus(name, a, b):
    if not E.get(a) or not E.get(b): return
    ok = True
    for k in K:
        n, x, y, ci = pair(a, b, k); print(f"  {name} {a} against {b} {k:20s} n={n:3d} {x:5.1f} against {y:5.1f}  [{ci[0]:+.1f}, {ci[1]:+.1f}]")
        if k in K[2:]: ok &= bool(ci[1] < 0)
    print(name, "holds" if ok else "FAILS")
for s in list(E): print(s, len(E[s]), "refused", sum(r["sims"] == s and "refused" in r for r in R), " ".join("%.1f" % med(s, k, E[s]) for k in K))
versus("W1", "std", "ais"); versus("W2", "chg", "reuse")
g = {k: med("std", k, E["std"]) - check[k] for k in K[2:]}
print("W3", "holds" if max(g.values()) <= 3 else "FAILS", {k: round(v, 1) for k, v in g.items()})
versus("AA1", "fam", "std")
by = {h: {C[i]["model"] for i in E.get("fam", {}) if C[i]["hardware"] == h} for h in ("b200", "b300")}; same = by["b200"] & by["b300"]
if same:
    t = {h: med("fam", K[2], [i for i in E["fam"] if C[i]["hardware"] == h and C[i]["model"] in same]) for h in by}
    print("AA2", "holds" if abs(t["b300"] - t["b200"]) <= 3 else "FAILS", sorted(same), {k: round(v, 1) for k, v in t.items()})
versus("AA3", "fam", "ais")
print("\nper model and GPU: n, then TTFT ITL TPOT throughput; signed medians in brackets")
G = collections.defaultdict(list)
for s in E:
    for i in E[s]: G[C[i]["model"], C[i]["hardware"], C[i]["engine"], s].append(i)
for k, v in sorted(G.items()):
    print("%-46s %3d " % (" ".join(k), len(v)) + "  ".join("%5.1f (%+4.0f)" % (med(k[3], m, v), 100 * np.median([E[k[3]][i][m] for i in v if m in E[k[3]][i]])) if any(m in E[k[3]][i] for i in v) else "    -       " for m in K))
