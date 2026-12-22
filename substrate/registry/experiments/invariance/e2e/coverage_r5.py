#!/usr/bin/env python3
"""Coverage and scoreboard of a score_r5_cov.sh output directory (dev; no held-out value).

usage: coverage_r5.py OUTDIR      prints, per source, cells / scored / refused by reason, and pooled median |err| standard/layered.
A cell is scored when it has a layered sim and measured rows; otherwise its reason is the first like-for-like gap naming it,
or its simulator refusal ('why'), shortened.
"""
import glob, json, re, sys, collections
out = sys.argv[1]
cells, gaps, pooled = [], collections.defaultdict(list), collections.defaultdict(dict)
for f in sorted(glob.glob(out + "/score-cells_*.json")):
    d = json.load(open(f)); tag = f.split("score-")[1][:-5]
    for c in d["cells"]:
        c["_tag"] = tag; cells.append(c)
    for g in d["like_for_like"]["gaps"]:
        for cid in g["cells"]:
            if cid in d["like_for_like"]["unscored"]: gaps[cid].append(g["key"])
def reason(c):
    if c["id"] in gaps: return "ll: " + gaps[c["id"]][0]
    w = (c.get("why") or {}).get("layered") or ""
    m = re.search(r"issues/(\d+)", w); lowered = re.search(r"(the (?:layered )?forward of \w+)", w)
    return "sim: " + (lowered.group(1) if lowered else re.sub(r"scenario \"[^\"]+\": ", "", w)[-60:]) + (" #" + m.group(1) if m else "")
def scored(c): return c["sims"].get("layered") is not None and c["id"] not in gaps
by = collections.defaultdict(list)
for c in cells: by[c["source"]].append(c)
BEFORE = ("cells_dev", "cells_r4_dev")  # the round-4 dev cells
for s, cs in sorted(by.items()):
    n = [c for c in cs if scored(c)]; b = [c for c in cs if c["_tag"] in BEFORE]
    print(f"{s}: before {len(b)} cells, {sum(scored(c) for c in b)} scored; after {len(cs)} cells, {len(n)} scored, {len(cs)-len(n)} refused")
    for r, k in collections.Counter(reason(c) for c in cs if not scored(c)).most_common(): print(f"    {k}  {r}")
print("\nscoreboard, all dev cells pooled per source (median |err| %, standard / layered; E2' = layered <= 0.8 x standard; F1 floors in the per-file sources[])")
import statistics
for s, cs in sorted(by.items()):
    ms = sorted({m for c in cs for m in (c["err"].get("layered") or {})})
    for m in ms:
        v = {}
        for core in ("standard", "layered"):
            xs = [abs(c["err"][core][m]) for c in cs if scored(c) and (c["err"].get(core) or {}).get(m) is not None]
            v[core] = (statistics.median(xs) * 100 if xs else None, len(xs))
        a, b = v["standard"], v["layered"]
        if b[1] and a[0] is not None:
            print(f"  {s:15s} {m:20s} n={b[1]:3d}  {a[0]:5.1f} / {b[0]:5.1f}  {'E2 ok' if b[0] <= 0.8 * a[0] else 'E2 no'}")
