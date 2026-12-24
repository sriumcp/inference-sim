#!/usr/bin/env python3
"""Open and score the second ConfigIQ test (PREREG4 amendment KK), once.

Run: python3 -I open_kk.py CELLS.yaml DATADIR FREEZE_R5_KK.json OUT.json PREDICTIONS.jsonl...
Refuses to read a measured column unless every predictions file has the sha256 the committed freeze record names.
Reads the four measured columns and successful_requests/errored_requests of the cells' rows and nothing else.
OUT.json holds third-party values and is never committed.
"""
import collections, hashlib, json, os, statistics as st, sys

import pyarrow.parquet as pq
import yaml

M = {"median_ttft_ms": "ttft_median", "median_itl_ms": "itl_median", "median_tpot_ms": "tpot_median", "output_tput_per_gpu": "output_tok/sec"}


def main():
    cells, data, freeze, out, files = yaml.safe_load(open(sys.argv[1])), sys.argv[2], json.load(open(sys.argv[3])), sys.argv[4], sys.argv[5:]
    for f in files:
        if hashlib.sha256(open(f, "rb").read()).hexdigest() != freeze["predictions"][os.path.basename(f)]:
            raise SystemExit(f + " is not the frozen file")
    table, meas = {}, {}
    for c in cells:
        path, _, i = c["measured"]["records"][0].rpartition(":")
        if path not in table:
            table[path] = pq.read_table(data + "/" + path, columns=list(M.values()) + ["successful_requests", "errored_requests"]).to_pylist()
        r = table[path][int(i)]
        ok, bad = float(r["successful_requests"] or 0), float(r["errored_requests"] or 0)
        meas[c["id"]] = dict({m: float(r[k]) if r[k] is not None else None for m, k in M.items()}, failed=bad / max(ok + bad, 1))
        if meas[c["id"]]["output_tput_per_gpu"]:
            meas[c["id"]]["output_tput_per_gpu"] /= c["gpus"]
    json.dump(meas, open(out, "w"))
    C = {c["id"]: c for c in cells}
    print("dropped, more than 5%% failed: %d" % sum(m["failed"] > .05 for m in meas.values()))
    groups = collections.defaultdict(list)
    for i, c in C.items():
        if meas[i]["failed"] <= .05:
            groups[c["hardware"], c["tp"], c["concurrency"]].append(i)
    for f in files:
        e = collections.defaultdict(list)
        n = 0
        for line in open(f):
            p = json.loads(line)
            c, m = C[p["id"]], meas[p["id"]]
            if not p["m"]:
                n += 1
                continue
            if m["failed"] > .05:
                continue
            for k in ("all", c["hardware"], "%s tp%d" % (c["hardware"], c["tp"]), "%s c%d" % (c["hardware"], c["concurrency"]), c["hardware"] + " v" + c["version"]):
                e[k].append([p["m"][x] / m[x] - 1 if m[x] else None for x in M])
        print("\n%s: %d without a prediction\n%-20s %4s  median |error| %% TTFT ITL TPOT tput   | signed" % (os.path.basename(f), n, "", "n"))
        for k, v in sorted(e.items()):
            col = [[x for x in y if x is not None] for y in zip(*v)]
            print("%-20s %4d  %s   | %s" % (k, len(v), " ".join("%5.1f" % (100 * st.median(map(abs, y))) if y else "-" for y in col), " ".join("%+6.1f" % (100 * st.median(y)) if y else "-" for y in col)))
    print("\nspread of measured rows of one server shape and load across releases (median |value/median - 1|, %)")
    print(" ".join("%5.1f" % (100 * st.median([abs(meas[i][x] / st.median([meas[j][x] for j in g if meas[j][x]]) - 1) for g in groups.values() if len(g) > 2 for i in g if meas[i][x]])) for x in M))


main()
