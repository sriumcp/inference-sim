"""Breadth-pass lowering: dense attention (context, generation) and encoder attention on H200.

Tables: (attention, context_attention), (attention, generation_attention),
        (encoder_attention, encoder_attention).
Each row -> the kernel launches of one timed call (AISimulate benchmark_with_power: CUDA-graph
replay, warm L2, no flush; collector/helper.py:211-330). Citations: LOWER_attention.md, and
the `cite` column of every launch.

Kernel families:
  FA3 (hopper/ of Dao-AILab flash-attention; vLLM fork @803020a/2c839c3/506341a, SGLang sgl-attn
       @65c54cc/f89bc23): persistent warp-specialised kernel, tiles from tile_size_fwd_sm90,
       PackGQA, split-KV with dynamic per-batch splits + combine kernel.
  FA4 (vLLM hd512 bf16 KV), Triton (SGLang triton, vLLM TRITON_ATTN), TRT-LLM (FMHA v2 context,
       XQA / MMHA generation), cache-write kernels.
"""
from __future__ import annotations

import functools
import math
import os
import sys

import numpy as np
import pandas as pd

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
import launch  # noqa: E402
from lowering.triton_mma import mma_version  # noqa: E402

# Triton pins (round 1): torch 2.11.0 -> triton 3.6.0 (sglang v0.5.14 pyproject torch==2.11.0;
# pytorch@v2.11.0:.ci/docker/triton_version.txt), torch 2.13.0 -> triton 3.7.1 (sglang v0.5.21,
# vllm v0.30.0 requirements/cuda.txt; pytorch@v2.13.0 same file). supportMMA(op, 3) is identical in
# both (triton@v3.6.0/v3.7.1:lib/Analysis/Utility.cpp:895-924 / 926-955).
C_TMMA = ("triton@v3.6.0:lib/Analysis/Utility.cpp:895-924 supportMMA v3; "
          "lib/Dialect/TritonGPU/Transforms/AccelerateMatmul.cpp:34-60 getMMAVersionSafe, "
          ":906-933 sm90 MMAv2 fp8 operands promoted to fp16")
C_TSTAGE = ("triton@v3.6.0:lib/Dialect/TritonGPU/Transforms/Pipeliner/AssignLatencies.cpp:241-247 "
            "(num_stages<=1: loads not pipelined)")

SMS = 132
L2 = 50 * 1024 * 1024

# --------------------------------------------------------------------------- citations
VFA = {"vllm/0.24.0": "vllm-fa@803020a", "vllm/0.25.0": "vllm-fa@2c839c3", "vllm/0.30.0": "vllm-fa@506341a"}
SFA = {"sglang/0.5.14": "sgl-attn@65c54cc", "sglang/0.5.21": "sgl-attn@f89bc23"}
# FA4 (vLLM hd512 bf16 KV) cites at each collection's own vllm-flash-attn pin (Round 2: the round-1
# lines were 803020a's under every pin). Anchors: hd512 FwdConfig(64, 64), num_splits_heuristic,
# num_splits / out_partial, paged-non-TMA flag, FlashAttentionForwardSm90(num_stages, paged_kv_non_tma).
C_FA4 = {
    "vllm/0.24.0": "vllm-fa@803020a:flash_attn/cute/interface.py:151-153,258-270,573-591,741,861-870 "
                   "(page 64 == tile_n -> TMA paged KV); flash_fwd_sm90.py:101-122",
    "vllm/0.25.0": "vllm-fa@2c839c3:flash_attn/cute/interface.py:151-153,323-335,641-669,820,939-948 "
                   "(page 64 == tile_n -> TMA paged KV); runtime vllm@dd10e03f95 (v0.25.0rc3+1)",
    "vllm/0.30.0": "vllm-fa@506341a:flash_attn/cute/interface.py:175-177,345-357,434-452,982-992,1364,1528-1537 "
                   "(page 16 != tile_n 64 -> paged_kv_non_tma); flash_fwd_sm90.py:71,308,620-638,1018-1036,1094-1146; "
                   "paged_kv.py:137-156,159-172,211-247; aisim@ee219cc60e:python/aisimulate/collector/vllm/"
                   "collect_attn.py:125-128,200-202 + utils.py:617-642; vllm@v0.30.0:vllm/v1/attention/backends/"
                   "flash_attn.py:322-327, config/cache.py:71",
}
C_FA4_COMB = {"vllm/0.24.0": "2466-2476", "vllm/0.25.0": "2611-2621", "vllm/0.30.0": "4036-4046"}
C_TILE = "hopper/tile_size.h:9-90 tile_size_fwd_sm90"
C_SPLIT = "hopper/heuristics.h:31-60 num_splits_heuristic; flash_api.cpp:468-501 get_num_splits"
C_DYN = "hopper/flash_prepare_scheduler.cu:140-152 dynamic split"
C_COMB = "hopper/flash_api.cpp:406-428 + flash_fwd_combine_launch_template.h:60-80"
C_SCHED = "hopper/flash_fwd_launch_template.h:60-78 (persistent varlen scheduler)"
# Round 2: flash_api.cpp line numbers at vllm-fa@506341a (v0.30.0) moved by +30 (audit_dense: get_num_splits
# :498, TMA test :473, causal drop :641-644, combine :436-458, semaphore zero :1300-1303).
FAPI_506 = {"split": "hopper/heuristics.h:31-60 num_splits_heuristic; flash_api.cpp:498-531 get_num_splits",
            "comb": "hopper/flash_api.cpp:436-458 + flash_fwd_combine_launch_template.h:60-80",
            "sem": "hopper/flash_api.cpp:1300-1303 tile_count_semaphore zero_()",
            "tma": "hopper/flash_api.cpp:473 (page_size % kBlockN && seqlen_q*G > kBlockM -> TMA)"}


def _fapi(pin, k):
    if pin.endswith("506341a"):
        return FAPI_506[k]
    return {"split": C_SPLIT, "comb": C_COMB, "sem": "hopper/flash_api.cpp:1275-1278 tile_count_semaphore zero_()",
            "tma": "hopper/flash_api.cpp:443 (page_size % kBlockN && seqlen_q*G > kBlockM -> TMA)"}[k]


C_RCF = "vllm@v{v}:csrc/libtorch_stable/cache_kernels.cu:{l} grid(num_tokens) block(min(H*d,512))"
# Round 2: per-tag lines (audit_dense: v0.25.0 :746-811); the v0.25 collection ran vllm@dd10e03f95
# (v0.25.0rc3+1; aisim benchmarks/evidence/collector/pr244/README.md:53-54), byte-identical for the
# attention files, so v0.25.0 cites stand with the runtime recorded.
RCF_LINES = {"0.24.0": "741-806", "0.25.0": "746-811", "0.30.0": "814-880 (grid/block :879-880)"}


def rcf(v):
    c = C_RCF.format(v=v, l=RCF_LINES.get(v, "741-806"))
    return c + ("; runtime vllm@dd10e03f95 (v0.25.0rc3+1)" if v == "0.25.0" else "")


