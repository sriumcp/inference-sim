#!/usr/bin/env python3
"""Score predictions that were written down before a sealed InferenceX set was opened.

usage: python -I open_sealed.py FREEZE.json CELLS.yaml OUT.json LABEL=SIMS.jsonl... [--versions 0.21.0,...] [--cache FILE]
FREEZE.json holds {file name: sha256} of every predictions file and was committed before the first opening; a file
whose hash differs is refused. Measured values come from /api/v1/benchmarks/history, only for the records of the cells
asked for; they stay in the private cache file (third-party data). Prints medians of |relative error|.
"""
import collections, hashlib, json, os, re, sys, urllib.request, yaml
import numpy as np
A = sys.argv[1:]; opt = {}
for k in ("--versions", "--cache"):
    if k in A: i = A.index(k); opt[k] = A[i + 1]; del A[i:i + 2]
freeze, cells, out, *sims = A; F = json.load(open(freeze)); S = {}
for s in sims:
    n, f = s.split("=", 1); h = hashlib.sha256(open(f, "rb").read()).hexdigest()
    if F.get(os.path.basename(f)) != h: sys.exit(f"{f}: sha256 {h} is not the frozen one")
    for l in open(f): d = json.loads(l); S[n, d["core"], d["id"]] = d["sim"]
C = [c for c in yaml.safe_load(open(cells)) if "--versions" not in opt or c["version"] in opt["--versions"].split(",")]
want = {str(r) for c in C for r in c["measured"]["records"]}
API = "https://inferencex.semianalysis.com/api/v1/benchmarks/history?model=%s&isl=%d&osl=%d"
NAME = {"llama-3.3": "Llama-3.3-70B-Instruct-FP8", "gpt-oss": "gpt-oss-120b", "deepseek-v4": "DeepSeek-V4-Pro", "kimi": "Kimi-K2.5", "minimax-m3": "MiniMax-M3", "minimax": "MiniMax-M2.5", "qwen3.5": "Qwen-3.5-397B-A17B", "glm-5": "GLM-5", "deepseek-r1": "DeepSeek-R1-0528"}
KEY = {"median_ttft_ms": ("median_ttft", 1e3), "median_itl_ms": ("median_itl", 1e3), "median_tpot_ms": ("median_tpot", 1e3), "output_tput_per_gpu": ("output_tput_per_gpu", 1)}
M = json.load(open(opt["--cache"])) if "--cache" in opt and os.path.exists(opt["--cache"]) else {}
for m, i, o in sorted({(next(v for k, v in NAME.items() if c["model"].startswith(k)), c["isl"], c["osl"]) for c in C if any(str(r) not in M for r in c["measured"]["records"])}):
    r = json.load(urllib.request.urlopen(urllib.request.Request(API % (m, i, o), headers={"User-Agent": "python"}), timeout=300))
    for x in r:
        if str(x["id"]) in want: M[str(x["id"])] = x["metrics"]
if "--cache" in opt: json.dump(M, open(opt["--cache"], "w"))
R = []; miss = [r for r in want if r not in M]
for c in C:
    rows = [M[str(r)] for r in c["measured"]["records"] if str(r) in M]
    for (n, core, i), s in S.items():
        if i != c["id"]: continue
        g = dict(sims=n, core=core, id=i, model=c["model"], hardware=c["hardware"], engine=c["engine"], version=c["version"], tp=c["tp"], isl=c["isl"], concurrency=c["concurrency"])
        if "error" in s: R.append(dict(g, refused=s["error"][:200])); continue
        g["err"] = {k: s["metrics"][k] / (float(np.median([x[a] for x in rows if x.get(a)])) * u) - 1 for k, (a, u) in KEY.items() if any(x.get(a) for x in rows) and s["metrics"].get(k)}
        R.append(g)
json.dump(R, open(out, "w"), indent=0); print(len(C), "cells;", len(miss), "records without metrics")
def table(by):
    G = collections.defaultdict(list)
    for r in R: G[(r["sims"], r["core"]) + tuple(str(r[b]) for b in by)].append(r)
    for k, v in sorted(G.items()):
        e = {m: [r["err"][m] for r in v if "err" in r and m in r["err"]] for m in KEY}
        print("%-62s n=%3d refused %2d " % (" ".join(k), len(v), sum("refused" in r for r in v)) + "  ".join("%s %.3f (%+.2f)" % (m.split("_")[1], np.median(np.abs(x)), np.median(x)) for m, x in e.items() if x))
table([]); table(["hardware", "engine", "model"])
