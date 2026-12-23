"""PREREG3 amendment M.5-6: the kernel-only refit of eps_mma2 and gates GM1-GM3 (dev kernel rows only).

    venv/bin/python -I attrib/marlin_refit.py <rows.json> <old.json> <new.json> <out.json>

rows.json: attrib/marlin_rows.py. old.json / new.json: the Go harnesses' prices (TestMarlinRowsHarness of the vLLM
engine's kernelmodel package, TestSGLangMarlinRowsHarness in cmd), merged {"eps": [...], "pred": {id: [...]}};
old at r11a's eps_mma2 (0.383) under the old form (one column; a build with -ldflags
"-X .../motif/moe.marlinLockstepBuild=0"), new at 0.383 then at every eps of the grid (the default build). The other families
eps_mma2 reaches are the r11a sample's (r4fit/joint.py Kernel), priced by the round-3 evaluator (unchanged form).
Loss: Huber 0.5 on log(pred/meas), rows weighted to sum 1 per family, families equal; the minimum over the grid
(step 0.001 in the band [0.2, 1.0]) is the exact 1-D minimum to the grid's resolution.
"""
import json
import os
import sys

import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.join(os.path.dirname(HERE), "r4fit"))
import joint  # noqa: E402

BAND = (0.2, 1.0)
# r11a-sample families that are the declared Marlin families (priced here by Go, not the round-3 evaluator).
DECLARED = {"moe/sglang_marlin_moe/int4_wo", "moe/sglang_marlin_moe/w4a16_mxfp4",
            "moe/sglang_marlin_moe_situ_as_silu/w4a16_mxfp4",  # the rerun's deviation (marlin_rows.py)
            "moe/vllm_compressedtensorswna16marlinmoe_marlin_marlinexperts/int4_wo",
            "moe/vllm_compressedtensorswna16moe_marlin_marlinexperts/int4_wo",
            "moe/vllm_compressedtensorsw4a4mxfp4moe_marlin_marlinexperts_situ_as_silu/w4a16_mxfp4"}


def main():
    rows = {r["id"]: r for r in json.load(open(sys.argv[1]))}
    old, new = json.load(open(sys.argv[2])), json.load(open(sys.argv[3]))
    eps = np.array(new["eps"][1:])
    fams = {}  # family -> (log err matrix [rows, grid], weights, log err at r11a old form)
    for fam in sorted({rows[i]["family"] for i in new["pred"]}):
        ids = [i for i in new["pred"] if rows[i]["family"] == fam]
        m = np.array([rows[i]["ms"] * 1e-3 for i in ids])
        P = np.array([new["pred"][i][1:] for i in ids])
        fams["go:" + fam] = (np.log(P / m[:, None]), np.full(len(ids), 1 / len(ids)),
                             np.log(np.array([old["pred"][i][0] for i in ids]) / m), ids)
    K = joint.Kernel()
    th = K.r11a_full(); th[K.names.index('eps_mma2')] = np.log(0.348)  # amendment N baseline: h200-r12m
    k = K.names.index("eps_mma2")
    ogs = [i for i, f in enumerate(K.fams) if "gptossmxfp4moe_triton" in f]  # amendment R: wgmma, not mma.sync
    rr = np.where(np.isin(K.fam_codes, ogs))[0]
    e0 = np.log(K.pred(th, rr) / K.t[rr])
    K.L.loc[K.L['row'].isin(rr), 'mma_v2'] = 0.0
    K._X.clear()
    e1 = np.log(K.pred(th, rr) / K.t[rr])
    print("GR", "median |err| %.4f -> %.4f signed %.3f -> %.3f n %d" % (
        np.median(abs(e0)), np.median(abs(e1)), np.median(e0), np.median(e1), len(rr)))
    allr = np.arange(len(K.t))
    p0 = K.pred(th, allr)
    th2 = th.copy(); th2[k] += np.log(1.2)
    reach = np.abs(np.log(K.pred(th2, allr) / p0)) > 1e-6
    fam_of = np.array(K.fams)[K.fam_codes]
    for fam in sorted(set(fam_of[reach]) - DECLARED):
        r = np.where(fam_of == fam)[0]
        cols = []
        for e in eps:
            t = th.copy(); t[k] = np.log(e)
            cols.append(np.log(K.pred(t, r) / K.t[r]))
        fams["py:" + fam] = (np.array(cols).T, K.wn[r], np.log(p0[r] / K.t[r]), None)
    marlin = [f for f in fams if f.startswith("go:")]

    def loss(names):
        return sum((fams[f][1][:, None] * joint.huber(fams[f][0])).sum(0) for f in names)

    def s2(f, j):
        return float(np.median(np.abs(fams[f][0][:, j])))

    res = {"families": {}, "grid": [float(eps[0]), float(eps[-1]), len(eps)]}
    j = int(np.argmin(loss(list(fams))))
    res["eps_mma2"] = float(eps[j])
    res["in_band_interior"] = bool(BAND[0] < eps[j] < BAND[1])
    for f in fams:
        jf = int(np.argmin(loss([g for g in fams if g != f])))
        res["families"][f] = {"S2_before": float(np.median(np.abs(fams[f][2]))), "S2_after": s2(f, jf),
                              "eps_fold": float(eps[jf]), "n": len(fams[f][1])}
    F = res["families"]
    mean = lambda names, key: float(np.mean([F[f][key] for f in names]))  # noqa: E731
    res["GM1"] = {"before": mean(marlin, "S2_before"), "after": mean(marlin, "S2_after")}
    res["GM1"]["pass"] = res["GM1"]["after"] <= res["GM1"]["before"]
    res["GM3"] = {f: F[f]["S2_after"] - F[f]["S2_before"] for f in fams}
    res["GM3_pass"] = all(v <= 0.01 for v in res["GM3"].values())
    # GM2: Kimi shape, T >= 1024, both engines; signed median error per TP, before and at the fit.
    tp = {}
    for f in marlin:
        E, _, B, ids = fams[f]
        for n, i in enumerate(ids):
            r = rows[i]
            if (r["H"], r["I"], r["E"], r["topk"]) == (7168, 2048, 384, 8) and r["T"] >= 1024 and r["tp"] <= 8:
                tp.setdefault(r["tp"], ([], []))
                tp[r["tp"]][0].append(B[n]); tp[r["tp"]][1].append(E[n, j])
    tps = sorted(tp)
    med = {w: [float(np.median(tp[t][w])) for t in tps] for w in (0, 1)}
    slope = {w: float(np.polyfit(np.log2(tps), med[w], 1)[0]) for w in (0, 1)}
    res["GM2"] = {"tp": tps, "before": med[0], "after": med[1], "slope_before": slope[0], "slope_after": slope[1],
                  "tp1_minus_tp8_before": med[0][0] - med[0][tps.index(8)],
                  "tp1_minus_tp8_after": med[1][0] - med[1][tps.index(8)]}
    g = res["GM2"]
    g["pass"] = abs(g["tp1_minus_tp8_after"]) < abs(g["tp1_minus_tp8_before"]) and abs(slope[1]) < abs(slope[0])
    json.dump(res, open(sys.argv[4], "w"), indent=1)
    print(json.dumps({k: v for k, v in res.items() if k != "families"}, indent=1))
    for f, v in F.items():
        print("%-100s S2 %.3f -> %.3f  (fold eps %.3f, n %d)" % (f, v["S2_before"], v["S2_after"], v["eps_fold"], v["n"]))


if __name__ == "__main__":
    main()
