"""Breadth-pass lowering of the AISimulate h200_sxm `moe/*` tables into the launch schema (SCHEMA.md).

Group "moe": tables moe, wideep_context_moe, wideep_generation_moe, wideep_moe.
Companion notes, citations per (table, kernel_source) and the list of guesses: LOWER_moe.md.

Every row is one timed MoE call: routing (top-k), token permutation / block alignment, the two
grouped GEMMs (w13 gated or non-gated, w2), activation, quantisation where the dtype needs it,
and un-permute / reduce. Token distribution (balanced / power_law_a / uniform) is turned into
per-expert token counts on the measured rank (EP rank 0 = the max-load rank, helper.py:3150-3162)
by re-running the collector's generators (helper.py balanced_logits :2780, power-law generator
:3076, DeepEP generators :3467,:3508) with a numpy RNG; power-law rows average 5 draws, exactly
as the collectors average 5 logits sets per timed call.

Citation keys (all paths are inside the scratchpad clones named in BRIEF.md):
  COL   = AISimulate collector @ AISIM_SHA (common.py), python/aisimulate/collector/...
  VLLM  = src-vllm/repo at the collection tag (v0.19.0 / v0.24.0 / v0.25.0 / v0.30.0 / v0.31.0)
  SGL   = src-sglang at the collection tag (v0.5.6.post2 / v0.5.10 / v0.5.14 / v0.5.20 / v0.5.21)
  TRT   = src-trtllm at the collection tag (v1.3.0rc10 / rc20 / rc23 / rc29)
"""
from __future__ import annotations

import functools
import json
import math
import os
import subprocess
import sys
import zlib

import numpy as np
import pandas as pd

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import launch  # noqa: E402

HERE = os.path.dirname(os.path.abspath(__file__))
SCR = os.environ.get("BLIS_INV_CACHE", os.path.expanduser("~/.cache/blis-invariance"))
CFG_CACHE = os.path.join(SCR, "moe_triton_configs.json")   # generated snapshot of the tuned JSONs
SMS = 132
SMEM_SM = 228 * 1024        # hopper_facts.yaml: 228 KB smem / SM (227 KB opt-in per block)
REGS_SM = 65536
THREADS_SM = 2048
BMS = (1, 8, 16, 32, 48, 64, 128, 256)

# ------------------------------------------------------------------------------------ citations
C_COL_V = "COL:vllm/collect_moe.py:897-970 (FusedMoE module call, benchmark_with_power CUDA graph, 5 logits/iter for power_law)"
C_COL_S = "COL:sglang/collect_moe.py:463-620,1074-1124 (direct fused_moe w/ override_config, or framework layer; graph)"
C_COL_T = "COL:trtllm/collect_moe.py:740-790 (create_moe().forward, autotuned, graph w/ eager fallback)"
C_COL_DE = "COL:wideep/sglang/collect_deepep_moe.py:430-640 (context: run_moe_core eager, cuda events) / :663-900 (generation: graph)"
C_COL_WT = "COL:wideep/trtllm/collect_moe_compute.py:1080-1180 (router on dp tokens + fused_moe on rank0 tokens; graph)"
C_TOPK_V = "VLLM:csrc/libtorch_stable/moe/topk_softmax_kernels.cu:602-616 (topkGating, WARPS_PER_TB rows/CTA)"
C_ALIGN_V = "VLLM:csrc/libtorch_stable/moe/moe_align_sum_kernels.cu:497-585 (small-batch 1 CTA if numel<1024&&E<=64 else align<<<2,1024>>> + sort<<<numel/256>>>)"
C_PAD_V = "VLLM:vllm/model_executor/layers/fused_moe/moe_align_block_size.py:74-80 (max_num_tokens_padded)"
C_TRI_V = "VLLM:vllm/model_executor/layers/fused_moe/fused_moe.py:706-770 (grid=cdiv(EM,BM)*cdiv(N,BN)), :1425-1471 (naive block assignment), :999-1075 (E=..,N=..,device_name=NVIDIA_H200 JSON), :1203-1300 (default config)"
C_TRI_S = "SGL:python/sglang/srt/layers/moe/moe_runner/triton_utils/fused_moe_triton_config.py:52-150 (configs/triton_*/E=..,N=..,device_name=NVIDIA_H200 JSON, newest-first fallback), :153-240 (default); COL:sglang/collect_moe.py:1166-1181 (same config both GEMMs)"
C_FLOW_V = "VLLM:vllm/model_executor/layers/fused_moe/fused_moe.py:1537-1740 (quant a1, align, w13, act, quant a2, zero cache3 if expert_map, w2, moe_sum)"
C_FLOW_S = "SGL:python/sglang/srt/layers/moe/moe_runner/triton_utils/fused_moe.py:358-760 (align, w13, silu_and_mul, w2, moe_sum_reduce)"
C_MARLIN = "VLLM:vllm/model_executor/layers/fused_moe/experts/marlin_moe.py:315-381 (block_size_m loop, 2x moe_wna16_marlin_gemm, act, sum); VLLM:csrc/libtorch_stable/moe/marlin_moe_wna16/ops.cu:132-146,488-533 (thread cfg, grid=sms*blocks_per_sm)"
C_CUT_T = "TRT:cpp/tensorrt_llm/kernels/cutlass_kernels/moe_gemm/moe_kernels.cu:4232-4300 (prologue fused<=256 tok else 3-step, expandInputRows, setupTmaWS, gemm1, act, gemm2, finalize), :4429 (strides kernel)"
C_TILE_T = "TRT:cpp/tensorrt_llm/kernels/cutlass_kernels/cutlass_heuristic.cpp:221-241 (grouped sm90 tiles 128x{16,32,64,128,256},256x128; swap_ab tactic :4509) - autotuner choice -> alts"
C_ROUTE_T = "TRT:tensorrt_llm/_torch/modules/fused_moe/routing.py:751-761 (renorm_moe_routing_op, torch.topk+softmax if E>512)"
C_OAI = "VLLM:vllm/model_executor/layers/fused_moe/experts/gpt_oss_triton_kernels_moe.py (routing + 2x matmul_ogs, fused swiglu); TRT collect_moe.py:440-450 (Hopper gpt-oss -> TritonFusedMoE)"
C_DG = "SGL:python/sglang/srt/layers/moe/ep_moe/layer.py DeepEPMoE.run_moe_core (deep_gemm runner: ep_scatter, m_grouped_fp8_gemm_nt_contiguous/masked, silu_and_mul(+quant), ep_gather)"


# ------------------------------------------------------------------------------------ workloads
def _sample_power_law(rng, n, alpha, xmin, xmax):          # COL:helper.py:2799-2819
    u = rng.random(n)
    if alpha == 1:
        return xmin * np.exp(u * math.log(xmax / xmin))
    return ((xmax ** (1 - alpha) - xmin ** (1 - alpha)) * u + xmin ** (1 - alpha)) ** (1 / (1 - alpha))


def _waterfill_add(c, r, cap):
    """Add r units to the lowest entries without exceeding cap (the argmin round-robin of
    helper.py:3047-3073 converges to this water level)."""
    if r <= 0:
        return c
    lo, hi = c.min(), cap
    for _ in range(60):
        mid = 0.5 * (lo + hi)
        if np.clip(mid - c, 0, cap - c).sum() < r:
            lo = mid
        else:
            hi = mid
    add = np.floor(np.clip(hi - c, 0, cap - c))
    rest = int(r - add.sum())
    out = c + add
    if rest > 0:
        idx = np.argsort(out, kind="stable")
        idx = idx[out[idx] < cap][:rest]
        out[idx] += 1
    return out


