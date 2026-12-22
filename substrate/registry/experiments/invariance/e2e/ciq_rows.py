#!/usr/bin/env python3
"""The measured rows of the ConfigIQ cells, in blis score's own form (--measured FILE).

    python3 -I ciq_rows.py CELLS.yaml DATADIR OUT.json

DATADIR holds the downloaded revision's pinned files (manifest.json and pairs/*/ground_truth.parquet), the
directory `ledger ingest-configiq -data` checked against sources.yaml. For each cell, the record its
measured.records names ("pairs/<pair>/ground_truth.parquet:<row>") is read, and its four gated metrics are
written: median TTFT, ITL and TPOT in ms (the dataset's units) and output tokens/s per GPU (the row's
output_tok/sec over the cell's GPUs). The output holds third-party values: it is a scoring input, never
committed (X12). Reading Parquet needs pyarrow.
"""
import json, sys

import pyarrow.parquet as pq
import yaml


def main(argv):
    if len(argv) != 3:
        print(__doc__, file=sys.stderr)
        return 2
    cells = yaml.safe_load(open(argv[0]))
    data, out = argv[1], argv[2]
    tables = {}
    res = {}
    for c in cells:
        rows = []
        for rec in c["measured"]["records"]:
            path, _, idx = rec.rpartition(":")
            if path not in tables:
                tables[path] = pq.read_table("%s/%s" % (data, path)).to_pylist()
            r = tables[path][int(idx)]
            if r["measurement_kind"] != "aggregate":
                raise SystemExit("%s: %s is not a summary row" % (c["id"], rec))
            f = lambda k: None if r[k] is None else float(r[k])
            tput = f("output_tok/sec")
            rows.append({"commit": r["version"], "metrics": {
                "median_ttft_ms": f("ttft_median"), "median_itl_ms": f("itl_median"),
                "median_tpot_ms": f("tpot_median"),
                "output_tput_per_gpu": None if tput is None else tput / c["gpus"]}})
        res[c["id"]] = rows
    with open(out, "w") as fh:
        json.dump({"cells": res}, fh, sort_keys=True, separators=(",", ":"))
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
