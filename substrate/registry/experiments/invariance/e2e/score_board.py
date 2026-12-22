"""score_board.py: the round-5 scoreboard of `blis score` documents (stdlib only).

    python3 -I e2e/score_board.py SCORE.json[.gz]... [--fastpath FASTPATH.json]

Per source x gated metric: n (cells scored on both cores), median |err| standard and layered, the F1
same-commit floor, ratio layered/standard, and the margin gate "layered <= 0.8 x standard OR both <= floor".
Cells of one source from several score documents are pooled (an id seen twice counts once). Then the count
of unscored cells by reason.
"""
import gzip
import json
import statistics
import sys
from collections import Counter, OrderedDict

MARGIN = 0.8
F1 = "F1 (same commit)"


def load(p):
    return json.load((gzip.open if p.endswith(".gz") else open)(p, "rt"))


def floor(entries, m):
    """The F1 same-commit floor of metric m: from the document that scored most cells of the source that has
    one (a source whose same-commit rows are missing falls back to its first F1 proxy)."""
    for _, fe in sorted(entries, key=lambda e: -e[0]):
        for k in sorted(fe, key=lambda k: (k != F1, k)):
            if k.startswith("F1") and (fe[k] or {}).get(m) is not None:
                return fe[k][m]
    return None


def main():
    args = sys.argv[1:]
    fpath = None
    if "--fastpath" in args:
        i = args.index("--fastpath")
        fpath = args[i + 1]
        del args[i:i + 2]
    paths = args
    docs = [load(p) for p in paths]
    cells, metrics, floors = OrderedDict(), {}, {}
    for d in docs:
        for s in d["sources"]:
            metrics.setdefault(s["source"], [m["Key"] for m in s["metrics"] if m["Gated"]])
            floors.setdefault(s["source"], []).append((s["scored"], s.get("floor_err") or {}))
        for c in d["cells"]:
            cells.setdefault(c["id"], c)
    print("| source | metric | n | standard | layered | floor | ratio | margin gate |")
    print("|---|---|---|---|---|---|---|---|")
    fails = 0
    for src in sorted(metrics):
        for m in metrics[src]:
            pairs = [(abs(c["err"]["standard"][m]), abs(c["err"]["layered"][m])) for c in cells.values()
                     if c["source"] == src and c["err"]["standard"].get(m) is not None and c["err"]["layered"].get(m) is not None]
            if not pairs:
                print(f"| {src} | {m} | 0 | - | - | - | - | - |")
                continue
            s = statistics.median(p[0] for p in pairs)
            l = statistics.median(p[1] for p in pairs)
            fl = floor(floors[src], m)
            ok = l <= MARGIN * s or (fl is not None and s <= fl and l <= fl)
            fails += not ok
            print(f"| {src} | {m} | {len(pairs)} | {100*s:.1f} | {100*l:.1f} | {'-' if fl is None else f'{100*fl:.1f}'} | "
                  f"{l/s if s else float('inf'):.2f} | {'pass' if ok else 'FAIL'} |")
    print(f"\nmargin gate: {fails} of the rows above fail (median |err| in percent; floor is F1 same-commit).")
    why = Counter()
    for c in cells.values():
        if not c.get("gated", True):
            continue
        e = c["err"].get("layered") or {}
        if any(v is not None for v in e.values()):
            continue
        r = (c.get("why") or {}).get("layered") or "unscored (no reason stated)"
        why[(c["source"], r[:110])] += 1
    print("\nunscored cells (layered) by reason:")
    for (s, r), n in sorted(why.items()):
        print(f"  {n:3d}  {s}: {r}")
    if not why:
        print("  none")
    if fpath:
        fp = [json.loads(l) for l in open(fpath) if l.strip()]
        ran = [x for x in fp if x.get("fast_path")]
        full = [x for x in ran if x["fast_path"].get("full_steps", 0) > 0]
        reasons = Counter(r for x in full for r in (x["fast_path"].get("refusals") or {}))
        silent = [x for x in full if not x["fast_path"].get("refusals")]
        print(f"\nfast path: {len(ran)} cell runs reported; {len(full)} took full steps "
              f"({'every one with a stated reason' if not silent else str(len(silent)) + ' SILENT'}).")
        for r, n in reasons.most_common():
            print(f"  {n:3d}  {r}")
        lay = [x for x in full if x.get("core") == "layered"]
        print(f"  layered cell runs with full steps: {len(lay)}")


main()
