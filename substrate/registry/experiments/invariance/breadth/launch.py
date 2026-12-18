"""Breadth-pass evaluator: prices the launch schema (SCHEMA.md) with one coefficient set per chip.

Three forms share one coefficient vector (unused entries are ignored by the simpler forms):
  roofline : t = max(tc + cc + sfu, hbm) + launch                       (whole-chip rates)
  waves    : busiest-SM compute over quantised waves, per-SM bandwidth cap, L2, per-CTA
             cost, dependent-latency chain, host cost when eager, NVLink alpha-beta
  overlap  : as waves, but tensor, CUDA-core and SFU work on one SM add rather than overlap
             unless the kernel is pipelined (a crude stand-in for the descriptor evaluator)
"""
from __future__ import annotations

import math

import numpy as np
import pandas as pd
import torch

torch.set_default_dtype(torch.float64)

COLS = dict(alt=0, name="", grid=1.0, occ=1.0, persistent=0, units=np.nan, u_tc_bf16=0.0, u_tc_fp8=0.0,
            u_tc_tf32=0.0, u_cc=0.0, u_sfu=0.0, skew=1.0, hbm_bytes=0.0, l2_bytes=np.nan, dep=0.0,
            graph=1, link_bytes=0.0, link_steps=0.0, link_gpus=1.0,
            nvls_bytes=0.0, net_bytes=0.0, net_steps=0.0, pcie_bytes=0.0, pcie_steps=0.0,
            comm_sms=0.0, guessed=0, cite="")
NUM = [c for c, v in COLS.items() if not isinstance(v, str)]


def frame(row, **kw):
    """Vectorised launch builder: row is an array of row indices; fields broadcast."""
    row = np.asarray(row)
    n = len(row)
    out = {"row": row.astype(np.int64)}
    for c, d in COLS.items():
        v = kw.pop(c, d)
        out[c] = np.broadcast_to(np.asarray(v), (n,)).copy() if not isinstance(v, str) else np.full(n, v, object)
    if kw:
        raise KeyError(f"unknown launch fields {sorted(kw)}")
    f = pd.DataFrame(out)
    f["units"] = np.where(np.isnan(f["units"].astype(float)), f["grid"], f["units"])
    f["l2_bytes"] = np.where(np.isnan(f["l2_bytes"].astype(float)), f["hbm_bytes"], f["l2_bytes"])
    return f


# ------------------------------------------------------------------ coefficients (per chip)
# name, prior median (physical units), prior sd in log space, lo, hi (log space bounds rel. prior)
THETA = [
    ("eps_bf16", 1.0, 0.15),      # achieved/peak tensor rate, bf16 (boost clock lets it exceed 1)
    ("eps_fp8", 0.85, 0.25),
    ("eps_tf32", 0.9, 0.3),
    ("eps_cc", 0.6, 0.5),         # of FP32 CUDA-core peak
    ("sfu_rate", 16 * 4 * 1.98e9 * 132, 0.7),  # SFU ops/s, chip (16/SM/clk x 4 sub-cores)
    ("eta_hbm", 0.88, 0.15),      # achievable / datasheet HBM bandwidth
    ("bw_sm", 40e9, 0.7),         # per-SM achievable DRAM bandwidth (Little's law cap), B/s
    ("l2bw", 10e12, 1.0),         # chip L2->SM bandwidth, B/s
    ("lat", 700e-9, 0.5),         # dependent global-memory round trip, s
    ("c_cta", 1.0e-6, 1.0),       # per-wave CTA scheduling + prologue/epilogue, s
    ("t_launch", 3e-6, 0.7),      # per graph-replayed launch, s
    ("t_host", 8e-6, 0.7),        # extra per eager launch, s
    # --- fabric tiers: each byte is charged to the tier it crosses (SCHEMA.md, topology)
    ("link_bw", 300e9, 0.5),      # NVLink via NVSwitch, per-GPU busiest direction, B/s (H200 nominal 450)
    ("link_alpha", 1.5e-6, 0.7),  # NVLink round trip incl. flag/fence, per algorithm step, s
    ("nvls_bw", 400e9, 0.7),      # NVSwitch multicast/in-switch reduction (NVLS), per GPU, B/s
    ("net_bw", 45e9, 0.5),        # NIC/RDMA per GPU (catalog networks/ib-400g: 50 GB/s nominal)
    ("net_alpha", 5e-6, 0.7),     # network round trip per step, s
    ("pcie_bw", 50e9, 0.5),       # PCIe Gen5 x16 per GPU, B/s
    ("pcie_alpha", 2e-6, 0.7),
    ("comm_bw_sm", 25e9, 0.7),    # per-SM injection rate of SM-driven transfers, B/s
    ("p", 4.0, 0.4),              # smooth-max sharpness
]
# Physical bounds (hard): efficiencies cannot exceed the boost/base clock ratio (~1980/1830 MHz,
# lowering/hopper_facts.md) nor fall below what any shipping kernel reaches; the rest are wide.
BOUNDS = {"eps_bf16": (0.3, 1.1), "eps_fp8": (0.3, 1.1), "eps_tf32": (0.2, 1.1), "eps_cc": (0.05, 1.1),
          "eta_hbm": (0.5, 1.0), "p": (2.0, 20.0), "link_bw": (20e9, 480e9)}
