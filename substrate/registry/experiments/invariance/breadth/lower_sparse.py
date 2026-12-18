"""Breadth lowering, group "sparse": DSA (DeepSeek-V3.2 / GLM-5 indexer + sparse FlashMLA),
DeepSeek-V4 CSA/HCA compressed sparse attention, MiniMax-M3 MSA (Triton block-sparse).

See LOWER_sparse.md for the per-(table, kernel_source) kernel lists, citations and guesses.
Coverage first: every structural default is marked guessed=1. No fitting here.

Ref shorthands used in `cite`:
  AIC      aisimulate collector @ common.AISIM_SHA (python/aisimulate/collector/...)
  FMLA     deepseek-ai/FlashMLA@15f13e5030374295491c5ce31b02d7e63a7772c6 (last commit with csrc/sm90)
  DGSGL    sgl-project/DeepGEMM@v0.1.3 (sglang 0.5.14 pin) / v0.2.0 (sglang 0.5.21)
  SGL      sgl-project/sglang@v0.5.x (tag of the collection)
"""
from __future__ import annotations

import json
import os
import sys

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))
sys.path.insert(0, HERE)
import launch  # noqa: E402

SMS = 132
_SCRATCH = os.path.join(os.environ.get("BLIS_INV_CACHE", os.path.expanduser("~/.cache/blis-invariance")), "aisim-src") + "/repo/python/aisimulate/src/aisimulate_core/model_configs"
_CFG_DIR = os.environ.get("AISIM_MODEL_CONFIGS", _SCRATCH)
if not os.path.isdir(_CFG_DIR) and os.environ.get("AISIMULATE_DATA"):
    _CFG_DIR = os.path.join(os.path.dirname(os.path.dirname(os.environ["AISIMULATE_DATA"])), "model_configs")

FMLA = "deepseek-ai/FlashMLA@15f13e50"
DG = "sgl-project/DeepGEMM@v0.1.3"


# ------------------------------------------------------------------ model configs
_CFG_CACHE: dict = {}


def cfg(model: str) -> dict:
    """HF config of a model id as AIC stores it (model_configs/<org>--<name>_config.json)."""
    if model not in _CFG_CACHE:
        name = model.replace("/", "--")
        p = os.path.join(_CFG_DIR, f"{name}_config.json")
        if not os.path.exists(p):  # -FP8 checkpoints share the bf16 geometry
            p = os.path.join(_CFG_DIR, f"{name.replace('-FP8', '')}_config.json")
        with open(p) as f:
            c = json.load(f)
        if "text_config" in c:
            c = {**c, **c["text_config"]}
        _CFG_CACHE[model] = c
    return _CFG_CACHE[model]


def col(df, name, default):
    return df[name].to_numpy() if name in df.columns else np.full(len(df), default)


def cdiv(a, b):
    return np.ceil(np.asarray(a, float) / b)


# ------------------------------------------------------------------ generic launch builders
def gemm(row, M, N, K, fp8, graph, name, cite, batch=1.0, guessed=1, a_reuse_l2=True):
    """Coarse tensor-core GEMM [M,K]x[K,N] (x batch). Tile 64x128 when M<=64 else 128x128
    (wgmma M granularity 64). fp8: DeepGEMM-like persistent, no split-K. bf16: cuBLAS-like,
    split-K to fill SMs when tiles < SMs and K is long (guessed). Returns a list of frames."""
    row = np.asarray(row)
    n = len(row)
    M = np.broadcast_to(np.asarray(M, float), (n,)).astype(float)
    N = np.broadcast_to(np.asarray(N, float), (n,)).astype(float)
    K = np.broadcast_to(np.asarray(K, float), (n,)).astype(float)
    B = np.broadcast_to(np.asarray(batch, float), (n,)).astype(float)
    fp8 = np.broadcast_to(np.asarray(fp8, bool), (n,))
    graph = np.broadcast_to(np.asarray(graph), (n,))
    bm = np.where(M <= 64, 64.0, 128.0)
    bn = 128.0
    tiles = B * cdiv(M, bm) * cdiv(N, bn)
    split = np.where(fp8, 1.0, np.clip(np.floor(SMS / tiles), 1, np.maximum(np.floor(K / 512), 1)))
    units = tiles * split
    fl = 2 * bm * bn * K / split
    eb = np.where(fp8, 1.0, 2.0)
    hbm = B * (M * K * eb + N * K * eb + M * N * 2) + np.where(fp8, B * N * K / 128 / 128 * 4 + M * K / 128 * 4, 0)
    l2 = units * (bm + bn) * (K / split) * eb + B * M * N * 2
    out = [launch.frame(row, name=name, grid=np.where(fp8, np.minimum(units, SMS), units), occ=1.0,
                        persistent=fp8.astype(int), units=units,
                        u_tc_bf16=np.where(fp8, 0, fl), u_tc_fp8=np.where(fp8, fl, 0),
                        u_cc=np.where(fp8, 2 * bm * bn * K / 128, 0),  # fp8 block-scale promotion FMAs
                        hbm_bytes=hbm, l2_bytes=np.maximum(l2, hbm), graph=graph, guessed=guessed, cite=cite)]
    sk = split > 1
    if sk.any():
        out.append(launch.frame(row[sk], name=name + "_splitk_reduce", grid=cdiv(B[sk] * M[sk] * N[sk], 4096), occ=8,
                                hbm_bytes=B[sk] * M[sk] * N[sk] * (4 * split[sk] + 2),
                                u_cc=4096 * split[sk], graph=graph[sk], guessed=1, cite=cite + " (split-K reduce, guessed)"))
    return out


def ew(row, nbytes, name, graph, cite, ops_per_elem=4.0, elem_bytes=2.0, sfu_per_elem=0.0, guessed=1):
    """Memory-bound elementwise / norm / rope / quant / cache-store launch."""
    row = np.asarray(row)
    nb = np.maximum(np.broadcast_to(np.asarray(nbytes, float), (len(row),)), 1.0)
    elems = nb / elem_bytes
    grid = np.maximum(cdiv(elems, 2048), 1)  # 256 threads x 8 elems per CTA
    return [launch.frame(row, name=name, grid=grid, occ=8.0, u_cc=2048 * ops_per_elem, u_sfu=2048 * sfu_per_elem,
                         hbm_bytes=nb, graph=graph, guessed=guessed, cite=cite)]


def fmla_sparse_prefill(row, T, Hq, topk, dqk, graph, cite, valid_k=None, guessed=0, kv_unique_tok=None):
    """FlashMLA SM90 sparse prefill (flash_mla_sparse_fwd, bf16 KV).
    FMLA:csrc/sm90/prefill/sparse/config.h B_H=64, B_TOPK=64, 384 threads, launch_bounds(...,1);
    phase1.cuh:46-47 grid = s_q * h_q/64; loop over topk/64 blocks (phase1.cuh:81). Invalid (-1)
    indices are still iterated (masked), so work is the padded topk unless topk_length is given."""
    row = np.asarray(row)
    Hp = np.maximum(cdiv(Hq, 64), 1) * 64
    k = np.broadcast_to(np.asarray(topk, float), (len(row),))
    vk = k if valid_k is None else np.broadcast_to(np.asarray(valid_k, float), (len(row),))
    grid = np.asarray(T, float) * Hp / 64
    fl = 2 * 64 * k * (dqk + 512)
    gath = np.asarray(T, float) * (Hp / 64) * vk * dqk * 2
    ut = np.asarray(T, float) * vk if kv_unique_tok is None else np.asarray(kv_unique_tok, float)
    uniq = np.minimum(gath, ut * dqk * 2)
    hbm = uniq + np.asarray(T, float) * Hp * (dqk * 2 + 512 * 2 + 8)
    return [launch.frame(row, name="flash_mla_sparse_fwd", grid=grid, occ=1.0, u_tc_bf16=fl,
                         u_sfu=64 * k, u_cc=64 * k * 4, hbm_bytes=hbm, l2_bytes=np.maximum(gath, hbm) + hbm,
                         graph=graph, guessed=guessed, cite=cite)]


def fmla_sparse_decode(row, b, s_q, Hq, topk_total, dqk, bytes_per_tok, graph, cite, guessed=0, kv_unique_tok=None):
    """FlashMLA SM90 sparse fp8 decode (flash_mla_with_kvcache with indices) + combine.
    FMLA:csrc/sm90/decode/sparse_fp8/config.h BLOCK_M=64 heads, TOPK_BLOCK_SIZE=64, 384 thr, 1 CTA/SM;
    splitkv_mla.cuh:770 grid (h_q/64, s_q, num_sm_parts); api/sparse_decode.h:62
    num_sm_parts = max(num_sms / s_q / (h_q/64), 1): persistent over (batch, topk-block) work.
    Combine: FMLA csrc/smxx/decode/combine (one CTA per (b, s_q), guessed)."""
    row = np.asarray(row)
    n = len(row)
    b = np.broadcast_to(np.asarray(b, float), (n,))
    s_q = np.broadcast_to(np.asarray(s_q, float), (n,))
    Hp = np.where(np.asarray(Hq, float) > 64, 128.0, 64.0)
    kt = np.broadcast_to(np.asarray(topk_total, float), (n,))
    nblk = np.maximum(cdiv(kt, 64), 1)
    units = b * s_q * (Hp / 64) * nblk
    parts = np.maximum(np.floor(SMS / s_q / (Hp / 64)), 1)
    grid = (Hp / 64) * s_q * parts
    fl = 2 * 64 * 64 * (dqk + 512)
    gath = units * 64 * bytes_per_tok
    uk = gath / (Hp / 64) if kv_unique_tok is None else np.asarray(kv_unique_tok, float) * bytes_per_tok
    hbm = np.minimum(gath, uk) + b * s_q * Hp * (dqk * 2 + 512 * 2)
    split = np.minimum(parts, nblk * b * s_q) > b * s_q  # some request split across parts
    out = [launch.frame(row, name="flash_mla_sparse_decode", grid=np.minimum(grid, units), occ=1.0, persistent=1,
                        units=units, u_tc_bf16=fl, u_cc=64 * 64 * 6, u_sfu=64 * 64,
                        hbm_bytes=hbm, l2_bytes=np.maximum(gath, hbm), graph=graph, guessed=guessed, cite=cite)]
    out.append(launch.frame(row, name="flash_mla_combine", grid=b * s_q, occ=4.0,
                            hbm_bytes=b * s_q * Hp * 512 * 4 * np.minimum(parts, nblk) * split + b * s_q * Hp * 512 * 2,
                            u_cc=Hp * 512 * 2, dep=1.0, graph=graph, guessed=1, cite=FMLA + ":csrc/smxx/decode/combine (grid guessed)"))
    return out


