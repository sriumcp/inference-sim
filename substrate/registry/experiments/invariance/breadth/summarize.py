"""Summarise a breadth results JSON: per group, worst families, error budget, coefficients."""
import json
import sys

import numpy as np
import pandas as pd

r = json.load(open(sys.argv[1]))
pd.set_option("display.width", 200); pd.set_option("display.max_colwidth", 60)
print(f"rows={r['n_rows']} families={r['n_families']}")
for form, f in r["forms"].items():
    t = pd.DataFrame(f["per_family"])
    t["gap"] = t["in"] / t["floor"].clip(lower=1e-3)
    g = t.groupby("group").agg(fams=("family", "size"), floor=("floor", "median"), insample=("in", "median"),
                               S1=("S1", "median"), S2=("S2", "median"), bias=("bias_in", "median"))
    # error budget: share of total weighted (equal per family) median error, by group
    g["budget_%"] = (t.groupby("group")["in"].sum() / t["in"].sum() * 100).round(1)
    print(f"\n=== {form}: tau={f['tau']:.3f}  at_bound={f.get('at_bound')}")
    print(g.round(3).to_string())
    print(f"all families: median in={t['in'].median():.3f} S1={t['S1'].median():.3f} S2={t['S2'].median():.3f}"
          f"  S2/in={np.median(t['S2']/t['in']):.2f}  families within 2x floor: {(t['gap']<=2).sum()}/{len(t)}")
    print("worst 12 families (in-sample):")
    print(t.nlargest(12, "in")[["family", "in", "S2", "bias_in", "floor"]].round(3).to_string(index=False))
    print("theta:", {k: float(f"{np.exp(v):.3g}") for k, v in f["theta"].items()})
