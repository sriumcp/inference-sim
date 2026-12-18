"""Shared plumbing for the invariant-coefficient PoC (see GATES.md).

Reads AISimulate collections from $AISIMULATE_DATA (a checkout at the SHA GATES.md names),
canonicalises kernel families, runs the pre-declared splits and scores held-out points.
Nothing here writes a registry coefficient.
"""
from __future__ import annotations

import glob
import json
import os
from dataclasses import dataclass

import numpy as np
import pandas as pd
import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, "..", "..", "..", ".."))
CACHE = os.environ.get("BLIS_INV_CACHE", os.path.expanduser("~/.cache/blis-invariance"))
DATA = os.environ.get("AISIMULATE_DATA", os.path.join(CACHE, "aisim-src/repo/python/aisimulate/src/aisimulate_core/systems/data"))
AISIM_SHA = "8ae6b65801c4993febb3c827a0e68518b20b379e"


# ---------------------------------------------------------------- hardware (features, not keys)
@dataclass(frozen=True)
class Chip:
    name: str
    sms: int
    peak: dict          # dtype -> FLOP/s (dense)
    hbm: float          # bytes/s, datasheet
    l2: float           # bytes


# Fields the catalog does not state are sourced here, each with its citation.
EXTRA = {
    # NVIDIA H100 Tensor Core GPU Architecture whitepaper (v1.04), "50 MB L2 cache" for H100 SXM5;
    # H200 SXM uses the same GH100 die (catalog h200.yaml _comment).
    "h200": {"l2_mb": 50.0},
}
SKU_TO_CHIP = {"h200_sxm": "h200"}


def chip(sku: str) -> Chip:
    name = SKU_TO_CHIP[sku]
    with open(os.path.join(REPO, "substrate/catalog/hardware", name + ".yaml")) as f:
        c = yaml.safe_load(f)
    t = 1e12
    peak = {"bfloat16": c["TFlopsPeak"] * t, "float16": c["TFlopsPeak"] * t,
            "fp8": c.get("TFlopsFP8", 0) * t, "fp8_block": c.get("TFlopsFP8", 0) * t}
    return Chip(name, int(c["SMCount"]), peak, c["BwPeakTBs"] * 1e12, EXTRA[name]["l2_mb"] * 1e6)


# ---------------------------------------------------------------- loading
def load(sku: str, op: str, table: str) -> pd.DataFrame:
    if not DATA:
        raise SystemExit("set AISIMULATE_DATA to <aisimulate>/python/aisimulate/src/aisimulate_core/systems/data")
    frames = []
    for f in sorted(glob.glob(f"{DATA}/{sku}/{op}/*/*/{table}_perf.parquet")):
        fw, ver = f.split("/")[-3:-1]
        if ver.startswith("dev-"):
            continue  # single-shape smoke collections, not sweeps
        df = pd.read_parquet(f)
        df["collection"] = f"{fw}/{ver}"
        df["fw"] = fw
        frames.append(df)
    df = pd.concat(frames, ignore_index=True)
    df = df[np.isfinite(df["latency"]) & (df["latency"] > 0)].copy()
    df["t"] = df["latency"] * 1e-3  # AISimulate latencies are milliseconds
    return df


# ---------------------------------------------------------------- canonical families
# A family is library + variant: the code that runs, whatever an engine calls it. The map is the
# hand-made stand-in for what the AI-native lowering will emit. Keyed (kernel_source, dtype)
# because some engine names are dispatchers whose kernel depends on the dtype.
GEMM_FAMILY = {
    ("torch.nn.functional.linear", "bfloat16"): "cublas.bf16",
    ("sglang_torch_linear", "bfloat16"): "cublas.bf16",
    ("torch_flow", "bfloat16"): "cublas.bf16",
    ("CutlassFP8ScaledMMLinearKernel", "fp8"): "cutlass.fp8_scaled_mm",
    # sgl-kernel ships its own sm90 dispatch table: same library, different variant (v3).
    ("sglang_sgl_kernel_fp8_scaled_mm", "fp8"): "sglkernel.fp8_scaled_mm",
    ("torch_flow", "fp8"): "trtllm.fp8",
    ("DeepGemmFp8BlockScaledMMKernel", "fp8_block"): "deepgemm.fp8_block",
    ("sglang_deepgemm_gemm_nt_f8f8bf16", "fp8_block"): "deepgemm.fp8_block",
    ("CutlassFp8BlockScaledMMKernel", "fp8_block"): "cutlass.fp8_block",
    ("FlashInferFp8BlockScaledMMKernel", "fp8_block"): "flashinfer.fp8_block",
    ("sglang_triton_w8a8_block_fp8", "fp8_block"): "triton.fp8_block",
    ("torch_flow", "fp8_block"): "trtllm.fp8_block",
}


def canon(df: pd.DataFrame, table: dict, dcol: str) -> pd.Series:
    keys = list(zip(df["kernel_source"], df[dcol]))
    fam = [table.get(k) for k in keys]
    missing = {k for k, f in zip(keys, fam) if f is None}
    if missing:
        raise SystemExit(f"no canonical family for {sorted(missing)}")
    return pd.Series(fam, index=df.index)


# ---------------------------------------------------------------- scoring
def rel_err(pred, meas):
    return np.abs(pred - meas) / meas


def summarize(err: np.ndarray) -> dict:
    return {"n": int(len(err)), "median": float(np.median(err)), "p90": float(np.quantile(err, 0.9)),
            "mean_log_bias": None}


def sample(df: pd.DataFrame, n: int, seed: int = 0) -> pd.DataFrame:
    return df if len(df) <= n else df.sample(n=n, random_state=seed)


def dump(path: str, obj) -> None:
    with open(path, "w") as f:
        json.dump(obj, f, indent=1, sort_keys=True, default=float)
