#!/usr/bin/env python3
"""Fit the two Python-dispatch costs of vLLM's uncompiled architectures from measured engine iterations.

    python scripts/fit_host_eager_dispatch.py --rows ROWS.csv --eager-a A.csv --eager-b B.csv --region-a C.csv --region-b D.csv
        --eager-at 50 100 --region-at 500 1000 --ceiling 512

WHAT IS FITTED. A MiniMax-M3 vLLM step that carries a prefill runs one of two ways. Up to the capture ceiling it
replays a breakable CUDA graph: the graph is cut at every eager region (one per attention layer, the indexer and the
attention), and each region runs with Python dispatch. Above the ceiling nothing is captured and every op pays Python
dispatch. Measured steps show both: about 35 ms above a decode step for steps of at most 512 tokens and a flat 140 ms
for every step above 512 tokens up to 4,096, however many tokens or how much context. A decode-only step replays a FULL
graph and pays neither (the kernel prices those at 0.88 of measured, the same as without these terms).

    host_launch_eager_per_kernel   microseconds of dispatch per launch of an uncompiled step above the ceiling,
                                   the entry the kernel already reads for DeepSeek-V4.1 (92.87 us, derived on an
                                   enforce-eager run). Fitted here on the M3 rows above the ceiling.
    host_eager_region              microseconds of dispatch per eager region of a breakable capture, charged to a
                                   step that replays piecewise. Fitted on the M3 rows at or below the ceiling,
                                   with the dispatch value above held at its fitted value.

THE FORM. The kernel's prediction is linear in each value (it is charged once per launch or once per region of the
step), so a row scored twice at two values gives its own count: slope = (pred_b - pred_a) / (b - a). A value is the
grid point that minimises the median |log(pred / measured)| over the rows the term applies to. The interval is the
2.5 and 97.5 percentiles of 400 bootstrap resamples of the rows (one run, so it understates the spread between runs;
the end-to-end gate is the check).

INPUT. ROWS.csv: columns b_n_pre,b_ptok,b_pre_kv,b_n_dec,b_dec_kv,wall_s of one engine's iterations
(experiments/scripts/a22r/extract_live_iter.py of the research tree reads them from NVIDIA's AISimulate
forward-pass collection: nvidia--MiniMax-M3-NVFP4, b200-sxm, vllm 0.28.0, pure-tp4, concurrency 15). The four
priced CSVs hold `ms_pred` per row, from the kernel scoring those rows at the two values of each term.
"""
import argparse
import random

import numpy as np
import pandas as pd


def fit(measured, base, slope, rows, grid, seed=1, boots=400):
    def best(idx):
        errs = [np.median(np.abs(np.log(np.maximum(base[idx] + g * slope[idx], 1e-6) / measured[idx]))) for g in grid]
        return grid[int(np.argmin(errs))]
    idx = np.flatnonzero(rows)
    point = best(idx)
    rng = random.Random(seed)
    draws = sorted(best(np.array([idx[rng.randrange(len(idx))] for _ in idx])) for _ in range(boots))
    return point, draws[int(0.025 * boots)], draws[int(0.975 * boots)]


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--rows", required=True)
    for n in ("eager-a", "eager-b", "region-a", "region-b"):
        ap.add_argument("--" + n, required=True)
    ap.add_argument("--eager-at", nargs=2, type=float, required=True)
    ap.add_argument("--region-at", nargs=2, type=float, required=True)
    ap.add_argument("--ceiling", type=int, default=512)
    a = ap.parse_args()
    r = pd.read_csv(a.rows)
    measured = (r.wall_s * 1e3).to_numpy()
    tot = (r.b_ptok + r.b_n_dec).to_numpy()
    prefills = (r.b_n_pre > 0).to_numpy()
    above, below = prefills & (tot > a.ceiling), prefills & (tot <= a.ceiling)
    ea, eb = (pd.read_csv(f).ms_pred.to_numpy() for f in (a.eager_a, a.eager_b))
    es = (eb - ea) / (a.eager_at[1] - a.eager_at[0])
    d, dlo, dhi = fit(measured, ea - a.eager_at[0] * es, es, above, list(np.arange(10, 200, 1.0)))
    print("host_launch_eager_per_kernel %.0f us  ci95 [%.0f, %.0f]  rows above the ceiling %d" % (d, dlo, dhi, above.sum()))
    ra, rb = (pd.read_csv(f).ms_pred.to_numpy() for f in (a.region_a, a.region_b))
    rs = (rb - ra) / (a.region_at[1] - a.region_at[0])
    reg, rlo, rhi = fit(measured, ra - a.region_at[0] * rs, rs, below, list(np.arange(0, 2000, 10.0)))
    print("host_eager_region %.0f us  ci95 [%.0f, %.0f]  rows at or below the ceiling %d" % (reg, rlo, rhi, below.sum()))


if __name__ == "__main__":
    main()
