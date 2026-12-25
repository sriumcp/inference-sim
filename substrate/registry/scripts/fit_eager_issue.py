#!/usr/bin/env python3
"""Fit host_issue_eager_per_kernel, the host's time to issue one kernel of a forward with no CUDA graph.

    measured TTFT = max(sim(price 0), sim(price p)) + shift
    p = speed[hardware] * work[text or multimodal]          (speed of B200 is 1)

The simulated TTFT is linear in the price once the host is slower than the device, so three runs of every
setup (price 0, 500 and 1000 us) give the kernels a prefill issues and the price at which the host starts
to show. One shift applies to every setup and one more to the multimodal ones (their admission differs).
The inputs are e2e/eager_issue_inputs.csv, BLIS's simulated medians, and a table of the median TTFT that InferenceX
publishes for the same setups (cells in e2e/cells_*.yaml), with the columns cell and measured_ttft_ms. The published
values are third-party data and are not in this repository.

    fit_eager_issue.py <eager_issue_inputs.csv> <measured.csv>              # the fit and its left-out errors
    fit_eager_issue.py <eager_issue_inputs.csv> <measured.csv> --interval   # the 95% intervals the registry's ci95 states
"""
import csv
import sys

import numpy as np
from scipy.optimize import least_squares

PARTS = ["b200", "b300", "h100", "h200"]
LOW = np.array([0.2, 0.5, 0.5, 30, 30, -60, -60.0])
HIGH = np.array([2, 3, 3, 300, 300, 40, 60.0])


def read(path, published):
    measured = {r["cell"]: float(r["measured_ttft_ms"]) for r in csv.DictReader(open(published))}
    rows = []
    for r in csv.DictReader(open(path)):
        a, b, c = (float(r[f"sim_ttft_ms_price_{p}"]) for p in (0, 500, 1000))
        kernels = (c - b) / 500  # ms per us of price
        if kernels > 0.001:
            rows.append((r["hardware"], r["model"].startswith("qwen3.5"), a, kernels, 1000 - (c - a) / kernels, measured[r["cell"]]))
    return rows


def predict(z, d):
    speed = dict(zip(PARTS, (1, *z[:3])))[d[0]]
    t = d[2] + z[5] + (z[6] if d[1] else 0) + d[3] * max(0, z[4 if d[1] else 3] * speed - d[4])
    return max(t, 1)


def fit(rows):
    rng, best = np.random.default_rng(0), None
    for _ in range(25):
        r = least_squares(lambda z: [np.log(predict(z, d) / d[5]) for d in rows], rng.uniform(LOW, HIGH),
                          bounds=(LOW, HIGH), loss="soft_l1", f_scale=0.05)
        best = r if best is None or r.cost < best.cost else best
    return best.x


def intervals(rows, draws=200):
    """The 95% interval of each price and of the multimodal shift: refits over setups drawn with replacement."""
    start = fit(rows)
    kept = []
    for seed in range(draws):
        pick = np.random.default_rng(seed).integers(0, len(rows), len(rows))
        z = least_squares(lambda z: [np.log(predict(z, rows[i]) / rows[i][5]) for i in pick], start,
                          bounds=(LOW, HIGH), loss="soft_l1", f_scale=0.05).x
        kept.append([speed * z[k] for k in (3, 4) for speed in (1, *z[:3])] + [z[6]])
    names = [f"{part} {kind}, us" for kind in ("text", "multimodal") for part in PARTS] + ["multimodal shift, ms"]
    return dict(zip(names, np.percentile(kept, [2.5, 97.5], axis=0).T))


def error(z, rows):
    return 100 * np.median([abs(predict(z, d) / d[5] - 1) for d in rows])


def main():
    rows = read(sys.argv[1], sys.argv[2])
    if "--interval" in sys.argv:
        for name, (low, high) in intervals(rows).items():
            print(f"{name}: [{low:.1f}, {high:.1f}]")
        return
    z = fit(rows)
    print(f"{len(rows)} setups, median error {error(z, rows):.1f}%, shift {z[5]:.1f} ms, multimodal {z[6]:+.1f} ms")
    for part, speed in zip(PARTS, (1, *z[:3])):
        print(f"  {part}: text {speed * z[3]:.1f} us, multimodal {speed * z[4]:.1f} us")
    for part in PARTS:
        for mm in (False, True):
            test = [d for d in rows if d[0] == part and d[1] == mm]
            train = [d for d in rows if d not in test]
            if test and any(d[0] == part for d in train):
                print(f"  left out {part} {'multimodal' if mm else 'text'} ({len(test)}): "
                      f"{100 * np.median([abs(d[2] / d[5] - 1) for d in test]):.1f}% without a price, "
                      f"{error(fit(train), test):.1f}% with the price the other setups give")


if __name__ == "__main__":
    main()