def mqa_logits_ragged(row, Mq, nh, hd, pairs, out_elems, graph, cite, guessed=1, kv_unique_tok=None):
    """DeepGEMM sm90_fp8_mqa_logits (non-paged): block_qh=128 -> block_q=128/nh query tokens per
    block, block_kv=256, 512 math threads (DG:csrc/jit_kernels/impls/smxx_fp8_mqa_logits.hpp:93-98);
    persistent grid = num_sms (guessed). pairs = sum over queries of the kv range scanned.
    A q-block streams its kv range once (shared by its block_q queries). FLOPs: fp8 2*nh*hd per
    (q,k) pair, + nh relu*weight FMAs per pair on CUDA cores."""
    row = np.asarray(row)
    pairs = np.asarray(pairs, float)
    Mq = np.maximum(np.asarray(Mq, float), 1)
    bq = 128.0 / nh
    units = np.maximum(cdiv(Mq, bq), 1)
    rq = pairs / Mq                      # mean kv range per query
    tc = 2 * nh * hd * rq * bq
    cc = 2 * nh * rq * bq * 2
    kv_reads = units * rq * (hd + 4)
    uk = kv_reads if kv_unique_tok is None else np.minimum(kv_reads, np.asarray(kv_unique_tok, float) * (hd + 4))
    hbm = Mq * nh * (hd + 1 + 4) + np.asarray(out_elems, float) * 4 + uk
    return [launch.frame(row, name="fp8_mqa_logits", grid=np.minimum(units, SMS), occ=1.0, persistent=1, units=units,
                         u_tc_fp8=tc, u_cc=cc, hbm_bytes=hbm, l2_bytes=np.maximum(kv_reads + hbm - uk, hbm),
                         graph=graph, guessed=guessed, cite=cite)]


def mqa_logits_paged(row, b, next_n, nh, hd, ctx_len, kv_unique_tok, graph, cite, guessed=1):
    """DeepGEMM sm90_fp8_paged_mqa_logits: persistent over num_sms, work split into
    split_kv = block_kv*4 = 256-token chunks per (batch row) via get_paged_mqa_logits_metadata
    (DG:csrc/jit_kernels/impls/smxx_fp8_paged_mqa_logits.hpp:57-62,177-181). The schedule-metadata
    kernel runs outside the timed call in the kernel-level benches and is omitted (guessed for modules)."""
    row = np.asarray(row)
    b = np.asarray(b, float)
    ctx = np.asarray(ctx_len, float)
    chunks = np.maximum(cdiv(ctx, 256), 1)
    units = b * chunks
    tc = 2 * nh * hd * 256 * next_n
    cc = 2 * nh * 256 * next_n * 2
    l2 = units * 256 * (hd + 4) + b * next_n * nh * (hd + 4)
    hbm = np.minimum(l2, np.asarray(kv_unique_tok, float) * (hd + 4)) + b * next_n * ctx * 4 + b * next_n * nh * (hd + 4)
    main = launch.frame(row, name="fp8_paged_mqa_logits", grid=np.minimum(units, SMS), occ=1.0, persistent=1, units=units,
                        u_tc_fp8=tc, u_cc=cc, hbm_bytes=hbm + b * next_n * ctx * 0, l2_bytes=np.maximum(l2, hbm),
                        graph=graph, guessed=guessed, cite=cite)
    return [main]


def topk_radix(row, rows, L, topk, graph, cite, flat=False, guessed=1, name="topk"):
    """sgl-kernel radix top-k: one 1024-thread CTA per score row (topk.cu:24,94-98: RADIX=256,
    8-bit histogram passes). First pass reads the row from global; refinement passes run on the
    smem candidate buffer unless the candidates overflow it (all-tie 'flat' rows), in which case
    each of up to 4 refinement passes re-reads the row (guessed)."""
    row = np.asarray(row)
    rows = np.maximum(np.asarray(rows, float), 1)
    L = np.maximum(np.asarray(L, float), 1)
    passes = np.where(np.broadcast_to(np.asarray(flat), rows.shape), 5.0, 1.0)
    per_row_cc = L * 6 * passes  # total FP32-pipe ops of the CTA (histogram, compare, scatter)
    # all-tie rows: every element's histogram atomicAdd hits the same smem bin -> a warp's 32
    # atomics serialise (topk_v1.cuh:110-112,154,220); charged as 32 issue slots per element per pass
    per_row_cc = per_row_cc + np.where(np.broadcast_to(np.asarray(flat), rows.shape), L * 32 * passes, 0.0)
    hbm = rows * L * 4 + rows * topk * 4 * 2
    return [launch.frame(row, name=name, grid=rows, occ=2.0, u_cc=per_row_cc, hbm_bytes=hbm,
                         l2_bytes=hbm + rows * L * 4 * (passes - 1), dep=passes + 1, graph=graph, guessed=guessed, cite=cite)]


def cat(parts):
    parts = [p for p in parts if p is not None and len(p)]
    return pd.concat(parts, ignore_index=True)


def fa3_dense_causal(row, bs, isl, prefix, H, dqk, dv, graph, cite, guessed=1):
    """FlashAttention-3 varlen causal prefill (dense MHA one-shot path). Tile 128 q-rows x 128 kv
    (hdim<=256 sm90 fwd, guessed), grid = bs * H * ceil(isl/128), 1 CTA/SM. Per-unit kv length
    = prefix + mean causal extent."""
    row = np.asarray(row)
    bs, isl, prefix = (np.asarray(x, float) for x in (bs, isl, prefix))
    mt = cdiv(isl, 128)
    units = bs * H * mt
    kv_avg = prefix + isl / 2 + 64
    fl = 2 * 128 * kv_avg * (dqk + dv)
    kvb = bs * (prefix + isl) * H * (dqk + dv) * 2
    hbm = kvb + bs * isl * H * (dqk + dv) * 2
    l2 = units * kv_avg * (dqk + dv) * 2 + hbm
    return [launch.frame(row, name="fa3_fwd_causal", grid=units, occ=1.0, u_tc_bf16=fl, u_sfu=128 * kv_avg,
                         u_cc=128 * kv_avg * 4, skew=(prefix + isl) / np.maximum(kv_avg, 1), hbm_bytes=hbm,
                         l2_bytes=l2, graph=graph, guessed=guessed, cite=cite)]


# ------------------------------------------------------------------ DSA attention module (V3.2 / GLM-5)
SGL_DSA = "SGL@v0.5.14:python/sglang/srt/layers/attention/dsa/dsa_indexer.py"
SGL_MLA = "SGL@v0.5.14:python/sglang/srt/models/deepseek_v2.py (forward_absorb / MHA one-shot)"


def _lin(row, M, N, K, gt, graph, name, cite):
    """Linear in the module's gemm_type: bf16 cuBLAS, fp8 per-tensor (cutlass scaled_mm) or
    fp8_block (DeepGEMM) -- the fp8 paths add a per-token(-group) activation quant launch."""
    fp8 = gt != "bfloat16"
    parts = gemm(row, M, N, K, fp8, graph, name, cite)
    if fp8.any():
        r = np.asarray(row)[fp8]
        Mq = np.broadcast_to(np.asarray(M, float), (len(row),))[fp8]
        Kq = np.broadcast_to(np.asarray(K, float), (len(row),))[fp8]
        parts += ew(r, Mq * Kq * 3 + Mq * Kq / 128 * 4, name + "_act_quant", np.broadcast_to(np.asarray(graph), (len(row),))[fp8],
                    cite + " (activation quant)", ops_per_elem=4)
    return parts


