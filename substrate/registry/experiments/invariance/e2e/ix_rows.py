"""ix_rows.py: the InferenceX dev rows {"cells": {id: rows}} that `blis score --measured` reads.

    ~/.cache/blis-invariance/venv/bin/python -I e2e/ix_rows.py REPO_ROOT OUT.json

Reads sim/score/testdata/r3-dev-input.json.gz (split dev), keeps the InferenceX cells (id ix-*) and drops
every held-out family of PREREG3 section 3 on vLLM (the same rule as r4fit/joint.py dev_only and
ix_rows). Nothing held-out is read or written. Byte-identical to the file the round-4 rescore used.
"""
import gzip
import json
import os
import sys

HELDOUT_VLLM = ("gemma-4-31b", "kimi-k2.5", "qwen3.5-397b")


def main():
    repo, out = sys.argv[1:3]
    src = json.load(gzip.open(os.path.join(repo, "sim/score/testdata/r3-dev-input.json.gz")))
    assert src["split"] == "dev", src["split"]
    cells = {}
    for c in src["cells"]:
        if not c["id"].startswith("ix-"):
            continue
        if any(c["model"].startswith(m) or m in c["id"] for m in HELDOUT_VLLM):
            continue
        cells[c["id"]] = c["rows"]
    with open(out, "w") as f:
        json.dump({"cells": cells}, f)
    print(f"ix_rows: {len(cells)} InferenceX dev cells -> {out}", file=sys.stderr)


main()