def ceil_div(a, b):
    return -(-np.asarray(a) // np.asarray(b))


def round_hd(d):
    """FA3 round_up_headdim (flash_api.cpp): 64/96/128/192/256."""
    d = np.asarray(d)
    return np.select([d <= 64, d <= 96, d <= 128, d <= 192], [64, 96, 128, 192], 256)


# --------------------------------------------------------------------------- FA3 tile choice
def fa3_tile(variant, d, dv, causal, local, elem, nontma, one_wg):
    """tile_size_fwd_sm90 for the two pins (scalar). variant: 'vllm' or 'sgl'.
    vllm-fa@803020a:hopper/tile_size.h:9-90; sgl-attn@65c54cc:hopper/tile_size.h:9-70."""
    if elem == 2:
        if d <= 64:
            if dv == 512:
                return 64, 64
            if dv == 256:
                return 128, 96
            if one_wg:
                return 64, 192
            if variant == "vllm":
                return 192, (128 if causal else (160 if (local or nontma) else 192))
            return 192, (128 if (causal or (not local and nontma)) else 192)
        if d <= 96:
            return 192, (128 if (local or nontma) else 144)
        if d <= 128:
            if one_wg:
                return 64, (128 if (causal or local or nontma) else 176)
            if variant == "vllm":
                return 128, (128 if (causal or local or nontma) else 160)
            return 128, (128 if (causal or local or nontma) else 176)
        if d <= 192:
            if nontma or local:
                return 128, 96
            return 128, (128 if dv <= 128 else (96 if variant == "vllm" else 112))
        return 128, (64 if local else 80)
    # fp8 (e4m3)
    if variant == "vllm":  # two-level accumulation tiles (FLASHATTENTION_DISABLE_FP8_TWO_LEVEL_ACCUMULATION unset)
        if one_wg:
            return (64, 128) if d <= 96 else (64, 96)
        if d <= 64:
            return 192, 128
        if d <= 96:
            return 128, 128
        if d <= 128:
            return 128, 192
        if d <= 192:
            return 128, 96
        return 128, (64 if local else 128)
    if d <= 64:
        return (64, 128) if one_wg else (192, 160)
    if d <= 96:
        return 192, 128
    if d <= 128:
        return (64, 96) if one_wg else (128, 160 if nontma else 224)
    if d <= 192:
        return 128, (128 if (nontma and local) else 160)
    return 128, (64 if local else 128)


def fa3_overlap(variant, d, dv, local, elem, nontma, one_wg):
    """Round 3: IntraWGOverlap, the 4th element of tile_size_fwd_sm90 (vllm-fa@803020a:hopper/tile_size.h:9-90;
    sgl-attn@65c54cc:hopper/tile_size.h:9-70; byte-identical at vllm-fa 2c839c3/506341a and sgl-attn f89bc23).
    bf16: hdim<=64 with dv 512 or 256 -> False; the 192-row hdim64 tile -> !is_local (vLLM) / True (SGLang);
    every other bf16 tile True. fp8: True except hdim>192, where it is !paged_kv_non_TMA."""
    if elem == 2:
        if d <= 64:
            if dv in (512, 256):
                return False
            if one_wg:
                return True
            return (not local) if variant == "vllm" else True
        return True
    if d > 192 and not one_wg:
        return not nontma
    return True


def fa3_streams(BM, dv, ovl):
    """Round 3: independent MMA issue streams per CTA (SCHEMA.md ilp) of the FA3 sm90 mainloop.
    NumMmaWarpGroups = kBlockM/64 (AtomLayoutQK, vllm-fa@803020a:hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp:92,127).
    With >= 2 consumer WGs each WG's softmax runs while another WG's GEMMs hold the tensor pipe: inter-WG
    ping-pong under warp_scheduler_barrier_sync/arrive (:367-371, :953-990), or free drift when the barrier is
    off -> ilp = NWG. One WG: IntraWGOverlap's fwd_step issues QK of block n and PV of block n+1 async and runs
    softmax of n while PV is in flight (:1212-1278) -> 2 streams; without it, 1."""
    nwg = np.maximum(np.asarray(BM, float) // 64, 1)
    return np.where(nwg >= 2, nwg, np.where(np.asarray(ovl, bool), 2.0, 1.0))


def splits_heuristic(total_mblocks, n_blocks, m_blocks, size_one_kv_head, causal_or_local, max_splits=128):
    """hopper/heuristics.h:31-60 (identical in all five pins)."""
    if total_mblocks >= 0.8 * SMS:
        if size_one_kv_head > L2 and m_blocks >= SMS * 2 and not causal_or_local:
            return min(ceil_div(size_one_kv_head, L2).item(), max_splits)
        return 1
    if n_blocks <= 4:
        return 1
    ms = min(max_splits, SMS, n_blocks)
    eff = []
    for s in range(1, ms + 1):
        w = total_mblocks * s / SMS
        eff.append(w / math.ceil(w))
    best = max(eff)
    for s in range(1, ms + 1):
        if eff[s - 1] >= 0.85 * best:
            return s
    return 1


@functools.lru_cache(maxsize=None)
def tile_iters(sq, sk, g, BM, BN, pack, causal, wl):
    """KV-block iterations per (batch, head-tile): (m_blocks, sum over m-blocks, max over m-blocks).
    Row r of a packed tile is query r//g (PackGQA); causal is bottom-right aligned (keys <= q+sk-sq);
    local keeps keys in [q+sk-sq-wl, q+sk-sq]. FA3 block_min/max: hopper/block.h get_n_block_min_max."""
    R = sq * g if pack else sq
    mb = -(-R // BM)
    i = np.arange(mb)
    lo_r = i * BM
    hi_r = np.minimum((i + 1) * BM, R) - 1
    q_lo = lo_r // g if pack else lo_r
    q_hi = hi_r // g if pack else hi_r
    nfull = -(-sk // BN)
    if causal or wl >= 0:
        n_max = np.minimum(nfull, (q_hi + sk - sq) // BN + 1)
    else:
        n_max = np.full(mb, nfull)
    if wl >= 0:
        n_min = np.maximum(0, (q_lo + sk - sq - wl) // BN)
    else:
        n_min = np.zeros(mb, dtype=np.int64)
    it = np.maximum(n_max - n_min, 0)
    return int(mb), int(it.sum()), int(it.max()) if mb else 0


def mma2_kchain(BM, BN, K, warps):
    """Dependent mma.sync k-steps per dot for a chained Triton MMAv2 dot whose warps sit on N
    (warpsPerTileV2 with a chained dot and M < N puts every warp on N, AccelerateMatmul.cpp:98-104):
    each warp owns a BM x (BN/warps) output; with <= 2 m16n8 accumulator fragments per warp the
    K/16 m16n8k16 steps accumulate into the same registers back to back, so their latency is
    serial (no other independent fragment to issue in between). Returns K/16 in that case, else 0
    (enough independent fragments: issue-rate bound, priced by the tensor term)."""
    BM, BN, K = (np.asarray(x, float) for x in (BM, BN, K))
    frags = np.ceil(BM / 16) * np.maximum(np.floor(BN / warps / 8), 1)
    return np.where(frags <= 2, np.ceil(K / 16), 0.0)


# --------------------------------------------------------------------------- launch builders
def L(rows, **kw):
    return launch.frame(rows, **kw)


def elementwise(rows, name, n_elems, bytes_rw, cite, ops_per_elem=1.0, guessed=0, vec=8, threads=256, dep=1.0):
    """Generic vectorised elementwise / copy kernel: one thread per `vec` elements."""
    n = np.maximum(np.asarray(n_elems, float), 1.0)
    grid = np.maximum(np.ceil(n / (vec * threads)), 1.0)
    occ = 2048 // threads
    return L(rows, name=name, grid=grid, occ=occ, u_cc=ops_per_elem * n / grid,
             hbm_bytes=bytes_rw, dep=dep, guessed=guessed, cite=cite)


def tiny(rows, name, cite, guessed=0, dep=1.0, threads=32):
    """A 1-CTA bookkeeping kernel (memset of a semaphore, metadata prep)."""
    return L(rows, name=name, grid=1.0, occ=1.0, u_cc=64.0, hbm_bytes=64.0, dep=dep, guessed=guessed, cite=cite)


def fa_core(rows, *, b, sq, sk, H, Hkv, d, dv, causal, wl, elem_q, elem_kv, BM, BN, pack, splits,
            name, cite, guessed=0, d_mma=None, dv_mma=None, occ=1.0, persistent=True, dep=1.0,
            out_elem=2.0, extra_cc_per_iter=0.0, tc_fp8=None, qk_mult=1.0, cc_only=False,
            mma_v2=0.0, fp8_promote=None, gdep_per_iter=0.0, chain_per_iter=0.0, mchain_per_iter=0.0, ilp=1.0, cycle=None, softmax_isa=False):
    """Price one flash-attention forward main kernel (FA3/FA4/FMHA-like tile loop).
    All arguments are numpy arrays aligned with `rows` except name/cite.
    Per KV-block iteration of a (BM x BN) tile: QK^T 2*BM*BN*d + PV 2*BM*BN*dv tensor FLOPs (padded
    tile, as the hardware issues it), BM*BN exp (SFU), ~5 FP32 ops per score (scale/max/sub/sum/cvt)
    + BM*dv rescale of O.
    Round 1: mma_v2 = fraction of tensor FLOPs issued as mma.sync (Triton rule, triton_mma.py);
    fp8_promote = fp8 dots lowered to MMAv2 on sm90 are upcast to fp16 (AccelerateMatmul.cpp:906-933):
    priced at the bf16 rate plus one cvt.f16x2.e4m3x2 per 2 operand elements (K, V, P tiles);
    gdep_per_iter / chain_per_iter = synchronous global loads / on-chip barrier rounds per KV block;
    mchain_per_iter = dependent MMA k-steps per KV block on the tensor pipe (u_mchain, SCHEMA.md: they
    overlap the unit's pipe time instead of adding to it)."""
    n = len(rows)
    d_mma = round_hd(d) if d_mma is None else d_mma
    dv_mma = round_hd(dv) if dv_mma is None else dv_mma
    g = H // Hkv
    mb = np.empty(n)
    isum = np.empty(n)
    imax = np.empty(n)
    for k in range(n):
        mb[k], isum[k], imax[k] = tile_iters(int(sq[k]), int(sk[k]), int(g[k]) if pack[k] else 1, int(BM[k]),
                                             int(BN[k]), bool(pack[k]), bool(causal[k]), int(wl[k]))
    heads = np.where(pack, Hkv, H).astype(float)
    tiles = b * heads * mb
    units = tiles * splits
    iters_total = b * heads * isum
    it_unit_mean = iters_total / np.maximum(units, 1)
    it_unit_max = np.ceil(imax / splits)
    slots = SMS * occ
    waves = np.ceil(units / slots)
    skew = np.maximum(1.0, (it_unit_max / np.maximum(it_unit_mean, 1e-9)) / waves) if persistent else \
        np.maximum(1.0, it_unit_max / np.maximum(it_unit_mean, 1e-9))
    per_iter_tc = 2.0 * BM * BN * (qk_mult * d_mma + dv_mma)
    per_iter_sfu = BM * BN
    per_iter_cc = 5.0 * BM * BN + BM * dv_mma + extra_cc_per_iter
    if softmax_isa:
        # Round 4 (FA3 only): the online softmax counted per instruction, each instruction charged at its own
        # issue rate in FP32-op equivalents (u_cc is FMA = 2 at 128 FMA/clk/SM, i.e. 256 units/clk; an
        # instruction at r per clk costs 256/r). Rates for cc 9.0, CUDA Best Practices Guide Table 5:
        # FP32 add/mul/FMA 128, max.f32 64, warp shuffle 32, MUFU (ex2) 16, f32->bf16 conversion 16 (fn 10).
        # vllm-fa@803020a / sgl-attn@65c54cc hopper/softmax.h:
        #   reduce_max: thread_reduce (1 FMNMX per score) + quad_allreduce_ (Allreduce<4>: 2 SHFL + 2 FMNMX per
        #     row per thread; a thread holds 2 rows x BN/4 columns of each 64-row atom) (:20-35, utils.h:79-96)
        #   scale_apply_exp2: 1 FFMA + 1 ex2 per score (:77-85); rescale: 1 ex2 per row (:119), O *= scale
        #     (1 FMUL per O element) and row_sum *= scale
        #   reduce_sum without warp reduce: 1 FADD per score (:37-41)
        #   P converted to bf16/fp8 for the RS PV gemm: 1 packed cvt per 2 scores (convert_type_out,
        #     mainloop :1361/:1412) -> on the 16/clk conversion path, priced with the SFU work
        #   masking: the first KV block always (Seqlenk mask, mainloop :1224) and ceil(BM/BN) more blocks per
        #     tile at the causal diagonal / each local edge (:1283-1322): ~1 ISETP + 1 FSEL per score (64/clk + 128/clk)
        mask_blocks = 1.0 + np.where(causal | (wl >= 0), np.ceil(BM / BN), 0.0) + np.where(wl >= 0, np.ceil(BM / BN) + 1, 0.0)
        mfrac = np.clip(mask_blocks * b * heads * mb / np.maximum(b * heads * isum, 1.0), 0.0, 1.0)
        per_iter_cc = ((2.0 + 4.0 + 2.0 + 96.0 / BN + 6.0 * mfrac) * BM * BN + 2.0 * BM * dv_mma + 4.0 * BM
                       + extra_cc_per_iter)
        per_iter_sfu = 1.5 * BM * BN + BM
    fp8 = (elem_q == 1) if tc_fp8 is None else tc_fp8
    if fp8_promote is not None:
        prom = np.asarray(fp8_promote, bool) & np.asarray(fp8, bool)
        per_iter_cc = per_iter_cc + np.where(prom, 0.5 * (BN * (d_mma + dv_mma) + BM * BN), 0.0)
        fp8 = np.asarray(fp8, bool) & ~prom
    tc = per_iter_tc * it_unit_mean
    if cc_only:  # no tensor cores (CUDA-core dot products): 2 FLOP per MAC on the FP32 pipe
        per_iter_cc = per_iter_cc + per_iter_tc
        tc = tc * 0.0
    # bytes: Q read, K/V unique read (window-limited for decode), O (or O_accum+LSE when split) write
    q_b = b * sq * H * d * elem_q
    kv_touch = np.minimum(sk, np.where(wl >= 0, np.minimum(sk, sq + wl + BN), sk))
    kv_b = b * Hkv * kv_touch * (d + dv) * elem_kv
    o_b = np.where(splits > 1, splits * b * sq * H * (dv * 4 + 4), b * sq * H * dv * out_elem)
    hbm = q_b + kv_b + o_b
    l2 = q_b * np.maximum(1, splits) + iters_total * BN * (d + dv) * elem_kv * np.where(pack, 1, 1) + o_b
    l2 = np.maximum(l2, hbm)
    grid = np.minimum(units, slots) if persistent else units
    # Pipeline fields (form cycle, SCHEMA.md), only when the caller passes the kernel's pipeline
    # structure: per KV block the producer loads one K and one V tile (BN rows; PackGQA: one load
    # serves the pack), the Q tile once per tile (prologue), O (or O_partial fp32 + LSE) once
    # (epilogue, normalised by 1/row_sum: BM*dv FP32 ops). The fill's round trip is the prologue's
    # lat, so it leaves `dep`.
    pipe = {}
    if cycle is not None:
        epi_b = np.where(splits > 1, BM * (dv * 4 + 4), BM * dv * out_elem)
        # fp8 KV (FA3 Transpose_V = Is_FP8 && !V_colmajor): V lands in smem_vt and the producer, now a
        # full warpgroup, transposes every KV block into smem_v (2 LDSM.T, byte permutes, STSM) before
        # the PV wgmma may read it; V is loaded in K's iteration (KV_Same_Iter). The transpose moves
        # 2*BN*dv smem bytes at 32 banks x 4 B per clock = 128 B/clk/SM (CUDA C++ Programming Guide,
        # shared memory banks, cc 9.0), i.e. BN*dv/64 clocks = 4*BN*dv FP32-op equivalents at the
        # SM's 256 FP32 ops/clk; O is byte-permuted once in the epilogue (permute_output_fp8).
        # sgl-attn@65c54cc / vllm-fa@803020a: hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp:59/57 (Transpose_V),
        # :128/124 (NumProducerThreads), :778/731 (KV_Same_Iter), :802-825/755-778 (transpose_V), :1485 (permute_output_fp8)
        fp8v = np.asarray(elem_kv) == 1
        spill = np.asarray(cycle.get("spill_per_iter", 0.0), float) * it_unit_mean
        pipe = dict(n_iter=it_unit_mean, st_bytes=BN * (d + dv) * elem_kv, stages=cycle["stages"],
                    pro_bytes=BM * d * elem_q, epi_bytes=epi_b, epi_cc=BM * dv_mma * np.where(fp8v, 2.0, 1.0),
                    pro_hidden=cycle["pro_hidden"], epi_hidden=cycle["epi_hidden"],
                    u_prod=np.where(fp8v, 4.0 * BN * dv * it_unit_mean, 0.0), spill_bytes=spill)
        l2 = l2 + spill * units
        dep = np.maximum(np.asarray(dep, float) - 1.0, 0.0)
    return L(rows, name=name, grid=grid, occ=occ, persistent=int(persistent), units=units, **pipe,
             u_tc_bf16=np.where(fp8, 0.0, tc), u_tc_fp8=np.where(fp8, tc, 0.0),
             u_cc=per_iter_cc * it_unit_mean, u_sfu=per_iter_sfu * it_unit_mean, skew=skew,
             hbm_bytes=hbm, l2_bytes=l2, dep=dep, guessed=guessed, cite=cite,
             mma_v2=np.where(cc_only, 0.0, mma_v2) if np.ndim(cc_only) else (0.0 if cc_only else mma_v2),
             u_gdep=gdep_per_iter * it_unit_mean, u_chain=chain_per_iter * it_unit_mean,
             u_mchain=mchain_per_iter * it_unit_mean, ilp=ilp)


def fa3_combine(rows, *, rows_q, H, dv, splits, cite):
    """flash_fwd_combine: 256 threads, kBlockM = 8 (dv>64, kBlockK 128) or 16 (kBlockK 64) rows of
    (token, head); reads splits x (O_partial fp32 + LSE), writes bf16 O. MinBlocksPerSM = 2,
    smem = 4 stages x kBlockM x kBlockK x 4 B (flash_fwd_combine_kernel.h:36-42,131-138)."""
    kK = np.where(dv <= 64, 64, 128)
    kM = np.where(kK == 128, 8, 16)
    nrow = rows_q * H
    grid = np.maximum(ceil_div(nrow, kM) * ceil_div(dv, kK), 1).astype(float)
    rd = splits * nrow * (dv * 4 + 4)
    wr = nrow * dv * 2
    return L(rows, name="fa_combine", grid=grid, occ=4.0, u_cc=(splits * kM * kK * 3.0), u_sfu=splits * kM,
             hbm_bytes=rd + wr, dep=2.0, cite=cite)


def kv_store(rows, *, tokens, Hkv, d, dv, elem_kv, name, cite, guessed=0, threads=None):
    """Scatter of new K,V rows into the paged cache (reshape_and_cache_flash-like: one CTA per token)."""
    tok = np.maximum(tokens, 1).astype(float)
    thr = np.minimum(Hkv * d, 512) if threads is None else threads
    occ = np.minimum(32, 2048 // np.maximum(thr, 32))
    elems = Hkv * (d + dv)
    return L(rows, name=name, grid=tok, occ=occ, u_cc=2.0 * elems,
             hbm_bytes=tok * (elems * (2 + elem_kv) + 8), dep=2.0, guessed=guessed, cite=cite)


# --------------------------------------------------------------------------- FA3 (vLLM / SGLang)
def fa3_rows(df, variant, phase, total_q_split=False, page=None):
    """Vectorised FA3 decision per row -> dict of arrays. phase: 'ctx' | 'gen' | 'enc'."""
    n = len(df)
    b = df["batch_size"].to_numpy(np.int64)
    H = df["num_heads"].to_numpy(np.int64)
    if phase == "enc":
        Hkv = H.copy()
        d = df["head_dim"].to_numpy(np.int64)
        sq = df["isl"].to_numpy(np.int64)
        sk = sq.copy()
        W = np.zeros(n, np.int64)
        kv8 = np.zeros(n, bool)
    else:
        Hkv = df["num_key_value_heads"].to_numpy(np.int64)
        d = df["head_dim"].to_numpy(np.int64)
        W = df["window_size"].to_numpy(np.int64)
        kv8 = (df["kv_cache_dtype"] == "fp8").to_numpy()
        if phase == "ctx":
            sq = df["isl"].to_numpy(np.int64)
            sk = sq.copy()
        else:
            sq = np.ones(n, np.int64)
            sk = df["step"].to_numpy(np.int64) + 1
    dv = d.copy()
    if variant == "sgl" and phase != "enc":
        dv = np.where(d == 192, 128, d)  # MiMo-V2 contract (collector/sglang/collect_attn.py:394-397)
    elem = np.where(kv8, 1, 2)
    out = {k: np.empty(n) for k in ("BM", "BN", "splits", "pack", "causal", "wl", "nontma", "ovl")}
    cache = {}
    tokens = b * sq
    for k in range(n):
        key = (int(b[k]), int(sq[k]), int(sk[k]), int(H[k]), int(Hkv[k]), int(d[k]), int(dv[k]), int(W[k]), int(elem[k]))
        if key not in cache:
            cache[key] = _fa3_decide(variant, total_q_split, phase, *key, page=page)
        r = cache[key]
        for f in out:
            out[f][k] = r[f]
    out.update(b=b, sq=sq, sk=sk, H=H, Hkv=Hkv, d=d, dv=dv, elem=elem, W=W, tokens=tokens)
    return out


def _fa3_decide(variant, total_q_split, phase, b, sq, sk, H, Hkv, d, dv, W, elem, page=None):
    g = H // Hkv
    dr, dvr = int(round_hd(d)), int(round_hd(dv))
    causal = phase != "enc"
    # window: vLLM passes (W-1, 0), SGLang (W, 0); dropped if >= max_seqlen_k - 1 (flash_api.cpp:607-621)
    wl = -1
    if W > 0:
        wl = W - 1 if variant == "vllm" else W
        if wl >= sk - 1:
            wl = -1
    if sq == 1 and wl < 0 and causal:
        # flash_api.cpp:609-615: causal dropped for seqlen_q==1 unless 64<hd<=128 with paged KV
        if not (64 < dr <= 128 and phase != "enc"):
            causal = False
    local = wl >= 0
    if local:
        causal = False
    one_wg = (dr in (64, 128)) and sq * g <= 64 and (not local or variant == "sgl")
    paged = phase != "enc"
    if page is None:
        # vLLM 0.24/0.25 collector block_size=64 (aic@d5bad971c / aisim@cbaf51b64f vllm/collect_attn.py:96-99);
        # SGLang fa3 page_size=1. vLLM 0.30 passes page=16 (lower_vllm_fa3, Round 2).
        page = 64 if variant == "vllm" else 1
    BM0, BN0 = fa3_tile(variant, dr, dvr, causal, local, elem, False, one_wg)
    tma = paged and (page % BN0 == 0) and sq * g > BM0 and not local
    nontma = paged and not tma
    BM, BN = fa3_tile(variant, dr, dvr, causal, local, elem, nontma, one_wg)
    # splits: vLLM passes num_splits = max_num_splits (32 when tokens <= cudagraph capture size
    # min(2b, 512, 8192), else 0 = heuristic); SGLang passes 0 (heuristic).
    static = 0
    if variant == "vllm" and phase != "enc":
        cap = min(2 * b, 512, 8192)
        if b * sq <= cap:
            static = 32
    seqlen_k_loaded = sk if not local else max(0, min(sk, wl + 0 + 1 + BM))
    nb = -(-seqlen_k_loaded // BN)
    mb = -(-(sq * g) // BM)
    if static == 0:
        if total_q_split:
            # sgl-attn@f89bc23 flash_api.cpp:448-459: varlen total_mblocks from total_q
            tm = Hkv * (-(-(b * sq * g) // BM))
        else:
            # vllm-fa / sgl-attn@65c54cc: varlen pretends batch = 1 (flash_api.cpp:494)
            tm = Hkv * mb
        static = splits_heuristic(tm, nb, mb, sk * (d + dv) * elem, causal or local)
    pack = True if (nontma or static > 1 or g > 1) else False   # varlen -> should_pack_gqa true
    splits = 1
    if static > 1 and b <= 992:
        # dynamic split (flash_prepare_scheduler.cu:140-152)
        nb_full = -(-sk // BN)
        mbp = -(-(sq * (g if pack else 1)) // BM)
        nh = Hkv if pack else H
        total = b * mbp * nb_full
        bps = math.ceil(total * 1.1 * nh / SMS)
        splits = max(min(-(-nb_full // bps), static), 1)
    ovl = fa3_overlap(variant, dr, dvr, local, elem, nontma, one_wg)
    return dict(BM=BM, BN=BN, splits=splits, pack=pack, causal=causal, wl=wl, nontma=nontma, ovl=ovl)


def _sub(o, m):
    return {k: (v[m] if isinstance(v, np.ndarray) else v) for k, v in o.items()}


# FA3 sm90 pipeline (form cycle), identical at vllm-fa@803020a/2c839c3/506341a and sgl-attn@65c54cc/f89bc23:
#  stages: kStages = 2 for Arch >= 90 (hopper/flash_fwd_launch_template.h:48), separate K and V pipelines.
#  pro_hidden: the producer warp runs its own persistent tile loop (mainloop.load, flash_fwd_kernel_sm90.h:371
#    vllm-fa / :398 sgl-attn) and the consumers fetch the next tile before the epilogue ("so that the next
#    tile is ready to go", :452 / :503): the next tile's Q/K/V loads overlap this tile's epilogue.
#  epi_hidden = 0: both MMA warpgroups split one tile's rows and run its epilogue together (no other
#    consumer to hide it under); O goes out by st.global, not TMA, for varlen or split or PackGQA
#    (Use_TMA_O, hopper/epilogue_fwd.hpp:38 / :37), and every timed FA3 call here is varlen/paged.
FA3_PIPE = {"stages": 2.0, "pro_hidden": 1.0, "epi_hidden": 0.0}
from lowering import cubin_facts as CF  # noqa: E402  (read-only helpers; no binary is read here)


@functools.lru_cache(maxsize=None)
def _fa3_frame(d, dv, BM, BN):
    """Largest median stack frame (B) of vLLM's e4m3 FA3 kernels for this tile in the shipped wheels
    (lowering/cubin_facts.yaml fa3_fwd, TMA path, no split/softcap); 0 when not listed."""
    import yaml
    y = yaml.safe_load(open(os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
                                         "lowering", "cubin_facts.yaml")))["fa3_fwd"]
    best = 0
    for pkg, v in y.items():
        if not pkg.startswith("vllm"):
            continue
        for r in v if isinstance(v, list) else v.get("rows", []):
            fb = r.get("frame_bytes_tma_nosplit_nosoftcap")
            if r.get("elem") == "e4m3" and fb and (r["hdim"], r["hdim_v"], r["kBlockM"], r["kBlockN"]) == (d, dv, BM, BN):
                best = max(best, fb["median"])
    return best


def fa3_main_and_tail(idx, o, pin, *, tail_zero, name="fa3_fwd", two_level=False):
    """Main FA3 kernel + (combine when split | semaphore zero-fill when needed).
    two_level (vLLM's FA fork only; absent from sgl-attn): FP8 gemms that accumulate into a live
    accumulator (PV into O; QK^T is zero_init) copy O to a backup fragment, clear, run the wgmma and
    add the backup back (hopper/utils.h:238-251, 320-326 @803020a/2c839c3/506341a): 2 extra FP32 ops
    per O element per KV block on the MMA warpgroup's critical path."""
    out = []
    c_main = f"{pin}:{C_TILE}; {_fapi(pin, 'split')}; {C_DYN}; {C_SCHED}; {_fapi(pin, 'tma')}"
    tl = two_level & (o["elem"] == 1)
    extra = np.where(tl, 2.0 * o["BM"] * o["dv"], 0.0)
    if two_level:
        c_main += f"; {pin}:hopper/utils.h:238-251,320-326 (FP8 two-level accumulation)"
    # Round 3: FA3 softmax/MMA overlap as issue streams (fa3_streams) instead of tc + cc + sfu in series.
    ilp = fa3_streams(o["BM"], o["dv"], o["ovl"])
    c_main += f"; {pin}:hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp:92,127,367-371,953-990,1196-1240 (WG ping-pong, IntraWGOverlap)"
    # Round 3 (item 7): vLLM's two-level FP8 accumulation copies and clears the live accumulator with ordinary
    # register moves before the async wgmma batch and adds the backup back right after it is issued
    # (hopper/utils.h:238-251 copy+clear, :320-326 add; the PV gemm is called with wg_wait=-1 in fwd_step,
    # mainloop :1256). Non-wgmma instructions defining accumulator registers inside a wgmma pipeline stage make
    # ptxas serialize the kernel's wgmma.mma_async (wait after each), so each fp8 wgmma (k = 32) exposes its
    # pipeline latency: QK d/32 + PV kBlockN/32 instructions per KV block per WG. With the scheduler barrier
    # (fp8: hdim >= 128 and >= 2 WGs, :367-369) the WGs' GEMMs are serialized, so the chain is NWG x that;
    # otherwise per WG. One WG loses its intra-WG overlap (PV completes before softmax). The serialization is
    # ptxas behaviour, not readable from source: guessed=1. Evidence it exists: tile_size.h:77 "FP8 prefill
    # ~0.54x of BF16 with two-level accum at hd256".
    nwg = np.maximum(o["BM"] // 64, 1)
    sb = (nwg >= 2) & (round_hd(o["d"]) >= 128) & (o["ovl"] > 0)
    wg_chain = (round_hd(o["d"]) + o["BN"]) / 32.0
    chain = np.where(tl, wg_chain * np.where(sb, nwg, 1.0), 0.0)
    ilp = np.where(tl & (nwg == 1), 1.0, ilp)
    # Register spills of the two-level fp8 kernels (form cycle): live accumulator registers per consumer
    # thread (O + its backup + S + P, lowering/cubin_facts.py fa3_live_regs) above the setmaxnreg budget
    # (fa3_reg_budget; vllm-fa hopper/flash_fwd_kernel_sm90.h:85-87) are stored and reloaded every KV
    # block: 2 x excess x 4 B x consumer threads. Counted only where the shipped binary has a stack frame
    # above the bf16 baseline (<= 40 B; lowering/cubin_facts.yaml fa3_fwd, frame_bytes_tma_nosplit_nosoftcap).
    spill_it = np.zeros(len(idx))
    if tl.any():
        for k in np.where(tl)[0]:
            BMk, BNk, dvk = int(o["BM"][k]), int(o["BN"][k]), int(round_hd(o["dv"][k]))
            nw = max(BMk // 64, 1)
            ex = CF.fa3_live_regs(BMk, BNk, dvk, "e4m3", True) - CF.fa3_reg_budget(nw, bool(o["nontma"][k]), True, True, dvk)
            if ex > 0 and _fa3_frame(int(round_hd(o["d"][k])), dvk, BMk, BNk) > 40:
                spill_it[k] = 2.0 * ex * 4.0 * nw * 128
    pipe = dict(FA3_PIPE, spill_per_iter=spill_it)
    out.append(fa_core(idx, b=o["b"], sq=o["sq"], sk=o["sk"], H=o["H"], Hkv=o["Hkv"], d=o["d"], dv=o["dv"],
                       causal=o["causal"].astype(bool), wl=o["wl"].astype(int), elem_q=o["elem"],
                       elem_kv=o["elem"], BM=o["BM"], BN=o["BN"], pack=o["pack"].astype(bool),
                       splits=o["splits"], name=name, cite=c_main, extra_cc_per_iter=extra,
                       dep=np.where(o["nontma"] > 0, 2.0, 1.0), ilp=ilp, mchain_per_iter=chain, cycle=pipe, softmax_isa=True))
    if tl.any():
        out[-1]["guessed"] = np.where(tl, 1, out[-1]["guessed"])
    sp = o["splits"] > 1
    if sp.any():
        s = _sub(o, sp)
        out.append(fa3_combine(idx[sp], rows_q=s["b"] * s["sq"], H=s["H"], dv=s["dv"], splits=s["splits"],
                               cite=f"{pin}:{_fapi(pin, 'comb')}"))
    if tail_zero is not None:
        z = (~sp) & tail_zero
        if z.any():
            out.append(tiny(idx[z], "semaphore_zero", f"{pin}:{_fapi(pin, 'sem')}"))
    return out


def lower_vllm_fa3(df, idx, phase, coll):
    # Round 2: the v0.30 collector asks the backend for its page (aisim@ee219cc60e:python/aisimulate/
    # collector/vllm/collect_attn.py:125-128,200-202 + vllm/utils.py:617-642): FLASH_ATTN preferred block
    # = DEFAULT_BLOCK_SIZE 16 (vllm@v0.30.0:vllm/v1/attention/backends/flash_attn.py:322-327, config/cache.py:71).
    # 0.24/0.25 collectors fix block_size=64. Encoder (vit) is unpaged.
    page = 16 if coll == "vllm/0.30.0" else 64
    o = fa3_rows(df.iloc[idx], "vllm", phase, page=page)
    pin = VFA[coll]
    v = coll.split("/")[1]
    out = []
    if phase != "enc":
        # timed run() calls impl.do_kv_cache_update (forward_includes_kv_cache_update=False,
        # vllm@v0.24.0:vllm/v1/attention/backends/flash_attn.py:96) -> reshape_and_cache_flash
        out.append(kv_store(idx, tokens=o["b"] * o["sq"], Hkv=o["Hkv"], d=o["d"], dv=o["dv"], elem_kv=o["elem"],
                            name="reshape_and_cache_flash", cite=rcf(v)))
        # AOT scheduler_metadata built outside the timed call (flash_attn.py:428-490); varlen ->
        # scheduler_needs_semaphore; splits==1 with precomputed metadata -> zero_() launch
        out += fa3_main_and_tail(idx, o, pin, tail_zero=np.ones(len(idx), bool), two_level=True)
    else:
        # vit_flash_attn_wrapper -> flash_attn_varlen_func, no scheduler_metadata -> prepare kernel
        c_prep = "1053-1058" if pin.endswith("506341a") else "1028-1033"   # Round 2: per-pin line
        out.append(tiny(idx, "prepare_varlen_num_blocks", f"{pin}:hopper/flash_api.cpp:{c_prep} + flash_fwd_launch_template.h:169-170", dep=3.0))
        out += fa3_main_and_tail(idx, o, pin, tail_zero=None, two_level=True)
    return out


def lower_sglang_fa3(df, idx, phase, coll):
    pin = SFA[coll]
    new = coll.endswith("0.5.21")
    o = fa3_rows(df.iloc[idx], "sgl", phase, total_q_split=new)
    out = []
    n = len(idx)
    c_be = f"sglang@v{coll.split('/')[1]}:python/sglang/srt/layers/attention/flashattention_backend.py"
    if phase == "enc":
        # Round 2 (doc): the AOT FA3 pin is exact, not a stand-in: SGLANG_USE_SGL_FA3_KERNEL defaults True and the
        # collector does not override it -> sgl_kernel.flash_attn (sglang@v0.5.14:python/sglang/jit_kernel/
        # flash_attention_v3.py:31-38 + srt/environ.py:602; sglang@v0.5.21:srt/environ.py:1311 via
        # sglang.kernels.ops.attention.flash_attention)
        c_env = "sglang@v0.5.21:python/sglang/srt/environ.py:1311" if new else \
            "sglang@v0.5.14:python/sglang/jit_kernel/flash_attention_v3.py:31-38 + python/sglang/srt/environ.py:602"
        out.append(tiny(idx, "prepare_varlen_num_blocks", f"{pin}:hopper/flash_api.cpp:964-967 + flash_fwd_launch_template.h:169-170; {c_env}", dep=3.0))
        out += fa3_main_and_tail(idx, o, pin, tail_zero=None)
        return out
    kv8 = o["elem"] == 1
    # Round 2: line anchors per version (v0.5.21: q cast :1332, scheduler metadata :393-420 + :930-935,
    # MHATokenToKVPool.set_kv_buffer memory_pool.py:2584-2627; the round-1 numbers were v0.5.14's)
    c_q = ":1328-1335" if new else ":857-872"
    c_mp = "memory_pool.py:2584-2627 set_kv_buffer .to(dtype)" if new else "memory_pool.py set_kv_buffer .to(dtype)"
    c_sched = ":393-420,930-935" if new else ":255-290"
    if phase == "gen" and kv8.any():
        s = _sub(o, kv8)
        # q.to(kv dtype) in forward_decode
        out.append(elementwise(idx[kv8], "cast_q_fp8", s["b"] * s["H"] * s["d"], s["b"] * s["H"] * s["d"] * 3.0,
                               f"{c_be}{c_q} q.to(fp8)"))
        # set_kv_buffer: cache_k/v.to(fp8)
        for nm, dd in (("cast_k_fp8", s["d"]), ("cast_v_fp8", s["dv"])):
            out.append(elementwise(idx[kv8], nm, s["b"] * s["Hkv"] * dd, s["b"] * s["Hkv"] * dd * 3.0,
                                   f"sglang@v{coll.split('/')[1]}:python/sglang/srt/mem_cache/{c_mp}"))
    if new:
        # Round 2: v0.5.21 store_cache handles asymmetric K/V rows in one launch; grid from the thread
        # heuristic (sgl21_store_cache)
        out.append(sgl21_store_cache(idx, T=o["b"] * o["sq"], k_row_bytes=o["Hkv"] * o["d"] * o["elem"],
                                     v_row_bytes=o["Hkv"] * o["dv"] * o["elem"], elems=o["Hkv"] * (o["d"] + o["dv"]),
                                     elem_kv=o["elem"],
                                     cite="sglang@v0.5.21:python/sglang/kernels/ops/kvcache/kvcache.py:25-48,70-125 + "
                                          "kernels/jit/csrc/elementwise/kvcache.cuh:169-181; memory_pool.py:150-175"))
    else:
        # store_cache JIT kernel (one launch for K and V); 0.5.14 falls back to two index_put when
        # K/V widths differ (hd192/dv128): memory_pool.py _set_kv_buffer_impl
        out.append(kv_store(idx, tokens=o["b"] * o["sq"], Hkv=o["Hkv"], d=o["d"], dv=o["dv"], elem_kv=o["elem"],
                            name="store_cache", guessed=1, threads=np.full(n, 256),
                            cite=f"sglang@v{coll.split('/')[1]}:python/sglang/srt/mem_cache/memory_pool.py _set_kv_buffer_impl (grid guessed)"))
    if not new:
        m = o["d"] != o["dv"]
        if m.any():
            s = _sub(o, m)
            out.append(kv_store(idx[m], tokens=s["b"] * s["sq"], Hkv=s["Hkv"], d=s["d"] * 0, dv=s["dv"], elem_kv=s["elem"],
                                name="index_put_v", guessed=1, threads=np.full(m.sum(), 256),
                                cite="sglang@v0.5.14:memory_pool.py _set_kv_buffer_impl naive k_cache[idx]=k; v_cache[idx]=v"))
    # scheduler metadata: precomputed only for decode on non-SWA layers (flashattention_backend.py v0.5.14 :255-290; v0.5.21 :393-420,930-935)
    swa = o["wl"] >= 0
    W = o["W"] > 0
    prep = np.ones(n, bool) if phase == "ctx" else W
    if prep.any():
        out.append(tiny(idx[prep], "prepare_varlen_num_blocks", f"{pin}:hopper/flash_fwd_launch_template.h:169-170; {c_be}{c_sched}", dep=3.0))
    out += fa3_main_and_tail(idx, o, pin, tail_zero=~prep)
    return out


# --------------------------------------------------------------------------- common row fields
def basic(df, phase):
    n = len(df)
    o = dict(b=df["batch_size"].to_numpy(np.int64), H=df["num_heads"].to_numpy(np.int64),
             d=df["head_dim"].to_numpy(np.int64))
    if phase == "enc":
        o["Hkv"] = o["H"].copy()
        o["sq"] = df["isl"].to_numpy(np.int64)
        o["sk"] = o["sq"].copy()
        o["W"] = np.zeros(n, np.int64)
        o["kv8"] = np.zeros(n, bool)
        o["q8"] = np.zeros(n, bool)
    else:
        o["Hkv"] = df["num_key_value_heads"].to_numpy(np.int64)
        o["W"] = df["window_size"].to_numpy(np.int64)
        o["kv8"] = (df["kv_cache_dtype"] == "fp8").to_numpy()
        o["q8"] = (df["attn_dtype"] == "fp8").to_numpy()
        if phase == "ctx":
            o["sq"] = df["isl"].to_numpy(np.int64)
            o["sk"] = o["sq"].copy()
        else:
            o["sq"] = np.ones(n, np.int64)
            o["sk"] = df["step"].to_numpy(np.int64) + 1
    o["dv"] = o["d"].copy()
    o["g"] = o["H"] // o["Hkv"]
    o["ekv"] = np.where(o["kv8"], 1, 2)
    return o


def full(n, v):
    return np.full(n, v)


# --------------------------------------------------------------------------- SGLang Triton backend
C_SGT14 = "sglang@v{v}:python/sglang/srt/layers/attention/triton_ops/{f}"
# Round 2: at v0.5.21 the Triton attention ops moved to python/sglang/kernels/ops/attention/
# (triton_backend.py:159-186 imports; the old triton_ops/ paths do not exist). sm90 CUDA config unchanged.
C_SGT21 = "sglang@v0.5.21:python/sglang/kernels/ops/attention/{f}"
# per-version line anchors: extend tile table / kernel / num_stages; decode stage1 / grouped / stage2
SGT_LINES = {
    "0.5.14": dict(ext="extend_attention.py:93-122,445-489,571-676", dec_g="decode_attention.py:324-326,344,429-516",
                   dec_n="decode_attention.py:182-246", dec_2="decode_attention.py:597-645"),
    "0.5.21": dict(ext="extend_attention.py:118-125,147,327-780 (SKIP_TILE :521-525,712-716), :1004-1010 grid + "
                       "num_stages 1 on CUDA (_get_num_stages_for_extend_attention :152-164 only gfx95 shapes differ)",
                   dec_g="decode_attention.py:510-767,768-838 (BLOCK 32, BLOCK_H 16, num_warps 4, num_stages 2; "
                         "_grouped_head_tiles :114-116; MLA tuning HIP-only :159-170)",
                   dec_n="decode_attention.py:226-412,413-500", dec_2="decode_attention.py:904-1030"),
}


def _sgt(v, k):
    return (C_SGT21 if v == "0.5.21" else C_SGT14).format(v=v, f=SGT_LINES[v][k])


def sgl21_store_cache(rows, *, T, k_row_bytes, v_row_bytes, elems, elem_kv, cite):
    """SGLang v0.5.21 JIT store_cache (one launch for K and V), num_split = 0 -> thread heuristic
    (sglang@v0.5.21:python/sglang/kernels/ops/kvcache/kvcache.py:25-48 _jit_kvcache_module: start at 32
    threads per row; double while per-thread K and V bytes are multiples of 8 and their sum >= 64; rows not
    divisible by 32 stay at 32). Grid (kernels/jit/csrc/elementwise/kvcache.cuh:169-181): total_warps =
    T * threads/32; warps per CTA = 1/2/4 if total_warps <= 132*{1,2,4} else 8; CTAs =
    ceil(total_warps / warps_per_CTA), block (32, warps). Launched with PDL (kUsePDL; no schema field)."""
    kb = np.asarray(k_row_bytes, np.int64)
    vb = np.asarray(v_row_bytes, np.int64)
    thr = np.full(len(kb), 32, np.int64)
    for i in range(len(kb)):
        if kb[i] % 32 or vb[i] % 32:
            continue
        n, a, c = 32, kb[i] / 32, vb[i] / 32
        while a % 8 == 0 and c % 8 == 0 and (a + c) >= 64:
            n *= 2; a /= 2; c /= 2
        thr[i] = n
    tw = np.maximum(T, 1) * (thr // 32)
    wpc = np.where(tw <= SMS, 1, np.where(tw <= 2 * SMS, 2, np.where(tw <= 4 * SMS, 4, 8)))
    grid = np.maximum(ceil_div(tw, wpc), 1).astype(float)
    occ = np.minimum(32, 64 // wpc).astype(float)
    tok = np.maximum(T, 1).astype(float)
    return L(rows, name="store_cache", grid=grid, occ=occ, u_cc=2.0 * tok * elems / grid,
             hbm_bytes=tok * (elems * (2 + elem_kv) + 8), dep=2.0, cite=cite)


def lower_sglang_triton(df, idx, phase, coll):
    v = coll.split("/")[1]
    o = basic(df.iloc[idx], phase)
    n = len(idx)
    b, H, Hkv, d, dv, g, sq, sk = (o[k] for k in ("b", "H", "Hkv", "d", "dv", "g", "sq", "sk"))
    out = []
    T = b * sq
    # set_kv_buffer: bf16->fp8 casts of K and V when the inputs are bf16
    # (v0.5.14 memory_pool.py:1421-1427; v0.5.21 MHATokenToKVPool.set_kv_buffer memory_pool.py:2584-2627)
    c_mp = "1421-1427" if v == "0.5.14" else "2584-2627"
    cast = o["kv8"] & ~o["q8"]
    if cast.any():
        for nm in ("cast_k_fp8", "cast_v_fp8"):
            ne = (T * Hkv * d)[cast]
            out.append(elementwise(idx[cast], nm, ne, ne * 3.0, f"sglang@v{v}:python/sglang/srt/mem_cache/memory_pool.py:{c_mp}"))
    rowb = Hkv * d * o["ekv"]
    if v == "0.5.21":
        # Round 2: v0.5.21 store_cache = thread-count heuristic (sgl21_store_cache), not the 0.5.14 nsplit rule
        out.append(sgl21_store_cache(idx, T=T, k_row_bytes=rowb, v_row_bytes=Hkv * dv * o["ekv"], elems=Hkv * (d + dv),
                                     elem_kv=o["ekv"],
                                     cite="sglang@v0.5.21:python/sglang/kernels/ops/kvcache/kvcache.py:25-48,70-125 + "
                                          "kernels/jit/csrc/elementwise/kvcache.cuh:169-181; memory_pool.py:150-175"))
    else:
        # store_kvcache JIT kernel: 128 threads, grid ceil(T*num_split/4) (kvcache.cuh:30, kvcache.py:77-83)
        nsplit = np.where(rowb % 2048 == 0, 4, np.where(rowb % 1024 == 0, 2, 1))
        grid = np.maximum(ceil_div(T * nsplit, 4), 1).astype(float)
        out.append(L(idx, name="store_kvcache", grid=grid, occ=16.0, u_cc=2.0 * T * Hkv * (d + dv) / grid,
                     hbm_bytes=T * Hkv * (d + dv) * o["ekv"] * 2 + T * 8, dep=2.0,
                     cite=f"sglang@v{v}:python/sglang/jit_kernel/kvcache.py:77-83 + csrc kvcache.cuh:30"))
    if phase == "ctx":
        # _fwd_kernel grid (b, H, ceil(isl/BLOCK_M)); BLOCK_M x BLOCK_N = 64x64 (hd256) / 32x64 (hd512);
        # 8 warps, 1 stage; causal loop from 0 (window masks but does not prune)
        BM = np.where(d <= 256, 64, 32)
        BN = full(n, 64)
        # Round 7: ptxas (CUDA 12.8; Triton 3.6.0 build at sglang@49e384ce9d for v0.5.14, Triton 3.7.1 for v0.5.21; logs in
        # ci-compile/*/kernels-triton-3.6.0/out/sglang-0.5.14_extend_attention_hd{256,512}_*/ptxas_v.log):
        # 254-255 registers (hd256) and 246-255 (hd512) x 256 threads -> 1 CTA per SM for both.
        occ = full(n, 1.0)
        ein = np.where(o["q8"], 1, 2)
        # Round 1 (Triton 3.6/3.7 rule, lowering/triton_mma.py): 8 warps; QK^T result tile BM x BN,
        # PV result tile BM x dv. BM=64 -> MMAv3 (wgmma) for both dots; BM=32 (hd512) -> MMAv2.
        v_qk = mma_version(BM, BN, d, 8)
        v_pv = mma_version(BM, dv, BN, 8)
        f_qk = d / (d + dv)
        mv2 = f_qk * (v_qk == 2) + (1 - f_qk) * (v_pv == 2)
        # QK^T feeds the PV dot (chained): warpsPerTileV3 puts all 8 warps on M
        # (AccelerateMatmul.cpp:138-147), so a 64-row wgmma tile is covered twice by the two
        # warpgroups (replicated layout) -> QK^T issued twice; the P operand changes layout
        # (8x1 -> PV's 4x2 warps) through shared memory once per KV block. MMAv2 chained dots
        # put the warps on N when M < N (warpsPerTileV2, :98-104) -> the row max and row sum are
        # cross-warp shared-memory reductions (2 barrier rounds per KV block).
        qk_mult = np.where(v_qk == 3, 2.0, 1.0)
        chain = np.where(v_qk == 3, 1.0, 2.0)
        mchain = np.where(v_qk == 3, 0.0, mma2_kchain(BM, BN, d, 8) + mma2_kchain(BM, dv, BN, 8))
        # SWA layers: the SKIP_TILE test is a full-tile tl.max (one more cross-warp round,
        # extend_attention.py:486-489)
        # Round 7: SKIP_TILE (extend_attention.py:486-489) skips the K/V loads and both dots of a KV block
        # wholly outside the window, but every block still runs the mask build and the full-tile tl.max
        # (kernel.sass hd256_*_swa: the swa builds carry 8 more BAR.SYNC per loop than the full builds (28 vs 12 for 2 loops), ~300 instructions per
        # thread). Real work = windowed blocks (wl = W, mask q <= k + W); each block, real or skipped, pays
        # the 8 rounds; skipped blocks add ~300 instructions x 256 threads.
        Wa = o["W"].astype(np.int64)
        wl_eff = np.where((Wa > 0) & (Wa < sk - 1), Wa, -1)
        r_skip = np.zeros(n)
        for k in np.nonzero(wl_eff >= 0)[0]:
            _, i_full, _ = tile_iters(int(sq[k]), int(sk[k]), 1, int(BM[k]), int(BN[k]), False, True, -1)
            _, i_win, _ = tile_iters(int(sq[k]), int(sk[k]), 1, int(BM[k]), int(BN[k]), False, True, int(wl_eff[k]))
            r_skip[k] = max(i_full - i_win, 0) / max(i_win, 1)
        swa = o["W"] > 0
        chain = chain + np.where(swa, 8.0 * (1.0 + r_skip), 0.0)
        # Round 7 (kernel.sass of the same builds): with MMAv3 the K and V tiles are loaded to registers,
        # stored to shared memory and fenced (fence.proxy.async -> MEMBAR.ALL.CTA + FENCE.VIEW.ASYNC.S)
        # before each wgmma: 2 fences per KV block in the loop; the MMAv2 (hd512) builds have none.
        chain = chain + np.where(v_qk == 3, 2.0, 0.0)
        # fp8 V on MMAv3: fp8 wgmma takes only K-major operands (AccelerateMatmul.cpp v3.6.0:377-378), so
        # V (BN x dv, dv contiguous) is transposed in registers: 64 STS.U8 per thread per KV block
        # (kernel.sass hd256_fp8: 128 STS.U8 = 2 loops x 64). Verified in the SASS (Triton 3.6.0 build,
        # /*6830*/-/*68b0*/ and /*0140*/-/*0170*/): every STS.U8 is [R167 + imm], R167 = smem base +
        # (tid & 15) * 0x400 + ((tid >> 4) & 15); the 64B swizzle is folded into the immediates (lane terms do
        # not touch address bits 7-8), so lanes 0-15 sit 1024 B apart in one bank and lanes 16-31 write the
        # neighbouring byte of the same word: 16 wavefronts per STS.U8. The 3.7.1 build (v0.5.21) has the same
        # immediates and the same (tid >> 4) & 15 term. Wavefronts per KV block = 8 warps x 64 x 16 = BN*dv/2,
        # expressed at the FP32 issue rate (128 per clock per SM) as CUDA-core ops.
        v8 = (v_pv == 3) & (ein == 1)
        xcc = np.where(v8, 128.0 * BN * dv / 2.0, 0.0) + np.where(swa, 300.0 * 256.0 * r_skip, 0.0)
        # num_stages = 1 (extend_attention.py:622): the K and V tile loads of each KV block are
        # synchronous (no software pipelining) -> 2 exposed global round trips per KV block.
        out.append(fa_core(idx, b=b, sq=sq, sk=sk, H=H, Hkv=Hkv, d=d, dv=dv, causal=full(n, True), wl=wl_eff,
                           elem_q=ein, elem_kv=ein, BM=BM, BN=BN, pack=full(n, False), splits=full(n, 1),
                           name="extend_attention_fwd", d_mma=d, dv_mma=dv, occ=occ, persistent=False,
                           qk_mult=qk_mult, mma_v2=mv2, fp8_promote=(v_qk == 2), gdep_per_iter=2.0,
                           extra_cc_per_iter=xcc,
                           chain_per_iter=chain, mchain_per_iter=mchain, guessed=1,
                           cite=_sgt(v, "ext") + "; " + C_TMMA
                           + "; " + C_TSTAGE))
        return out
    # decode: stage1 + stage2, s = min(ceil(132*max(log2(L/64),1)/(b*Hkv)), 8) (metadata.py:12-60)
    L_ = sk
    denom = np.where(g > 1, b * Hkv, b * H)
    s = np.minimum(np.ceil(SMS * np.maximum(np.log2(np.maximum(L_, 1) / 64.0), 1.0) / denom), 8).astype(np.int64)
    s = np.maximum(s, 1)
    Lw = np.where(o["W"] > 0, np.minimum(L_, o["W"] - 1), L_)  # window_kv_indptr length (triton_backend.py:1369-1374)
    per_split = ceil_div(ceil_div(Lw, s), 32) * 32
    s_eff = np.maximum(np.minimum(s, ceil_div(Lw, per_split)), 1)
    grp = g > 1
    if grp.any():
        m = grp
        out.append(fa_core(idx[m], b=b[m], sq=sq[m], sk=Lw[m], H=H[m], Hkv=Hkv[m], d=d[m], dv=dv[m],
                           causal=full(m.sum(), False), wl=full(m.sum(), -1), elem_q=full(m.sum(), 2), elem_kv=o["ekv"][m],
                           BM=full(m.sum(), 16), BN=full(m.sum(), 32), pack=full(m.sum(), True), splits=s_eff[m],
                           name="decode_grouped_stage1", d_mma=d[m], dv_mma=dv[m], occ=2.0, persistent=False, dep=2.0,
                           # BLOCK_H=16 rows, 4 warps -> MMAv2 (M % 64 != 0); fp8 dots promoted to fp16;
                           # chained dots with M < N put the 4 warps on N -> 2 cross-warp rounds per block
                           mma_v2=1.0, fp8_promote=full(m.sum(), True),
                           chain_per_iter=2.0, mchain_per_iter=mma2_kchain(16, 32, d[m], 4) + mma2_kchain(16, dv[m], 32, 4),
                           tc_fp8=o["kv8"][m], cite=_sgt(v, "dec_g") + "; " + C_TMMA))
    if (~grp).any():
        m = ~grp
        out.append(fa_core(idx[m], b=b[m], sq=sq[m], sk=Lw[m], H=H[m], Hkv=Hkv[m], d=d[m], dv=dv[m],
                           causal=full(m.sum(), False), wl=full(m.sum(), -1), elem_q=full(m.sum(), 2), elem_kv=o["ekv"][m],
                           BM=full(m.sum(), 1), BN=full(m.sum(), 64), pack=full(m.sum(), False), splits=s_eff[m],
                           name="decode_stage1", d_mma=d[m], dv_mma=dv[m], occ=4.0, persistent=False, dep=2.0,
                           cc_only=True, cite=_sgt(v, "dec_n")))
    # stage2: grid (b, H), 4 warps; reads the 8-slot partials (valid ones), writes bf16
    rd = b * H * s_eff * (dv * 4 + 4)
    out.append(L(idx, name="decode_stage2", grid=(b * H).astype(float), occ=8.0, u_cc=s_eff * dv * 4.0, u_sfu=s_eff * 1.0,
                 hbm_bytes=rd + b * H * dv * 2, dep=2.0, cite=_sgt(v, "dec_2")))
    return out


# --------------------------------------------------------------------------- vLLM TRITON_ATTN (v0.30, hd512 fp8 KV)
C_VT = "vllm@v0.30.0:vllm/v1/attention/ops/{f}"


def lower_vllm_triton(df, idx, phase, coll):
    o = basic(df.iloc[idx], phase)
    n = len(idx)
    b, H, Hkv, d, dv, g, sq, sk = (o[k] for k in ("b", "H", "Hkv", "d", "dv", "g", "sq", "sk"))
    T = b * sq
    out = []
    # Round 2: TRITON_ATTN is the collector's override for head_dim > 256 with fp8 KV (aisim@ee219cc60e:
    # python/aisimulate/collector/vllm/collect_attn.py:170-190, mirroring Gemma4's uniform-backend policy).
    # KV page 16 (framework_kv_block_size, collect_attn.py:200-202; triton_attn.py:307-314 MultipleOf(16)):
    # a TILE_SIZE 32 KV block spans 2 pages (two block-table entries per tile); not modelled beyond this note.
    # Triton reshape_and_cache_kernel_flash: grid (T, ceil(Hkv*D/TILE)), TILE=min(2048,next_pow2(Hkv*D)), 16 warps
    tile = np.minimum(2048, 2 ** np.ceil(np.log2(Hkv * d)))
    grid = T * ceil_div(Hkv * d, tile)
    out.append(L(idx, name="reshape_and_cache_triton", grid=grid.astype(float), occ=4.0,
                 u_cc=2.0 * T * Hkv * (d + dv) / grid, hbm_bytes=T * Hkv * (d + dv) * (2 + o["ekv"]) + T * 8, dep=2.0,
                 cite=C_VT.format(f="triton_reshape_and_cache_flash.py:417-432") + "; backend: aisim@ee219cc60e:"
                      "python/aisimulate/collector/vllm/collect_attn.py:170-190 (TRITON_ATTN override), page 16 :200-202"))
    # BLOCK_M = 16 (G <= 16), TILE 32, Triton defaults num_warps=4 / num_stages=3
    # (triton@v3.7.1:third_party/nvidia/backend/compiler.py:107-109; triton_unified_attention.py:937-960,
    # 1090-1093 sets neither on sm90). Round 1: M = 16 -> MMAv2 for both dots (triton_mma.py); the
    # collector feeds an fp8 query (aisim@ee219cc60e:python/aisimulate/collector/vllm/collect_attn.py:358-359
    # needs_fp8_query), so both dots are fp8 and
    # MMAv2 upcasts them to fp16 on sm90 (AccelerateMatmul.cpp:906-933). Chained dots with M < N:
    # warps on N (warpsPerTileV2) -> row max / row sum are cross-warp rounds. 3 stages: loads pipelined.
    BMq = 16
    thr3d = np.maximum(128 // Hkv, 1)
    is3d = (sq == 1) & (b <= thr3d)
    # 2D: grid (q-blocks, Hkv), BLOCK_M=16 rows = BLOCK_Q queries x G heads, TILE_SIZE 32, fp8 dots
    m = ~is3d
    if m.any():
        k = int(m.sum())
        out.append(fa_core(idx[m], b=b[m], sq=sq[m], sk=sk[m], H=H[m], Hkv=Hkv[m], d=d[m], dv=dv[m],
                           causal=full(k, True), wl=full(k, -1), elem_q=full(k, 1), elem_kv=full(k, 1),
                           BM=full(k, BMq), BN=full(k, 32), pack=full(k, True), splits=full(k, 1),
                           name="kernel_unified_attention_2d", d_mma=d[m], dv_mma=dv[m], occ=2.0, persistent=False,
                           dep=2.0, guessed=1, mma_v2=1.0, fp8_promote=full(k, True),
                           chain_per_iter=2.0, mchain_per_iter=mma2_kchain(16, 32, d[m], 4) + mma2_kchain(16, dv[m], 32, 4), cite=C_VT.format(f="triton_unified_attention.py:789-804,937-1055 (warps/stages default: guessed)")))
    if is3d.any():
        k = int(is3d.sum())
        m = is3d
        nt = ceil_div(sk[m], 32)
        tps = ceil_div(nt, 16)
        segs = ceil_div(nt, tps)
        out.append(fa_core(idx[m], b=b[m], sq=sq[m], sk=sk[m], H=H[m], Hkv=Hkv[m], d=d[m], dv=dv[m],
                           causal=full(k, False), wl=full(k, -1), elem_q=full(k, 1), elem_kv=full(k, 1),
                           BM=full(k, BMq), BN=full(k, 32), pack=full(k, True), splits=segs,
                           name="kernel_unified_attention_3d", d_mma=d[m], dv_mma=dv[m], occ=2.0, persistent=False,
                           dep=2.0, guessed=1, mma_v2=1.0, fp8_promote=full(k, True),
                           chain_per_iter=2.0, mchain_per_iter=mma2_kchain(16, 32, d[m], 4) + mma2_kchain(16, dv[m], 32, 4), cite=C_VT.format(f="triton_unified_attention.py:323-325,1046-1093; triton_attn.py:139-152")))
        rd = b[m] * H[m] * segs * (dv[m] * 4 + 8)
        out.append(L(idx[m], name="reduce_segments", grid=(b[m] * H[m]).astype(float), occ=8.0,
                     u_cc=segs * dv[m] * 4.0, u_sfu=segs * 1.0, hbm_bytes=rd + b[m] * H[m] * dv[m] * 2, dep=2.0,
                     cite=C_VT.format(f="triton_unified_attention.py:1170-1193")))
    return out


# --------------------------------------------------------------------------- vLLM FA4 on sm90 (hd512 bf16 KV)
def lower_vllm_fa4(df, idx, phase, coll):
    v = coll.split("/")[1]
    pin = VFA[coll]
    o = basic(df.iloc[idx], phase)
    n = len(idx)
    b, H, Hkv, d, dv, g, sq, sk = (o[k] for k in ("b", "H", "Hkv", "d", "dv", "g", "sq", "sk"))
    T = b * sq
    out = [kv_store(idx, tokens=T, Hkv=Hkv, d=d, dv=dv, elem_kv=o["ekv"], name="reshape_and_cache_flash",
                    cite=rcf(v))]
    nblk = ceil_div(sk, 64)
    mbs = ceil_div(g * sq, 64)
    cap = np.minimum(2 * b, 512)
    heur = np.where(nblk <= 4, 1, np.maximum(np.minimum.reduce([SMS // np.maximum(b * Hkv * mbs, 1), np.full(n, 128), nblk]), 1))
    # vLLM passes num_splits = attn_metadata.max_num_splits = 32 when T <= min(2b, 512) (full-cudagraph AOT
    # path, flash_attn.py:350-391,448-458 @v0.24; :1370 @v0.30), else 0 -> FA4 heuristic
    # (interface.py:258-270,575-576). FA4 does not clamp the split count to the KV blocks: every split
    # CTA runs (empty ones still write their fp32 partial tile) and the combine reads all of them
    # (out_partial [num_splits, ...], interface.py:588-591).
    s_req = np.where(T <= cap, 32, heur)
    splits = np.maximum(s_req, 1)
    units = b * np.where(g > 1, Hkv * mbs, H * ceil_div(sq, 64)) * splits
    causal = sq > 1
    # FlashAttentionForwardSm90: 64x64 tile, 2 MMA WGs + producer (384 thr), PV split 2x256 V columns,
    # S computed by both WGs (guessed -> qk_mult=2), pack_gqa when G>1, num_stages = 1 (hd > 256);
    # 1 stage and 1 CTA/SM: no latency hiding across CTAs -> the per-CTA chain (page table -> K -> V ->
    # partial store) repeats every wave (dep = 3 x waves).
    # Round 2 (audit_dense FIX): the KV page decides TMA vs cp.async (paged_kv_non_tma = page_size not in
    # [None, tile_n]). v0.24/v0.25 collectors ran block_size 64 == tile_n -> TMA paged KV. The v0.30
    # collector (aisim@ee219cc60e:python/aisimulate/collector/vllm/collect_attn.py:125-128,200-202 +
    # vllm/utils.py:617-642) asks the backend for its page: FlashAttentionBackend.get_preferred_block_size
    # (DEFAULT_BLOCK_SIZE = 16; vllm@v0.30.0:vllm/v1/attention/backends/flash_attn.py:322-327,
    # vllm/v1/attention/backend.py:150-158, vllm/config/cache.py:71) = 16 != 64 -> NON-TMA: the producer
    # warpgroup (128 threads) gathers each 64-key tile from 4 pages with cp.async (PagedKVManager,
    # vllm-fa@506341a:flash_attn/cute/paged_kv.py:137-156 load_page_table, :211-247 load_KV;
    # flash_fwd_sm90.py:620-638 PipelineCpAsync, :1018-1036). Non-TMA takes the non-overlapped producer
    # loop (flash_fwd_sm90.py:1116 `not intra_wg_overlap or not use_tma_KV`): per KV block the page-table
    # entries are read with a plain load (load_page_table, :1130) whose result the cp.async addresses
    # need (compute_X_ptr, paged_kv.py:159-172) -> 1 unpipelined dependent global round trip per KV
    # block (u_gdep = 1 per iteration), K(n) then V(n) with no K(n)/V(n-1) interleave.
    # Round 3 (item 3): qk_mult = 2 is the code's structure, not a guess. hd512 sets atom_layout_n = 2 for BOTH
    # tiled MMAs (vllm-fa@803020a/2c839c3:flash_attn/cute/flash_fwd_sm90.py:101-110, @506341a :107-116):
    # tiled_mma_qk = wgmma atom m64 x n(tile_n = 64) x k16 (cutlass@v4.7.1:python/CuTeDSL/cutlass/utils/
    # hopper_helpers.py:92-170 make_trivial_tiled_mma: instruction shape (*tiler_mn, 16)) laid out (1, 2, 1).
    # The 64 x 64 S tile is exactly one atom, so the second WG's N coordinate indexes a size-1 rest mode
    # (stride 0) and both WGs compute the full 64 x 64 x 512 S; softmax does no cross-WG reduction
    # (softmax.py:42-45,79 @803020a: per-thread fmax_reduce + quad shuffle only), which is only correct if
    # each WG holds whole S rows. PV is split: tiler (64, min(256, dv)) x 2 WGs -> each WG 64 x 256 of O.
    # Overlap: FwdConfig(64, 64, mma_pv_is_rs=False, intra_wg_overlap=True) (interface.py:151-153 @803020a/
    # 2c839c3, :175-177 @506341a); num_wg_mma = 2 and use_scheduler_barrier = (num_wg >= 2 and hdim <= 128)
    # = False (flash_fwd_sm90.py:228-245 / :286-301 @506341a): the two WGs drift, each WG's softmax hides
    # under the other's GEMMs -> ilp = 2 (same rule as fa3_streams).
    waves = np.ceil(units / SMS)
    paged_nontma = v == "0.30.0"
    gdep = np.where(paged_nontma, 1.0, 0.0)
    # Round 7: at vllm-fa@506341a (v0.30) the SM90 split-KV range is degenerate. BlockInfo.get_n_block_min_max
    # (flash_attn/cute/block_info.py:51-67) ignores its num_splits argument when pack_split_idx is False and
    # uses self.num_splits, and FlashAttentionForwardSm90 builds BlockInfo without num_splits
    # (flash_fwd_sm90.py:680-689; the sm100 kernel passes it, flash_fwd_sm100.py:1167-1178) -> self.num_splits
    # = 1: per-split blocks = all KV blocks, split 0 runs the whole range and splits 1..S-1 get an empty
    # range (n_block_min = split_idx * all >= n_block_max) and only write their partial tile. The combine
    # still runs over all S partials. At 803020a / 2c839c3 (v0.24 / v0.25) the argument is used
    # (block_info.py:47-53 @803020a). Measured v0.30 decode rows scale with seqlen alone, 32x the v0.24
    # rows at the same per-block cost.
    deg = paged_nontma & (splits > 1)
    s_work = np.where(deg, 1, splits)
    f = fa_core(idx, b=b, sq=sq, sk=sk, H=H, Hkv=Hkv, d=d, dv=dv, causal=causal, wl=full(n, -1),
                elem_q=full(n, 2), elem_kv=full(n, 2), BM=full(n, 64), BN=full(n, 64), pack=g > 1,
                splits=s_work, name="fa4_fwd_sm90" + ("_paged_cpasync" if paged_nontma else "_paged_tma"),
                d_mma=d, dv_mma=dv, occ=1.0, persistent=False, qk_mult=2.0, ilp=2.0,
                dep=3.0 * waves, guessed=1, gdep_per_iter=gdep,
                cite=C_FA4[coll] + "; flash_fwd_sm90.py atom_layout_n=2 (S replicated per WG), softmax.py fmax_reduce")
    if deg.any():
        # empty split CTAs: one fp32 partial tile (64 x dv) + LSE each
        tiles = b * np.where(g > 1, Hkv * mbs, H * ceil_div(sq, 64))
        f["hbm_bytes"] = f["hbm_bytes"] + np.where(deg, tiles * (splits - 1) * 64.0 * (dv * 4 + 4), 0.0)
        f["cite"] = np.where(deg, f["cite"] + "; vllm-fa@506341a block_info.py:51-67 degenerate SM90 split (Round 7)",
                             f["cite"])
    out.append(f)
    sp = splits > 1
    if sp.any():
        out.append(fa3_combine(idx[sp], rows_q=T[sp], H=H[sp], dv=dv[sp], splits=splits[sp],
                               cite=f"{pin}:flash_attn/cute/interface.py:{C_FA4_COMB[coll]} (combine tile_m 8, k_block 128)"))
    if v == "0.30.0":
        m = b > 256
        if m.any():
            for nm in ("cu_seqlens_to_blocks_a", "cu_seqlens_to_blocks_b"):
                out.append(tiny(idx[m], nm, f"{pin}:flash_attn/cute/interface.py:1259-1290", guessed=1))
    return out


# --------------------------------------------------------------------------- TRT-LLM (torch_flow, TrtllmAttention)
C_TR = "trtllm@v{v}:cpp/tensorrt_llm/{f}"


def _trt_prep(idx, o, v, T, heads_rw, out_q_elem, write_kv, gen_mode=False, rope=True):
    """computeSeqAndPaddingOffsets (ctx only) + applyBiasRopeUpdateKVCacheV2.
    BLOCK = 256 (Dh 64/128/256), 192 (Dh 192), 288/160 (Dh 72/80, encoder); tokens/CTA = BLOCK/(Dh/8);
    grid (x, H_q), x via calGridSizeWithBestEfficiency (body not found -> capped at ~132*2048/BLOCK CTAs, guessed)."""
    b, H, Hkv, d = o["b"], o["H"], o["Hkv"], o["d"]
    blk = np.select([d == 192, d == 72, d == 80], [192, 288, 160], 256)
    tok = np.maximum(blk // (d // 8), 1)
    x = ceil_div(T, tok)
    cap = np.maximum((SMS * (2048 // blk)) // np.maximum(H, 1), 1)
    grid = (np.minimum(x, cap) * H).astype(float)
    nrot = np.minimum(d, 128) if rope else d * 0
    cc = T * (H + Hkv) * (6.0 * nrot + 2.0 * d)
    rd = T * (H + 2 * Hkv) * d * 2
    wr = T * H * d * out_q_elem + (T * 2 * Hkv * d * o["ekv"] if write_kv else 0)
    out = []
    if not gen_mode:
        out.append(L(idx, name="computeSeqAndPaddingOffsets", grid=b.astype(float), occ=8.0, u_cc=256.0 * 8,
                     hbm_bytes=b * 64.0 + 4096.0, dep=3.0, cite=C_TR.format(v=v, f="common/attentionOp.cpp:1639; kernels/gptKernels.cu:339-340")))
    out.append(L(idx, name="applyBiasRopeUpdateKVCacheV2", grid=grid, occ=np.maximum(1, 2048 // blk).astype(float),
                 u_cc=cc / grid, u_sfu=T * (H + Hkv) * nrot / grid, hbm_bytes=rd + wr, dep=2.0, guessed=1,
                 cite=C_TR.format(v=v, f="common/attentionOp.cpp:1881; kernels/unfusedAttentionKernels/unfusedAttentionKernels_2_template.h:1273-1277,1617-1651 (grid cap guessed)")))
    return out


def _fmha_v2(idx, o, v, causal, wl, fp8, name="fmha_v2_sm90_ws", guessed=0):
    """fmha_v2 Hopper warp-specialised: 384 thr (1 DMA + 2 compute WGs), Q tile 128 rows of one head (no GQA
    packing), KV tile bf16 256/128/64 for d<=64 / <=128 / <=256, e4m3 256 (d<=128) / 128; persistent
    min(tiles,132) with atomic tile counter; causal skips tiles above the diagonal; D padded to
    min(roundUp(d,64), nextPow2(d))."""
    d = o["d"]
    dp = np.minimum(ceil_div(d, 64) * 64, 2 ** np.ceil(np.log2(d)).astype(np.int64))
    BN = np.where(fp8, np.where(dp <= 128, 256, 128), np.select([dp <= 64, dp <= 128], [256, 128], 64))
    n = len(idx)
    eq = np.where(fp8, 1, 2)
    return fa_core(idx, b=o["b"], sq=o["sq"], sk=o["sk"], H=o["H"], Hkv=o["Hkv"], d=d, dv=d, causal=causal, wl=wl,
                   elem_q=eq, elem_kv=eq, BM=full(n, 128), BN=BN, pack=full(n, False), splits=full(n, 1),
                   name=name, d_mma=dp, dv_mma=dp, occ=1.0, persistent=True, out_elem=eq, guessed=guessed,
                   cite=C_TR.format(v=v, f="kernels/contextFusedMultiHeadAttention/fmhaRunner.cpp:325,365-435; fmha_v2/setup.py:4141-4400; fmha_v2/src/fmha/warpspec/kernel_traits.h:128,221; fused_multihead_attention_v2.cpp:379-437"))


def _xqa_multiblock(L_, B, Hkv):
    """decoderXQARunnerUtils.h:404-438."""
    m = np.floor(L_ / 128.0)
    m = np.minimum(m, np.round(np.sqrt(8 * m)))
    wave = B * Hkv * m / SMS
    m = np.where(wave > 8, np.floor(m / np.maximum(wave / 8, 1e-9)), m)
    return np.clip(m, 1, np.maximum(6000 // B, 1)).astype(np.int64)


def lower_trtllm(df, idx, phase, coll):
    v = coll.split("/")[1]
    rc29 = v.endswith("rc29")
    o = basic(df.iloc[idx], phase)
    n = len(idx)
    b, H, Hkv, d, g, sq, sk, W = (o[k] for k in ("b", "H", "Hkv", "d", "g", "sq", "sk", "W"))
    T = b * sq
    out = []
    # Round 2 (audit_dense): KV page. rc20 collector tokens_per_block = 64 (aic@dec5f4cd2:collector/trtllm/
    # collect_attn.py:147-148); rc29 collector takes KvCacheConfig().tokens_per_block = 32 (aisim@3c6b058f2f:
    # python/aisimulate/collector/trtllm/collect_attn.py:100-119,198; TensorRT-LLM@v1.3.0rc29:tensorrt_llm/
    # llmapi/llm_args.py:4289). XQA sm90 (byte-identical rc20->rc29) handles a 32-token page inside its
    # 64-token tile as nbPagesPerTile = 2 TMA page loads into the same smem tile, page indices staged in smem
    # (cpp/kernels/xqa/mha_sm90.cu:231-233,310,2035-2055; TOKENS_PER_PAGE macro nvrtcWrapper.cpp:182):
    # same bytes, still TMA-pipelined -> no launch field changes. Recorded in the cite.
    c_page = (f"; page 32 (aisim@3c6b058f2f:python/aisimulate/collector/trtllm/collect_attn.py:100-119,198): "
              f"64-token tile = 2 page TMA loads (cpp/kernels/xqa/mha_sm90.cu:231-233,2035-2055)") if rc29 else "; page 64"
    if phase in ("ctx", "enc"):
        if phase == "ctx":
            # rc20 forces paged-context FMHA on SM90 -> fp8 KV => fp8 FMHA (trtllm.py:1432-1435, thop attentionOp.cpp:1155);
            # rc29: fp8 FMHA only with fp8 attention (out_scale) (thop attentionOp.cpp:1354)
            fp8 = o["q8"] | (o["kv8"] & (not rc29))
            g_ = ((o["kv8"] & ~o["q8"]) if not rc29 else np.zeros(n, bool))
            out += _trt_prep(idx, o, v, T, None, np.where(fp8, 1, 2), True)
            wl = np.where((W > 0) & (W < sk), W - 1, -1)
            causal = np.ones(n, bool)
            out.append(_fmha_v2(idx, o, v, causal, wl, fp8))
            if g_.any():
                out[-1].loc[np.isin(out[-1]["row"], idx[g_]), "guessed"] = 1
        else:
            out += _trt_prep(idx, o, v, T, None, full(n, 2), False, rope=False)
            out.append(_fmha_v2(idx, o, v, np.zeros(n, bool), full(n, -1), np.zeros(n, bool)))
        return out
    # ---------------- generation
    L_ = sk
    Lw = np.where((W > 0) & (W < L_), W, L_)
    gate = Hkv * b * np.maximum(1, np.floor(L_ / 128.0)) * 4 >= SMS          # decoderXQARunner.cpp:133-152
    xqa = (g > 1) & (g <= 32) & gate                                          # kernelUtils.cpp:56-62,104-146
    mmha = ~xqa
    if xqa.any():
        m = xqa
        s = _sub(o, m)
        k = int(m.sum())
        mb = _xqa_multiblock(L_[m], b[m], Hkv[m])
        ntiles = ceil_div(Lw[m], 64)
        sub = np.maximum(np.minimum(ntiles, mb), 1)
        q8 = s["kv8"]
        # bf16 KV (HMMA mha.cu) and hd64 (RoPE not fusable) need the generation-mode preprocessing kernel
        pre = (~q8) | (s["d"] == 64)
        if pre.any():
            sp = _sub(s, pre)
            out += _trt_prep(idx[m][pre], sp, v, sp["b"], None, full(int(pre.sum()), 2), True, gen_mode=True)
        BM = np.where(q8, ceil_div(s["g"], 8) * 8, ceil_div(s["g"], 16) * 16)
        f = fa_core(idx[m], b=s["b"], sq=s["sq"], sk=Lw[m], H=s["H"], Hkv=s["Hkv"], d=s["d"], dv=s["d"],
                    causal=full(k, False), wl=full(k, -1), elem_q=full(k, 2), elem_kv=s["ekv"], BM=BM, BN=full(k, 64),
                    pack=full(k, True), splits=sub, name="xqa", d_mma=s["d"], dv_mma=s["d"],
                    occ=np.where(q8, 1.0, 2.0), persistent=False, tc_fp8=q8, out_elem=np.where(q8, 1, 2),
                    dep=np.where(sub > 1, 3.0, 1.0),
                    cite=C_TR.format(v=v, f="kernels/decoderMaskedMultiheadAttention/decoderXQARunner.cpp:133-152,526-544; decoderXQARunnerUtils.h:404-438")
                    + f"; trtllm@v{v}:cpp/kernels/xqa/mha_sm90.cu:64,93-98,801-875,1709-1840; cpp/kernels/xqa/mha.cu:63,76" + c_page)
        # Round 6: bf16 KV runs the HMMA kernel cpp/kernels/xqa/mha.cu (8 warps: 4 GEMM0 x 2 warp-specialised,
        # CTA tile 4 x 64 = 256 tokens, cp.async K/V double-buffered, :63-122). Fixed per-CTA serial path
        # (trtllm@v1.3.0rc20; rc29 adds gemm0ToPostProcBarrier, +1): dependent global round trips = Q load,
        # K page indices -> first K tile (waitGroup<0>, :1763-1881), first V tile (:2091-2287) -> 4;
        # barriers = init :1621, Q barrier :1893-1900 (2), epilogue :2478-2539 (6), plus per 256-token tile
        # the GEMM0->GEMM1 X hand-off and row-max exchange (xBar produced/consumed, ctaRowMaxBwdBarriers,
        # :2060-2067, :2391-2467) -> 3 per tile.
        hm = ~q8
        if hm.any():
            tok = Lw[m] / np.maximum(sub, 1)
            ch = 9.0 + (1.0 if rc29 else 0.0) + 3.0 * np.ceil(np.maximum(tok, 1) / 256.0)
            f["u_gdep"] = f["u_gdep"] + np.where(hm, 4.0, 0.0)
            f["u_chain"] = f["u_chain"] + np.where(hm, ch, 0.0)
            f["cite"] = np.where(hm, f["cite"] + "; xqa/mha.cu per-CTA chain (Round 6)", f["cite"])
        # in-kernel multi-block merge: last CTA re-reads the partials
        f["hbm_bytes"] = f["hbm_bytes"] + np.where(sub > 1, sub * s["b"] * s["H"] * (s["d"] * 4 + 8), 0)
        f["l2_bytes"] = np.maximum(f["l2_bytes"], f["hbm_bytes"])
        out.append(f)
    if mmha.any():
        m = mmha
        s = _sub(o, m)
        BH = s["b"] * s["H"]
        tpv = s["d"] * 2 // 16
        blk = 256
        max_tile = ceil_div(SMS, BH)
        lim = ceil_div(L_[m] + 1, ceil_div(blk, tpv) * 8)
        tiles = np.where(BH < SMS, np.maximum(np.minimum.reduce([ceil_div(SMS * (2048 // blk), BH), lim, max_tile]), 1), 1)
        Lm = Lw[m]
        # one CTA per (Q head, batch, seq tile): CUDA-core dot products, K/V re-read per Q head (L2), fused
        # RoPE + KV append + multi-block merge (decoderMaskedMultiheadAttentionTemplate.h:2587-2750)
        units = (BH * tiles).astype(float)
        per_unit_tok = Lm / tiles
        cc = per_unit_tok * (4.0 * s["d"] + 8.0 + np.where(s["kv8"], 2.0 * s["d"], 0.0)) + 6.0 * s["d"]
        hbm = s["b"] * s["Hkv"] * Lm * 2 * s["d"] * s["ekv"] + BH * s["d"] * (2 + 2) \
            + np.where(tiles > 1, BH * tiles * (s["d"] * 4 + 8) * 2, 0)
        l2 = np.maximum(hbm, BH * Lm * 2 * s["d"] * s["ekv"])
        # Round 6: the per-CTA serial path of masked_multihead_attention_kernel (trtllm@v1.3.0rc20
        # cpp/tensorrt_llm/kernels/decoderMaskedMultiheadAttention/decoderMaskedMultiheadAttentionTemplate.h,
        # kernel :1309; rc29 same structure). Each CTA owns one (batch, Q head, seq tile) and walks a fixed
        # sequence of block-wide phases whatever the step count:
        #   barriers: RoPE smem transpose :1720/:1758, :1896, :2180, :2338, :2411            -> 6
        #   block_sum (QK of the new token :1829, softmax sum :2261): warp tree 5 + barrier + warp-of-warps
        #     tree log2(8 warps) (:1005-1040)                                                  -> 2 x 9
        #   qk_max: in-warp xor tree (:2151-2165, 4) + cross-warp tree (:2215-2223, 3)          -> 7
        #   output reduction over the V groups (:2490-2534): 2 barriers per halving, groups =
        #     256 threads / (Dh / V_VEC), V_VEC = 16 B / elem                                 -> 2 log2(groups)
        #   dependent global round trips: qkv load, K page pointer + K, V page pointer + V    -> 5
        vvec = 16 // np.where(s["kv8"], 1, 2)
        groups = np.maximum(blk // np.maximum(s["d"] // vvec, 1), 1)
        chain = 6.0 + 18.0 + 7.0 + 2.0 * np.log2(groups)
        out.append(L(idx[m], name="mmha", grid=units, occ=float(2048 // blk), units=units, u_cc=cc,
                     u_chain=chain, u_gdep=5.0,
                     u_sfu=per_unit_tok, hbm_bytes=hbm, l2_bytes=l2, dep=np.where(tiles > 1, 4.0, 2.0), guessed=1,
                     cite=C_TR.format(v=v, f="common/attentionOp.cpp:1011-1018,2632; kernels/decoderMaskedMultiheadAttention/decoderMaskedMultiheadAttentionLaunch.h:100-149,255-345 (block tuning 512/1024 ignored)")))
    return out


# --------------------------------------------------------------------------- dispatch
DISPATCH = {
    "vllm_flash_attn_fa3": lower_vllm_fa3,
    "vllm_vit_flash_attn_fa3": lower_vllm_fa3,
    "fa3": lower_sglang_fa3,
    "flash_attention_v3": lower_sglang_fa3,
    "triton": lower_sglang_triton,
    "vllm_triton_attn": lower_vllm_triton,
    "vllm_flash_attn_fa4": lower_vllm_fa4,
    "torch_flow": lower_trtllm,
}


def _lower(df, phase):
    df = df.reset_index(drop=True)
    parts = []
    for (coll, ks), grp in df.groupby(["collection", "kernel_source"], sort=False):
        idx = grp.index.to_numpy()
        fn = DISPATCH[ks]
        parts += fn(df, idx, phase, coll)
    return pd.concat(parts, ignore_index=True)


def lower_context(df):
    return _lower(df, "ctx")


def lower_generation(df):
    return _lower(df, "gen")


def lower_encoder(df):
    return _lower(df, "enc")


TABLES = {
    ("attention", "context_attention"): lower_context,
    ("attention", "generation_attention"): lower_generation,
    ("encoder_attention", "encoder_attention"): lower_encoder,
}