NAMES = [t[0] for t in THETA]
PRIOR_MU = np.log([t[1] for t in THETA])
PRIOR_SD = np.array([t[2] for t in THETA])


class Chip:
    def __init__(self, sms=132, bf16=989.5e12, fp8=1979e12, tf32=494.7e12, fp32=67e12, hbm=4.8e12):
        self.sms, self.bf16, self.fp8, self.tf32, self.fp32, self.hbm = sms, bf16, fp8, tf32, fp32, hbm


def smax(a, b, p):
    m = torch.clamp(torch.maximum(a, b), min=1e-30)
    # clamp the ratios away from 0: d(x^p)/dp = x^p log x is NaN at x = 0
    ra = torch.clamp(a / m, min=1e-12); rb = torch.clamp(b / m, min=1e-12)
    return m * (torch.pow(ra, p) + torch.pow(rb, p)) ** (1.0 / p)


def tensors(L):
    return {c: torch.as_tensor(L[c].to_numpy(float)) for c in NUM if c not in ("alt",)} | {
        "row": torch.as_tensor(L["row"].to_numpy()), "alt": torch.as_tensor(L["alt"].to_numpy())}


def launch_time(th, T, chip, form="waves"):
    e = {n: torch.exp(th[i]) for i, n in enumerate(NAMES)}
    S = chip.sms
    tc = (T["u_tc_bf16"] / (chip.bf16 * e["eps_bf16"]) + T["u_tc_fp8"] / (chip.fp8 * e["eps_fp8"])
          + T["u_tc_tf32"] / (chip.tf32 * e["eps_tf32"]))            # per unit, whole-chip rate
    cc = T["u_cc"] / (chip.fp32 * e["eps_cc"])
    sf = T["u_sfu"] / e["sfu_rate"]
    units = torch.clamp(T["units"], min=1.0)
    hbm = T["hbm_bytes"]
    # fabric: SM-driven transfers are capped by the SMs driving them (comm_sms > 0)
    cs = T["comm_sms"]
    def cap(bw):
        return torch.where(cs > 0, torch.minimum(bw + 0 * cs, cs * e["comm_bw_sm"]), bw + 0 * cs)
    comm = (T["link_steps"] * e["link_alpha"] + T["link_bytes"] / cap(e["link_bw"])
            + T["nvls_bytes"] / cap(e["nvls_bw"])
            + T["net_steps"] * e["net_alpha"] + T["net_bytes"] / e["net_bw"]
            + T["pcie_steps"] * e["pcie_alpha"] + T["pcie_bytes"] / e["pcie_bw"])
    over = (1 - T["graph"]) * e["t_host"] + e["t_launch"]
    if form == "roofline":
        comp = units * (tc + cc + sf)
        return torch.maximum(comp, hbm / (chip.hbm * e["eta_hbm"])) + comm + over
    occ = torch.clamp(T["occ"], min=1.0)
    slots = S * occ
    waves = torch.ceil(units / slots)                                # rounds on the busiest SM
    active = torch.clamp(torch.minimum(units, torch.full_like(units, float(S))), min=1.0)
    occ_eff = torch.minimum(occ, torch.ceil(units / S))
    per_unit = (tc + cc + sf) if form == "waves" else (tc + cc + sf)
    if form == "overlap":
        per_unit = smax(tc, cc + sf, e["p"])
    # one SM does occ_eff units at a time sharing its pipes: a round costs occ_eff * per-unit-at-SM-rate
    comp = waves * occ_eff * per_unit * S * T["skew"]
    bw = torch.minimum(chip.hbm * e["eta_hbm"] + 0 * active, active * e["bw_sm"])
    t_hbm = hbm / bw
    t_l2 = T["l2_bytes"] / torch.minimum(e["l2bw"] + 0 * active, active * e["l2bw"] / S * 2)
    body = smax(smax(comp, t_hbm, e["p"]), t_l2, e["p"])
    return body + T["dep"] * e["lat"] + waves * e["c_cta"] + comm + over


def row_time(th, T, chip, nrows, form="waves"):
    """Sum launches per (row, alt); min over alts."""
    t = launch_time(th, T, chip, form)
    nalt = int(T["alt"].max()) + 1 if len(T["alt"]) else 1
    key = T["row"] * nalt + T["alt"]
    acc = torch.zeros(nrows * nalt).index_add(0, key, t)
    present = torch.zeros(nrows * nalt).index_add(0, key, torch.ones_like(t)) > 0
    acc = torch.where(present, acc, torch.full_like(acc, float("inf"))).view(nrows, nalt)
    return acc.min(dim=1).values