def _waterfill_drain(c, r):
    if r <= 0:
        return c
    lo, hi = 0.0, c.max()
    for _ in range(60):
        mid = 0.5 * (lo + hi)
        if np.clip(c - mid, 0, None).sum() > r:
            lo = mid
        else:
            hi = mid
    sub = np.floor(np.clip(c - hi, 0, None))
    out = c - sub
    rest = int(r - sub.sum())
    if rest > 0:
        idx = np.argsort(-out, kind="stable")[:rest]
        out[idx] -= 1
    return out


def _power_law_counts(rng, T, E, topk, ep, alpha):
    """helper.py:3076-3176: sampled per-expert counts, max-load EP rank swapped to rank 0."""
    if T * topk > E:
        x = _sample_power_law(rng, E, alpha, 1, T * 0.8)
    else:
        x = _sample_power_law(rng, E, alpha, 0.01, 2)
    target = T * topk
    c = np.round(x / x.sum() * target).astype(np.float64)
    over = np.clip(c - T, 0, None).sum()
    c = np.minimum(c, T)
    c = _waterfill_add(c, over, T)
    delta = target - c.sum()
    c = _waterfill_add(c, delta, T) if delta > 0 else _waterfill_drain(c, -delta)
    g = c.reshape(ep, E // ep)
    j = int(g.sum(1).argmax())
    if j:
        g[[0, j]] = g[[j, 0]]
    return g.reshape(-1).astype(np.int64)


def _assign(counts, T, topk):                               # helper.py:3021-3044
    order = np.argsort(-counts, kind="stable")
    flat = np.repeat(order, counts[order])
    if flat.size != T * topk:                               # rounding residue: pad/trim like a
        flat = np.resize(flat, T * topk)                    # best-effort fill (rare)
    return flat.reshape(topk, T).T


def _balanced_sel(T, E, topk):                              # helper.py:2780-2796
    stride = math.ceil(E / topk)
    ti = np.arange(T)[:, None].astype(np.float64)
    kj = np.arange(topk)[None, :].astype(np.float64)
    if T >= stride:
        sel = (ti + kj * stride) % E
    else:
        sel = (ti * stride / T + kj * stride) % E
    sel = sel.astype(np.int64)
    # duplicate ids in a row: topk of the one-hot softmax keeps each once and fills with the
    # lowest unused expert ids (ties).  Rare; handled approximately.
    return sel


def _stats(counts_local, tok0, topk, clamp_extra=0):
    c = counts_local.astype(np.int64).copy()
    if clamp_extra:
        c[0] += clamp_extra
    d = {"tok0": float(tok0), "pairs": float(c.sum()), "n_act": float((c > 0).sum()),
         "maxc": float(c.max() if c.size else 0)}
    for bm in BMS:
        d[f"t{bm}"] = float(np.ceil(c / bm).sum())
    return d


@functools.lru_cache(maxsize=None)
def workload(T, E, topk, ep, dist, draws=5):
    """Per-key token statistics on the measured rank (rank 0) for its E/ep local experts.

    std    : local token-expert pairs only (vLLM expert_map / TRT start..end expert / SGLang
             framework dispatcher drop remote pairs).
    clamp  : SGLang direct-Triton EP path: remote ids clamped to expert 0 with weight 0
             (COL:sglang/collect_moe.py:567-578), M = rank-0 tokens only.
    """
    T, E, topk, ep = int(T), int(E), int(topk), int(ep)
    El = E // ep
    acc_s, acc_c = [], []
    if dist in ("balanced", "uniform_bal"):
        sel = _balanced_sel(T, E, topk)
        it = [sel]
    else:
        alpha = float(dist.split("_")[-1])
        rng = np.random.default_rng(zlib.crc32(repr((T, E, topk, ep, dist)).encode()))
        it = []
        for _ in range(draws):
            cnt = _power_law_counts(rng, T, E, topk, ep, alpha)
            it.append(_assign(cnt, T, topk))
    for sel in it:
        loc = sel < El
        tok0 = int(loc.any(1).sum())
        cl = np.bincount(sel[loc], minlength=El)[:El]
        acc_s.append(_stats(cl, tok0, topk))
        acc_c.append(_stats(cl, tok0, topk, clamp_extra=int(tok0 * topk - cl.sum())))
    out = {k: float(np.mean([a[k] for a in acc_s])) for k in acc_s[0]}
    out.update({k + "_c": float(np.mean([a[k] for a in acc_c])) for k in acc_c[0]})
    return out


def _rowstats(keys: pd.DataFrame):
    """keys: columns T,E,topk,ep,dist -> DataFrame of workload stats aligned to keys."""
    u = keys.drop_duplicates().reset_index(drop=True)
    st = pd.DataFrame([workload(*r) for r in u.itertuples(index=False)])
    u = pd.concat([u, st], axis=1)
    return keys.merge(u, on=list(keys.columns), how="left")


# ------------------------------------------------------------------------------------ helpers
def cdiv(a, b):
    return -(-np.asarray(a, dtype=np.float64) // b)


def occ_of(threads, smem, regs):
    """CTAs/SM from the three sm_90 limits (hopper_facts.yaml; occupancy.py reproduces the
    header; this is its first-order form): threads 2048, regs 64K, smem 228 KB (+1 KB/CTA)."""
    threads = np.asarray(threads, float)
    a = np.floor(THREADS_SM / threads)
    b = np.floor(REGS_SM / (threads * np.asarray(regs, float)))
    c = np.floor(SMEM_SM / (np.asarray(smem, float) + 1024))
    return np.clip(np.minimum(np.minimum(a, b), np.minimum(c, 32)), 1, 32)


class Acc:
    def __init__(self, n):
        self.n, self.frames = n, []

    def add(self, mask, alt=0, **kw):
        idx = np.nonzero(mask)[0] if mask is not None else np.arange(self.n)
        if not len(idx):
            return
        sub = {}
        for k, v in kw.items():
            if isinstance(v, np.ndarray) and v.ndim == 1 and len(v) == self.n:
                sub[k] = v[idx]
            elif isinstance(v, pd.Series):
                sub[k] = v.to_numpy()[idx]
            else:
                sub[k] = v
        f = launch.frame(idx, alt=alt, **sub)
        self.frames.append(f)

    def out(self):
        L = pd.concat(self.frames, ignore_index=True)
        num = [c for c in launch.NUM if c in L.columns]
        L[num] = L[num].astype(float)
        L["alt"] = L["alt"].astype(np.int64)
        return L


def small(A, mask, name, grid, total_cc, hbm, sfu=0.0, threads=256, l2=None, dep=1.0, graph=1,
          cite="", guessed=0, alt=0):
    grid = np.maximum(1.0, np.asarray(grid, float))
    occ = min(32.0, THREADS_SM // threads)
    A.add(mask, alt=alt, name=name, grid=grid, occ=occ, u_cc=np.asarray(total_cc, float) / grid,
          u_sfu=np.asarray(sfu, float) / grid, hbm_bytes=hbm, l2_bytes=hbm if l2 is None else l2,
          dep=dep, graph=graph, cite=cite, guessed=guessed)


def ew(A, mask, name, elems, rbytes, wbytes, cc=2.0, sfu=0.0, threads=256, vec=8, graph=1, cite="",
       guessed=0, alt=0, dep=1.0, maxgrid=None, l2=None):
    elems = np.asarray(elems, float)
    grid = np.maximum(1.0, cdiv(elems, threads * vec))
    if maxgrid is not None:
        grid = np.minimum(grid, maxgrid)
    small(A, mask, name, grid, cc * elems, np.asarray(rbytes, float) + wbytes, sfu=sfu * elems,
          threads=threads, l2=l2, dep=dep, graph=graph, cite=cite, guessed=guessed, alt=alt)


def gemm(A, mask, name, *, m_tiles, BM, BN, K, N, n_act, a_rows, pairs, wb, ab, ob, tc,
         grid_total=None, occ=1.0, persistent=0, dep=2.0, graph=1, cite="", guessed=0, alt=0,
         cc_per_welem_tile=0.0, k_parts=1.0, extra_hbm=0.0):
    """Grouped GEMM over the active experts: m_tiles row-tiles of BM (summed over experts),
    cdiv(N,BN) column tiles, full K.  Padding rows/cols count as tensor work (the MMA runs them).
    grid_total > units adds idle (early-exit) CTAs: per-unit work is the mean over all CTAs."""
    m_tiles = np.asarray(m_tiles, float)
    n_tiles = cdiv(N, BN)
    work = np.maximum(m_tiles * n_tiles, 1.0)
    flops = m_tiles * BM * n_tiles * BN * np.asarray(K, float) * 2.0
    deq = m_tiles * n_tiles * BN * np.asarray(K, float) * cc_per_welem_tile
    if persistent:
        units = work * k_parts
        grid = np.minimum(units, SMS * occ)
    else:
        units = work if grid_total is None else np.maximum(grid_total, work)
        grid = units
    hbm = (np.asarray(n_act, float) * N * K * wb + np.asarray(a_rows, float) * K * ab
           + np.asarray(pairs, float) * N * ob + extra_hbm)
    l2 = m_tiles * n_tiles * (BM * K * ab + BN * K * wb) + np.asarray(pairs, float) * N * ob
    kw = {f"u_tc_{tc}": flops / units}
    A.add(mask, alt=alt, name=name, grid=grid, occ=occ, persistent=persistent, units=units,
          u_cc=deq / units, hbm_bytes=hbm, l2_bytes=np.maximum(l2, hbm), dep=dep, graph=graph,
          cite=cite, guessed=guessed, **kw)


# ------------------------------------------------------------------------------------ row prep
def prep(df, T=None):
    d = {}
    d["T"] = df["num_tokens"].to_numpy(float) if T is None else T
    d["H"] = df["hidden_size"].to_numpy(float)
    d["E"] = df["num_experts"].to_numpy(float)
    d["k"] = df["topk"].to_numpy(float)
    d["tp"] = df["moe_tp_size"].to_numpy(float)
    d["ep"] = df["moe_ep_size"].to_numpy(float)
    d["I"] = np.floor(df["inter_size"].to_numpy(float) / d["tp"])
    d["El"] = np.floor(d["E"] / d["ep"])
    return d


def attach_stats(df, d, dist_col="distribution", E=None, ep=None, T=None):
    keys = pd.DataFrame({"T": (df["num_tokens"] if T is None else pd.Series(T)).astype(np.int64).to_numpy(),
                         "E": (df["num_experts"] if E is None else pd.Series(E)).astype(np.int64).to_numpy(),
                         "topk": df["topk"].astype(np.int64).to_numpy(),
                         "ep": (df["moe_ep_size"] if ep is None else pd.Series(ep)).astype(np.int64).to_numpy(),
                         "dist": df[dist_col].astype(str).to_numpy()})
    st = _rowstats(keys)
    for c in st.columns:
        if c not in ("T", "E", "topk", "ep", "dist"):
            d[c] = st[c].to_numpy(float)
    return d


WB = {"bfloat16": 2.0, "fp8": 1.0, "fp8_block": 1.0 + 4.0 / (128 * 128), "int4_wo": 0.5 + 2.0 / 128,
      "w4a16_mxfp4": 0.5 + 1.0 / 32}
TC = {"bfloat16": "bf16", "fp8": "fp8", "fp8_block": "fp8", "int4_wo": "bf16", "w4a16_mxfp4": "bf16"}
AB = {"bfloat16": 2.0, "fp8": 1.0, "fp8_block": 1.0, "int4_wo": 2.0, "w4a16_mxfp4": 2.0}


# ------------------------------------------------------------------------------------ Triton configs
def _git_show(repo, tag, path):
    try:
        return subprocess.run(["git", "-C", repo, "show", f"{tag}:{path}"], capture_output=True,
                              text=True, check=True, timeout=120).stdout
    except Exception:
        return None


@functools.lru_cache(maxsize=None)
def _git_ls(repo, tag, path):
    try:
        out = subprocess.run(["git", "-C", repo, "ls-tree", "-r", "--name-only", tag, path],
                             capture_output=True, text=True, check=True).stdout
        return out.split("\n")
    except Exception:
        return []


_CFG = None


def _cfg_cache():
    global _CFG
    if _CFG is None:
        _CFG = json.load(open(CFG_CACHE)) if os.path.exists(CFG_CACHE) else {}
    return _CFG


def build_config_cache(needed):
    """Snapshot the tuned fused_moe JSONs the rows can hit (needed: set of (fw, tag, E, N, dtype))."""
    cache = _cfg_cache()
    vllm, sgl = f"{SCR}/src-vllm/repo", f"{SCR}/src-sglang"
    for fw, tag, E, N, dt in sorted(needed):
        key = f"{fw}|{tag}|{E}|{N}|{dt}"
        if key in cache:
            continue
        hit = None
        if fw == "vllm":
            sel = {"bfloat16": "", "fp8": ",dtype=fp8_w8a8", "fp8_block": ",dtype=fp8_w8a8,block_shape=[128,128]"}[dt]
            p = f"vllm/model_executor/layers/fused_moe/configs/E={E},N={N},device_name=NVIDIA_H200{sel}.json"
            s = _git_show(vllm, tag, p) if p in _git_ls(vllm, tag, "vllm/model_executor/layers/fused_moe/configs") else None
            if s:
                hit = (p, json.loads(s))
        else:
            sel = {"bfloat16": "", "fp8_block": ",dtype=fp8_w8a8,block_shape=[128, 128]"}.get(dt, "")
            names = [x for x in _git_ls(sgl, tag, "python/sglang/srt/layers/moe")
                     if f"/E={E},N={N},device_name=NVIDIA_H200{sel}.json" in x and "/configs/triton_" in x]
            def ver(p):
                v = p.split("/configs/triton_")[1].split("/")[0]
                return tuple(int(t) for t in v.split("_"))
            for p in sorted(names, key=ver, reverse=True):            # newest-first fallback
                s = _git_show(sgl, tag, p)
                if s:
                    hit = (p, json.loads(s))
                    break
        if hit:
            js = {k: v for k, v in hit[1].items() if k != "triton_version"}
            cache[key] = {"file": f"{fw}@{tag}:{hit[0]}", "cfg": js}
        else:
            cache[key] = None
        print("cfg", key, "->", cache[key]["file"] if cache[key] else "default", file=sys.stderr, flush=True)
    json.dump(cache, open(CFG_CACHE, "w"), indent=0, sort_keys=True)
    return cache


def _default_cfg(fw, tag, M, E, N, dt):
    if fw == "vllm":
        new = tag >= "v0.25.0"
        if dt == "fp8_block":                     # VLLM fused_moe.py get_default_config
            if new and M <= 8:
                bn, st = 64, (4 if M <= 4 else 3)
            else:
                bn, st = 128, 3
            return dict(BLOCK_SIZE_M=16 if M <= 64 else 64, BLOCK_SIZE_N=bn, BLOCK_SIZE_K=128,
                        GROUP_SIZE_M=1 if M <= 16 else 32, num_warps=4, num_stages=st)
        bm = 16 if M <= 32 else 32 if M <= 96 else 64 if M <= 512 else 128
        return dict(BLOCK_SIZE_M=bm, BLOCK_SIZE_N=64 if M <= 64 else 128,
                    BLOCK_SIZE_K=128 if (dt == "fp8" or M <= 64) else 64, GROUP_SIZE_M=16 if M // max(E, 1) > 128 else 1,
                    num_warps=4 if M <= 128 else 8, num_stages=4 if M <= 32 else 3)
    if dt == "fp8_block":                         # SGL fused_moe_triton_config.py:198-207
        return dict(BLOCK_SIZE_M=64, BLOCK_SIZE_N=128, BLOCK_SIZE_K=128, GROUP_SIZE_M=32, num_warps=4, num_stages=3)
    if M <= E:                                    # :208-221
        return dict(BLOCK_SIZE_M=16, BLOCK_SIZE_N=32, BLOCK_SIZE_K=64, GROUP_SIZE_M=1)
    return dict(BLOCK_SIZE_M=64, BLOCK_SIZE_N=64, BLOCK_SIZE_K=32, GROUP_SIZE_M=8)


def triton_cfg(fw, tag, M, E, N, dt):
    c = _cfg_cache().get(f"{fw}|{tag}|{E}|{N}|{dt}")
    if c:
        keys = sorted(int(k) for k in c["cfg"])
        m = min(keys, key=lambda x: abs(x - M))
        cfg = dict(c["cfg"][str(m)])
        src = c["file"].split("/")[-1]
    else:
        cfg, src = _default_cfg(fw, tag, M, E, N, dt), "default"
    cfg.setdefault("num_warps", 4)
    cfg.setdefault("num_stages", 2 if fw == "sglang" else 3)  # triton.Config defaults (num_stages=3 / sgl override 2 guessed)
    return cfg, src


FW_TAG = {"0.19.0": "v0.19.0", "0.19.1": "v0.19.1", "0.24.0": "v0.24.0", "0.25.0": "v0.25.0", "0.30.0": "v0.30.0",
          "0.31.0": "v0.31.0", "0.5.10": "v0.5.10", "0.5.14": "v0.5.14", "0.5.20": "v0.5.20", "0.5.21": "v0.5.21",
          "0.5.6.post2": "v0.5.6.post2"}


# ------------------------------------------------------------------------------------ families
def _router(A, d, mask, fw, graph=1, T=None, E=None, alt=0, cite=None):
    T = d["T"] if T is None else T
    E = d["E"] if E is None else E
    k = d["k"]
    elems = T * E
    if mask is None:
        mask = np.ones(len(k), bool)
    if fw == "trtllm":
        big = (E > 512) | (k > 16)
        # renorm_moe_routing_op: one fused kernel; E>512: torch.topk (+cast) + softmax = 3 launches
        small(A, mask & ~big, "renorm_routing", cdiv(T, 4), elems * (3 + k), T * E * 2 + T * k * 8,
              sfu=T * k, threads=128, graph=graph, cite=C_ROUTE_T, alt=alt)
        small(A, mask & big, "torch_topk", cdiv(T, 1), elems * (3 + k), T * E * 2 + T * k * 6, threads=256,
              graph=graph, cite=C_ROUTE_T, alt=alt, guessed=1)
        ew(A, mask & big, "topk_idx_cast", T * k, T * k * 8, T * k * 4, graph=graph, cite=C_ROUTE_T, alt=alt)
        ew(A, mask & big, "softmax", T * k, T * k * 2, T * k * 4, sfu=1.0, cc=4, graph=graph, cite=C_ROUTE_T, alt=alt)
        return
    small(A, mask, "topk_softmax", cdiv(T, 4), elems * (3 + 2 * k), T * E * 2 + T * k * 8, sfu=elems,
          threads=128, graph=graph, cite=cite or C_TOPK_V, alt=alt)


def _align(A, d, mask, numel, Eg, BM, graph=1, cite=C_ALIGN_V, alt=0):
    numel = np.asarray(numel, float)
    if mask is None:
        mask = np.ones(len(numel), bool)
    mpad = numel + Eg * (BM - 1)
    mpad = np.where(numel < Eg, np.minimum(numel * BM, mpad), mpad)
    sm = (numel < 1024) & (Eg <= 64)
    small(A, mask & sm, "moe_align_small", 1, numel * 4 + mpad, numel * 4 + mpad * 4 + Eg * 8, threads=1024,
          dep=4, graph=graph, cite=cite, alt=alt)
    small(A, mask & ~sm, "moe_align", 2, numel * 4 + mpad + Eg * 16, numel * 4 + mpad * 4 + Eg * 8, threads=1024,
          dep=4, graph=graph, cite=cite, alt=alt)
    small(A, mask & ~sm, "count_and_sort", np.minimum(cdiv(numel, 256), 65535), numel * 6, numel * 12, threads=256,
          dep=2, graph=graph, cite=cite, alt=alt)
    return mpad


def _act(A, mask, rows, I, gated, out_b, graph=1, cite="", alt=0, name="silu_and_mul"):
    n_in = rows * I * np.where(np.asarray(gated), 2.0, 1.0)
    ew(A, mask, name, rows * I, n_in * 2, rows * I * out_b, cc=6, sfu=2, graph=graph, cite=cite, alt=alt)


def _quant_group(A, mask, rows, K, graph=1, cite="", alt=0, name="per_token_group_quant_fp8", guessed=0):
    # 1x128 groups: read bf16, write fp8 + fp32 scale per group
    ew(A, mask, name, rows * K, rows * K * 2, rows * K * (1 + 4.0 / 128), cc=5, graph=graph, cite=cite,
       alt=alt, guessed=guessed)


# ---------- Triton fused_moe (vLLM, SGLang)
def lower_triton(df, d, fw, ks):
    n = len(df)
    A = Acc(n)
    dt = df["moe_dtype"].astype(str).to_numpy()
    ver = df["version"].astype(str).map(FW_TAG).to_numpy()
    H, I, E, El, k, T, ep = d["H"], d["I"], d["E"], d["El"], d["k"], d["T"], d["ep"]
    gated = np.ones(n, bool)
    graph = 1
    direct_clamp = np.zeros(n, bool)
    if fw == "sglang":
        # direct (non-framework) path unless the model's case YAML carries routing overrides
        fwk = np.array([_sgl_framework_shape(r) for r in zip(df.hidden_size, df.inter_size, df.num_experts, df.topk)])
        direct_clamp = (~fwk) & (ep > 1)
    M = np.where(direct_clamp, d["tok0"], T)                    # tokens the kernel sees
    pairs = np.where(direct_clamp, d["pairs_c"], d["pairs"])
    nact = np.where(direct_clamp, d["n_act_c"], d["n_act"])
    numel = M * k
    # config per row (unique keys)
    key = pd.DataFrame({"tag": ver, "M": M.astype(np.int64), "E": El.astype(np.int64), "N": I.astype(np.int64), "dt": dt})
    u = key.drop_duplicates()
    rows = []
    for r in u.itertuples(index=False):
        cfg, src = triton_cfg(fw, r.tag, int(r.M), int(r.E), int(r.N), r.dt)
        rows.append((cfg["BLOCK_SIZE_M"], cfg["BLOCK_SIZE_N"], cfg["BLOCK_SIZE_K"], cfg["num_warps"], cfg["num_stages"], src))
    u = pd.concat([u.reset_index(drop=True), pd.DataFrame(rows, columns=["BM", "BN", "BK", "W", "S", "src"])], axis=1)
    m = key.merge(u, on=list(key.columns), how="left")
    BM, BN, BK, W, S = (m[c].to_numpy(float) for c in ("BM", "BN", "BK", "W", "S"))
    BK = np.where(dt == "fp8_block", np.minimum(BK, 128), BK)
    src = m["src"].to_numpy()
    # m-tiles over local experts for the chosen BM
    tiles = np.zeros(n)
    for bm in BMS:
        sel = BM == bm
        tiles[sel] = np.where(direct_clamp, d[f"t{bm}_c"], d[f"t{bm}"])[sel]
    other = ~np.isin(BM, BMS)
    if other.any():                                             # BM not in table: bound by pairs/BM + n_act
        tiles[other] = np.minimum(pairs[other], cdiv(pairs[other], BM[other]) + nact[other])
    naive = np.zeros(n, bool)
    if fw == "vllm":
        naive = (ep == 1) & (T * k * 4 <= E) & (ver >= "v0.24.0")
    tiles = np.where(naive, numel, tiles)
    ab = np.array([AB[x] for x in dt])
    wb = np.array([WB[x] for x in dt])
    tc = np.array([TC[x] for x in dt])
    q = (dt == "fp8") | (dt == "fp8_block")
    # 1. routing
    if fw == "vllm":
        _router(A, d, None, fw, graph)
    else:
        nr = ~direct_clamp
        _router(A, d, nr, fw, graph, cite="SGL:sgl_kernel topk_softmax (select_experts)")
        # direct path copies topk_weights/ids/router_logits into the captured buffers (COL:556-563)
        ew(A, nr & ~_fwmask(df), "copy_router_logits", T * E, T * E * 4, T * E * 4, cc=0, graph=graph, cite=C_COL_S)
        ew(A, nr & ~_fwmask(df), "copy_topk", T * k * 2, T * k * 8, T * k * 8, cc=0, graph=graph, cite=C_COL_S)
        ew(A, direct_clamp, "topk_ids_clamp", numel, numel * 4, numel * 4, cc=1, graph=graph, cite=C_COL_S)
    # 2. input quant
    ew(A, dt == "fp8", "dyn_fp8_absmax", M * H, M * H * 2, 4, cc=2, graph=graph, cite=C_FLOW_V, guessed=1)
    ew(A, dt == "fp8", "scaled_fp8_quant", M * H, M * H * 2, M * H, cc=3, graph=graph, cite=C_FLOW_V)
    _quant_group(A, dt == "fp8_block", M, H, graph, cite=C_FLOW_V)
    # 3. align
    Eg = np.where(fw == "vllm", E, El)
    mpad = _align(A, d, ~naive, numel, Eg, BM, graph, cite=C_ALIGN_V + "; " + C_PAD_V)
    EM = np.where(naive, numel * BM, np.where(M < BM, np.minimum(mpad, numel * BM), mpad))
    grid_m = cdiv(EM, BM)
    # occupancy (registers guessed: 64 + accumulator fp32 per thread * 1.5)
    thr = W * 32
    regs = np.minimum(255, 64 + 1.5 * BM * BN / thr)
    a_rows = np.minimum(M, pairs)
    for g, (N_, K_, nm) in enumerate(((2 * I, H, "fused_moe_w13"), (H, I, "fused_moe_w2"))):
        smem = S * (BM * BK * ab + BK * BN * wb)
        oc = occ_of(thr, smem, regs)
        ob = 2.0
        grid_total = grid_m * cdiv(N_, BN)
        cite = (C_TRI_V if fw == "vllm" else C_TRI_S)
        A_rows = a_rows if g == 0 else pairs
        for s in np.unique(src):
            msk = src == s
            for t in np.unique(tc[msk]):
                mm = msk & (tc == t)
                gemm(A, mm, nm, m_tiles=tiles, BM=BM, BN=BN, K=K_, N=N_, n_act=nact, a_rows=A_rows, pairs=pairs,
                     wb=wb, ab=ab, ob=ob, tc=t, grid_total=grid_total, occ=oc, dep=2, graph=graph,
                     cite=f"{cite}; cfg={s}", guessed=0)
        if g == 0:
            _act(A, None, np.where(direct_clamp, numel, T * k), I, True, 2.0, graph, cite=C_FLOW_V if fw == "vllm" else C_FLOW_S)
            _quant_group(A, dt == "fp8_block", numel, I, graph, cite=C_FLOW_V)
            ew(A, dt == "fp8", "dyn_fp8_absmax2", numel * I, numel * I * 2, 4, cc=2, graph=graph, cite=C_FLOW_V, guessed=1)
            ew(A, dt == "fp8", "scaled_fp8_quant2", numel * I, numel * I * 2, numel * I, cc=3, graph=graph, cite=C_FLOW_V)
            if fw == "vllm":
                ew(A, ep > 1, "zero_cache3", T * k * H, 0, T * k * H * 2, cc=0, graph=graph, cite=C_FLOW_V)
    # 4. reduce over topk
    red = np.ones(n, bool) if fw == "vllm" else (k > 2)
    ew(A, red, "moe_sum", M * H, numel * H * 2, M * H * 2, cc=k, graph=graph,
       cite=(C_FLOW_V if fw == "vllm" else C_FLOW_S))
    ew(A, (~red) & (k == 2), "add_topk2", M * H, numel * H * 2, M * H * 2, cc=1, graph=graph, cite=C_FLOW_S)
    return A.out()


@functools.lru_cache(maxsize=None)
def _sgl_framework_shapes():
    import yaml
    out = set()
    root = f"{SCR}/aisim-src/repo/python/aisimulate/collector/cases/models"
    for f in os.listdir(root):
        try:
            y = yaml.safe_load(open(os.path.join(root, f)))
        except Exception:
            continue
        for c in ((y or {}).get("model_case_values") or {}).get("moe") or []:
            if any(c.get(x) not in (None, False) for x in ("sglang_moe_routing_method_type", "sglang_moe_num_expert_group",
                                                           "sglang_moe_has_correction_bias", "sglang_moe_topk_group")) or \
               c.get("sglang_moe_scoring_func", "softmax") != "softmax" or c.get("sglang_moe_renormalize", True) is False:
                out.add((c.get("hidden_size"), c.get("inter_size"), c.get("num_experts"), c.get("topk")))
    return frozenset(out)


def _sgl_framework_shape(r):
    return tuple(int(x) for x in r) in _sgl_framework_shapes()


def _fwmask(df):
    return np.array([_sgl_framework_shape(r) for r in zip(df.hidden_size, df.inter_size, df.num_experts, df.topk)])


# ---------- Marlin MoE (vLLM / SGLang weight-only int4 / mxfp4)
def lower_marlin(df, d, fw):
    n = len(df)
    A = Acc(n)
    dt = df["moe_dtype"].astype(str).to_numpy()
    H, I, E, El, k, T = d["H"], d["I"], d["E"], d["El"], d["k"], d["T"]
    graph = 1
    _router(A, d, None, fw, graph, cite=C_TOPK_V if fw == "vllm" else "SGL:TopK select_experts")
    # block_size_m loop: first of [8,16,32,48,64] with M*topk/E/bsm < 0.9 (E = local experts)
    r = T * k / El
    bsm = np.full(n, 64.0)
    for b in (48, 32, 16, 8):
        bsm = np.where(r / b < 0.9, b, bsm)
    numel = T * k
    _align(A, d, None, numel, np.where(fw == "vllm", E, El), bsm, graph, cite=C_ALIGN_V)
    tiles = np.zeros(n)
    for b in (8, 16, 32, 48, 64):
        tiles = np.where(bsm == b, d[f"t{b}"], tiles)
    tmb = cdiv(bsm, 16)
    tk = np.where(tmb > 1, 64.0, 128.0)
    tn = np.where(tmb > 1, 256.0, 128.0)
    wb = np.array([WB[x] for x in dt])
    for g, (N_, K_, nm) in enumerate(((2 * I, H, "marlin_moe_w13"), (H, I, "marlin_moe_w2"))):
        tn_g = np.minimum(tn, np.maximum(64.0, N_))
        work = tiles * cdiv(N_, tn_g)
        kt = cdiv(K_, tk)
        kp = np.minimum(kt, np.maximum(1.0, cdiv(SMS, np.maximum(work, 1))))
        gemm(A, None, nm, m_tiles=tiles, BM=tmb * 16, BN=tn_g, K=K_, N=N_, n_act=d["n_act"],
             a_rows=np.minimum(T, d["pairs"]) if g == 0 else d["pairs"], pairs=d["pairs"], wb=wb, ab=2.0, ob=2.0,
             tc="bf16", occ=1.0, persistent=1, dep=2 + 2 * (kp > 1), graph=graph, cite=C_MARLIN, guessed=1,
             cc_per_welem_tile=1.5, k_parts=kp)
        if g == 0:
            _act(A, None, numel, I, True, 2.0, graph, cite=C_MARLIN)
    ew(A, None, "moe_sum", T * H, numel * H * 2, T * H * 2, cc=k, graph=graph, cite=C_MARLIN)
    return A.out()


# ---------- OAI triton_kernels matmul_ogs (gpt-oss mxfp4 on Hopper)
def lower_oai(df, d, fw):
    n = len(df)
    A = Acc(n)
    H, I, E, El, k, T = d["H"], d["I"], d["E"], d["El"], d["k"], d["T"]
    graph = 1
    _router(A, d, None, "vllm" if fw != "trtllm" else "trtllm", graph, cite=C_OAI)
    # routing(): bitmatrix/histogram + scatter/gather index compaction (guessed 3 launches)
    for nm in ("routing_hist", "routing_offsets", "routing_indx"):
        small(A, None, nm, cdiv(T * k, 1024), T * k * 8, T * k * 16 + El * 8, threads=1024, dep=2, graph=graph,
              cite=C_OAI, guessed=1)
    avg = d["pairs"] / np.maximum(d["n_act"], 1)
    BM = np.clip(2 ** np.ceil(np.log2(np.maximum(avg, 1))), 16, 128)
    tiles = np.zeros(n)
    for b in (16, 32, 64, 128):
        tiles = np.where(BM == b, d[f"t{b}"], tiles)
    for g, (N_, K_, nm) in enumerate(((2 * I, H, "matmul_ogs_w13_swiglu"), (H, I, "matmul_ogs_w2_scatter"))):
        gemm(A, None, nm, m_tiles=tiles, BM=BM, BN=128.0, K=K_, N=N_ / (2 if g == 0 else 1) * (2 if g == 0 else 1),
             n_act=d["n_act"], a_rows=np.minimum(T, d["pairs"]) if g == 0 else d["pairs"], pairs=d["pairs"],
             wb=WB["w4a16_mxfp4"], ab=2.0, ob=2.0, tc="bf16", occ=1.0, dep=2, graph=graph, cite=C_OAI, guessed=1,
             cc_per_welem_tile=2.0)
    ew(A, None, "reduce_topk", T * H, T * k * H * 2, T * H * 2, cc=k, graph=graph, cite=C_OAI, guessed=1)
    return A.out()


# ---------- CUTLASS grouped-GEMM MoE (TRT-LLM CutlassFusedMoE, FlashInfer cutlass_fused_moe)
def lower_cutlass(df, d, fw, router="trtllm", gated=None, M=None, pairs=None, nact=None, maxc=None, tiles_tab=None,
                  router_T=None, router_E=None):
    n = len(df)
    A = Acc(n)
    dt = df["moe_dtype"].astype(str).to_numpy()
    H, I, El, k = d["H"], d["I"], d["El"], d["k"]
    T = d["T"] if M is None else M
    pairs = d["pairs"] if pairs is None else pairs
    nact = d["n_act"] if nact is None else nact
    maxc = d["maxc"] if maxc is None else maxc
    gated = np.ones(n, bool) if gated is None else gated
    graph = 1
    wb = np.array([WB[x] for x in dt])
    ab = np.array([AB[x] for x in dt])
    tcs = np.array([TC[x] for x in dt])
    blk = dt == "fp8_block"
    pt = dt == "fp8"
    N1 = np.where(gated, 2 * I, I)
    # tile alternatives: (out-feature tile, token tile); swap_ab puts tokens on the narrow side
    tt = np.clip(2 ** np.ceil(np.log2(np.maximum(maxc, 1))), 16, 256)
    alts = [("swapab_fit", 128.0, tt), ("swapab_half", 128.0, np.maximum(16.0, tt / 2)), ("noswap_128x128", 128.0, 128.0)]
    for a, (tag, bo, btok) in enumerate(alts):
        btok = np.broadcast_to(np.asarray(btok, float), (n,))
        rmask = None
        if router is not None:
            _router(A, d, rmask, router, graph, T=router_T, E=router_E, alt=a,
                    cite=C_ROUTE_T if router == "trtllm" else C_TOPK_V)
        ew(A, pt, "static_fp8_quant", T * H, T * H * 2, T * H, cc=2, graph=graph, cite=C_CUT_T, alt=a)
        fused = (T <= 256) & (El + 1 < 512)
        small(A, fused, "fusedBuildExpertMapsSortFirstToken", 1, T * k * 8, T * k * 12 + El * 8, threads=256, dep=3,
              graph=graph, cite=C_CUT_T, alt=a)
        for nm in ("blockExpertPrefixSum", "globalExpertPrefixSum", "mergeExpertPrefixSum"):
            small(A, ~fused, nm, np.minimum(cdiv(T * k, 256), SMS * 8), T * k * 4, T * k * 8 + El * 8, threads=256,
                  dep=2, graph=graph, cite=C_CUT_T, alt=a)
        ew(A, None, "expandInputRows", pairs * H, T * H * ab, pairs * H * ab, cc=1, graph=graph, cite=C_CUT_T,
           alt=a, maxgrid=SMS * 8, l2=pairs * H * ab * 2)
        small(A, ~blk, "computeStridesTmaWS", cdiv(El, 128), El * 64, El * 256, threads=128, dep=2, graph=graph,
              cite=C_CUT_T, alt=a)
        for g in (0, 1):
            N_ = N1 if g == 0 else H
            K_ = H if g == 0 else I
            if g == 1:
                _act(A, None, pairs, I, gated, ab, graph, cite=C_CUT_T, alt=a, name="doActivation")
            _quant_group(A, blk, pairs, K_, graph, cite="TRT:cutlass_kernels/fp8_blockscale_gemm (1x128 act quant before grouped GEMM)",
                         alt=a, guessed=1)
            if a < 2:
                tiles_m = _tiles_for(d, btok, tiles_tab)      # token tiles per expert
                bm_, bn_, mt = btok, bo, tiles_m
                # swapped: output features on the 128 side -> m-tiles count tokens, n-tiles out features
                m_tiles, BMx, BNx = mt, bm_, bn_
            else:
                m_tiles, BMx, BNx = _tiles_for(d, np.full(n, 128.0), tiles_tab), 128.0, 128.0
            BMa = np.broadcast_to(np.asarray(BMx, float), (n,))
            stg_smem = 4 * (BMa * 128 + BNx * 128)                 # 128B K-tile, ~4 stages (guessed)
            oc = occ_of(256, np.minimum(stg_smem, 200 * 1024), 128)
            oc = np.minimum(oc, 1.0)
            for t in np.unique(tcs):
                mm = tcs == t
                gemm(A, mm, f"grouped_gemm{g + 1}_{tag}", m_tiles=m_tiles, BM=BMa, BN=BNx, K=K_, N=N_, n_act=nact,
                     a_rows=pairs, pairs=pairs, wb=wb, ab=ab, ob=2.0, tc=t, occ=oc, persistent=1, dep=2,
                     graph=graph, cite=C_TILE_T, guessed=1, alt=a)
        small(A, None, "finalizeMoeRouting", T, pairs * H * 3 + T * H * 2, pairs * H * 2 + T * H * 2 + pairs * 8,
              threads=256, graph=graph, cite=C_CUT_T, alt=a, guessed=1)
    return A.out()


def _tiles_for(d, bm, tiles_tab=None):
    """Sum over local experts of ceil(c/bm) for per-row bm (bm in BMS)."""
    tab = d if tiles_tab is None else tiles_tab
    out = np.zeros(len(bm))
    for b in BMS:
        sel = np.asarray(bm) == b
        if sel.any():
            out[sel] = tab[f"t{b}"][sel]
    return out


# ------------------------------------------------------------------------------------ table fns
FAMILY = {
    "vllm_fused_moe": "triton_v", "vllm_unquantizedfusedmoe_triton_tritonexperts": "triton_v",
    "vllm_fp8moe_triton_tritonexperts": "triton_v", "sglang_fused_moe_triton": "triton_s",
    "vllm_marlin_int4_moe": "marlin_v", "vllm_compressedtensorswna16marlinmoe_marlin_marlinexperts": "marlin_v",
    "vllm_compressedtensorswna16moe_marlin_marlinexperts": "marlin_v",
    "vllm_compressedtensorsw4a4mxfp4moe_marlin_marlinexperts_situ_as_silu": "marlin_v",
    "sglang_marlin_moe": "marlin_s", "sglang_marlin_moe_situ_as_silu": "marlin_s",
    "vllm_gptossmxfp4moe_triton_oaitritonmxfp4expertsmonolithic": "oai_v", "vllm_mxfp4_moe": "oai_v",
    "moe_torch_flow": "oai_t",
    "moe_torch_flow_cutlass": "cutlass_t", "moe_torch_flow_nongated": "cutlass_t_ng",
    "vllm_fp8moe_flashinfer_cutlass_flashinferexperts": "cutlass_fi_v",
    "vllm_modeloptfp8moe_flashinfer_cutlass_flashinferexperts": "cutlass_fi_v",
    "sglang_flashinfer_cutlass_moe": "cutlass_fi_s",
}


def lower_moe_table(df):
    df = df.reset_index(drop=True)
    d = attach_stats(df, prep(df))
    # tuned-config snapshot for the Triton rows
    tri = df["kernel_source"].map(FAMILY).isin(["triton_v", "triton_s"])
    if tri.any():
        need = set()
        sub = df[tri]
        for r in sub[["kernel_source", "version", "num_experts", "moe_ep_size", "inter_size", "moe_tp_size", "moe_dtype"]].drop_duplicates().itertuples(index=False):
            fw = "sglang" if r.kernel_source.startswith("sglang") else "vllm"
            need.add((fw, FW_TAG[r.version], int(r.num_experts // r.moe_ep_size), int(r.inter_size // r.moe_tp_size), r.moe_dtype))
        if any(f"{a}|{b}|{c}|{e}|{f}" not in _cfg_cache() for a, b, c, e, f in need):
            build_config_cache(need)
    out = []
    fam = df["kernel_source"].map(FAMILY).to_numpy()
    if pd.isna(fam).any():
        raise SystemExit(f"unmapped kernel_source {sorted(set(df.kernel_source[pd.isna(fam)]))}")
    for f in np.unique(fam):
        idx = np.nonzero(fam == f)[0]
        sdf = df.iloc[idx].reset_index(drop=True)
        sd = {k: v[idx] for k, v in d.items()}
        if f == "triton_v":
            L = lower_triton(sdf, sd, "vllm", None)
        elif f == "triton_s":
            mx = sdf["moe_dtype"].to_numpy() == "w4a16_mxfp4"
            parts = []
            for msk, fn in ((~mx, lambda a, b: lower_triton(a, b, "sglang", None)), (mx, lambda a, b: _guess(lower_oai(a, b, "sglang")))):
                ii = np.nonzero(msk)[0]
                if len(ii):
                    Lp = fn(sdf.iloc[ii].reset_index(drop=True), {k: v[ii] for k, v in sd.items()})
                    Lp["row"] = ii[Lp["row"].to_numpy()]
                    parts.append(Lp)
            L = pd.concat(parts, ignore_index=True)
        elif f in ("marlin_v", "marlin_s"):
            L = lower_marlin(sdf, sd, "vllm" if f == "marlin_v" else "sglang")
        elif f in ("oai_v", "oai_t"):
            L = lower_oai(sdf, sd, "vllm" if f == "oai_v" else "trtllm")
        elif f in ("cutlass_t", "cutlass_t_ng"):
            L = lower_cutlass(sdf, sd, "trtllm", router="trtllm", gated=np.full(len(sdf), f == "cutlass_t"))
        elif f == "cutlass_fi_v":
            L = lower_cutlass(sdf, sd, "vllm", router="vllm")
        elif f == "cutlass_fi_s":
            L = lower_cutlass(sdf, sd, "sglang", router="sglang")
        L["row"] = idx[L["row"].to_numpy()]
        out.append(L)
    return pd.concat(out, ignore_index=True)


def _guess(L):
    L["guessed"] = 1.0
    return L


# ---------- wideep_moe (TRT-LLM WideEP compute, fp8_block CUTLASS/DeepGEMM-JIT blockscale)
def lower_wideep_trt(df):
    df = df.reset_index(drop=True)
    d = prep(df)
    n = len(df)
    eplb = df["distribution"].str.endswith("_eplb").to_numpy()
    base = df["distribution"].str.replace("_eplb", "", regex=False)
    d = attach_stats(df.assign(distribution=base), d)
    slots = df["num_slots"].to_numpy(float)
    El = np.floor(slots / d["ep"])
    d["El"] = El
    M = df["rank0_num_tokens"].to_numpy(float)
    # EPLB: hot experts replicated and placed to balance ranks -> local slot loads ~ even (guessed)
    pe = d["T"] * d["k"] / d["ep"]
    pairs = np.where(eplb, np.maximum(pe, M), np.maximum(d["pairs"], np.minimum(M, d["pairs"] + 0)))
    nact = np.where(eplb, np.minimum(El, pairs), d["n_act"])
    per = pairs / np.maximum(nact, 1)
    tab = {}
    for b in BMS:
        tab[f"t{b}"] = np.where(eplb, nact * cdiv(per, b), d[f"t{b}"])
    maxc = np.where(eplb, np.ceil(per), d["maxc"])
    dp = np.where(d["T"] < d["ep"], d["T"], np.floor(d["T"] / d["ep"]))
    L = lower_cutlass(df, d, "trtllm", router="trtllm", M=M, pairs=pairs, nact=nact, maxc=maxc, tiles_tab=tab,
                      router_T=dp, router_E=slots)
    L["cite"] = L["cite"].astype(str) + "; " + C_COL_WT
    return L


# ---------- SGLang DeepEP expert compute (DeepGEMM grouped fp8)
def _deepep_counts(df, phase):
    """Per-row local counts. context uniform: N*topk//E per local expert; decode uniform:
    COL:collect_deepep_moe.py:767-777; power-law: the same generator (rank-0 local)."""
    rows = []
    cache = {}
    for r in df[["num_tokens", "num_experts", "topk", "moe_ep_size", "distribution"]].itertuples(index=False):
        key = tuple(r)
        if key not in cache:
            N, E, k, ep, dist = int(r[0]), int(r[1]), int(r[2]), int(r[3]), r[4]
            El = E // ep
            if dist == "uniform":
                if phase == "context":
                    c = np.full(El, N * k // E)
                else:
                    num_token = N // ep
                    base = int(num_token * k) * ep // E
                    c = np.full(El, base) if base else (np.arange(El) < num_token * k).astype(int)
                draws = [c]
            else:
                alpha = float(dist.split("_")[-1])
                rng = np.random.default_rng(zlib.crc32(repr(key).encode()))
                draws = [_power_law_counts(rng, N, E, k, ep, alpha)[:El] for _ in range(5)]
            st = [_stats(c, 0, k) | {"pad128": float((np.ceil(c / 128) * 128).sum())} for c in draws]
            cache[key] = {kk: float(np.mean([s[kk] for s in st])) for kk in st[0]}
        rows.append(cache[key])
    return pd.DataFrame(rows)


def lower_deepep(df, phase):
    df = df.reset_index(drop=True)
    n = len(df)
    d = prep(df)
    st = _deepep_counts(df, phase)
    for c in st.columns:
        d[c] = st[c].to_numpy(float)
    A = Acc(n)
    H = np.ceil(d["H"] / 128) * 128
    I, El, N = d["I"], d["El"], d["T"]
    graph = 0 if phase == "context" else 1
    cite = C_DG + "; " + C_COL_DE
    if phase == "context":
        Mtot = d["pad128"]
        ew(A, None, "ep_scatter_1", El * 128, N * d["k"] * 4, El * 8 + Mtot * 4, cc=4, graph=graph, cite=cite, guessed=1)
        ew(A, None, "ep_scatter_2", N * H, N * H * (1 + 4.0 / 128), Mtot * H * (1 + 4.0 / 128), cc=1, graph=graph,
           cite=cite, guessed=1, maxgrid=8192)
        BM = 128.0
        tiles = Mtot / 128
        for g, (N_, K_) in enumerate(((2 * I, H), (H, I))):
            if g == 1:
                _act(A, None, Mtot, I, True, 2.0, graph, cite=cite)
                _quant_group(A, None, Mtot, I, graph, cite=cite)
            gemm(A, None, f"m_grouped_fp8_contiguous_{g + 1}", m_tiles=tiles, BM=BM, BN=128.0, K=K_, N=N_,
                 n_act=d["n_act"], a_rows=Mtot, pairs=Mtot, wb=WB["fp8_block"], ab=1.0, ob=2.0, tc="fp8", occ=1.0,
                 persistent=1, dep=2, graph=graph, cite=cite, guessed=1)
        ew(A, None, "ep_gather", N * H, d["pairs"] * H * 2, N * H * 2, cc=d["k"], graph=graph, cite=cite, guessed=1)
    else:
        exp_m = d["pairs"] / np.maximum(El, 1)
        BM = np.where(exp_m <= 64, 64.0, 128.0)
        tiles = np.where(BM == 64, d["t64"], d["t128"])
        for g, (N_, K_) in enumerate(((2 * I, H), (H, I))):
            if g == 1:
                rows_buf = El * 128 * d["ep"]
                small(A, None, "silu_and_mul_masked_post_quant", El * cdiv(np.maximum(d["maxc"], 1), 64) * cdiv(I, 128),
                      d["pairs"] * I * 6, d["pairs"] * 2 * I * 2 + d["pairs"] * I * (1 + 4.0 / 128), sfu=d["pairs"] * I * 2,
                      threads=128, graph=graph, cite=cite, guessed=1)
            gemm(A, None, f"m_grouped_fp8_masked_{g + 1}", m_tiles=tiles, BM=BM, BN=128.0, K=K_, N=N_,
                 n_act=d["n_act"], a_rows=d["pairs"], pairs=d["pairs"], wb=WB["fp8_block"], ab=1.0, ob=2.0, tc="fp8",
                 occ=1.0, persistent=1, dep=2, graph=graph, cite=cite, guessed=1)
    return A.out()


TABLES = {
    ("moe", "moe"): lower_moe_table,
    ("moe", "wideep_moe"): lower_wideep_trt,
    ("moe", "wideep_context_moe"): lambda df: lower_deepep(df, "context"),
    ("moe", "wideep_generation_moe"): lambda df: lower_deepep(df, "generation"),
}


# ------------------------------------------------------------------------------------ self-check
def _selfcheck():
    import torch
    sys.path.insert(0, os.path.dirname(HERE))
    import common
    for (dr, tb), fn in TABLES.items():
        df = common.load("h200_sxm", dr, tb).reset_index(drop=True)
        L = fn(df)
        num = [c for c in launch.NUM if c in L.columns]
        bad = ~np.isfinite(L[num].to_numpy(float)).all(1)
        cov = np.bincount(L["row"].to_numpy(), minlength=len(df)) > 0
        print(f"== {tb}: rows={len(df)} launches={len(L)} covered={cov.mean():.4f} nonfinite={int(bad.sum())}")
        pred = launch.row_time(torch.as_tensor(launch.PRIOR_MU), launch.tensors(L), launch.Chip(), len(df), "waves").numpy()
        r = df["t"].to_numpy() / pred
        g = pd.DataFrame({"ks": df["kernel_source"], "r": r})
        q = g.groupby("ks")["r"].quantile([0.1, 0.5, 0.9]).unstack()
        q["n"] = g.groupby("ks").size()
        print(q.to_string(float_format=lambda x: f"{x:.3g}"))


if __name__ == "__main__":
    _selfcheck()
