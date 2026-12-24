#!/usr/bin/env python3
"""Fit the multi-head MLA prefill form (attention_prefill_{floor,per_token,per_token_head,rate}_mla).

    t = floor + per_token*N + per_token_head*N*H + 2*B*S^2*H*160 / rate        (N = B*S tokens, H = local heads)

over AISimulate's SGLang context_mla_perf rows (the kernel an eager SGLang prefill runs:
trtllm_ragged_attention_deepseek on SM100, FlashAttention on SM90), fp8 cache rows, 64 <= N <= 65536,
4 <= H <= 128. 160 is the mean of the per-head QK and V widths (192, 128). The fit reads the 0.5.14
collection; the 0.5.21 collection is only scored. Relative error, iteratively reweighted towards L1.

    fit_mla_multihead_prefill.py <aisimulate_core/systems/data> [--yaml <aisimulate commit>]
"""
import hashlib, sys
import numpy as np
import pandas as pd
from scipy.optimize import nnls

PARTS = [("b200_sxm", "b200"), ("b300_sxm", "b300"), ("gb200", "gb200-nvl72"), ("gb300", "gb300"), ("h100_sxm", "h100"), ("h200_sxm", "h200")]


def rows(root, part, version):
    path = f"{root}/{part}/mla/sglang/{version}/context_mla_perf.parquet"
    d = pd.read_parquet(path)
    n = d.batch_size * d.isl
    d = d[(d.kv_cache_dtype == "fp8") & d.num_heads.between(4, 128) & n.between(64, 65536)]
    b, s, h = (d[c].to_numpy(float) for c in ("batch_size", "isl", "num_heads"))
    x = np.c_[np.ones(len(d)), b * s, b * s * h, 2 * b * s * s * h * 160]
    return x, d.latency.to_numpy(float) * 1e3, hashlib.sha256(open(path, "rb").read()).hexdigest()


def fit(x, y):
    scale, w = x.max(0), 1 / y
    for _ in range(40):
        c = nnls(x / scale * w[:, None], y * w)[0] / scale
        w = 1 / y / np.sqrt(np.maximum(abs(np.log(x @ c / y)), 0.02))
    return c


def main():
    root, commit = sys.argv[1], sys.argv[3] if len(sys.argv) > 3 else ""
    for part, hw in PARTS:
        x, y, sha = rows(root, part, "0.5.14")
        x2, y2, _ = rows(root, part, "0.5.21")
        c = fit(x, y)
        err = [100 * np.median(abs(a @ c / b - 1)) for a, b in ((x, y), (x2, y2))]
        vals = [("floor", c[0], "us_per_transfer", "%.1f"), ("per_token", c[1], "us_per_token", "%.6f"),
                ("per_token_head", c[2], "us_per_token", "%.7f"), ("rate", 1 / c[3], "bytes_per_us", "%.0f")]
        if not commit:
            print(hw, len(y), " ".join(f"{n} {f % v}" for n, v, _, f in vals), "median error %.1f%%, release 0.5.21 (not fitted) %.1f%%" % tuple(err))
            continue
        for name, v, unit, f in vals:
            print(f"""  - attention_prefill_{name}_mla:
      value: {f % v}
      units: {unit}
      method: measured
      fitted: true
      scope: {{hardware: [{hw}]}}
      sources:
        - {{kind: model, cite: "NVIDIA AISimulate @{commit[:8]} systems/data/{part}/mla/sglang/0.5.14/context_mla_perf.parquet (sha256 {sha[:16]}), {len(y)} fp8-cache points", role: primary}}
      rationale: >
        One of the four jointly fitted terms of the multi-head dense MLA prefill kernel, the one an uncaptured prefill runs over per-head keys and values (192 and 128 wide): floor + per_token x tokens + per_token_head x tokens x local heads + key and value bytes attended at BF16 / rate. Median error {err[0]:.1f}% on the fitted rows and {err[1]:.1f}% on the SGLang 0.5.21 collection, which was not fitted. Reproduce with scripts/fit_mla_multihead_prefill.py.""")


main()
