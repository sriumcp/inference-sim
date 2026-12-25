#!/usr/bin/env python3
"""Score the agentic part of the third blind test (PREREG4.md, amendment XX).

usage: python -I score_a.py FREEZE.json CELLS.json TRIPOD.jsonl BLIS.jsonl API_MODEL[,...] CACHE.json OUT.csv
CELLS.json maps each public record to the replay that predicts it. A predictions file whose hash is not in FREEZE.json is refused.
Measured values are third-party data: they stay in the cache file, and OUT.csv holds relative errors only.
Medians of |relative error| in percent; intervals resample server setups (everything but the number of sessions).
"""
import csv, hashlib, json, os, sys, urllib.request
import numpy as np
freeze, cells, ft, fb, api, cache, out = sys.argv[1:]
F = json.load(open(freeze)); J = json.load(open(cells)); P = {}
for f in (cells, ft, fb):
    if F.get(os.path.basename(f)) != hashlib.sha256(open(f, "rb").read()).hexdigest(): sys.exit(f"{f} is not the frozen file")
for s, f in (("tripod", ft), ("blis", fb)): P[s] = {d["id"]: d for d in map(json.loads, open(f))}
want = set(J["runs"]); M = json.load(open(cache)) if os.path.exists(cache) else {}
if want - set(M):
    for m in api.split(","):
        u = f"https://inferencex.semianalysis.com/api/v1/benchmarks/history?model={m}&benchmarkType=agentic_traces"
        for x in json.load(urllib.request.urlopen(urllib.request.Request(u, headers={"User-Agent": "python"}), timeout=300)):
            if str(x["id"]) in want: M[str(x["id"])] = x["metrics"]
    json.dump(M, open(cache, "w"))
K = {"ttft": ("ttft_p50_ms", "median_ttft", 1e3), "tpot": ("tpot_p50_ms", "median_tpot", 1e3), "interactivity": ("interactivity_p50", "median_intvty", 1), "e2e": ("e2e_p50_ms", "median_e2el", 1e3), "tput": ("output_tok_s_per_gpu", "output_tput_per_gpu", 1)}
LOAD = ("max_running_requests", "max_num_seqs", "cuda_graph_max_bs_decode", "cuda_graph_max_bs", "cudagraph_capture_sizes")   # follow the number of sessions
R = {}; S = {r["id"]: r for r in J["replays"]}; lost = {s: 0 for s in P}
for i, c in J["runs"].items():
    r = S[c["replay"]]; pools = [dict(q, engine={k: v for k, v in q["engine"].items() if k not in LOAD}) for q in r["p"]["pools"]]; g = "|".join([c["hardware"], c["model"], c["precision"], c["image"], c["offload"], c["spec"], json.dumps(pools, sort_keys=True)])
    for s in P:
        p = P[s].get(c["replay"], {}).get("metrics")
        if not p or i not in M: lost[s] += 1; continue
        R[s, i] = dict(sim=s, id=i, model=c["model"], hardware=c["hardware"], precision=c["precision"], offload=c["offload"], sessions=c["concurrency"], g=g,
                       **{k: p[a] / (M[i][b] * u) - 1 if p.get(a) and M[i].get(b) else float("nan") for k, (a, b, u) in K.items()})
both = sorted(i for i in want if ("tripod", i) in R and ("blis", i) in R); A = {s: np.array([[R[s, i][k] for k in K] for i in both]) for s in P}
print(len(want), "records,", len(both), "scored by both; without a prediction or a measurement:", lost, "|", *K)
def row(n, ix):
    if len(ix): print("%-22s %4d " % (n, len(ix)), *("%s " % s + " ".join("%5.1f(%+4.0f)" % z for z in zip(100 * np.nanmedian(abs(A[s][ix]), 0), 100 * np.nanmedian(A[s][ix], 0))) + "  " for s in P))
row("all", np.arange(len(both)))
for by in ("model", "hardware", "precision", "offload"):
    for v in sorted({R["tripod", i][by] for i in both}): row(v, np.array([n for n, i in enumerate(both) if R["tripod", i][by] == v]))
G = {}
for n, i in enumerate(both): G.setdefault(R["tripod", i]["g"], []).append(n)
G = [np.array(v) for v in G.values()]; rng = np.random.default_rng(0); B = []
for _ in range(2000): j = np.concatenate([G[t] for t in rng.integers(0, len(G), len(G))]); B.append(np.nanmedian(abs(A["tripod"][j]), 0) - np.nanmedian(abs(A["blis"][j]), 0))
print(len(G), "setups; Tripod less BLIS, 95% intervals in points:", *("%s [%.1f, %.1f]" % (k, *z) for k, z in zip(K, 100 * np.percentile(B, [2.5, 97.5], 0).T)))
with open(out, "w", newline="") as w:
    f = csv.DictWriter(w, ["sim", "id", "model", "hardware", "precision", "offload", "sessions", *K], extrasaction="ignore", lineterminator="\n"); f.writeheader()
    for r in R.values(): f.writerow({k: round(v, 4) if isinstance(v, float) else v for k, v in r.items()})