def dsa_module(df, phase):
    """Whole DSA attention layer forward (projections + indexer + sparse attention + o_proj)."""
    n = len(df)
    r = np.arange(n)
    fw = df["fw"].to_numpy()
    ks = df["kernel_source"].astype(str).to_numpy()
    op = df["op_name"].astype(str).to_numpy()
    gt = df["gemm_type"].astype(str).to_numpy()
    kvd = df["kv_cache_dtype"].astype(str).to_numpy()
    H = df["num_heads"].to_numpy(float)
    bs = df["batch_size"].to_numpy(float)
    isl = df["isl"].to_numpy(float) if phase == "context" else np.ones(n)
    step = df["step"].to_numpy(float)
    prefix = step if phase == "context" else np.where(fw == "sglang", step - 1, step)
    T = bs * isl
    kvlen = prefix + isl
    # timing protocol: sglang context eager (collect_mla_module.py:1551-1558), everything else graph
    graph = np.where((fw == "sglang") & (phase == "context"), 0, 1)
    parts = []
    models = df["model"].astype(str).to_numpy()
    for m in np.unique(models):
        sel = models == m
        c = cfg(m)
        hid, ql, kl, rope = c["hidden_size"], c["q_lora_rank"], c["kv_lora_rank"], c["qk_rope_head_dim"]
        nope, vd = c["qk_nope_head_dim"], c["v_head_dim"]
        ih, idd, topk = c["index_n_heads"], c["index_head_dim"], c["index_topk"]
        rs, Hs, Ts, gs, g = r[sel], H[sel], T[sel], gt[sel], graph[sel]
        bss, isls, pre, kvl = bs[sel], isl[sel], prefix[sel], kvlen[sel]
        kss, ops, kv8, fws = ks[sel], op[sel], kvd[sel] == "fp8", fw[sel]
        dense = np.char.find(kss.astype(str), "dense_mha") >= 0
        skip = np.char.find(ops.astype(str), "skip_indexer") >= 0
        cite = f"{SGL_MLA}; AIC collector/{{sglang,vllm,trtllm}}/collect_mla_module.py"
        # 1. fused q_a + kv_a projection, norms
        parts += _lin(rs, Ts, ql + kl + rope, hid, gs, g, "fused_qkv_a_proj", cite)
        parts += ew(rs, Ts * (ql + kl) * 2 * 2, "q_a_kv_a_rmsnorm", g, cite)
        parts += _lin(rs, Ts, Hs * (nope + rope), ql, gs, g, "q_b_proj", cite)
        # 2. indexer (full unless skip; k-only on dense one-shot)
        full_idx = ~skip & ~dense
        k_only = ~skip & dense
        anyidx = full_idx | k_only
        if anyidx.any():
            a = anyidx
            ci = SGL_DSA + ":470-580 (_get_q_k_bf16: wq_b, wk, k_norm, rope, hadamard), :1259 (_store_index_k_cache)"
            parts += _lin(rs[a], Ts[a], idd, hid, gs[a], g[a], "idx_wk", ci)
            parts += ew(rs[a], Ts[a] * idd * 2 * 3, "idx_k_norm_rope_hadamard", g[a], ci, ops_per_elem=8)
            parts += ew(rs[a], Ts[a] * idd * 2 + Ts[a] * (idd + 4), "idx_k_quant_store", g[a], ci)
        if full_idx.any():
            f = full_idx
            ci = SGL_DSA + ":470-560, :590-740 (_get_topk_paged), :794-975 (_get_topk_ragged)"
            parts += _lin(rs[f], Ts[f], ih * idd, ql, gs[f], g[f], "idx_wq_b", ci)
            parts += gemm(rs[f], Ts[f], ih, hid, False, g[f], "idx_weights_proj", ci)
            parts += ew(rs[f], Ts[f] * ih * idd * 2 * 2, "idx_q_rope_hadamard", g[f], ci, ops_per_elem=8)
            parts += ew(rs[f], Ts[f] * ih * (idd * 3 + 8), "idx_q_quant_gate", g[f], ci)
            if phase == "context":
                pairs = bss[f] * (isls[f] * pre[f] + isls[f] * (isls[f] + 1) / 2)
                parts += mqa_logits_ragged(rs[f], Ts[f], ih, idd, pairs, pairs, g[f], DG + ":smxx_fp8_mqa_logits.hpp:93-98; " + ci,
                                            kv_unique_tok=bss[f] * kvl[f])
                L = pre[f] + (isls[f] + 1) / 2
            else:
                parts += mqa_logits_paged(rs[f], bss[f], 1, ih, idd, kvl[f], bss[f] * kvl[f], g[f], DG + ":smxx_fp8_paged_mqa_logits.hpp; " + ci)
                L = kvl[f]
            parts += topk_radix(rs[f], Ts[f], L, topk, g[f], "SGL@v0.5.14:sgl-kernel/csrc/elementwise/topk.cu:24,94-98 (fast_topk_transform_fused)")
        # 3. absorbed q_nope (W_UK) bmm, rope, kv-cache store
        sp = ~dense
        if sp.any():
            parts += gemm(rs[sp], Ts[sp], kl, nope, False, g[sp], "w_uk_bmm", cite, batch=Hs[sp])
        parts += ew(rs, Ts * (Hs * rope * 2 * 2 + (kl + rope) * 2 * 2), "rope_kv_cache_store", g, cite, ops_per_elem=6)
        # 4. attention core
        valid = np.minimum(topk, kvl)
        isprefill_kernel = sp & ((np.char.find(kss.astype(str), "flashmla_sparse") >= 0) |
                                 ((kss == "FLASHMLA_SPARSE") & ((phase == "context") | ~kv8)) |
                                 ((fws == "trtllm") & ((phase == "context") | ~kv8)))
        kvkern = sp & ~isprefill_kernel & ((np.char.find(kss.astype(str), "flashmla_kv") >= 0) | (kss == "FLASHMLA_SPARSE") | (fws == "trtllm"))
        fa3sp = sp & ~isprefill_kernel & ~kvkern
        if isprefill_kernel.any():
            p = isprefill_kernel
            # fp8 KV feeding the bf16 sparse prefill kernel: gather+dequant to a bf16 workspace first
            dq = p & kv8
            if dq.any():
                parts += ew(rs[dq], bss[dq] * kvl[dq] * (656 + (kl + rope) * 2), "kv_dequant_bf16", g[dq],
                            "SGL@v0.5.14:python/sglang/srt/layers/attention/dsa/dequant_k_cache.py (guessed for vLLM/TRT-LLM)")
            parts += fmla_sparse_prefill(rs[p], Ts[p], Hs[p], topk, kl + rope, g[p],
                                         FMLA + ":csrc/sm90/prefill/sparse/{config.h:23-27,phase1.cuh:46-47,81}",
                                         valid_k=valid[p], guessed=1, kv_unique_tok=bss[p] * kvl[p])
        if kvkern.any():
            k_ = kvkern
            parts += fmla_sparse_decode(rs[k_], Ts[k_], 1, Hs[k_], topk, kl + rope, np.where(kv8[k_], 656, 1152), g[k_],
                                        FMLA + ":csrc/sm90/decode/sparse_fp8/{config.h:20-34,splitkv_mla.cuh:770}; api/sparse_decode.h:62",
                                        guessed=1, kv_unique_tok=np.minimum(bss[k_] * kvl[k_], Ts[k_] * valid[k_]))
        if fa3sp.any():
            q = fa3sp
            parts += fmla_sparse_decode(rs[q], Ts[q], 1, Hs[q], valid[q], kl + rope, np.where(kv8[q], 656, 1152), g[q],
                                        "FA3 sparse (page_size=1 topk page table) -- structure borrowed from FlashMLA decode, guessed",
                                        guessed=1, kv_unique_tok=np.minimum(bss[q] * kvl[q], Ts[q] * valid[q]))
        if sp.any():
            parts += gemm(rs[sp], Ts[sp], vd, kl, False, g[sp], "w_uv_bmm", cite, batch=Hs[sp])
        if dense.any():
            d = dense
            ntok = bss[d] * kvl[d]
            parts += _lin(rs[d], ntok, Hs[d] * (nope + vd), kl, gs[d], g[d], "kv_b_proj_all_tokens", cite)
            parts += ew(rs[d], ntok * Hs[d] * (nope + rope) * 2 * 2, "k_concat_rope", g[d], cite)
            parts += fa3_dense_causal(rs[d], bss[d], isls[d], pre[d], Hs[d], nope + rope, vd, g[d],
                                      "flash-attention hopper varlen fwd (sglang fa3 backend), tile guessed")
        # 5. output projection
        parts += _lin(rs, Ts, hid, Hs * vd, gs, g, "o_proj", cite)
    return cat(parts)


def dsa_context(df):
    return dsa_module(df, "context")


def dsa_generation(df):
    return dsa_module(df, "generation")


# ------------------------------------------------------------------ kernel-level tables (sglang 'kernel-level', vLLM)
AIC_GLM5 = "AIC collector/sglang/glm5_dsa_sparse_modules.py"
AIC_DSV4K = "AIC collector/sglang/deepseekv4_sparse_modules.py"


def glm5_mqa(df):
    """deep_gemm.fp8_mqa_logits, ragged: M=bs*isl rows, per-token causal kv [r*seg, r*seg+past+p+1)
    (glm5_dsa_sparse_modules.py:199-260). CUDA graph x4 replay (deepseekv4_sparse_modules.py:283-330)."""
    r = np.arange(len(df))
    bs, isl, pre = (df[c].to_numpy(float) for c in ("batch_size", "isl", "step"))
    pairs = bs * (isl * pre + isl * (isl + 1) / 2)
    return cat(mqa_logits_ragged(r, bs * isl, 32, 128, pairs, pairs, 1,
                                 DG + ":csrc/jit_kernels/impls/smxx_fp8_mqa_logits.hpp:93-98; " + AIC_GLM5 + ":199-260",
                                 kv_unique_tok=bs * (pre + isl)))


def glm5_topk(df):
    """sgl_kernel.fast_topk_transform_fused (SGLANG_DSA_FUSE_TOPK default): one CTA per query row,
    row length = causal kv length (glm5_dsa_sparse_modules.py:300-470). flat = all-zero scores."""
    r = np.arange(len(df))
    bs, isl, pre = (df[c].to_numpy(float) for c in ("batch_size", "isl", "step"))
    flat = df["score_mode"].astype(str).to_numpy() == "flat"
    L = pre + (isl + 1) / 2
    return cat(topk_radix(r, bs * isl, L, 2048, 1, "SGL@v0.5.14:sgl-kernel/csrc/elementwise/topk.cu:24,94-98,254-350; "
                          + AIC_GLM5 + ":300-470", flat=flat, name="fast_topk_transform_fused"))


def glm5_dsa_attn(df):
    """flash_mla_sparse_fwd: q [M,64,576] bf16, kv bf16 [bs*seg,1,576], indices [M,1,2048] padded -1,
    no topk_length -> kernel iterates all 2048 (glm5_dsa_sparse_modules.py:475-505)."""
    r = np.arange(len(df))
    bs, isl, pre = (df[c].to_numpy(float) for c in ("batch_size", "isl", "step"))
    valid = np.minimum(2048, pre + isl)
    return cat(fmla_sparse_prefill(r, bs * isl, 64, 2048, 576, 1,
                                   FMLA + ":csrc/sm90/prefill/sparse/{config.h:23-27,phase1.cuh:46-47,81}; " + AIC_GLM5 + ":475-505",
                                   valid_k=valid, guessed=0, kv_unique_tok=bs * valid))


def dsv4_paged_mqa(df):
    """fp8 paged MQA logits, b=M=bs*isl rows, next_n=1, 64 idx heads x 128, ctx_c4 = causal//4,
    KV shared across rows (one physical copy). sglang: per-request causal (deepseekv4_sparse_modules.py:428-487);
    vLLM: causal over the packed M rows (collector/vllm/collect_dsv4_attn.py:599-660)."""
    r = np.arange(len(df))
    bs, isl, pre = (df[c].to_numpy(float) for c in ("batch_size", "isl", "step"))
    M = bs * isl
    vl = df["fw"].to_numpy() == "vllm"
    ctx = np.where(vl, (pre + (M + 1) / 2) / 4, (pre + (isl + 1) / 2) / 4)
    ctx = np.maximum(ctx, 1)
    uniq = np.maximum(np.where(vl, (pre + M) / 4, (pre + isl) / 4), 1)
    return cat(mqa_logits_paged(r, M, 1, 64, 128, ctx, uniq, 1,
                                DG + ":csrc/jit_kernels/impls/smxx_fp8_paged_mqa_logits.hpp:57-62,177-181; " + AIC_DSV4K + ":428-487"))


