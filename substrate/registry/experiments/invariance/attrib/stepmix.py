#!/usr/bin/env python3
"""stepmix: the step-kind decomposition of each dev cell's simulated run (ATTRIBUTION_R4.md, method (a)).

From each run's Result (reports.engine.cluster.class_shares: seconds and steps per step kind, decode / mixed /
prefill) it prints, per family, the share of busy time in prefill-carrying steps and the mean step time per kind,
for the hook (step model) and for BLIS today on the same cell, plus preemptions. The hook/BLIS ratio per kind shows
where the two pricers differ: on decode-only steps or on prefill-carrying ones. No measured value is read.

    stepmix.py --hook e2e/results/hook-dev-r11a --baseline e2e/results/baseline-dev-ir2 [--after DIR] [--md out.md]
"""
import argparse
import glob
import gzip
import json
import os
import re
import statistics as st


def runs(d):
    out = {}
    for f in glob.glob(os.path.join(d, "*.result.json.gz")):
        cid = os.path.basename(f)[: -len(".result.json.gz")]
        cid = re.sub(r"\.(h200|vllm-ci)[^/]*$", "", cid)   # hook runs carry a host suffix
        try:
            r = json.loads(gzip.open(f).read())
        except (OSError, ValueError):
            continue
        cl = (((r.get("reports") or {}).get("engine") or {}).get("cluster") or {})
        cs = cl.get("class_shares") or {}
        row = {k: (v.get("seconds", 0.0), v.get("steps", 0)) for k, v in cs.items()}
        row["preempt"] = (r.get("metrics") or {}).get("preemptions", {}).get("value", 0)
        out.setdefault(cid, row)
    return out


def fam(cid):
    m = re.match(r"(ix|ci)-(.+?)-(v?[\d.]+|[0-9a-f]{12}|minimax-m3)-(tp\d+)", cid)
    return f"{m[1]} {m[2]} {m[3][:7]} {m[4]}" if m else cid


def mean_ms(row, k):
    s, n = row.get(k, (0.0, 0))
    return 1e3 * s / n if n else None


def pf_share(row):
    tot = sum(v[0] for k, v in row.items() if k != "preempt")
    return (row.get("mixed", (0, 0))[0] + row.get("prefill", (0, 0))[0]) / tot if tot else None


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--hook", required=True)
    ap.add_argument("--baseline", required=True)
    ap.add_argument("--after", help="a second hook dir (e.g. after a fix): its rows replace --hook's where present")
    ap.add_argument("--md")
    a = ap.parse_args()
    H, B = runs(a.hook), runs(a.baseline)
    if a.after:
        H.update(runs(a.after))
    groups = {}
    for cid in sorted(set(H) & set(B)):
        groups.setdefault(fam(cid), []).append(cid)
    head = ["family", "n", "prefill-carrying share of time (hook / BLIS)", "mixed step ms (hook / BLIS)",
            "decode step ms (hook / BLIS)", "mixed ratio", "decode ratio", "preemptions (hook / BLIS)"]
    lines = ["| " + " | ".join(head) + " |", "|" + "---|" * len(head)]
    md = lambda v: st.median(v) if v else None
    f2 = lambda x, p=2: "-" if x is None else f"{x:.{p}f}"
    for g, ids in sorted(groups.items()):
        sh = [(pf_share(H[i]), pf_share(B[i])) for i in ids]
        mx = [(mean_ms(H[i], "mixed"), mean_ms(B[i], "mixed")) for i in ids]
        dc = [(mean_ms(H[i], "decode"), mean_ms(B[i], "decode")) for i in ids]
        rm = md([h / b for h, b in mx if h and b])
        rd = md([h / b for h, b in dc if h and b])
        lines.append("| " + " | ".join([
            g, str(len(ids)),
            f"{f2(md([x for x, _ in sh if x is not None]))} / {f2(md([y for _, y in sh if y is not None]))}",
            f"{f2(md([x for x, _ in mx if x]), 1)} / {f2(md([y for _, y in mx if y]), 1)}",
            f"{f2(md([x for x, _ in dc if x]), 2)} / {f2(md([y for _, y in dc if y]), 2)}",
            f2(rm), f2(rd),
            f"{sum(H[i]['preempt'] for i in ids)} / {sum(B[i]['preempt'] for i in ids)}"]) + " |")
    text = "\n".join(lines) + "\n"
    if a.md:
        open(a.md, "w").write(text)
    print(text)


if __name__ == "__main__":
    main()
