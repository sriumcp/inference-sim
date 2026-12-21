import sys, os, json, gzip
R = sys.argv[1]
sys.path.insert(0, R); sys.path.insert(0, os.path.join(R, "breadth"))
os.chdir(R)
import numpy as np, pandas as pd
import lower_gemm as LG
LG.copies = lambda df: (np.full(len(df), 1e6), np.ones(len(df), bool))  # step/compose.py:72 (cold weights)
rows = []
for n, k in ((2048, 3072), (3072, 1536), (1024, 3072), (3072, 768), (7168, 16384), (24576, 1536)):
    for m in (1, 2, 3, 4, 5, 7, 8, 16, 17, 31, 32, 64, 100, 128, 129, 256, 1000, 1024, 4096, 8192):
        rows.append(dict(m=m, n=n, k=k, gemm_dtype="fp8_block", kernel_source="CutlassFp8BlockScaledMMKernel",
                         collection="vllm/0.31.0", fw="vllm"))
df = pd.DataFrame(rows)
out = LG.gemm(df)
print(type(out)); print(out.columns.tolist() if hasattr(out,"columns") else [type(x) for x in out])
g = out[out["name"] == "gemm"]
cols = ["grid", "occ", "units", "u_tc_fp8", "u_cc", "ilp", "u_chain", "hbm_bytes", "l2_bytes"]
print(out["name"].unique())
for i in (0, 3, 4, 10, 25):
    r = g[g["row"] == i].iloc[0]
    print(rows[i]["m"], rows[i]["n"], rows[i]["k"], {c: float(r[c]) for c in cols})
cases = []
for _, r in g.iterrows():
    x = rows[int(r["row"])]
    cases.append({"m": x["m"], "n": x["n"], "k": x["k"], **{c: float(r[c]) for c in cols}})
json.dump({"source": "substrate/registry/experiments/invariance/breadth/lower_gemm.py gemm() main launch for kernel_source "
           "CutlassFp8BlockScaledMMKernel (lowering/vllm_fp8_linear.py cutlass_fp8_block_configs; collection vllm/0.31.0, whose "
           "blockwise dispatch equals the pin's, scaled_mm_blockwise_sm90_fp8_dispatch.cuh:205-224@3b3ffc97), copies as "
           "step/compose.py:72 sets them; written by a development-time script", "cases": cases},
          gzip.open(sys.argv[2], "wt"), separators=(",", ":"))
