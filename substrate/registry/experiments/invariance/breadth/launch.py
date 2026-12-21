"""Breadth-pass evaluator: prices the launch schema (SCHEMA.md) with one coefficient set per chip.

Three forms share one coefficient vector (unused entries are ignored by the simpler forms):
  roofline : t = max(tc + cc + sfu, hbm) + launch                       (whole-chip rates)
  waves    : busiest-SM compute over quantised waves, per-SM bandwidth cap, L2, per-CTA
             cost, dependent-latency chain, host cost when eager, NVLink alpha-beta
  overlap  : as waves, but tensor, CUDA-core and SFU work on one SM add rather than overlap
             unless the kernel is pipelined (a crude stand-in for the descriptor evaluator)
  cycle    : no smooth max anywhere (p unused). A launch carrying the pipeline fields (n_iter > 0,
             SCHEMA.md "Pipeline fields", filled from lowering/descriptors/) is priced by an explicit
             per-CTA software-pipeline model; every other launch by the waves form with hard maxes.

Measurement harness (every form, both evaluator paths; SCHEMA.md "Harness fields"): a row whose launches
carry tm >= 0 is priced as the collector timed it, with the host/driver split of the physical theta-map (P3,
t_host = t_pyop + t_drv): every kernel pays t_launch once as its GPU-side dispatch inside a graph or stream
(minus a PDL prologue overlap), one graph replay pays t_drv once on the host, an eager call pays t_host plus
its framework ops on the host; host and GPU run concurrently (back-to-back issue) unless the harness syncs
per call. tm = -1 (default) keeps the legacy pricing (graph flag, t_host per eager launch, everything summed).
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
            comm_sms=0.0, mma_v2=0.0, ilp=1.0, host_ops=0.0, u_chain=0.0, u_mchain=0.0, u_gdep=0.0, smem_bytes=0.0, stream=0, guessed=0, cite="",
            # pipeline fields (form cycle; SCHEMA.md): n_iter = 0 -> launch has none (waves fallback)
            n_iter=0.0, st_bytes=0.0, stages=1.0, pro_bytes=0.0, epi_bytes=0.0, epi_cc=0.0,
            pro_hidden=0.0, epi_hidden=0.0, u_prod=0.0, spill_bytes=0.0,
            # harness fields (SCHEMA.md "Harness fields"): how the collector timed the row
            tm=-1.0, rep_k=1.0, pdl=0.0, pdl_tail=0.0, py_ops=1.0)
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
    # --- refinement round 1 (ITERATIONS.md): structure the breadth pass showed missing
    ("eps_mma2", 0.6, 0.5),       # warp-level mma.sync (MMAv2) rate relative to wgmma, same dtype
    ("t_pyop", 15e-6, 0.7),       # host cost of one framework (Python/ATen) op in an eager region, s
    ("t_chain", 30e-9, 0.7),      # one dependent on-chip step (shared-mem/reduction round), s
    ("p", 4.0, 0.4),              # smooth-max sharpness
]
# Physical bounds (hard): efficiencies cannot exceed the boost/base clock ratio (~1980/1830 MHz,
# lowering/hopper_facts.md) nor fall below what any shipping kernel reaches; the rest are wide.
BOUNDS = {"eps_bf16": (0.3, 1.1), "eps_fp8": (0.3, 1.1), "eps_tf32": (0.2, 1.1), "eps_cc": (0.05, 1.1),
          "eta_hbm": (0.5, 1.0), "p": (2.0, 60.0), "link_bw": (20e9, 480e9), "eps_mma2": (0.1, 1.0)}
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
    """Legacy per-launch time (tm = -1 pricing): body + per-wave/dep/comm terms + dispatch and host."""
    return _launch(th, T, chip, form)[0]


TM_GRAPH, TM_EAGER, TM_SYNC, TM_KERNEL = 0.0, 1.0, 2.0, 3.0
SMEM_B_PER_CLK = 128.0   # Hopper shared memory, bytes per clock per SM (32 banks x 4 B)


def _launch(th, T, chip, form="waves"):
    """(legacy time, GPU-side time under the harness, host-side time under the harness) per launch.
    GPU side = kernel + comm + per-wave/dep terms + t_launch dispatch, less the PDL prologue overlap
    pdl * min(t_launch, pdl_tail * this launch's own work) (the predecessor's tail is taken as this launch's
    own: exact for graphs that repeat one op; the lowering states pdl_tail for that reading). tm 3 (kernel-only
    profiler time) pays no dispatch. Host side: tm 1, 2 = t_drv + (py_ops + host_ops) * t_pyop per launch
    (py_ops = 1: the Python call that issues it; 0 for a launch issued from C/C++ inside another call or by a
    C harness such as nccl-tests); tm 0 host is per replay, set at row level (row_time)."""
    e = {n: torch.exp(th[i]) for i, n in enumerate(NAMES)}
    S = chip.sms
    tc = (T["u_tc_bf16"] / (chip.bf16 * e["eps_bf16"]) + T["u_tc_fp8"] / (chip.fp8 * e["eps_fp8"])
          + T["u_tc_tf32"] / (chip.tf32 * e["eps_tf32"]))            # per unit, whole-chip rate
    tc = tc * (1 + T["mma_v2"] * (1 / e["eps_mma2"] - 1))           # fraction of MMAs issued as mma.sync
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
    over = (1 - T["graph"]) * e["t_host"] + e["t_launch"] + T["host_ops"] * e["t_pyop"]
    if form == "roofline":
        comp = units * (tc + cc + sf)
        pre = torch.maximum(comp, hbm / (chip.hbm * e["eta_hbm"])) + comm
        return _harness(e, T, pre, over)
    occ = torch.clamp(T["occ"], min=1.0)
    slots = S * occ
    waves = torch.ceil(units / slots)                                # rounds on the busiest SM
    active = torch.clamp(torch.minimum(units, torch.full_like(units, float(S))), min=1.0)
    occ_eff = torch.minimum(occ, torch.ceil(units / S))
    # ilp = independent MMA issue streams sharing the SM's tensor pipe within one unit (DeepGEMM
    # warpgroups that drift, resident CTAs): CUDA-core work of one stream hides under another's MMA.
    # ilp = 1 (lockstep / wait<0> then promote): tensor and CUDA-core work add.
    ilp = torch.clamp(T["ilp"], min=1.0)
    ch = T["u_chain"] * e["t_chain"] + T["u_gdep"] * e["lat"]         # serial on-chip steps + dependent global loads
    # Per round of occ_eff resident units on one SM (per-unit terms are chip-rate times; x S = SM rate):
    #   throughput bound: the units share the SM's pipes -> occ_eff * max(tc, (tc+cc+sf)/ilp)
    #   latency bound: one stream's own serial path, its share of the work plus its dependent
    #   on-chip steps and unpipelined global loads; other resident units and streams hide it, so
    #   it is NOT multiplied by occ_eff (SCHEMA.md u_chain, u_gdep)
    # each pipe bounds the unit on its own; ilp independent warpgroups overlap them (round 3)
    per_unit = torch.maximum(torch.maximum(tc, cc + sf), (tc + cc + sf) / ilp)
    # shared-memory bandwidth (architectural, not fitted): 32 banks x 4 B = 128 B/clk/SM (NVIDIA Hopper Tuning
    # Guide, shared memory; Luo et al. arXiv:2402.13499) at the P8 clock = FP32 peak / (SMs x 256) = 1.983 GHz.
    # smem_bytes per unit (TMA/cp.async writes + ldmatrix/wgmma/ld.shared operand reads, stores); x / S makes it a
    # whole-chip-rate time like tc / cc, so it sits inside the same per-unit pipe max.
    smem = T["smem_bytes"] / (SMEM_B_PER_CLK * chip.fp32 / (S * 256.0)) / S
    per_unit = torch.maximum(per_unit, smem)
    if form == "overlap":
        per_unit = torch.maximum(smax(tc, cc + sf, e["p"]), smem)
    # one SM does occ_eff units at a time sharing its pipes: a round costs occ_eff * per-unit-at-SM-rate
    thr = occ_eff * per_unit * S
    # u_mchain: dependent MMA k-steps on the tensor pipe; their latency overlaps the unit's own pipe time
    # (max), while u_chain / u_gdep steps on other resources (barriers, shuffles, global loads) add (SCHEMA.md)
    mch = T["u_mchain"] * e["t_chain"]
    lat_path = torch.maximum(per_unit * S, mch) + ch
    comp = waves * torch.maximum(thr, lat_path) * T["skew"]
    bw = torch.minimum(chip.hbm * e["eta_hbm"] + 0 * active, active * e["bw_sm"])
    t_hbm = hbm / bw
    t_l2 = T["l2_bytes"] / torch.minimum(e["l2bw"] + 0 * active, active * e["l2bw"] / S * 2)
    if form == "cycle":
        comp = torch.where(T["n_iter"] > 0, cycle_comp(e, T, chip, per_unit, (tc + cc + sf) / ilp, ch, occ_eff,
                                                       waves, active, hbm, mch),
                           comp)
        body = torch.maximum(torch.maximum(comp, t_hbm), t_l2)       # aggregate DRAM / L2 limits, hard max
    else:
        body = smax(smax(comp, t_hbm, e["p"]), t_l2, e["p"])
    # c_cta per wave, first wave included. Tested (Round 3 (e)): (waves - 1) * c_cta refits to t_launch 3.13 us =
    # the old t_launch + c_cta, i.e. the same fixed cost per one-wave kernel; not kept.
    return _harness(e, T, body + T["dep"] * e["lat"] + waves * e["c_cta"] + comm, over)


def _harness(e, T, pre, over):
    tm = T["tm"]
    hide = T["pdl"] * torch.minimum(e["t_launch"] + 0 * pre, T["pdl_tail"] * pre)
    gpu = pre + torch.where(tm == TM_KERNEL, torch.zeros_like(pre), e["t_launch"] - hide)
    t_drv = torch.clamp(e["t_host"] - e["t_pyop"], min=0.05 * e["t_host"])
    host = t_drv + (T["py_ops"] + T["host_ops"]) * e["t_pyop"]
    return pre + over, gpu, host


def _t_drv(th):
    """Driver cost of one launch call (cudaLaunchKernel / cudaGraphLaunch): t_host - t_pyop (P3; exact
    under the physical theta-maps, which expand t_host = t_pyop + t_drv), floored at 5% of t_host."""
    th_ = torch.exp(th[NAMES.index("t_host")]); tp = torch.exp(th[NAMES.index("t_pyop")])
    return torch.clamp(th_ - tp, min=0.05 * th_)


def _combine(th, gpu, host, tm, rep_k, form):
    """Row time from its GPU-side and host-side sums under the collector's timing mode (per (row, alt)).
    tm 0 graph replays back to back: one cudaGraphLaunch (t_drv) per replay of rep_k measured ops, host and
    GPU concurrent -> max(gpu, t_drv / rep_k). tm 1 eager back to back: max(gpu, host). tm 2 synced per
    call: gpu + host. tm 3 kernel-only time: gpu. max = smooth max (p) except in form cycle (hard)."""
    host = torch.where(tm == TM_GRAPH, _t_drv(th) / torch.clamp(rep_k, min=1.0), host)
    if form == "cycle":
        mx = torch.maximum(gpu, host)
    else:
        mx = smax(gpu, host, torch.exp(th[NAMES.index("p")]))
    r = torch.where(tm == TM_SYNC, gpu + host, mx)
    return torch.where(tm == TM_KERNEL, gpu, r)


def cycle_comp(e, T, chip, per_unit, per_stream, ch, occ_eff, waves, active, hbm, mch=0.0):
    """Explicit software pipeline of one CTA (form cycle), from the kernel's descriptor:

      a   = load time of one stage (st_bytes) at this SM's share of the memory system: DRAM share
            min(bw_sm, eta_hbm*HBM/active) for the DRAM fraction of the launch's L2 traffic, L2 share
            min(2*l2bw/S, l2bw/active) for all of it (two pipes, the slower binds)
      b   = MMA / CUDA-core / SFU work of one k-iteration at SM rates (the unit's work / n_iter;
            ilp streams overlap as in waves)
      c   = serial on-chip steps (u_chain) and unpipelined global loads (u_gdep) per iteration,
            paid by each of the ilp consumer streams (warpgroups) on its own path; dependent MMA
            k-steps (u_mchain) overlap the stream's own pipe work: w = max(work, mchain) + c + sp
      sp  = register-spill local-memory traffic per iteration (spill_bytes / n_iter, store + reload)
            at this SM's L2 share (1 CTA/SM leaves no L1 to hold it); the consumer issues and waits on it
      w   = one stream's path per iteration: its share (tc + cc + sfu) / ilp of the work, plus c + sp
      q   = the producer warpgroup's own on-chip work per iteration (u_prod / n_iter, CUDA-core
            op equivalents, e.g. FA3 fp8's in-smem V transpose), between the load landing and the
            consumer seeing the stage
      one iteration of one CTA in steady state = max(b, w, q, (lat + a + q + w) / stages):
            the SM's pipes, one consumer's serial path, the producer's path, or the stage ring's
            round trip (load issue -> data -> producer -> consume -> release) shared by `stages`
            buffers in flight (Little's law)
      prologue = lat + pro_bytes + one stage (pipeline fill);  epilogue = epi_bytes stored + epi_cc
      per tile, steady state: (1-epi_hidden) * max(epi, pro_hidden*pro) + (1-pro_hidden) * pro
            pro_hidden: the producer prefetches the next tile during this tile's epilogue
            epi_hidden: the epilogue runs under another consumer's mainloop (ping-pong, deferred store)
            the first fill (pro_hidden) and the last epilogue (epi_hidden) are paid once per launch
      one SM runs occ_eff CTAs concurrently: round = max(occ_eff * memory-pipe work,
            occ_eff * compute-pipe work, one CTA's latency path)  -- inter-CTA overlap from occupancy
      launch = waves * round * skew + once-terms.  Every max is a hard max (no p)."""
    S = chip.sms
    n = torch.clamp(T["n_iter"], min=1.0)
    stg = torch.clamp(T["stages"], min=1.0)
    r_hbm = torch.minimum(e["bw_sm"] + 0 * active, chip.hbm * e["eta_hbm"] / active)
    r_l2 = torch.minimum(2 * e["l2bw"] / S + 0 * active, e["l2bw"] / active)
    f = torch.clamp(hbm / torch.clamp(T["l2_bytes"], min=1.0), 0.0, 1.0)
    spb = torch.maximum(f / r_hbm, 1.0 / r_l2)                       # s per byte into one SM
    a = T["st_bytes"] * spb
    b = per_unit * S / n
    c = ch / n
    sp = T["spill_bytes"] / n / r_l2
    wst = torch.maximum(per_stream * S / n, mch / n) + c + sp     # MMA k-chain overlaps the stream's pipe work
    q = T["u_prod"] / n / (chip.fp32 * e["eps_cc"] / S)
    it = torch.maximum(torch.maximum(torch.maximum(b, wst), q), (e["lat"] + a + q + wst) / stg)
    pro = e["lat"] + T["pro_bytes"] * spb + a
    epi_c = T["epi_cc"] / (chip.fp32 * e["eps_cc"] / S)
    epi = T["epi_bytes"] * spb + epi_c
    ph, eh = T["pro_hidden"], T["epi_hidden"]
    ends = (1 - eh) * torch.maximum(epi, ph * pro) + (1 - ph) * pro
    path = n * it + ends
    thr_mem = occ_eff * (n * (a + sp) + (T["pro_bytes"] + T["epi_bytes"]) * spb)
    thr_cmp = occ_eff * (n * b + epi_c)
    rnd = torch.maximum(torch.maximum(thr_mem, thr_cmp), path)
    return waves * rnd * T["skew"] + ph * pro + eh * epi


def row_time(th, T, chip, nrows, form="waves"):
    """Sum launches per (row, alt, stream); streams run concurrently (max); min over alts."""
    t_old, t_gpu, t_host = _launch(th, T, chip, form)
    hm = T["tm"] >= 0
    t = torch.where(hm, t_gpu, t_old)
    nalt = int(T["alt"].max()) + 1 if len(T["alt"]) else 1
    st = T["stream"].long()
    ns = int(st.max()) + 1 if len(st) else 1
    k3 = (T["row"] * nalt + T["alt"]) * ns + st
    per = torch.zeros(nrows * nalt * ns).index_add(0, k3, t).view(nrows * nalt, ns)
    if ns > 1:   # smooth max over streams keeps gradients for the side stream
        m = torch.clamp(per.max(dim=1, keepdim=True).values, min=1e-30)
        acc = m.squeeze(1) * (torch.clamp(per / m, min=1e-12) ** 30).sum(1) ** (1 / 30)
        acc = torch.where(per.sum(1) > 0, acc, torch.zeros_like(acc))
    else:
        acc = per.squeeze(1)
    key = T["row"] * nalt + T["alt"]
    if bool(hm.any()):   # harness rows: GPU side combined over streams (acc), host side summed over all
        G = nrows * nalt
        host = torch.zeros(G).index_add(0, key, torch.where(hm, t_host, torch.zeros_like(t_host)))
        tmr = torch.full((G,), -1.0).scatter_reduce(0, key, T["tm"], "amax", include_self=True)
        kr = torch.ones(G).scatter_reduce(0, key, T["rep_k"], "amax", include_self=True)
        acc = torch.where(tmr >= 0, _combine(th, acc, host, tmr, kr, form), acc)
    present = torch.zeros(nrows * nalt).index_add(0, key, torch.ones_like(t)) > 0
    acc = torch.where(present, acc, torch.full_like(acc, float("inf"))).view(nrows, nalt)
    return acc.min(dim=1).values


# ------------------------------------------------------------------ compact evaluator (same result as row_time)
# launch_time reads only these columns; identical launches (equal on all of them) are priced once.
USED = ["u_tc_bf16", "u_tc_fp8", "u_tc_tf32", "mma_v2", "u_cc", "u_sfu", "units", "hbm_bytes", "comm_sms",
        "link_steps", "link_bytes", "nvls_bytes", "net_steps", "net_bytes", "pcie_steps", "pcie_bytes", "graph",
        "host_ops", "occ", "ilp", "u_chain", "u_mchain", "u_gdep", "smem_bytes", "skew", "l2_bytes", "dep",
        "n_iter", "st_bytes", "stages", "pro_bytes", "epi_bytes", "epi_cc", "pro_hidden", "epi_hidden", "u_prod", "spill_bytes",
        "tm", "rep_k", "pdl", "pdl_tail", "py_ops"]


def compact(L, nrows):
    """Theta-independent structure of row_time, built once: unique launch feature vectors (U),
    (row, alt, stream) groups as sparse sums over U with multiplicities, group -> (row, alt) and
    (row, alt) -> row maps (int64 indices, only present combinations; no dense nrows*nalt*ns grid)."""
    A = np.ascontiguousarray(L[USED].to_numpy(np.float64))
    U, uinv = np.unique(A, axis=0, return_inverse=True)
    uinv = uinv.reshape(-1)
    del A
    row = L["row"].to_numpy(np.int64); alt = L["alt"].to_numpy(np.int64); st = L["stream"].to_numpy(np.int64)
    ra, qinv = np.unique(np.stack([row, alt]), axis=1, return_inverse=True)        # (row, alt) present
    qinv = qinv.reshape(-1)
    gk, ginv = np.unique(np.stack([qinv, st]), axis=1, return_inverse=True)        # (row, alt, stream) present
    ginv = ginv.reshape(-1)
    pr, pc = np.unique(np.stack([ginv, uinv]), axis=1, return_counts=True)         # (group, unique launch)
    tm = L["tm"].to_numpy(np.float64) if "tm" in L else np.full(len(L), -1.0)
    rk = L["rep_k"].to_numpy(np.float64) if "rep_k" in L else np.ones(len(L))
    tm_q = np.full(len(ra[0]), -1.0); np.maximum.at(tm_q, qinv, tm)          # per (row, alt): harness mode
    rk_q = np.ones(len(ra[0])); np.maximum.at(rk_q, qinv, rk)
    return {"U": {c: torch.as_tensor(U[:, i].copy()) for i, c in enumerate(USED)},
            "pg": torch.as_tensor(pr[0]), "pu": torch.as_tensor(pr[1]),
            "pc": None if (pc == 1).all() else torch.as_tensor(pc.astype(np.float64)),
            "gq": torch.as_tensor(gk[0]), "qrow": torch.as_tensor(ra[0]),
            "streams": bool(len(st) and st.max() > 0), "nrows": int(nrows),
            "harness": bool((tm >= 0).any()), "tm_q": torch.as_tensor(tm_q), "rk_q": torch.as_tensor(rk_q),
            "nlaunch": len(L), "nunique": len(U)}


def row_time_compact(th, C, chip, form="waves"):
    """row_time on compact(L, nrows): equal to row_time up to float summation order.
    An empty stream slot of row_time contributes clamp(0, 1e-12)**30 = 0 exactly (underflow), so
    summing only present streams is the same smooth max; absent (row, alt) are +inf there and
    absent here."""
    U = C["U"]
    hm_u = U["tm"] >= 0
    t_old, t_gpu, t_host = _launch(th, U, chip, form)
    tu = torch.where(hm_u, t_gpu, t_old) if C["harness"] else t_old
    v = tu[C["pu"]]
    if C["pc"] is not None:
        v = v * C["pc"]
    G = len(C["gq"]); Q = len(C["qrow"])
    per = torch.zeros(G, dtype=tu.dtype).index_add(0, C["pg"], v)
    if C["streams"]:
        m = torch.zeros(Q, dtype=tu.dtype).scatter_reduce(0, C["gq"], per, "amax", include_self=False)
        m = torch.clamp(m, min=1e-30)
        s = torch.zeros(Q, dtype=tu.dtype).index_add(0, C["gq"], torch.clamp(per / m[C["gq"]], min=1e-12) ** 30)
        acc = m * s ** (1 / 30)
        tot = torch.zeros(Q, dtype=tu.dtype).index_add(0, C["gq"], per)
        acc = torch.where(tot > 0, acc, torch.zeros_like(acc))
    else:
        acc = per                                # one group per (row, alt): gq is the identity
    if C["harness"]:
        hv = torch.where(hm_u, t_host, torch.zeros_like(t_host))[C["pu"]]
        if C["pc"] is not None:
            hv = hv * C["pc"]
        hg = torch.zeros(G, dtype=tu.dtype).index_add(0, C["pg"], hv)
        host = torch.zeros(Q, dtype=tu.dtype).index_add(0, C["gq"], hg) if C["streams"] else hg
        acc = torch.where(C["tm_q"] >= 0, _combine(th, acc, host, C["tm_q"], C["rk_q"], form), acc)
    out = torch.full((C["nrows"],), float("inf"), dtype=tu.dtype)
    return out.scatter_reduce(0, C["qrow"], acc, "amin", include_self=False)


# ------------------------------------------------------------------ harness fields per collector (all groups)
# timing_protocols.json.gz: one entry per audit entry (dir, table, kernel_source, collection), read from the
# collector's timing code at the commit that ran (mode, ops per replay, divisor, syncs, ...). Rows of a table
# get tm / rep_k from it unless their lowering already set tm >= 0 (lowering knowledge wins); a C harness
# (nccl-tests) issues its launches with no Python op (py_ops = 0).
PROTOCOLS = __import__("os").path.join(__import__("os").path.dirname(__import__("os").path.abspath(__file__)),
                                       "timing_protocols.json.gz")
_PROT = None


def _protocols():
    global _PROT
    if _PROT is None:
        import gzip, json
        _PROT = {(e["dir"], e["table"], e["kernel_source"], e["collection"]): e
                 for e in json.load(gzip.open(PROTOCOLS))["entries"]}
    return _PROT


def _lead_int(s, default=1):
    import re
    m = re.match(r"\s*(\d+)", str(s))
    return int(m.group(1)) if m else default


def protocol_fields(e, d):
    """(tm, rep_k, py_ops) arrays for the rows d of one audit entry e. rep_k = measured ops per graph replay
    (what the collector divides the replay time by); 1 where it does not divide (the row is the replay)."""
    n = len(d)
    mode, ops, div = str(e["mode"]), str(e["ops_per_replay"]), str(e["divisor"])
    if mode.startswith("kineto"):
        return np.full(n, TM_KERNEL), np.ones(n), np.ones(n)
    if mode.startswith("nccl"):
        return np.full(n, TM_EAGER), np.ones(n), np.zeros(n)
    # py_issue: fine units (binding calls + library frames, t_pyop's unit in the step model) per Python-issued
    # launch of a module/layer forward (timing_protocols.json.gz, counted on the SGLang fp8 linear path); 1 elsewhere
    py = float(e.get("py_issue", 1))
    if mode.startswith("eager"):
        # TM_SYNC only if a host-device sync sits inside the timed interval between ops (sync_in_timed_region);
        # an event pair around eager calls with the sync after the end event overlaps host and GPU: TM_EAGER
        return np.full(n, TM_SYNC if e.get("sync_in_timed_region") else TM_EAGER), np.ones(n), np.full(n, py)
    tm = np.full(n, TM_GRAPH)
    if mode.startswith("graph (") and "batch_size" in d:          # graph iff bs covered by the capture list
        tm = np.where(d["batch_size"].to_numpy(float) <= 256, TM_GRAPH, TM_EAGER)
    if "NOT divided" in div:
        k = np.ones(n)
    elif ops.startswith(("balanced", "power_law")) and "distribution" in d:
        k = np.where(d["distribution"].astype(str).str.startswith("power_law").to_numpy(), 5.0, 1.0)
    elif ops.startswith("max(1, min(5, ceil(L2") and {"n", "k"} <= set(d.columns):
        k = np.clip(np.ceil(50e6 / (d["n"].to_numpy(float) * d["k"].to_numpy(float) * 2)), 1, 5)
    elif ops.startswith("outside_loop_count (memory-adaptive"):
        k = np.full(n, 6.0)                                         # 6 unless the weights exceed 45% of HBM
    else:
        k = np.full(n, float(_lead_int(ops)))
    return tm.astype(float), np.where(tm == TM_GRAPH, k, 1.0), np.where(tm == TM_GRAPH, 1.0, py)


def harness_fill(L, d, dname, table):
    """Fill tm / rep_k on the launches L of the rows d (one loaded table) from timing_protocols.json.gz."""
    P = _protocols()
    if "kernel_source" not in d or "collection" not in d:
        return L
    rows = L["row"].to_numpy()
    tm_r = np.full(len(d), -1.0); rk_r = np.ones(len(d)); py_r = np.ones(len(d))
    ks = d["kernel_source"].astype(str).str.split("/").str[0].to_numpy()
    for (k0, c), ix in d.groupby([pd.Series(ks, index=d.index), d["collection"].astype(str)]).indices.items():
        e = P.get((dname, table, k0, c)) or P.get((dname, table, str(d["kernel_source"].iloc[ix[0]]), c))
        if e is not None:
            tm_r[ix], rk_r[ix], py_r[ix] = protocol_fields(e, d.iloc[ix])
    own = L["tm"].to_numpy(float) if "tm" in L else np.full(len(L), -1.0)
    set_by_lowering = np.zeros(len(d), bool)
    np.logical_or.at(set_by_lowering, rows, own >= 0)
    take = ~set_by_lowering[rows]
    L = L.copy()
    L["tm"] = np.where(take, tm_r[rows], own)
    L["rep_k"] = np.where(take, rk_r[rows], L["rep_k"].to_numpy(float) if "rep_k" in L else 1.0)
    own_py = L["py_ops"].to_numpy(float) if "py_ops" in L else np.ones(len(L))
    # the lowering's py_ops (1 = issued from Python, 0 = from C/C++) scales the protocol's per-launch issue units
    L["py_ops"] = np.where(take, np.minimum(own_py, 1.0) * py_r[rows], own_py)
    return L
