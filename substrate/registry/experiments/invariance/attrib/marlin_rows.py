"""PREREG3 amendment M: the declared Marlin dev kernel rows, exported for the Go harness.

    venv/bin/python -I attrib/marlin_rows.py <aisimulate data dir> <out.json>

AISimulate 8ae6b658 h200_sxm/moe, distribution balanced, moe_ep_size 1, the families of amendment M.5.
Each row: id, family, version, engine (the harness that prices it), weight format, H, I, E, topk, tp, T,
measured ms. Nothing is fitted here; the file is local data (never committed).
"""
import json
import os
import sys

import pandas as pd

FAMILIES = [  # (framework, version, kernel_source, moe_dtype, harness)
    ("sglang", "0.5.10", "sglang_marlin_moe", "int4_wo", "sglang-int4"),
    ("sglang", "0.5.14", "sglang_marlin_moe", "int4_wo", "sglang-int4"),
    ("sglang", "0.5.21", "sglang_marlin_moe", "int4_wo", "sglang-int4"),
    ("sglang", "0.5.21", "sglang_marlin_moe", "w4a16_mxfp4", "sglang-mxfp4"),
    # Deviation (amendment M, rerun): GM3's failing family, unpriceable at declaration (SGLang's L4 lowered
    # Marlin for int4 only), priced by the Go core like every other Marlin user once lowered.
    ("sglang", "0.5.14", "sglang_marlin_moe_situ_as_silu", "w4a16_mxfp4", "sglang-mxfp4"),
    ("vllm", "0.24.0", "vllm_compressedtensorswna16marlinmoe_marlin_marlinexperts", "int4_wo", "vllm-int4"),
    ("vllm", "0.25.0", "vllm_compressedtensorswna16marlinmoe_marlin_marlinexperts", "int4_wo", "vllm-int4"),
    ("vllm", "0.30.0", "vllm_compressedtensorswna16moe_marlin_marlinexperts", "int4_wo", "vllm-int4"),
    ("vllm", "0.24.0", "vllm_compressedtensorsw4a4mxfp4moe_marlin_marlinexperts_situ_as_silu", "w4a16_mxfp4", "vllm-mxfp4"),
    ("vllm", "0.25.0", "vllm_compressedtensorsw4a4mxfp4moe_marlin_marlinexperts_situ_as_silu", "w4a16_mxfp4", "vllm-mxfp4"),
    ("vllm", "0.30.0", "vllm_compressedtensorsw4a4mxfp4moe_marlin_marlinexperts_situ_as_silu", "w4a16_mxfp4", "vllm-mxfp4"),
]


def main():
    data, out = sys.argv[1], sys.argv[2]
    rows = []
    for fw, ver, src, dt, harness in FAMILIES:
        d = pd.read_parquet(os.path.join(data, "h200_sxm", "moe", fw, ver, "moe_perf.parquet"))
        q = d[(d.kernel_source == src) & (d.moe_dtype == dt) & (d.distribution == "balanced") & (d.moe_ep_size == 1)]
        for _, r in q.iterrows():
            rows.append({"id": f"{fw}/{ver}/{src}/{dt}/{r.hidden_size}x{r.inter_size}x{r.num_experts}x{r.topk}/tp{r.moe_tp_size}/T{r.num_tokens}",
                         "family": f"{src}/{dt}", "version": f"{fw}/{ver}", "harness": harness,
                         "H": int(r.hidden_size), "I": int(r.inter_size), "E": int(r.num_experts), "topk": int(r.topk),
                         "tp": int(r.moe_tp_size), "T": int(r.num_tokens), "ms": float(r.latency)})
    seen = {}
    for r in rows:  # a repeated measurement of one shape keeps its own row, its id suffixed
        n = seen[r["id"]] = seen.get(r["id"], 0) + 1
        if n > 1:
            r["id"] += f"#{n}"
    json.dump(rows, open(out, "w"))
    print(len(rows), "rows")


if __name__ == "__main__":
    main()