def dsv4_topk_calib(df):
    """sglang.jit_kernel.dsv4.topk topk_transform_512 (v1, context) / _v2 (decode, planned):
    rows = bs*isl, row length = causal//4, topk = index_topk (512 Flash / 1024 Pro)
    (deepseekv4_sparse_modules.py:1094-1215). Rows with c4 <= topk are 0 and dropped by load."""
    r = np.arange(len(df))
    bs, isl, pre = (df[c].to_numpy(float) for c in ("batch_size", "isl", "step"))
    sm = df["score_mode"].astype(str).to_numpy()
    flat = np.char.find(sm.astype(str), "flat") >= 0
    topk = np.where(df["model"].astype(str).str.contains("Pro").to_numpy(), 1024, 512)
    L = np.maximum((pre + (isl + 1) / 2) / 4, 1)
    return cat(topk_radix(r, bs * isl, L, topk, 1, "SGL@v0.5.14:python/sglang/jit_kernel/dsv4/topk (structure as sgl-kernel radix topk, guessed); "
                          + AIC_DSV4K + ":1094-1215", flat=flat, name="topk_transform_512"))


TABLES = {
    ("sparse_attention", "dsa_context_module"): dsa_context,
    ("sparse_attention", "dsa_generation_module"): dsa_generation,
    ("sparse_attention", "glm5_mqa_logits_module"): glm5_mqa,
    ("sparse_attention", "glm5_topk_module"): glm5_topk,
    ("sparse_attention", "glm5_dsa_attn_module"): glm5_dsa_attn,
    ("sparse_attention", "dsv4_paged_mqa_logits_module"): dsv4_paged_mqa,
    ("sparse_attention", "dsv4_csa_topk_calib"): dsv4_topk_calib,
}


# ------------------------------------------------------------------ dsv41 (dev collection only)
# common.load skips dev-* collections, and dsv41 has only sglang/dev-1aa0e962..., so this table is
# NOT registered in TABLES (the runner would fail on an empty load). DEV_TABLES + load_dev() let
# it be lowered and checked directly. Timing: eager, used_cuda_graph=False in every row.
AIC_V41 = "AIC collector/sglang/collect_dsv41_module.py, dsv41_attention_runner.py (eager)"


def load_dev(table="dsv41_module"):
    import glob
    import common  # noqa: E402
    fs = glob.glob(f"{common.DATA}/h200_sxm/dsv41/*/*/{table}_perf.parquet")
    df = pd.concat([pd.read_parquet(f).assign(collection="/".join(f.split("/")[-3:-1]), fw=f.split("/")[-3]) for f in fs],
                   ignore_index=True)
    df = df[np.isfinite(df["latency"]) & (df["latency"] > 0)].copy()
    df["t"] = df["latency"] * 1e-3
    return df.reset_index(drop=True)


def dsv41(df):
    parts = []
    comp = df["component"].astype(str).to_numpy()
    geo = [json.loads(g) for g in df["geometry"]]
    bs = df["batch_size"].to_numpy(float)
    x = df["x"].to_numpy(float)
    pre = df["prefix"].to_numpy(float)
    r = np.arange(len(df))
    g0 = 0
    li = np.flatnonzero(comp == "linear")
    if len(li):
        N = np.array([geo[i]["n"] for i in li], float); K = np.array([geo[i]["k"] for i in li], float)
        parts += _lin(li, x[li] * bs[li], N, K, np.full(len(li), "fp8_block"), g0, "fp8_block_linear", AIC_V41 + " (Fp8LinearMethod -> DeepGEMM, guessed)")
    ei = np.flatnonzero(comp == "engram")
    if len(ei):
        hc = np.array([geo[i]["hash_columns"] for i in ei], float); hd = np.array([geo[i]["head_dim"] for i in ei], float)
        hid = np.array([geo[i]["hidden_size"] for i in ei], float); T = x[ei] * bs[ei]
        c = AIC_V41 + " (Engram.apply_gate + EngramEmbedding._owned_rows + ReplicatedLinear; structure guessed)"
        parts += ew(ei, T * 8 * 4, "engram_hash", g0, c)
        parts += ew(ei, T * hc * hd * 2 * 2, "engram_embedding_gather", g0, c)
        parts += _lin(ei, T, hid, hc * hd, np.full(len(ei), "fp8_block"), g0, "engram_proj", c)
        parts += ew(ei, T * hid * 2 * 3, "engram_gate", g0, c, sfu_per_elem=1)
    mi = np.flatnonzero(comp == "mhc")
    if len(mi):
        hc = np.array([geo[i]["hc_mult"] for i in mi], float); hid = np.array([geo[i]["hidden_size"] for i in mi], float)
        it = np.array([geo[i]["sinkhorn_iters"] for i in mi], float); T = x[mi] * bs[mi]
        c = AIC_V41 + " (DeepseekV4DecoderLayer._hc_mix_and_combine + hc_post; structure guessed)"
        parts += gemm(mi, T, hc * hc + 2 * hc, hc * hid, False, g0, "hc_mix_proj", c)
        parts += ew(mi, T * hc * hc * 4 * 2, "hc_sinkhorn", g0, c, ops_per_elem=4 * it, sfu_per_elem=it)
        parts += ew(mi, T * hc * hid * 2 * 2 + T * hid * 2, "hc_combine", g0, c)
        parts += ew(mi, T * hc * hid * 2 * 2 + T * hid * 2, "hc_post", g0, c)
    ai = np.flatnonzero(comp == "attention")
    if len(ai):
        G = pd.DataFrame([geo[i] for i in ai])
        H = G["num_heads"].to_numpy(float); hid = G["hidden_size"].to_numpy(float); ql = G["q_lora_rank"].to_numpy(float)
        hd = G["head_dim"].to_numpy(float); og = G["o_groups"].to_numpy(float); ol = G["o_lora_rank"].to_numpy(float)
        cr = G["compress_ratio"].to_numpy(float); win = G["window_size"].to_numpy(float)
        ih = G["index_n_heads"].to_numpy(float); itk = G["index_topk"].to_numpy(float)
        T = x[ai] * bs[ai]; ctx = pre[ai] + x[ai]
        gt = np.full(len(ai), "fp8_block")
        c = AIC_V41 + "; SGL dev:python/sglang/srt/models/deepseek_v4.py MQALayer.forward (structure as DSV4, guessed)"
        parts += _lin(ai, T, ql + hd, hid, gt, g0, "wq_a_wkv", c)
        parts += ew(ai, T * (ql + hd) * 2 * 2, "q_kv_norm", g0, c)
        parts += _lin(ai, T, H * hd, ql, gt, g0, "wq_b", c)
        parts += ew(ai, T * (H * 64 + 64) * 2 * 2 + T * 584, "rope_kv_quant_store", g0, c)
        comp_ = cr > 0
        if comp_.any():
            a = ai[comp_]
            parts += _lin(a, T[comp_], 2 * hd[comp_], hid[comp_], gt[comp_], g0, "compressor_wkv_gate", c)
            parts += ew(a, T[comp_] * hd[comp_] * 2 * 4, "compressor_pool_store", g0, c)
        csa = cr == 4
        if csa.any():
            a = ai[csa]
            parts += _lin(a, T[csa], ih[csa] * 128, ql[csa], gt[csa], g0, "idx_wq_b", c)
            parts += gemm(a, T[csa], ih[csa], hid[csa], False, g0, "idx_weights_proj", c)
            parts += ew(a, T[csa] * ih[csa] * 128 * 3, "idx_q_rope_quant", g0, c)
            ctx4 = np.maximum(ctx[csa] / 4, 1)
            parts += mqa_logits_paged(a, T[csa], 1, ih[csa], 128, ctx4, bs[ai][csa] * ctx4, g0, DG + ":smxx_fp8_paged_mqa_logits.hpp (guessed for V4.1)")
            parts += topk_radix(a, T[csa], ctx4, itk[csa], g0, "SGL jit_kernel/csrc/deepseek_v4/topk_v1.cuh (guessed)")
        ksel = np.where(cr == 4, np.minimum(itk, ctx / 4), np.where(cr > 0, ctx / np.maximum(cr, 1), 0))
        ktot = np.minimum(win, ctx) + ksel
        parts += fmla_sparse_decode(ai, T, 1, H, ktot, 512, 584, g0, FMLA + ":csrc/sm90/decode/sparse_fp8 (MODEL1, sparse decode kernel on SM90)",
                                    guessed=1, kv_unique_tok=bs[ai] * (np.minimum(win, ctx) + ksel))
        parts += gemm(ai, T, ol, H * hd / og, False, g0, "wo_a_grouped", c, batch=og)
        parts += _lin(ai, T, hid, og * ol, gt, g0, "wo_b", c)
    L = cat(parts)
    return L


DEV_TABLES = {("dsv41", "dsv41_module"): dsv41}


# ==== merged part: MSA ============================================================
# MSA part of lower_sparse: MiniMax-M3 block-sparse attention modules (msa_context_module,
# msa_generation_module). Merge into lower_sparse.py; uses its helpers (H.gemm, H.ew, ...).
# 
# Citations (refs in LOWER_sparse.md / part_msa.md):
#   AIC   collector/{sglang,vllm,trtllm}/collect_msa_module.py @ common.AISIM_SHA
#   SGL   sglang@v0.5.16 python/sglang/kernels/ops/attention/minimax_sparse/... (0.5.21: same structure assumed)
#   VLLM  vllm@v0.24.0 vllm/models/minimax_m3/common/ops/{index_topk,sparse_attn}.py
#   TRT   TensorRT-LLM@v1.3.0rc23 tensorrt_llm/_torch/attention_backend/sparse/minimax_m3/triton_backend.py
#         (rc29: tensorrt_llm/_torch/attention/backends/sparse/minimax_m3/triton_backend.py, same body)

# MiniMax-M3 geometry (model_configs/MiniMaxAI--MiniMax-M3_config.json, sparse_attention_config)
M3_HIDDEN = 6144
M3_HD = 128          # head_dim
M3_IDX_D = 128       # sparse_index_dim
M3_BLK = 128         # sparse_block_size
M3_TOPK = 16         # sparse_topk_blocks (init 0, local 1)
M3_GQA = 16          # 64 q heads / 4 kv heads
BUDGET = 512 * 1024 * 1024  # TRT _DEFAULT_SPARSE_CHUNK_BUDGET_BYTES (triton_backend.py:221)

