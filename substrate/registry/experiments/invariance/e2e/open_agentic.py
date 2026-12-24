#!/usr/bin/env python3
"""Score the agentic MiniMax-M3 predictions (PREREG4.md, amendments CC to EE).

usage: python -I open_agentic.py CELLS.json PREDICTIONS.jsonl check|heldout CACHE.json [FREEZE.json]
The cells file may name its InferenceX model in "model"; the default is MiniMax-M3 (set A).
Fetches measured values only for the records of the role asked for; heldout needs a freeze file whose hash matches.
"""
import collections, hashlib, json, os, sys, urllib.request
import numpy as np
cells, pred, role, cache, *fr = sys.argv[1:]
if role == "heldout" and json.load(open(fr[0]))[os.path.basename(pred)] != hashlib.sha256(open(pred, "rb").read()).hexdigest(): sys.exit("predictions are not the frozen ones")
J = json.load(open(cells)); C = {c["id"]: c for c in J["cells"] if c["role"] == role}
M = json.load(open(cache)) if os.path.exists(cache) else {}
if set(C) - set(M):
    u = "https://inferencex.semianalysis.com/api/v1/benchmarks/history?model=" + J.get("model", "MiniMax-M3") + "&benchmarkType=agentic_traces"
    for x in json.load(urllib.request.urlopen(urllib.request.Request(u, headers={"User-Agent": "python"}), timeout=200)):
        if str(x["id"]) in C: M[str(x["id"])] = x["metrics"]
    json.dump(M, open(cache, "w"))
K = {"TTFT": ("ttft_p50_ms", "median_ttft", 1e3), "TPOT": ("tpot_p50_ms", "median_tpot", 1e3), "interactivity": ("interactivity_p50", "median_intvty", 1), "E2E": ("e2e_p50_ms", "median_e2el", 1e3), "tput": ("output_tok_s_per_gpu", "output_tput_per_gpu", 1), "total tput": ("total_tokens_per_second_per_gpu", "tput_per_gpu", 1)}
P = {d["id"]: d for d in map(json.loads, open(pred))}; P = {i: P[c.get("replay", i)] for i, c in C.items() if c.get("replay", i) in P}; G = collections.defaultdict(list); n = 0
for i, c in sorted(C.items(), key=lambda z: (z[1]["hardware"], z[1]["concurrency"])):
    if "metrics" not in P.get(i, {}): print(i, "no prediction", P.get(i, {}).get("error", "")[-150:]); continue
    p, m = P[i]["metrics"], M[i]; n += 1
    e = {k: p[a] / (m[b] * u) - 1 if p.get(a) and m.get(b) else np.nan for k, (a, b, u) in K.items()}
    if role == "check" or os.environ.get("ROWS"): print(i, c["hardware"], c["image"].split(":")[1][:16], "c%d" % c["concurrency"], " ".join(f"{k} {p.get(a, 0):.1f}/{(m.get(b) or 0) * u:.1f}" for k, (a, b, u) in K.items()))
    for g in ("ALL", c["hardware"], "c%s" % ("1-4" if c["concurrency"] <= 4 else "5-15" if c["concurrency"] <= 15 else "16+")): G[g].append(list(e.values()))
print(n, "scored; median |error| (signed)", list(K))
for g, v in sorted(G.items()): v = 100 * np.array(v); print("%-6s %3d " % (g, len(v)), "  ".join("%5.1f (%+4.0f)" % z for z in zip(np.nanmedian(abs(v), 0), np.nanmedian(v, 0))))
