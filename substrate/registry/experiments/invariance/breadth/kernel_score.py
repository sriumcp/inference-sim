"""kernel_score: hand a kernel fit's per-row predictions to `blis score --kernel` and return its scores.

The scoring (per-family table, per-group medians, gates K1-K3) lives in Go only (sim/score/kernel.go,
DESIGN_R4 R2). This module only arranges the fit's rows as the scorer's input document and runs it.

    rows: one per measured kernel row; columns group, family, t (measured seconds), sigma (per-row
          noise sigma), sigma_measured (whether sigma came from the row's own family), and the
          predictions in, S1, S2 (None when the row was not in a test fold).
"""
from __future__ import annotations

import json
import math
import os
import subprocess

REPO = os.path.abspath(os.path.join(os.path.dirname(__file__), *[".."] * 5))


def _col(xs):
    return [None if (x is None or (isinstance(x, float) and math.isnan(x))) else float(x) for x in xs]


def score_input(D, preds, offsets=None, at_bound=()):
    """The scorer's input document. preds: {"in": array, "S1": array, "S2": array} aligned with D's rows;
    offsets: {family: hierarchical offset}; at_bound: fitted coefficient names at a physical bound."""
    return {
        "rows": {
            "group": [str(x) for x in D["group"]], "family": [str(x) for x in D["family"]],
            "t": _col(D["t"]), "sigma": _col(D["sigma"]), "sigma_measured": _col(D["sigma_measured"].astype(float)),
            **{k: _col(preds[k]) for k in ("in", "S1", "S2")},
        },
        "offsets": {str(k): float(v) for k, v in (offsets or {}).items()},
        "at_bound": list(at_bound),
    }


def blis_binary():
    """A blis built from this tree (go build; cached by Go's build cache)."""
    out = os.path.join(os.path.expanduser("~/.cache/blis-invariance/bin"), "blis-score")
    subprocess.run(["go", "build", "-o", out, "."], cwd=REPO, check=True)
    return out


def score(doc, blis=None):
    """Run `blis score --kernel` on the document; return its JSON."""
    p = subprocess.run([blis or blis_binary(), "score", "--kernel", "--input", "-"], input=json.dumps(doc).encode(),
                       capture_output=True, check=False)
    if p.returncode != 0:
        raise RuntimeError(f"blis score --kernel failed: {p.stderr.decode(errors='replace')[-2000:]}")
    return json.loads(p.stdout)
