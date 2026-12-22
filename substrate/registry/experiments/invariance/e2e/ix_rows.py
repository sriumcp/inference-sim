#!/usr/bin/env python3
"""InferenceX measured rows in `blis score --measured`'s form: {"cells": {id: rows}}.

usage: ix_rows.py SCORE_INPUT.json.gz OUT.json   (sim/score/testdata/r3-dev-input.json.gz or r3-heldout-input.json.gz)

Takes the cells of source inferencex and their rows as stored (the round-3 extraction; the freeze record of
round 4 names this file and its sha256 as the held-out InferenceX input). Prints counts only.
"""
import gzip, json, sys
d = json.load(gzip.open(sys.argv[1]))
out = {c["id"]: c["rows"] for c in d["cells"] if c.get("source") == "inferencex"}
json.dump({"cells": out}, open(sys.argv[2], "w"), indent=1, sort_keys=True)
print(len(out), "cells,", sum(len(v) for v in out.values()), "rows")