C_SGL = "sglang@v0.5.16:python/sglang/kernels/ops/attention/minimax_sparse"
C_VLLM = "vllm@v0.24.0:vllm/models/minimax_m3/common/ops"
C_TRT = "TensorRT-LLM@v1.3.0rc23:tensorrt_llm/_torch/attention_backend/sparse/minimax_m3/triton_backend.py"
C_AIC = "AIC:collector/{fw}/collect_msa_module.py"


def _pow2floor(x):
    x = np.maximum(np.asarray(x, float), 1)
    return 2.0 ** np.floor(np.log2(x))


def _pow2ceil(x):
    x = np.maximum(np.asarray(x, float), 1)
    return 2.0 ** np.ceil(np.log2(x))


def _geom_msa(df, phase):
    fw = df["fw"].to_numpy()
    Hq = df["num_heads"].to_numpy(float)          # local q heads (AIC: num_heads = native // tp)
    kvh = np.maximum(1.0, np.floor(Hq / M3_GQA))  # AIC sglang:580, trtllm:448, vllm: same ratio
    # index heads: sglang max(1, 4//tp) == kvh; vllm sets sparse_num_index_heads = num_kv_heads (AIC vllm:412);
    # trtllm leaves the 4 index heads replicated (AIC trtllm:430-436).
    nidx = np.where(fw == "trtllm", 4.0, kvh)
    bs = df["batch_size"].to_numpy(float)
    isl = df["isl"].to_numpy(float)
    step = df["step"].to_numpy(float)
    if phase == "context":
        L = step + isl
    else:
        isl = np.ones_like(isl)
        L = step + 1.0
    T = bs * isl
    ekv = np.where(df["kv_cache_dtype"].to_numpy() == "fp8", 1.0, 2.0)
    gfp8 = df["gemm_type"].to_numpy() == "fp8_block"
    return fw, Hq, kvh, nidx, bs, isl, step, L, T, ekv, gfp8


def _graph(df, phase):
    fw = df["fw"].to_numpy()
    ks = df["kernel_source"].to_numpy().astype(str)
    if phase == "context":
        # sglang prefill timed eagerly (AIC sglang:1053 use_cuda_graph=False); vllm/trtllm graph.
        return np.where(fw == "sglang", 0, 1)
    # sglang decode: graph iff bs covered by decode graph; topk_radix rows are exactly the eager ones
    # (graph capture pins max_seqlen_k = max_context_len -> >4096 score blocks -> split; AIC sglang:859-897).
    return np.where((fw == "sglang") & np.char.endswith(ks, "topk_radix"), 0, 1)


def _gemm(r, M, N, K, fp8, graph, name, cite):
    """gemm with a per-row graph flag (gemm's split-K frame needs a scalar graph)."""
    out = []
    for gv in np.unique(graph):
        m = graph == gv
        sel = lambda a: a[m] if np.ndim(a) else a
        out += gemm(r[m], sel(M), sel(N), sel(K), sel(fp8), int(gv), name, cite)
    return out


def _projections(r, T, Hq, kvh, nidx, gfp8, graph, fw, pre):
    """qkv(+index) projection, fused qk-norm+rope(+cache insert), o_proj; pre=True: before attention."""
    out = []
    cite = C_AIC.format(fw="sglang") + "; sglang@v0.5.16:python/sglang/srt/models/minimax_m3.py:523-560 (QKV + index_qkv proj)"
    Nq = (Hq + 2 * kvh) * M3_HD + (nidx + 1) * M3_IDX_D  # q|k|v|index_q|index_k (disable_index_value)
    if pre:
        q8 = gfp8
        if q8.any():
            out += ew(r[q8], T[q8] * M3_HIDDEN * 3, "act_quant_fp8", graph[q8], cite + " (per-token-group fp8 quant)")
        out += _gemm(r, T, Nq, M3_HIDDEN, gfp8, graph, "qkv_index_proj", cite)
        # fused Gemma qk-norm + partial rope (+ kv/index-cache insert in vLLM, nvidia/model.py:210)
        out += ew(r, T * Nq * 2 * 2, "qknorm_rope", graph, "vllm@v0.24.0:vllm/models/minimax_m3/nvidia/model.py:176-230; sglang fused qknorm rope",
                    ops_per_elem=8)
        store = fw != "vllm"
        if store.any():
            out += ew(r[store], T[store] * (2 * kvh[store] * M3_HD + M3_IDX_D) * 2 * 2, "kv_index_cache_store", graph[store],
                        "sglang@v0.5.16:minimax_sparse_backend.py:283-291 set_fused_kv_index_buffer")
    else:
        q8 = gfp8
        if q8.any():
            out += ew(r[q8], T[q8] * Hq[q8] * M3_HD * 3, "act_quant_fp8", graph[q8], cite)
        out += _gemm(r, T, M3_HIDDEN, Hq * M3_HD, gfp8, graph, "o_proj", cite)
    return out


# ------------------------------------------------------------------ Triton sparse path (sglang / vLLM)
def _triton_context(r, df, graph):
    fw, Hq, kvh, nidx, bs, isl, step, L, T, ekv, gfp8 = [a[r] if isinstance(a, np.ndarray) else a for a in _geom_msa(df, "context")]
    g = graph[r]
    sg = fw == "sglang"
    out = _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, True)
    nblk = cdiv(L, M3_BLK)
    # 1) index block score: grid (cdiv(max_q, 64), batch*num_idx_heads)
    #    VLLM index_topk.py:678-680 (BLOCK_SIZE_Q=64); SGL prefill/flash_with_topk_idx.py:488-491 (autotuned 64/128)
    nqb = cdiv(isl, 64)
    islp = nqb * 64
    kv_mean = step + (islp + 64) / 2
    kv_max = step + islp
    units = nqb * bs * nidx
    pairs_u = 64 * kv_mean
    if sg.any():  # eager metadata ops per forward: cu_seqlens cat/cumsum/casts (backend.py:299-310),
        # get_cu_seqblocks (common/utils.py:163-175), output reshape().contiguous() (backend.py:357-366)
        rs = np.repeat(r[sg], 14)
        out += ew(rs, 4096.0, "sparse_meta_small_op", 0, "sglang@v0.5.16:minimax_sparse_backend.py:299-366; "
                    "kernels/ops/attention/minimax_sparse/common/utils.py:163-175 (count guessed)")
        out += ew(r[sg], (T * Hq * M3_HD * 4)[sg], "out_contiguous", g[sg], "sglang@v0.5.16:minimax_sparse_backend.py:362-366")
    if sg.any():  # torch.full(-inf) score [nidx, total_q, max_blocks] fp32 (SGL prefill/flash_with_topk_idx.py:480)
        out += ew(r[sg], (nidx * T * nblk * 4)[sg], "score_fill", g[sg], C_SGL + "/prefill/flash_with_topk_idx.py:480")
    out.append(launch.frame(r, name="index_block_score", grid=units, occ=2.0, units=units,
                            u_tc_bf16=2 * pairs_u * M3_IDX_D, u_cc=pairs_u * 3, skew=kv_max / kv_mean,
                            hbm_bytes=bs * L * M3_IDX_D * 2 + T * nidx * M3_IDX_D * 2 + nidx * T * nblk * 4,
                            l2_bytes=units * kv_mean * M3_IDX_D * 2 + nidx * T * nblk * 4,
                            graph=g, guessed=1,
                            cite=np.where(sg, C_SGL + "/prefill/flash_with_topk_idx.py:487-491", C_VLLM + "/index_topk.py:678-680")))
    # 2) top-k over blocks: grid (max_query_len, batch, num_idx_heads); bitonic in Triton
    units = isl * bs * nidx
    if sg.any():
        out += ew(r[sg], (nidx * T * M3_TOPK * 4)[sg], "topk_idx_fill", g[sg], C_SGL + "/prefill/flash_with_topk_idx.py:535")
    out.append(launch.frame(r, name="block_topk", grid=units, occ=8.0, units=units,
                            u_cc=(step + isl / 2) / M3_BLK * 2 * 25, skew=nblk / cdiv(step + isl / 2, M3_BLK),
                            hbm_bytes=nidx * T * (nblk / 2 + step / M3_BLK / 2 + M3_TOPK) * 4, graph=g, guessed=1,
                            cite=np.where(sg, C_SGL + "/prefill/flash_with_topk_idx.py:542-543", C_VLLM + "/index_topk.py:735-736")))
    # 3) sparse GQA over selected blocks: grid (max_q, num_kv_heads, batch), BLOCK_H = pow2(max(16, group))
    #    SGL prefill/topk_sparse.py:305-312; VLLM sparse_attn.py:466-467
    gq = Hq / kvh
    BH = np.maximum(16, _pow2ceil(gq))
    ksel_mean = np.minimum(M3_TOPK * M3_BLK, cdiv(step + isl / 2, M3_BLK) * M3_BLK)
    ksel_max = np.minimum(M3_TOPK * M3_BLK, cdiv(L, M3_BLK) * M3_BLK)
    units = isl * kvh * bs
    gath = units * ksel_mean * 2 * M3_HD * ekv
    hbm = np.minimum(gath, bs * kvh * L * 2 * M3_HD * ekv) + T * Hq * M3_HD * 2 * 2
    out.append(launch.frame(r, name="sparse_gqa_fwd", grid=units, occ=2.0, units=units,
                            u_tc_bf16=2 * BH * ksel_mean * 2 * M3_HD, u_sfu=BH * ksel_mean,
                            u_cc=BH * ksel_mean * 4 + np.where(ekv == 1, ksel_mean * 2 * M3_HD, 0),
                            skew=ksel_max / ksel_mean, hbm_bytes=hbm, l2_bytes=gath + hbm, graph=g, guessed=1,
                            cite=np.where(sg, C_SGL + "/prefill/topk_sparse.py:305-312", C_VLLM + "/sparse_attn.py:466-467")))
    out += _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, False)
    return out


