"""A9: split the layered core's TP-dependent ITL excess between the experts role and the rest.

For each TP, prices a B=4 decode step at context 1500 role by role (go test TestLayeredMarlinRoleReport,
BLIS_A9_REPORT=1), takes the measured median ITL of the TP's 1024x1024 c4 cells from the dev score, and
solves measured = a*experts + rest + c by least squares (and measured = a*experts + b*rest).

python3 w4/a9_decompose.py w4/score-dev-gptoss-layered.json   (run from the invariance directory)
"""
import gzip, json, os, re, subprocess, sys
import numpy as np

root = os.path.abspath(os.path.join(os.path.dirname(__file__), *[".."] * 5))

def engine_pkg(suffix):
    """The import path of the one package of this module whose path ends in suffix (found with
    go list, so no path of an engine module is named here)."""
    out = subprocess.run(["go", "list", "./..."], cwd=root, check=True, capture_output=True, text=True).stdout.split()
    hit = [p for p in out if p.endswith(suffix)]
    assert len(hit) == 1, (suffix, hit)
    return hit[0]

score = json.load(gzip.open(sys.argv[1], "rt") if sys.argv[1].endswith(".gz") else open(sys.argv[1]))
rows = []
for tp in (1, 2, 4, 8):
    meas = [c["measured"]["median_itl_ms"] for c in score["cells"]
            if re.search(rf"-tp{tp}-1024x1024-c4$", c["id"])]
    out = subprocess.run(["go", "test", engine_pkg("/core/kernelmodel"), "-run", "TestLayeredMarlinRoleReport", "-v"],
                         cwd=root, env={**os.environ, "BLIS_A9_REPORT": "1", "BLIS_A9_TP": str(tp)},
                         capture_output=True, text=True, check=True).stdout
    m = re.search(r"TP\d+ B4 ctx1500 layered (\d+)us.*?\n\s+device/host us:(.*)", out)
    roles = {k: float(g) for k, g, _ in re.findall(r" (\w+) (\d+)/(\d+)", m.group(2))}
    total, ex = float(m.group(1)), roles["experts"]
    rows.append((tp, 1e3 * float(np.mean(meas)), total, ex, total - ex))
    print(f"TP{tp}: measured {rows[-1][1]:.0f} us (n={len(meas)}), layered {total:.0f} (experts {ex:.0f}, rest {total-ex:.0f})")
y = np.array([r[1] for r in rows]); E = np.array([r[3] for r in rows]); R = np.array([r[4] for r in rows])
(a, c), *_ = np.linalg.lstsq(np.c_[E, np.ones_like(E)], y - R, rcond=None)
(a2, b2), *_ = np.linalg.lstsq(np.c_[E, R], y, rcond=None)
print(f"measured = {a:.3f}*experts + rest + {c:.0f} us   residuals {np.round(a*E + R + c - y)}")
print(f"measured = {a2:.3f}*experts + {b2:.3f}*rest   residuals {np.round(a2*E + b2*R - y)}")
