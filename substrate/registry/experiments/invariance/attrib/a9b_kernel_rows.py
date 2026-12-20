"""A9b kernel-row check: the vLLM Marlin MoE rows (r11a sample, moe table) priced at r11a with round 3's schedule (K parts in launch waves) and with Marlin's stripes (marlin_template.h:344-365@3b3ffc97). Usage: venv/bin/python attrib/a9b_kernel_rows.py <invariance dir>"""
import os, sys, numpy as np, pandas as pd
INV = os.environ.get("INV") or sys.argv[1]; ILP = float(os.environ.get("ILP", "1"))
sys.path[:0] = [os.path.join(INV, "breadth"), INV, os.path.join(INV, "r4fit")]
import joint as J
import run_breadth as rb, launch, lower_moe as LM
K = J.Kernel(); th = K.r11a_full()
orig_gemm, orig_exec = LM.gemm, LM._marlin_exec
ST = {"on": False, "tk": None}
def ex(*a, **k):
    r = orig_exec(*a, **k); ST["tk"] = r[0]; ST["grp"] = a[5]; return r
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
    iters = np.ceil(kt * part2 / grid)
    # group-aligned stripes where the scale group spans at least thread_k (marlin_template.h:367-374)
    gb = np.broadcast_to(np.asarray(ST["grp"], float), np.shape(iters)) / 16.0; tkb = tk / 16.0
    if np.shape(tkb) != np.shape(iters):
        tkb = np.broadcast_to(tkb, (A.n,))[idx] if idx is not None and np.size(tkb) == A.n else np.broadcast_to(tkb, np.shape(iters))
    if np.size(gb) == A.n and idx is not None and np.size(iters) != A.n:
        gb = gb[idx]
    q = np.where(gb >= tkb, gb / tkb, 1.0)
    iters = q * np.ceil(iters / q)
    r = part1 * kt + iters
    active = np.minimum(grid, np.ceil(work * kt / r))
    tot_tc = f["u_tc_bf16"].to_numpy() * f["units"].to_numpy(); tot_cc = f["u_cc"].to_numpy() * f["units"].to_numpy()
    f["u_tc_bf16"] = tot_tc * r / (work * kt); f["u_cc"] = tot_cc * r / (work * kt)
    f["units"] = active
    if "grid" in f: f["grid"] = active
    f["dep"] = np.where(np.mod(iters, kt) != 0, 4.0, 2.0)
    if ILP != 1: f["ilp"] = ILP
LM.gemm, LM._marlin_exec = gemm, ex
class A: per_family = 300           # the r11a sample: --per-family 300 --stratify regimes (PREREG3 §5)
a = A(); a.only = "moe"; a.sku = "h200_sxm"; a.no_lower_cache = True; a.stratify = "regimes"


def moe_table(on):
    """The r11a sample's moe table (seed-0 sampling as run_breadth), lowered with Marlin's schedule on or off:
    (rows, launches) as table_sample returns them."""
    ST["on"] = on
    group, fn, loader = rb.tables()[("moe", "moe")]
    d0 = loader(a.sku) if loader else rb.common.load(a.sku, "moe", "moe")
    return rb.table_sample_strat(a, "moe", "moe", group, fn, d0, lambda m: None)


def main():
    import torch
    out = {}
    for on in (False, True):
        D, L = moe_table(on)
        fam = D["family"].astype(str)
        keep = np.nonzero((fam.str.contains("vllm") & fam.str.contains("marlin")).to_numpy())[0]
        X = rb.X_of(rb.subset(L, keep), np.arange(len(keep)))
        p = K.model.predict(torch.as_tensor(th), X).numpy()
        out[on] = pd.DataFrame({"family": fam.to_numpy()[keep], "e": np.log(p / D["t"].to_numpy()[keep])})
    for on in (False, True):
        o = out[on]
        print("stripes" if on else "waves  ", "ILP", ILP)
        print(pd.DataFrame({"median": o.groupby("family").e.median(),
                            "med|e|": o.assign(x=o.e.abs()).groupby("family").x.median()}).round(3).to_string())


if __name__ == "__main__":
    main()