def _triton_decode(r, df, graph):
    fw, Hq, kvh, nidx, bs, isl, step, L, T, ekv, gfp8 = [a[r] for a in _geom_msa(df, "generation")]
    g = graph[r]
    ks = df["kernel_source"].to_numpy().astype(str)[r]
    sg = fw == "sglang"
    out = _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, True)
    nblk = cdiv(L, M3_BLK)
    # 1) decode index score, split over kv chunks: grid (batch*NUM_KV_CHUNKS, 1)
    #    SGL decode/flash_with_topk_idx.py:808-835 (TARGET_GRID 4096, max 256 chunks); VLLM index_topk.py:812-824 (512)
    tg = np.where(sg, 4096.0, 512.0)
    nkc = _pow2floor(np.minimum(256, np.floor(tg / bs)))
    units = bs * nkc
    kvc = L / nkc
    out.append(launch.frame(r, name="decode_index_score", grid=units, occ=4.0, units=units,
                            u_tc_bf16=2 * 16 * M3_IDX_D * kvc, u_cc=kvc * nidx * 3,
                            hbm_bytes=bs * L * M3_IDX_D * 2 + bs * nidx * nblk * 4, graph=g, guessed=1,
                            cite=np.where(sg, C_SGL + "/decode/flash_with_topk_idx.py:808-837", C_VLLM + "/index_topk.py:812-824")))
    # 2) top-k: radix JIT (one launch) or 2-stage split (partial + merge)
    radix = np.char.endswith(ks, "topk_radix")
    if radix.any():
        rr = radix
        out.append(launch.frame(r[rr], name="decode_topk_radix", grid=(bs * nidx)[rr], occ=4.0,
                                u_cc=(nblk * 12)[rr], hbm_bytes=(bs * nidx * (nblk + M3_TOPK) * 4)[rr], dep=2.0,
                                graph=g[rr], guessed=1, cite=C_SGL + "/decode/flash_with_topk_idx.py:959-962 (sglang.jit_kernel.minimax_decode_topk)"))
    sp = ~radix
    if sp.any():
        ntc = _pow2floor(np.minimum(16, np.floor(64 / (bs * nidx))))
        units = bs * nidx * ntc
        out.append(launch.frame(r[sp], name="decode_topk_partial", grid=units[sp], occ=4.0,
                                u_cc=(nblk / ntc * 40)[sp], hbm_bytes=(bs * nidx * (nblk + ntc * 32) * 4)[sp],
                                graph=g[sp], guessed=1, cite=C_SGL + "/decode/flash_with_topk_idx.py:967-1022; " + C_VLLM + "/index_topk.py:862-890"))
        out.append(launch.frame(r[sp], name="decode_topk_merge", grid=(bs * nidx)[sp], occ=4.0,
                                u_cc=(ntc * 16 * 40)[sp], hbm_bytes=(bs * nidx * (ntc * 32 + M3_TOPK) * 4)[sp],
                                graph=g[sp], guessed=1, cite=C_SGL + "/decode/flash_with_topk_idx.py:1024-1040"))
    # 3) sparse GQA decode, split-K over selected blocks + merge
    #    SGL decode/topk_sparse.py:335-406 (TARGET_GRID 256); VLLM sparse_attn.py:529-581
    ntc2 = _pow2floor(np.minimum(M3_TOPK, np.floor(256 / (bs * kvh))))
    ksel = np.minimum(M3_TOPK * M3_BLK, nblk * M3_BLK)
    units = bs * ntc2 * kvh
    per = ksel / ntc2
    gath = units * per * 2 * M3_HD * ekv
    out.append(launch.frame(r, name="sparse_gqa_decode", grid=units, occ=4.0, units=units,
                            u_tc_bf16=2 * 16 * per * 2 * M3_HD, u_sfu=16 * per, u_cc=16 * per * 4,
                            hbm_bytes=gath + bs * Hq * M3_HD * 2 + ntc2 * bs * Hq * (M3_HD + 1) * 4, l2_bytes=gath * 1.0,
                            graph=g, guessed=1, cite=np.where(sg, C_SGL + "/decode/topk_sparse.py:335-404", C_VLLM + "/sparse_attn.py:529-578")))
    out.append(launch.frame(r, name="sparse_attn_merge", grid=bs * Hq, occ=8.0, u_cc=ntc2 * M3_HD * 4,
                            hbm_bytes=ntc2 * bs * Hq * (M3_HD + 1) * 4 + bs * Hq * M3_HD * 2, graph=g, guessed=1,
                            cite=np.where(sg, C_SGL + "/decode/topk_sparse.py:405-406", C_VLLM + "/sparse_attn.py:580-581")))
    out += _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, False)
    return out


# ------------------------------------------------------------------ TRT-LLM dense-masked torch reference
def _spread(r, n, cap=16):
    """Represent n sequential chunk launches by k=min(n,cap) frames, each carrying n/k chunks of work."""
    k = np.minimum(np.maximum(n, 1), cap).astype(int)
    rr = np.repeat(r, k)
    share = np.repeat(np.maximum(n, 1) / k, k)
    idx = np.repeat(np.arange(len(r)), k)
    return rr, share, idx


def _trt(r, df, phase):
    fw, Hq, kvh, nidx, bs, isl, step, L, T, ekv, gfp8 = [a[r] for a in _geom_msa(df, phase)]
    g = np.ones(len(r), int)  # AIC trtllm:904 use_cuda_graph=True for the triton backend
    out = _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, True)
    maxk = L
    nblk = cdiv(L, M3_BLK)
    gq = Hq / kvh
    # padded gathers: idx_k, k, v (_gather_paged_batched, triton_backend.py:89-143; ~2 torch ops each)
    for w, nm in ((M3_IDX_D, "gather_idx_k"), (kvh * M3_HD, "gather_k"), (kvh * M3_HD, "gather_v")):
        out += ew(r, bs * maxk * w * 2 * 2, nm, g, C_TRT + ":89-143")
        out += ew(r, bs * maxk * 8, nm + "_index", g, C_TRT + ":89-143")
    # mask prep (arange/index_select/compare/and on [T, max_k])
    for nm in ("valid_mask", "causal_mask", "and_mask"):
        out += ew(r, T * maxk * 2, nm, g, C_TRT + ":330-337", elem_bytes=1)
    # --- index attention, chunked over q (triton_backend.py:339-369)
    bpq = maxk * M3_IDX_D * 4 + nidx * maxk * 4
    c1 = np.minimum(T, np.maximum(1, np.floor(BUDGET / bpq)))
    n1 = cdiv(T, c1)
    rr, sh, ix = _spread(r, n1)
    gg = g[ix]
    c = (T / n1)[ix]
    mk = maxk[ix]
    out += ew(rr, sh * bs[ix] * mk * M3_IDX_D * 6, "idx_k_to_fp32", gg, C_TRT + ":352-354")
    out += ew(rr, sh * c * mk * M3_IDX_D * 8, "idx_k_index_select", gg, C_TRT + ":352-354", elem_bytes=4)
    units = sh * c * cdiv(mk, 128)
    out.append(launch.frame(rr, name="idx_einsum_fp32", grid=units, occ=2.0, units=units,
                            u_cc=2 * nidx[ix] * M3_IDX_D * 128, hbm_bytes=sh * c * mk * (M3_IDX_D + nidx[ix]) * 4,
                            graph=gg, guessed=1, cite=C_TRT + ":355-362 torch.einsum fp32 (SGEMM, guessed no TF32)"))
    out += ew(rr, sh * c * nidx[ix] * mk * 8, "idx_scale", gg, C_TRT + ":362", elem_bytes=4)
    out += ew(rr, sh * c * nidx[ix] * mk * 8, "idx_qk_copy", gg, C_TRT + ":363", elem_bytes=4)
    # selection (once): masked_fill, block max (triton), local/valid where, topk, scatter -> block_mask
    qkb = T * nidx * maxk * 4
    out += ew(r, qkb * 2, "qk_masked_fill", g, C_TRT + ":367", elem_bytes=4)
    out += ew(r, qkb + T * nidx * nblk * 4, "block_max_score", g, C_TRT + ":374 triton_block_max_score", elem_bytes=4)
    for nm in ("local_mask", "local_where", "valid_block", "valid_masked_fill"):
        out += ew(r, T * nidx * nblk * 4 * 2, nm, g, C_TRT + ":388-411", elem_bytes=4)
    out.append(launch.frame(r, name="torch_topk", grid=T * nidx, occ=4.0, u_cc=nblk * 20,
                            hbm_bytes=T * nidx * (nblk + 2 * M3_TOPK) * 4, dep=2.0, graph=g, guessed=1,
                            cite=C_TRT + ":426 s.topk(k=16)"))
    for nm in ("topk_where", "mask_zeros", "mask_scatter"):
        out += ew(r, T * np.maximum(nidx, kvh) * np.maximum(nblk, M3_TOPK) * 8, nm, g, C_TRT + ":179-215,428", elem_bytes=4)
    # sparse GQA prep: block mask -> per-position mask [T, kvh, max_k]
    for nm in ("mask_per_pos", "mask_permute", "attended_and", "row_any"):
        out += ew(r, T * kvh * maxk * 2, nm, g, C_TRT + ":514-527", elem_bytes=1)
    # --- sparse GQA (dense masked) chunked over q (triton_backend.py:547-583)
    bpq = maxk * kvh * M3_HD * 8 + kvh * gq * maxk * 8
    c2 = np.minimum(T, np.maximum(1, np.floor(BUDGET / bpq)))
    n2 = cdiv(T, c2)
    rr, sh, ix = _spread(r, n2)
    gg = g[ix]
    c = (T / n2)[ix]
    mk = maxk[ix]
    kvb = kvh[ix] * M3_HD
    hq = Hq[ix]
    out += ew(rr, sh * bs[ix] * mk * kvb * 6, "k_to_fp32", gg, C_TRT + ":554")
    out += ew(rr, sh * bs[ix] * mk * kvb * 6, "v_to_fp32", gg, C_TRT + ":557")
    out += ew(rr, sh * c * mk * kvb * 8, "k_index_select", gg, C_TRT + ":554-556", elem_bytes=4)
    out += ew(rr, sh * c * mk * kvb * 8, "v_index_select", gg, C_TRT + ":557", elem_bytes=4)
    units = sh * c * kvh[ix] * cdiv(mk, 128)
    for nm, ln in (("gqa_qk_einsum_fp32", ":563"), ("gqa_pv_einsum_fp32", ":573")):
        out.append(launch.frame(rr, name=nm, grid=units, occ=2.0, units=units,
                                u_cc=2 * (hq / kvh[ix]) * M3_HD * 128,
                                hbm_bytes=sh * c * mk * (kvb + hq) * 4, graph=gg, guessed=1,
                                cite=C_TRT + ln + " torch.einsum fp32 (guessed SGEMM)"))
    out += ew(rr, sh * c * hq * mk * 8, "gqa_scale", gg, C_TRT + ":563", elem_bytes=4)
    out += ew(rr, sh * c * hq * mk * 8, "gqa_masked_fill", gg, C_TRT + ":564", elem_bytes=4)
    out += ew(rr, sh * c * hq * mk * 8 + sh * c * kvh[ix] * mk, "triton_sparse_softmax", gg, C_TRT + ":569",
                elem_bytes=4, sfu_per_elem=1)
    out += ew(rr, sh * c * hq * M3_HD * 8, "gqa_keep_mul", gg, C_TRT + ":575-577", elem_bytes=4)
    out += ew(rr, sh * c * hq * M3_HD * 8, "gqa_out_copy", gg, C_TRT + ":578", elem_bytes=4)
    out += ew(r, T * Hq * M3_HD * 6, "out_cast", g, C_TRT + ":580-590")
    out += _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, False)
    return out


