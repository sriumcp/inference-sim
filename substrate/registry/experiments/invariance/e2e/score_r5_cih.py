#!/usr/bin/env python3
"""Score the ConfigIQ blind test (PREREG4 amendment II).

Run: python3 -I score_r5_cih.py CELLS.yaml PREDICTIONS.jsonl MEASURED.json [OUT.csv]
MEASURED.json comes from ciq_rows.py. Rows that repeat one configuration at one concurrency are scored
together against their median; the median spread of such repeats around it is the noise floor. OUT.csv holds
relative errors only, never a measured value.
"""
import collections
import csv
import json
import statistics as st
import sys

import yaml

METRICS = ["median_ttft_ms", "median_itl_ms", "median_tpot_ms", "output_tput_per_gpu"]


def key(c):
    s = {k: v for k, v in c["settings"].items() if k not in ("uvicorn_log_level", "enable_log_requests", "disable_log_requests")}
    return (c["model"], c["hardware"], c["version"], c["tp"], c["isl"], c["osl"], c["concurrency"], json.dumps(s, sort_keys=True))


def pct(v):
    return "%5.1f" % (100 * st.median(v)) if v else "    -"


def main():
    cells = yaml.safe_load(open(sys.argv[1]))
    measured = json.load(open(sys.argv[3]))["cells"]
    sims, refused = {}, collections.Counter()
    for line in open(sys.argv[2]):
        r = json.loads(line)
        sims[r["id"], r["core"]] = r["sim"].get("metrics") if r.get("sim") else None
    groups = collections.defaultdict(list)
    for c in cells:
        groups[key(c)].append(c)
    rows, noise = [], collections.defaultdict(list)
    for k, cs in groups.items():
        truth = {}
        for m in METRICS:
            v = [x["metrics"][m] for c in cs for x in measured[c["id"]] if x["metrics"][m]]
            if v:
                truth[m] = st.median(v)
                if len(v) > 1:
                    noise[k[0], k[1], m] += [abs(x / truth[m] - 1) for x in v]
        for core in ("layered", "standard"):
            sim = sims.get((cs[0]["id"], core))
            if sim is None:
                refused[core, k[0], k[1]] += 1
                continue
            rows.append((core, k, [sim[m] / truth[m] - 1 if m in truth and sim.get(m) else None for m in METRICS]))
    print("%d rows, %d configurations; refused: %s" % (len(cells), len(groups), dict(refused)))

    def report(label, keep):
        for core in ("layered", "standard"):
            by = collections.defaultdict(list)
            for co, k, e in rows:
                if co == core and keep(k):
                    by[k[0], k[1]].append(e)
            for g, v in sorted(by.items()):
                cols = [[abs(e[j]) for e in v if e[j] is not None] for j in range(4)]
                signed = [[e[j] for e in v if e[j] is not None] for j in range(4)]
                print("%-14s %-8s %-13s %-5s %3d | TTFT ITL TPOT tput %s | signed %s"
                      % (label, core, g[0], g[1], len(v), " ".join(map(pct, cols)), " ".join(map(pct, signed))))

    report("all", lambda k: True)
    report("conc<=64", lambda k: k[6] <= 64)
    both = {k for co, k, _ in rows if co == "layered"}
    report("both cores", lambda k: k in both)
    for g in sorted({k[:2] for k in noise}):
        print("repeats", *g, " ".join(pct(noise[g + (m,)]) for m in METRICS))
    if len(sys.argv) > 4:
        with open(sys.argv[4], "w") as f:
            w = csv.writer(f)
            w.writerow(["core", "model", "hardware", "version", "tp", "isl", "osl", "concurrency", "ttft", "itl", "tpot", "tput"])
            for core, k, e in rows:
                w.writerow([core, *k[:7], *["" if x is None else round(x, 5) for x in e]])


if __name__ == "__main__":
    main()
