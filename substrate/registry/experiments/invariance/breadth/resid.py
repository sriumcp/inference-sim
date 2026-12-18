"""Residual diagnostic for one group at a results JSON's fitted theta: log(pred/meas) by shape bins."""
import json, sys, os
import numpy as np, pandas as pd, torch
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__))); sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
import common, launch, run_breadth
res, dname, table, fams = sys.argv[1], sys.argv[2], sys.argv[3], sys.argv[4].split(",")
by = sys.argv[5].split(",") if len(sys.argv) > 5 else ["m", "k"]
r = json.load(open(res)); th = r["forms"]["waves"]["theta"]
theta = torch.as_tensor([th[n] for n in launch.NAMES])
group, fn, loader = run_breadth.tables()[(dname, table)]
d = loader("h200_sxm") if loader else common.load("h200_sxm", dname, table)
d["family"] = run_breadth.family_of(d, table)
d = d[d.family.str.contains("|".join(fams))].sample(frac=1, random_state=1).groupby("family").head(1500).reset_index(drop=True)
L = fn(d)
p = launch.row_time(theta, launch.tensors(L), launch.Chip(), len(d), "waves").numpy()
d["lr"] = np.log(p / d.t)
for b in by:
    d[b + "_bin"] = pd.qcut(np.log2(d[b].astype(float) + 1), 5, duplicates="drop")
pd.set_option("display.width", 200)
for f, g in d.groupby("family"):
    print(f"== {f}  n={len(g)} median log(pred/meas)={g.lr.median():.3f}")
    for b in by:
        print(g.groupby(b + "_bin", observed=True)["lr"].median().round(3).to_string())
