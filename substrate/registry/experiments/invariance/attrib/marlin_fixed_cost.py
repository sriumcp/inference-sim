"""DECODE_GAP §18: the N-independent cost of the Marlin MoE op in AISimulate's measured H200 rows.

    venv/bin/python attrib/marlin_fixed_cost.py <aisimulate data dir> <framework> <versions> <kernel_source> H I E topk

Balanced routing only (exact per-expert counts), moe_ep_size 1, num_tokens >= 1024. Per row it fits
latency = a * (padded rows x N) + b * T by weighted least squares (weights 1/latency), N = I / moe_tp_size,
padded rows = sum over experts of ceil(c_e / block_size_m) * thread_m_blocks * 16, block_size_m by
fused_marlin_moe's rule (first of 8, 16, 32, 48, 64 with T*topk/E/b < 0.9). b is the cost per token that
does not scale with the expert shard (the w2 output tiles, T*topk*H). Prints b and the measured table
(rows T, columns N). Diagnosis only: nothing here is fitted into θ.
"""
import math
import os
import sys

import numpy as np
import pandas as pd


def block_size_m(t, k, e):
    for b in (8, 16, 32, 48, 64):
        if t * k / e / b < 0.9:
            return b
    return 64


def main():
    data, fw, vers, src = sys.argv[1], sys.argv[2], sys.argv[3].split(","), sys.argv[4]
    h, i, e, k = (int(x) for x in sys.argv[5:9])
    d = pd.concat([pd.read_parquet(os.path.join(data, "h200_sxm", "moe", fw, v, "moe_perf.parquet")) for v in vers])
    q = d[(d.kernel_source == src) & (d.hidden_size == h) & (d.inter_size == i) & (d.num_experts == e) &
          (d.topk == k) & (d.moe_ep_size == 1) & (d.distribution == "balanced") & (d.num_tokens >= 1024)]
    rows = []
    for _, r in q.iterrows():
        t, n = int(r.num_tokens), i // int(r.moe_tp_size)
        b = block_size_m(t, k, e)
        c = t * k / e
        lo, f = math.floor(c), c - math.floor(c)
        blocks = e * ((1 - f) * math.ceil(lo / b) + f * math.ceil((lo + 1) / b))
        rows.append((blocks * ((b + 15) // 16) * 16 * n, t, r.latency, n))
    x = np.array(rows, float)
    a, y = x[:, :2], x[:, 2]
    w = 1 / y
    coef, *_ = np.linalg.lstsq(a * w[:, None], y * w, rcond=None)
    rel = np.sqrt(np.mean((a @ coef / y - 1) ** 2))
    print(f"{fw} {','.join(vers)} {src}: {len(y)} rows; per-token N-independent {coef[1] * 1e3:.4f} us "
          f"({coef[1] * 1e9 / (k * h):.2f} ps per w2 output element); rel rms {rel:.3f}")
    print(pd.DataFrame(x[:, [3, 1, 2]], columns=["N", "T", "ms"]).pivot_table(index="T", columns="N", values="ms").to_string())


if __name__ == "__main__":
    main()
