"""A9b kernel-row check: the vLLM Marlin MoE rows (r11a sample, moe table) priced at r11a with round 3's schedule (K parts in launch waves) and with Marlin's stripes (marlin_template.h:344-365@3b3ffc97). Usage: venv/bin/python attrib/a9b_kernel_rows.py <invariance dir>"""
import os, sys, numpy as np, pandas as pd
INV = sys.argv[1]; ILP = float(os.environ.get("ILP", "1"))
sys.path[:0] = [os.path.join(INV, "breadth"), INV, os.path.join(INV, "r4fit")]
import joint as J
import run_breadth as rb, launch, lower_moe as LM
K = J.Kernel(); th = K.r11a_full()
orig_gemm, orig_exec = LM.gemm, LM._marlin_exec
ST = {"on": False, "tk": None}
def ex(*a, **k):
    r = orig_exec(*a, **k); ST["tk"] = r[0]; return r
def gemm(A, mask, name, **kw):
    orig_gemm(A, mask, name, **kw)
    if not (ST["on"] and name.startswith("marlin_moe_w") and LM.C_MARLIN_EXEC in str(kw.get("cite", ""))):
        return
    f = A.frames[-1]; idx = f["row"].to_numpy() if "row" in f else None
    m_tiles = np.asarray(kw["m_tiles"], float); BN = np.asarray(kw["BN"], float); Kk = np.asarray(kw["K"], float)
    N = np.asarray(kw["N"], float); occ = np.asarray(kw["occ"], float); tk = np.asarray(ST["tk"], float)
    work = np.maximum(m_tiles * np.ceil(N / BN), 1.0); kt = np.ceil(Kk / tk); grid = LM.SMS * occ
    if idx is not None and len(np.atleast_1d(work)) > len(f):
        work, kt, grid = [np.broadcast_to(x, (A.n,))[idx] for x in (work, kt, grid)]
    part2 = np.where(work > grid, np.mod(work, grid), work)
    part2 = np.where((work > grid) & (part2 * 3 <= grid), part2 + grid, part2)
    part1 = np.where(work > grid, (work - part2) / grid, 0)
    iters = np.ceil(kt * part2 / grid); r = part1 * kt + iters
    active = np.minimum(grid, np.ceil(work * kt / r))
    tot_tc = f["u_tc_bf16"].to_numpy() * f["units"].to_numpy(); tot_cc = f["u_cc"].to_numpy() * f["units"].to_numpy()
    f["u_tc_bf16"] = tot_tc * r / (work * kt); f["u_cc"] = tot_cc * r / (work * kt)
    f["units"] = active
    if "grid" in f: f["grid"] = active
    f["dep"] = np.where(np.mod(iters, kt) != 0, 4.0, 2.0)
    if ILP != 1: f["ilp"] = ILP
LM.gemm, LM._marlin_exec = gemm, ex
class A: per_family = 600
a = A(); a.only = "moe"; a.sku = "h200_sxm"; a.no_lower_cache = True
tabs = rb.tables()
group, fn, loader = tabs[("moe", "moe")]
d0 = loader(a.sku) if loader else rb.common.load(a.sku, "moe", "moe")
out = {}
for on in (False, True):
    ST["on"] = on
    r = rb.table_sample(a, "moe", "moe", group, fn, d0.copy(), lambda m: None)
    D, L = r
    fam = D["family"].astype(str)
    keep = np.nonzero((fam.str.contains("vllm") & fam.str.contains("marlin")).to_numpy())[0]
    Ls = rb.subset(L, keep)
    import torch
    X = rb.X_of(Ls, np.arange(len(keep)))
    p = K.model.predict(torch.as_tensor(th), X).numpy()
    e = np.log(p / D["t"].to_numpy()[keep])
    out[on] = pd.DataFrame({"family": fam.to_numpy()[keep], "e": e, "T": D.index.to_numpy()[keep]})
for on in (False, True):
    g = out[on].groupby("family")["e"]
    print("stripes" if on else "waves  ", "ILP", ILP)
    print(pd.DataFrame({"median": g.median(), "med|e|": out[on].assign(a=out[on].e.abs()).groupby("family")["a"].median()}).round(3).to_string())