def _lower(df, phase):
    df = df.reset_index(drop=True)
    fw = df["fw"].to_numpy()
    graph = _graph(df, phase)
    parts = []
    tri = np.nonzero(fw != "trtllm")[0]
    trt = np.nonzero(fw == "trtllm")[0]
    if len(tri):
        parts += (_triton_context if phase == "context" else _triton_decode)(tri, df, graph)
    if len(trt):
        parts += _trt(trt, df, phase)
    return cat(parts)


def msa_context(df):
    return _lower(df, "context")


def msa_generation(df):
    return _lower(df, "generation")


TABLES_MSA = {("msa", "msa_context_module"): msa_context, ("msa", "msa_generation_module"): msa_generation}

TABLES.update(TABLES_MSA)


# ==== merged part: DSV4 ============================================================
# DeepSeek-V4 CSA/HCA attention-module lowerings (part of lower_sparse.py; see part_dsv4.md).
# 
# Tables: dsv4_{csa,hca}_{context,generation}_module (sglang compressed_flashmla, vllm
# FLASHMLA_SPARSE_DSV4, trtllm DeepseekV4TrtllmAttention) and dsv4_hca_attn_module (vllm forward_mqa).
# Row semantics (all three collectors, #1429): num_heads = rank-LOCAL heads, context isl = new
# tokens/request, step = cached prefix; generation isl = 1, step = past KV (query sees step+1).
# All timed calls replay a CUDA graph (graph=1).

AIC = "AIC:collector"
SGL_MOD = "sglang@v0.5.14:python/sglang/srt/models/deepseek_v4.py"
SGL_BE = "sglang@v0.5.14:python/sglang/srt/layers/attention/deepseek_v4_backend.py"
VLLM_ATT = "vllm@v0.24.0:vllm/models/deepseek_v4/attention.py"
VLLM_FM = "vllm@v0.24.0:vllm/models/deepseek_v4/nvidia/flashmla.py"
VLLM_IDX = "vllm@v0.24.0:vllm/model_executor/layers/sparse_attn_indexer.py"
TRT_FM = "TensorRT-LLM@v1.3.0rc29:tensorrt_llm/_torch/attention/backends/sparse/deepseek_v4/flash_mla.py"
BPT = 584.0      # MODEL1 fp8 cache bytes/token: 448 fp8 nope + 64 bf16 rope + 7 sf + 1 pad (AIC deepseekv4_sparse_modules.py:194-201)
IDX_BPT = 132.0  # indexer fp8 K (128) + fp32 scale (sglang indexer.py:493 head_dim_with_sf=132)
NS = 16          # midpoint samples over a request's new-token positions


def _geom_dsv4(df):
    models = df["model"].to_numpy()
    out = {k: np.zeros(len(df)) for k in ("D", "Hn", "QL", "G", "IH", "IHD", "K", "W", "R")}
    for m in np.unique(models):
        c = cfg(m)
        s = models == m
        out["D"][s] = c["hidden_size"]; out["Hn"][s] = c["num_attention_heads"]; out["QL"][s] = c["q_lora_rank"]
        out["G"][s] = c["o_groups"]; out["IH"][s] = c["index_n_heads"]; out["IHD"][s] = c["index_head_dim"]
        out["K"][s] = c["index_topk"]; out["W"][s] = c["sliding_window"]; out["R"][s] = c["o_lora_rank"]
    return out


def _lens(P, isl, r, K, W):
    """Mean over a request's query positions of (visible tokens p, swa len, extra len, c4 len).
    Query i (0-based) of a request with prefix P sees p = P + i + 1 tokens."""
    i = (np.arange(NS) + 0.5) / NS
    p = P[:, None] + 1 + i[None, :] * isl[:, None]           # midpoint rule over [P+1, P+isl]
    p = np.where(isl[:, None] == 1, P[:, None] + 1, p)
    swa = np.minimum(W[:, None], p)
    c = np.floor(p / r[:, None])
    extra = np.where(r[:, None] == 4, np.minimum(K[:, None], c), c)
    c4 = np.maximum(np.floor(p / 4), 1)
    return p.mean(1), swa.mean(1), extra.mean(1), c4.mean(1)


def _rup64(x):
    return np.maximum(np.ceil(x / 64), 1) * 64


def _attn_context_gather(row, T, bs, L, isl, Hq, swa, extra, r, P, fw, nchunk):
    """vLLM/sglang-0.5.21 prefill: dequantize+gather compressed and SWA KV into a bf16 workspace,
    combine indices, flash_mla_sparse_fwd with topk_length (iterates ceil(len/64) blocks).
    vLLM chunks requests by PREFILL_CHUNK_SIZE=4 (attention.py:119) -> per-chunk launches."""
    parts = []
    comp_tok = bs * np.floor(L / r)
    swa_tok = bs * np.minimum(L, isl + 128)
    cite = (VLLM_FM + ":237-347 (_forward_prefill)") if fw == "vllm" else (SGL_BE + "@v0.5.21:_forward_prefill_sparse")
    rr = np.repeat(row, nchunk.astype(int))
    rep = lambda a: np.repeat(np.asarray(a, float), nchunk.astype(int)) / np.repeat(nchunk, nchunk.astype(int))
    parts += ew(rr, rep(comp_tok * (BPT + 1024)), "dequant_gather_compressed", 1, cite)
    parts += ew(rr, rep(swa_tok * (BPT + 1024)), "dequant_gather_swa", 1, cite)
    parts += ew(rr, rep(T * _rup64(swa + extra) * 4 * 2), "combine_topk_swa_indices", 1, cite, elem_bytes=4)
    k = _rup64(swa + extra)
    parts += fmla_sparse_prefill(rr, rep(T), np.repeat(Hq, nchunk.astype(int)), np.repeat(k, nchunk.astype(int)), 512.0, 1,
                                   FMLA + ":csrc/sm90/prefill/sparse (D_QK=512 instantiation, topk_length)",
                                   valid_k=np.repeat(swa + extra, nchunk.astype(int)), guessed=1)
    return parts


