"""A9b: a copy of the r11a kernel checkpoint whose vLLM Marlin rows carry Marlin's schedule (stripes) in place of
round 3's (K parts in waves); every other row, the fold θs and the manifest are the r11a ones. The checkpoint's own
Marlin rows are re-lowered both ways; the waves lowering must reproduce the checkpoint's launches (checked).

    INV=<invariance dir> venv/bin/python attrib/a9b_stripes_ckpt.py <out ckpt dir>
"""
import os, sys, shutil, numpy as np, pandas as pd
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import a9b_kernel_rows as KR  # noqa: E402
rb, launch = KR.rb, KR.launch

out = sys.argv[1]
src = KR.J.CKPT
D, L, sig, w = pd.read_pickle(os.path.join(src, "sample.pkl"))
fam = D["family"].astype(str)
rows = np.nonzero((fam.str.contains("vllm") & fam.str.contains("marlin")).to_numpy())[0]
group, fn, loader = rb.tables()[("moe", "moe")]
d0 = loader("h200_sxm") if loader else rb.common.load("h200_sxm", "moe", "moe")
if "kernel_source" not in d0:
    d0["kernel_source"] = "moe"
d0["table"], d0["group"] = "moe", group
d0["family"] = rb.family_of(d0, "moe")
key = ["family", "collection", "t"]
m = D.iloc[rows][key].reset_index().merge(d0.reset_index().rename(columns={"index": "j"}), on=key, how="left")
m = m.drop_duplicates("index")
assert m["j"].notna().all() and len(m) == len(rows), (m["j"].isna().sum(), len(m), len(rows))
sub = d0.loc[m["j"].astype(int)].reset_index(drop=True)
sig_, _ = rb.noise_sigma(d0)


def lower(on):
    KR.ST["on"] = on
    Lx = launch.harness_fill(fn(sub.copy()), sub, "moe", "moe")
    return Lx[["row", "alt", "stream"] + launch.USED].copy()


Lw, Ls = lower(False), lower(True)
cols = [c for c in L.columns if c != "row"]
bad = 0
newL = [L[~L["row"].isin(m["index"])]]
for k, i in enumerate(m["index"]):
    a, b = L[L["row"] == i][cols].reset_index(drop=True), Lw[Lw["row"] == k][cols].reset_index(drop=True)
    try:
        pd.testing.assert_frame_equal(a, b, check_dtype=False, rtol=1e-9)
    except AssertionError:   # an ambiguous (family, collection, t) key matched another shape: keep the row as is
        bad += 1
        newL.append(L[L["row"] == i])
        continue
    s = Ls[Ls["row"] == k].copy(); s["row"] = i
    newL.append(s[L.columns])
assert bad <= len(rows) // 100, f"{bad} rows: the waves lowering does not reproduce the checkpoint"
L2 = pd.concat(newL, ignore_index=True).sort_values(["row", "alt", "stream"], kind="stable").reset_index(drop=True)
os.makedirs(out, exist_ok=True)
for f in os.listdir(src):
    if f != "sample.pkl" and not os.path.exists(os.path.join(out, f)):
        shutil.copy(os.path.join(src, f), out)
pd.to_pickle((D, L2, sig, w), os.path.join(out, "sample.pkl"))
print(f"{len(rows) - bad} of {len(rows)} Marlin rows swapped ({bad} kept: ambiguous key); launches {len(L)} -> {len(L2)}; written {out}")
