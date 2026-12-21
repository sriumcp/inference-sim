import json, math, os, sys
INV = sys.argv[1]
sys.path.insert(0, os.path.join(INV, "r4fit"))
import joint as J, triage as T
work = J.WORK; blis = os.path.join(work, "blis"); theta = J.load_theta()
import fastpath_guard
J.GUARD_SHA = fastpath_guard.check_binary(blis, J.REPO, os.environ.get('BLIS_SHA'))
ix = J.ix_rows(["gpt-oss-120b", "minimax-m2.5", "deepseek-v4-pro", "minimax-m3-mxfp8"])
cells, _, _ = T.base(blis, work, ix, "/tmp/w5/sgl-rows.json")
mm = [c for c in cells if getattr(c, "diag", False)]
E = J.E2E(blis, theta, mm)
th, tp = theta["t_host"].value, theta["t_pyop"].value
cases = {"tf0.25": {"t_frame": 0.25}, "tf0.05": {"t_frame": 0.05},
         "host_x0.1": {"t_frame": 0.1 * tp, "t_pyop": 0.1 * tp, "t_host": 0.1 * th}}
out = {}
for name, ov in cases.items():
    s = E.sims(ov)
    for c in mm:
        m = "median_itl_ms"
        if (s.get(c.id) or {}).get(m):
            out.setdefault(c.id, {})[name] = [round(s[c.id][m], 3), round(100 * math.log(s[c.id][m] / c.measured[m]), 1)]
json.dump(out, open(sys.argv[2], "w"), indent=1)
for k in sorted(out): print(k.replace("ix-minimax-m2.5-", ""), out[k])