def _module(df, kind):
    n = len(df)
    row = np.arange(n)
    fw = df["fw"].to_numpy()
    coll = df["collection"].to_numpy()
    g = _geom_dsv4(df)
    gen = (df["isl"].to_numpy() == 1) & df["op_name"].str.contains("generation").to_numpy()
    bs = df["batch_size"].to_numpy(float)
    isl = np.where(gen, 1.0, df["isl"].to_numpy(float))
    step = df["step"].to_numpy(float)
    P = np.where(gen, step, step)                    # gen: query at position step (sees step+1)
    L = P + isl                                      # tokens per request after this forward
    T = bs * isl
    h = df["num_heads"].to_numpy(float)              # rank-local heads
    tp = df["tp_size"].to_numpy(float)
    r = df["compress_ratio"].to_numpy(float)
    fp8 = (df["gemm_type"].to_numpy() == "fp8_block")
    gl = np.maximum(np.floor(g["G"] / tp), 1)        # local o_groups
    Hq = np.where(h <= 64, 64.0, 128.0)              # FlashMLA h_q pad (sglang deepseek_v4.py:957-961; vllm flashmla.py:59-66)
    pmean, swa, extra, c4 = _lens(P, isl, r, g["K"], g["W"])
    csa = r == 4
    parts = []
    lin = lambda s, M, N, K, f, name, cite: gemm(row[s], M[s] if np.ndim(M) else M, N[s] if np.ndim(N) else N,
                                                     K[s] if np.ndim(K) else K, f[s] if np.ndim(f) else f, 1, name, cite)
    allr = np.ones(n, bool)
    # ---- input projections (fused wq_a|wkv: SGLANG_OPT_FUSE_WQA_WKV=True environ.py:840; vllm fused_wqa_wkv)
    if fp8.any():
        parts += ew(row[fp8], (T * g["D"] * 3)[fp8], "act_quant_x", 1, SGL_MOD + " (fp8 block linear per-token-group quant)")
    parts += lin(allr, T, g["QL"] + 512, g["D"], fp8, "wqkv_a", SGL_MOD + ":742-748 / " + VLLM_ATT + ":411-416")
    parts += ew(row, T * (g["QL"] + 512) * 4, "q_kv_rmsnorm", 1, SGL_MOD + ":889 q_norm; " + VLLM_ATT + ":344 fused_q_kv_rmsnorm")
    if fp8.any():
        parts += ew(row[fp8], (T * g["QL"] * 3)[fp8], "act_quant_qlora", 1, SGL_MOD)
    parts += lin(allr, T, h * 512, g["QL"], fp8, "wq_b", SGL_MOD + ":489-501 wq_b (ColumnParallel, local heads)")
    parts += ew(row, T * h * 512 * 4 + T * (512 * 2 + BPT), "q_norm_rope_kv_insert", 1,
                  SGL_MOD + ":497-526 fused_q_norm_rope + set_swa_key_buffer_radix_fused_norm_rope; " + VLLM_ATT + ":509")
    # ---- attention compressor (coff = 1 + (ratio==4)): bf16 GEMM to fp32 kv_score + fused compress
    coff = np.where(csa, 2.0, 1.0)
    parts += lin(allr, T, 2 * coff * 512, g["D"], np.zeros(n, bool), "compressor_wkv_gate",
                 "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/compressor.py:369-380,441-447")
    parts += ew(row, T * 2 * coff * 512 * 4 + bs * np.ceil(isl / r + 1) * BPT, "compress_norm_rope_quant_store", 1,
                  "dsv4/compressor.py:455-470 forward_compress (fused Triton/JIT)", elem_bytes=4)
    # ---- C4 indexer (CSA only)
    if csa.any():
        s = csa
        rs = row[s]
        parts += lin(s, T, g["IH"], g["D"], np.zeros(n, bool), "indexer_weights_proj", "sglang dsv4/indexer.py:670-677 (bf16)")
        parts += lin(s, T, 2 * 2 * g["IHD"], g["D"], np.zeros(n, bool), "indexer_compressor_wkv_gate", "dsv4/indexer.py:678-686 (ratio 4, hd 128)")
        parts += ew(rs, (T * 4 * g["IHD"] * 4 + bs * np.ceil(isl / 4 + 1) * IDX_BPT)[s], "indexer_compress_store", 1,
                      "dsv4/compressor.py forward_compress (indexer, rotate=True)", elem_bytes=4)
        parts += lin(s, T, g["IH"] * g["IHD"], g["QL"], fp8, "indexer_wq_b", "dsv4/indexer.py:662-669,697-711")
        parts += ew(rs, (T * g["IH"] * g["IHD"] * 3)[s], "indexer_q_rope_hadamard_quant", 1, "dsv4/indexer.py:707-711")
        ragged = s & ~gen & (fw != "sglang")       # vLLM/TRT prefill: gather K + fp8_mqa_logits (ragged)
        paged = s & ~ragged                        # sglang all phases, everyone at decode: fp8_paged_mqa_logits
        if paged.any():
            parts += mqa_logits_paged(row[paged], T[paged], 1.0, g["IH"][paged], g["IHD"][paged], c4[paged],
                                        (bs * np.maximum(np.floor(L / 4), 1))[paged], 1,
                                        DG + ":csrc/jit_kernels/impls/smxx_fp8_paged_mqa_logits.hpp; sglang dsv4/indexer.py:529-566")
        if ragged.any():
            q = ragged
            parts += ew(row[q], (bs * np.floor(L / 4) * IDX_BPT * 2)[q], "cp_gather_indexer_k_quant_cache", 1, VLLM_IDX + ":192-203", elem_bytes=1)
            pairs = (T * _rup64(c4) )[q]
            parts += mqa_logits_ragged(row[q], T[q], g["IH"][q], g["IHD"][q], pairs, pairs, 1,
                                         DG + ":csrc/jit_kernels/impls/smxx_fp8_mqa_logits.hpp:93-98; " + VLLM_IDX + ":233-241")
        # top-k: sglang topk_transform_512 (v1 prefill / v2 decode), vLLM top_k_per_row_{prefill,decode}
        parts += topk_radix(rs, T[s], c4[s], g["K"][s], 1,
                              "sglang dsv4/indexer.py:587-610 topk_transform_512[_v2]; " + VLLM_IDX + ":247,376 (radix select, guessed)")
    # ---- core sparse attention: SWA window 128 (main cache) + compressed extra cache
    kv_u = bs * (np.minimum(L, isl + 128) + np.floor(L / r))
    dec_path = gen | ((fw == "sglang") & (coll == "sglang/0.5.14"))   # 0.5.14: SGLANG_OPT_FLASHMLA_SPARSE_PREFILL=False (environ.py:796)
    if dec_path.any():
        s = dec_path
        parts += fmla_sparse_decode(row[s], T[s], 1.0, Hq[s], (_rup64(swa) + _rup64(extra))[s], 512.0, BPT, 1,
                                      FMLA + ":csrc/sm90/decode/sparse_fp8 (MODEL1, extra_k_cache); " + SGL_BE + ":1434-1450",
                                      guessed=1, kv_unique_tok=kv_u[s])
    pre = ~dec_path & (fw != "trtllm")
    if pre.any():
        s = pre
        nch = np.where(fw[s] == "vllm", np.ceil(bs[s] / 4), 1.0)
        parts += _attn_context_gather(row[s], T[s], bs[s], L[s], isl[s], Hq[s], swa[s], extra[s], r[s], P[s],
                                      "vllm" if (fw[s] == "vllm").all() else "sglang", nch)
    trt = ~dec_path & (fw == "trtllm")
    if trt.any():
        parts += _trt_context(row[trt], T[trt], Hq[trt], swa[trt], g["K"][trt], L[trt], r[trt])
    # ---- output: inverse rope, grouped wo_a (fp8 einsum when fp8; SGLANG_OPT_FP8_WO_A_GEMM=True), wo_b
    parts += ew(row, T * h * 64 * 4, "inverse_rope", 1, SGL_MOD + ":1046-1052 fused_rope_inplace(inverse)")
    if fp8.any():
        parts += ew(row[fp8], (T * h * 512 * 3)[fp8], "o_group_quant", 1, SGL_MOD + ":1057-1062")
    parts += gemm(row, T, g["R"], h * 512 / gl, fp8, 1, "wo_a_grouped_einsum",
                    SGL_MOD + ":1054-1075 deep_gemm.fp8_einsum bhr,hdr->bhd; " + VLLM_FM + ":42-56", batch=gl)
    if fp8.any():
        parts += ew(row[fp8], (T * gl * g["R"] * 3)[fp8], "act_quant_wo_b", 1, SGL_MOD)
    parts += lin(allr, T, g["D"], gl * g["R"], fp8, "wo_b", SGL_MOD + ":1077 wo_b (RowParallel)")
    L_ = cat(parts)
    trtm = np.isin(L_["row"].to_numpy(), row[fw == "trtllm"])
    L_.loc[trtm, "guessed"] = 1
    return L_


TRT_CHUNK = 512    # flash_mla.py:20 _BF16_CONTEXT_CHUNK_SIZE
TRT_MAX_CHUNKS = 16  # breadth cap: beyond this, chunks are merged into 16 equal launches (guessed)


def _trt_context(row, T, Hq, swa, K, L, r):
    """TRT-LLM Hopper context (_forward_bf16, flash_mla.py:262-360): per 512-token chunk,
    dequant_gather the SWA pool for 128 indices/query and the compressed pool for the padded
    index width (CSA: index_topk; HCA: max c128 count) — one bf16 copy PER QUERY —, two
    flash_mla_sparse_fwd calls WITHOUT topk_length (full padded width iterated), a torch
    lse merge (~12 elementwise kernels, folded into one launch) and an output copy."""
    nch_true = np.maximum(np.ceil(T / TRT_CHUNK), 1)
    nch = np.minimum(nch_true, TRT_MAX_CHUNKS).astype(int)
    wc = np.where(r == 4, np.ceil(K / 128) * 128, np.maximum(np.ceil(np.floor(L / 128) / 128), 1) * 128)
    rr = np.repeat(row, nch)
    tc = np.repeat(T / nch, nch)
    rep = lambda a: np.repeat(np.asarray(a, float), nch)
    hq, wcr, swr = rep(Hq), rep(wc), rep(swa)
    parts = []
    parts += ew(rr, tc * 128 * (BPT + 1024 + 8), "dequant_gather_swa_per_query", 1, TRT_FM + ":173-197,317-322")
    parts += fmla_sparse_prefill(rr, tc, hq, np.full(len(rr), 128.0), 512.0, 1, TRT_FM + ":325-331 (no topk_length)", valid_k=np.minimum(swr, 128), guessed=1)
    parts += ew(rr, tc * wcr * (BPT + 1024 + 8), "dequant_gather_compressed_per_query", 1, TRT_FM + ":335-341")
    parts += fmla_sparse_prefill(rr, tc, hq, wcr, 512.0, 1, TRT_FM + ":342-348 (no topk_length)", valid_k=wcr, guessed=1)
    parts += ew(rr, tc * hq * 512 * 2 * 2 * 6, "merge_pools_torch", 1, TRT_FM + ":198-236 (~12 torch kernels folded)")
    parts += ew(rr, tc * hq * 512 * 2 * 2, "output_copy", 1, TRT_FM + ":354-358")
    return parts


def dsv4_module(df):
    return _module(df, None)


def dsv4_hca_attn(df):
    """vLLM forward_mqa alone on an HCA layer (collect_dsv4_attn.py:677-715): prefill path
    (isl>1: chunked dequant-gather + combine + flash_mla_sparse_fwd) or decode path (isl=1:
    flash_mla_with_kvcache sparse fp8 + combine). num_heads is NATIVE; padded to 64/128."""
    n = len(df)
    row = np.arange(n)
    g = _geom_dsv4(df)
    bs = df["batch_size"].to_numpy(float)
    isl = df["isl"].to_numpy(float)
    P = df["step"].to_numpy(float)
    L = P + isl
    T = bs * isl
    h = df["num_heads"].to_numpy(float)
    Hq = np.where(h <= 64, 64.0, 128.0)
    r = np.full(n, 128.0)
    _, swa, extra, _ = _lens(P, isl, r, g["K"], g["W"])
    gen = isl == 1
    parts = []
    if gen.any():
        s = gen
        parts += fmla_sparse_decode(row[s], T[s], 1.0, Hq[s], (_rup64(swa) + _rup64(extra))[s], 512.0, BPT, 1,
                                      FMLA + ":csrc/sm90/decode/sparse_fp8; " + VLLM_FM + ":145-235", guessed=1,
                                      kv_unique_tok=(bs * (np.minimum(L, 128) + np.floor(L / 128)))[s])
    if (~gen).any():
        s = ~gen
        parts += _attn_context_gather(row[s], T[s], bs[s], L[s], isl[s], Hq[s], swa[s], extra[s], r[s], P[s], "vllm",
                                      np.ceil(bs[s] / 4))
    return cat(parts)


TABLES_DSV4 = {
    ("sparse_attention", "dsv4_csa_context_module"): dsv4_module,
    ("sparse_attention", "dsv4_csa_generation_module"): dsv4_module,
    ("sparse_attention", "dsv4_hca_context_module"): dsv4_module,
    ("sparse_attention", "dsv4_hca_generation_module"): dsv4_module,
    ("sparse_attention", "dsv4_hca_attn_module"): dsv4_hca_attn,
}

TABLES.update(TABLES_DSV4)
