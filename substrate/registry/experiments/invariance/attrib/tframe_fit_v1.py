"""PREREG3 amendment 4, variant V1: the t_frame refit by the DECODE_GAP §6/§8 procedure, through a registry overlay
(no rebuild per grid value). Writes theta/v1-tframe-style overlays under /tmp/w4c/tframe and prints the grid.

    python3 attrib/tframe_fit_v1.py <blis> <repo root> <theta/v1-tframe/coefficients/layered/h200-tframe.yaml>
Measured values: IX_ROWS (default /tmp/w4c/ix-rows.json), {"cells": {id: rows}} of the InferenceX dev rows in
sim/score/testdata/r3-dev-input.json.gz (see w4/score_w4c.sh).
"""
import json, math, os, subprocess, sys
blis, repo = sys.argv[1], sys.argv[2]
R = "substrate/registry/experiments/invariance"
meas = {k: v[0]["metrics"] for k, v in json.load(open(os.environ.get("IX_ROWS", "/tmp/w4c/ix-rows.json")))["cells"].items()}
FIT = ["ix-minimax-m2.5-v0.22.0-tp4-1024x1024-c2", "ix-minimax-m2.5-v0.22.0-tp4-1024x1024-c4", "ix-minimax-m2.5-v0.22.0-tp4-8192x1024-c2"]
TMPL = open(os.path.join(repo, sys.argv[3])).read()
def sims(tf):
    d = f"/tmp/w4c/tframe/ov-{tf}"
    os.makedirs(d + "/coefficients/layered", exist_ok=True)
    open(d + "/coefficients/layered/h200-tframe.yaml", "w").write(TMPL.replace("value: 0.75", f"value: {tf}"))
    r = subprocess.run([blis, "score", "--cells", f"{R}/e2e/cells_dev.yaml", "--derived", f"{R}/e2e/derived_settings.yaml",
        "--server-logs", os.path.expanduser("~/.cache/blis-invariance/e2e/inferencex/serverlogs_dev"),
        "--cores", "standard,layered", "--only", ",".join(FIT), "--sims-only", "--registry-overlay", d], cwd=repo, capture_output=True, text=True)
    if r.returncode: sys.exit(r.stderr[-2000:])
    out = {}
    for l in r.stdout.splitlines():
        x = json.loads(l); m = (x.get("sim") or {}).get("metrics")
        if x.get("core") == "layered" and not m: sys.exit(json.dumps(x)[:800])
        if m and x.get("core") == "layered": out[x["id"]] = m
    return out
for tf in [2.9565130727421596, 2.0, 1.5, 1.25, 1.0, 0.75, 0.5, 0.25, 0.1]:
    s = sims(tf)
    obj = sum(abs(math.log(s[i]["median_itl_ms"] / meas[i]["median_itl_ms"])) for i in FIT) / len(FIT)
    print(f"t_frame {tf:.4f}  mean|log ITL ratio| {obj:.4f}  " + " ".join(f"{s[i]['median_itl_ms']:.2f}/{meas[i]['median_itl_ms']:.2f}" for i in FIT), flush=True)
