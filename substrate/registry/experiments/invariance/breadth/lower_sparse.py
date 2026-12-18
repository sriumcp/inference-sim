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

# ------------------------------------------------------------------ round 2: per-collection refs
# The builders below write cites with the round-0 placeholders FMLA / DG / SGL@v0.5.14 /
# vllm@v0.24.0 / TensorRT-LLM@v1.3.0rc23|rc29 / AIC; _recite() rewrites each launch's cite to the
# refs of ITS collection (audit/audit_moe_sparse_comm.json, "versions" and "collector" fields).
FMLA_PIN = {"sglang/0.5.14": "sgl-project/FlashMLA@df022eba", "sglang/0.5.21": "sgl-project/FlashMLA@3e18517f",
            "vllm/0.24.0": "vllm-project/FlashMLA@a6ec2ba7", "vllm/0.25.0": "vllm-project/FlashMLA@a6ec2ba7",
            "vllm/0.30.0": "vllm-project/FlashMLA@0eee43b1"}
DG_PIN = {"sglang/0.5.14": "sgl-project/DeepGEMM@v0.1.3", "sglang/0.5.21": "sgl-project/DeepGEMM@v0.2.0",
          "vllm/0.24.0": "deepseek-ai/DeepGEMM@891d57b4 (vllm v0.24.0 tools/install_deepgemm.sh:10)",
          "vllm/0.25.0": "deepseek-ai/DeepGEMM@a6b593d2 (vllm v0.25.0 tools/install_deepgemm.sh:11)",
          "vllm/0.30.0": "vllm-project/DeepGEMM@e1f418c2 (vllm v0.30.0 tools/install_deepgemm.sh:13)"}
# collector that produced each collection (audit "collector" field; hashes recomputed by the audit)
COLLECTOR = {
    "sparse_attention": {"sglang/0.5.14": "ai-dynamo/aiconfigurator@e23be5a79", "sglang/0.5.21": "AISimulate@5c0f54a5",
                         "vllm/0.24.0": "AISimulate@fe0102c (DSA) / ai-dynamo/aiconfigurator@d5bad971c (DSV4)",
                         "vllm/0.25.0": "AISimulate@cbaf51b6", "vllm/0.30.0": "AISimulate@ee219cc6 (DSA rows: @7716512/@743d178/@244b61f)",
                         "trtllm/1.3.0rc20": "ai-dynamo/aiconfigurator@dec5f4cd2", "trtllm/1.3.0rc23": "ai-dynamo/aiconfigurator@1982d8d4",
                         "trtllm/1.3.0rc29": "AISimulate@3c6b058f (DSA: @244b61f)"},
    "msa": {"sglang/0.5.16": "ai-dynamo/aiconfigurator@dbb322e6f", "sglang/0.5.21": "AISimulate@5c0f54a5",
            "vllm/0.24.0": "ai-dynamo/aiconfigurator@dbb322e6f", "vllm/0.25.0": "AISimulate@cbaf51b6",
            "vllm/0.30.0": "AISimulate@ee219cc6", "trtllm/1.3.0rc23": "ai-dynamo/aiconfigurator@dbb322e6f",
            "trtllm/1.3.0rc29": "AISimulate@3c6b058f"},
}
# sglang 0.5.21 moved kernels out of sgl-kernel / jit_kernel (audit, sparse FIX entries)
SGL21_MOVES = [("sgl-kernel/csrc/elementwise/topk.cu", "python/sglang/kernels/aot/csrc/elementwise/topk.cu"),
               ("python/sglang/srt/layers/attention/dsa/dequant_k_cache.py", "python/sglang/kernels/ops/attention/dsa/dequant_k_cache.py"),
               ("python/sglang/jit_kernel/", "python/sglang/kernels/jit/"), ("jit_kernel/dsv4/", "kernels/jit/csrc/deepseek_v4/")]


TRT_DSA_MOVES = {
    "1.3.0rc23": [("sparse/dsa.py:2073-2132", "sparse/dsa.py:2539-2598"), ("sparse/dsa.py:2300-2345", "sparse/dsa.py:2844"),
                  ("modules/attention.py:2870-2890", "modules/mla.py:2980-3000"),
                  ("modules/attention.py:2912-2917", "modules/mla.py:3020-3026"),
                  ("modules/attention.py:2893-2901", "modules/mla.py:3006-3012")],
    "1.3.0rc29": [("_torch/attention_backend/sparse/dsa.py:2073-2132", "_torch/attention/backends/sparse/dsa/indexer.py:1500-1630 (prefill top-k)"),
                  ("_torch/attention_backend/sparse/dsa.py:2300-2345", "_torch/attention/backends/sparse/dsa/indexer.py (decode top-k; call site not located)"),
                  ("_torch/modules/attention.py:2870-2890", "_torch/attention/backends/sparse/dsa/module.py:545-560"),
                  ("_torch/modules/attention.py:2912-2917", "_torch/attention/backends/sparse/dsa/module.py:570-573"),
                  ("_torch/modules/attention.py:2893-2901", "_torch/attention/backends/sparse/dsa/indexer.py:225-262")],
}


SGL_DSA_PH = "SGL@v0.5.14:python/sglang/srt/layers/attention/dsa/dsa_indexer.py"
SGL_MLA_PH = "SGL@v0.5.14:python/sglang/srt/models/deepseek_v2.py"


VLLM30_LINES = [(":192-203 (v0.30.0: :523-531)", ":523-531"),
                (":247-256 ops.top_k_per_row_prefill (v0.30.0: :617)", ":617-626 ops.top_k_per_row_prefill"),
                ("sampler.cu:330-545,728-750", "sampler.cu:579-, 998- (same kernel, kSortingAlgorithmThreshold 12288)"),
                ("flashmla_sparse.py:610-672 /", "flashmla_sparse.py:821-870 /"),
                ("flashmla_sparse.py:712-730 ops.cp_gather", "flashmla_sparse.py:1044 ops.cp_gather"),
                (":337-364 (v0.30.0 indexer_topk.py:208-236)", " -> vllm/model_executor/layers/indexer_topk.py:208-236 (cooperative if rows <= 64)")]


def _recite_one(cite: str, coll: str, group: str) -> str:
    fw, ver = coll.split("/", 1)
    c = cite
    if fw != "sglang" and group == "sparse_attention":
        # DSA module launches that used sglang file cites: point at the engine's own files
        # (same launch structure; the per-engine top-k / remap / attention launches carry their own cites)
        if fw == "vllm":
            eq = (f"vllm@v{ver}:vllm/model_executor/layers/sparse_attn_indexer.py + vllm/model_executor/layers/mla.py "
                  "(indexer/MLA projections; launch structure as the sglang path, lines not re-read)")
        else:
            eq = (f"TensorRT-LLM@v{ver}:tensorrt_llm/_torch/modules/attention.py forward_dsa_proj/forward_dsa_attn + "
                  "sparse dsa indexer (launch structure as the sglang path, lines not re-read)")
        for ph in (SGL_DSA_PH, SGL_MLA_PH):
            while ph in c:
                i = c.index(ph)
                j = c.find(";", i)
                c = c[:i] + eq + (c[j:] if j >= 0 else "")
        if fw == "trtllm":
            c = c.replace(FMLA + ":", "TRT-LLM vendored FlashMLA (pin not resolved; structure as " + FMLA + "):")
    if coll in FMLA_PIN:
        c = c.replace(FMLA, FMLA_PIN[coll])
        if coll == "sglang/0.5.21":
            c = c.replace(FMLA_PIN[coll] + ":csrc/sm90/", FMLA_PIN[coll] + ":csrc/kernels/sm90/")
    if coll in DG_PIN:
        c = c.replace(DG, DG_PIN[coll])
        if coll == "sglang/0.5.21":
            c = c.replace("impls/smxx_", "impls/sm90_")
            # line numbers at DeepGEMM v0.2.0 (audit glm5_mqa / dsv4_paged_mqa entries)
            c = c.replace("sm90_fp8_mqa_logits.hpp:93-98", "sm90_fp8_mqa_logits.hpp:23-25,89-90; csrc/apis/attention.hpp:150-151")
            c = c.replace("sm90_fp8_paged_mqa_logits.hpp:57-62,177-181", "sm90_fp8_paged_mqa_logits.hpp; csrc/apis/attention.hpp:561-590")
    if fw == "sglang":
        for old in ("SGL@v0.5.14", "sglang@v0.5.14", "sglang@v0.5.16", "SGL@v0.5.16"):
            c = c.replace(old, f"sglang@v{ver}")
        if ver == "0.5.21":
            for a, b in SGL21_MOVES:
                c = c.replace(a, b)
            c = c.replace("elementwise/topk.cu:24,94-98", "elementwise/topk.cu:23,90-98")
    if fw == "vllm":
        if ver == "0.30.0":   # line numbers re-read at v0.30.0
            for a, b in VLLM30_LINES:
                c = c.replace(a, b)
        c = c.replace("vllm@v0.24.0", f"vllm@v{ver}")
    if fw == "trtllm" and ver != "1.3.0rc20" and "TensorRT-LLM@v1.3.0rc20:" in c:
        # DSA cites were read at rc20; re-pointed to where the same code sits at rc23 / rc29
        for a, b in TRT_DSA_MOVES.get(ver, []):
            c = c.replace(a, b)
        c = c.replace("TensorRT-LLM@v1.3.0rc20:", f"TensorRT-LLM@v{ver}:")
    if fw == "trtllm":
        c = c.replace("TensorRT-LLM@v1.3.0rc23", f"TensorRT-LLM@v{ver}").replace("TensorRT-LLM@v1.3.0rc29", f"TensorRT-LLM@v{ver}")
        if ver in ("1.3.0rc20", "1.3.0rc23"):
            c = c.replace("_torch/attention/backends/", "_torch/attention_backend/")
        else:
            c = c.replace("_torch/attention_backend/", "_torch/attention/backends/")
    col = COLLECTOR.get(group, {}).get(coll)
    if col:
        c = c.replace("AIC:collector", col + ":collector").replace("AIC collector", col + ":collector")
    return c


def _recite(L: pd.DataFrame, df: pd.DataFrame, group: str) -> pd.DataFrame:
    """Rewrite every launch cite to the refs of the launch row's collection (audit FIX, cite part)."""
    colls = df["collection"].astype(str).to_numpy()[L["row"].to_numpy()]
    key = pd.Series(list(zip(L["cite"].astype(str), colls)))
    memo = {k: _recite_one(k[0], k[1], group) for k in set(key)}
    L["cite"] = [memo[k] for k in key]
    return L


def _on_stream(frames, rows, k):
    """Put the launches of `frames` that belong to `rows` on CUDA stream k (SCHEMA.md stream)."""
    rows = np.asarray(rows)
    for f in frames:
        m = np.isin(f["row"].to_numpy(), rows)
        f.loc[m, "stream"] = k
    return frames


def _host_ops_on(frames, rows, n):
    """Add n host (framework) ops to the first launch of each listed row (eager regions only)."""
    rows = np.asarray(rows)
    if not len(rows):
        return frames
    n = np.broadcast_to(np.asarray(n, float), rows.shape)
    f = frames[0]
    first = ~f["row"].duplicated() & f["row"].isin(rows)
    add = pd.Series(n, index=rows).groupby(level=0).first()
    f.loc[first, "host_ops"] = f.loc[first, "host_ops"].to_numpy() + add.reindex(f.loc[first, "row"]).to_numpy()
    return frames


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


# Round 3: FlashMLA SM90 sparse kernels, read at every pin the collections ran (FMLA_PIN: vllm-project/FlashMLA@a6ec2ba7,
# @0eee43b1; sgl-project/FlashMLA@df022eba, @3e18517f; phase1.cuh identical up to namespace/include, line numbers at a6ec2ba7).
# Sparse prefill (csrc/sm90/prefill/sparse/config.h:24-27 B_H 64, B_TOPK 64, 384 threads; phase1.cuh:44-47 grid
# s_q*h_q/64; :244-372 WG0, :374-430 WG1, :432-520 producer): per pair of 64-token blocks WG0 computes S0 = Q K0^T
# over all dqk (9 k-tiles at 576), WG1 S1 = Q K1^T; each WG owns one dv/2 half of O and multiplies BOTH P blocks into
# it (gemm_rs local P, gemm_ss remote P via sS0/sS1). Online softmax needs the peer's max (sM via wg0_bunch_0_ready /
# wg1_bunch_0_ready), then WG0 rescales P0 and O (scale_rS, rescale_rO) and the P blocks are swapped (wg0_s0_ready,
# wg1_s1_ready): 4 named-barrier handoffs per pair; warpgroup_wait<0> before each softmax -> no MMA/softmax overlap.
# CUDA-core ops per score: softmax ~6 (max, scaled sub, exp2 arg, cvt, sum, mask), P rescale 1, O rescale 6.
FMLA_SP_CC, FMLA_SP_CHAIN = 13.0, 2.0
FMLA_R3_PREFILL = ("vllm-project/FlashMLA@a6ec2ba7:csrc/sm90/prefill/sparse/config.h:24-27,phase1.cuh:44-47,"
                   "244-430 (WG0/WG1 split S by block, O by dv half; serial handoffs)")
# Sparse fp8 decode (csrc/sm90/decode/sparse_fp8/config.h:15-34; splitkv_mla.cuh:186-262 WG0, :366-417 WG1,
# :455-620 producer): WG0 computes S over dqk for the 64-token block, softmax, its dv/2 half of P V; WG1 only the
# other dv/2 half (P via smem, sScale_and_sS_ready / _free), so WG1's P V overlaps WG0's next QK^T:
# ilp = (dqk+512)/(dqk+256), one handoff per block. The producer warpgroup gathers each token row with ld.global
# (index prefetched one block ahead) and dequantises fp8 -> bf16 into smem (components/dequant.h cvt_fp8x8_bf16x8:
# fp8x4->float4, float2->bf162, bf162 scale mul ~ 2 ops per element), sharing the SM's ALU pipes with the consumers;
# with 2 K buffers its latency is hidden, its ALU work is not. h_q 128 = 2-CTA cluster, each CTA dequantises half
# the tokens and st.async's them to the peer (:460, :573-600).
# Round 3 recount (vllm-project/FlashMLA@a6ec2ba7:csrc/sm90/decode/sparse_fp8/splitkv_mla.cuh:32-85,380-396): per score
# mask ~2.5, row max 1, FFMA 1, cvt 0.5, row sum 1 (EX2 is u_sfu) = 6, plus the O rescale: each 64x64 score block
# rescales the 64 x 512 O accumulator (WG0 + WG1 halves) = 512*64/(64*64) = 8 per score -> 14 (was 6 + 2)
FMLA_SD_CC = 14.0
# fp8 -> bf16 per KV element (components/dequant.h cvt_fp8x8_bf16x8; splitkv_mla.cuh:583-591): e4m3x2->f16x2 0.5,
# f16->f32 ~1, pack 0.5, HMUL2 0.5 = 2.5 (was 2)
FMLA_DEQ = 2.5
FMLA_R3_DECODE = ("vllm-project/FlashMLA@a6ec2ba7:csrc/sm90/decode/sparse_fp8/splitkv_mla.cuh:186-262,366-417,"
                  "455-620; components/dequant.h (WG0 S+half PV, WG1 half PV, producer dequant)")
FMLA_COMBINE = ("vllm-project/FlashMLA@a6ec2ba7:csrc/smxx/decode/combine/combine.cu:55-135,192-203 (grid b x s_q x "
                "ceil(h_q/8), 256 thr, one dependent O-partial load per split)")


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
    # Round 3 (FMLA_R3_PREFILL): per 64-token block S over dqk once (WG0 even blocks, WG1 odd blocks), P V split by
    # dv halves, so the FLOPs above are not duplicated; the two WGs exchange row maxima and P through smem and every
    # gemm is waited before the softmax that needs it -> serial (ilp 1), 13 CUDA-core ops per score, 2 handoffs/block.
    return [launch.frame(row, name="flash_mla_sparse_fwd", grid=grid, occ=1.0, u_tc_bf16=fl,
                         u_sfu=64 * k, u_cc=64 * k * FMLA_SP_CC, u_chain=FMLA_SP_CHAIN * k / 64, ilp=1.0,
                         hbm_bytes=hbm, l2_bytes=np.maximum(gath, hbm) + hbm,
                         graph=graph, guessed=guessed, cite=cite + "; " + FMLA_R3_PREFILL)]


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
    deq = FMLA_DEQ * (64 / (Hp / 64)) * (dqk - 64)      # producer dequant ops per unit (cluster halves the tokens per CTA)
    out = [launch.frame(row, name="flash_mla_sparse_decode", grid=np.minimum(grid, units), occ=1.0, persistent=1,
                        units=units, u_tc_bf16=fl, u_cc=64 * 64 * FMLA_SD_CC + deq, u_sfu=64 * 64,
                        ilp=(dqk + 512) / (dqk + 256), u_chain=1.0,
                        hbm_bytes=hbm, l2_bytes=np.maximum(gath, hbm), graph=graph, guessed=guessed,
                        cite=cite + "; " + FMLA_R3_DECODE)]
    # combine: one warp per head, splits per (b, s_q) row = parts sharing it (sched meta spreads b*s_q*nblk over parts)
    spr = np.maximum(np.minimum(parts, nblk * b * s_q) / np.maximum(b * s_q, 1), 1.0)
    out.append(launch.frame(row, name="flash_mla_combine", grid=b * s_q * cdiv(np.asarray(Hq, float), 8), occ=8.0,
                            hbm_bytes=b * s_q * Hp * 512 * 4 * np.minimum(parts, nblk) * split + b * s_q * Hp * 512 * 2,
                            u_cc=8 * 512 * 2 * spr, u_sfu=8 * spr, u_gdep=np.where(spr > 1, spr + 1, 0.0), dep=1.0, graph=graph, guessed=1,
                            cite=FMLA_COMBINE))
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


def persistent_per_cta(ntask, sms=SMS):
    """A persistent kernel whose CTAs each walk a contiguous, balanced task range through ONE continuous
    pipeline (no per-task prologue/epilogue, the stage ring is not drained between tasks): one launch unit
    per resident CTA. Returns (units, tasks per unit, skew = busiest CTA's tasks / mean)."""
    ntask = np.maximum(np.asarray(ntask, float), 1.0)
    units = np.minimum(ntask, sms)
    per = ntask / units
    skew = np.where(ntask > sms, np.ceil(ntask / sms) / per, 1.0)
    return units, per, skew


def paged_c4_tasks(P, n, split=256):
    """sum_{i=1..n} ceil(max(floor((P+i)/4), 1) / split): the scheduler's task count for n query rows whose
    causal c4 lengths are clamp((P+i)//4, 1) (AIC collectors: sglang per request, vLLM over the packed rows)."""
    P = np.asarray(P, np.int64); n = np.asarray(n, np.int64)
    top = int((P + n).max()) + 1
    j = np.arange(top + 1)
    g = np.concatenate([[0], np.cumsum(np.ceil(np.maximum(j[1:] // 4, 1) / split))])
    return (g[P + n] - g[P]).astype(float)


# Round 3: DeepGEMM sm90_fp8_paged_mqa_logits, read at every pin that ran (sgl-project/DeepGEMM@v0.1.3, @v0.2.0;
# deepseek-ai/DeepGEMM@891d57b4 identical; @a6b593d2 / vllm-project/DeepGEMM@e1f418c2 add KV multicast only for next_n == 4).
#   host (v0.1.3 csrc/apis/attention.hpp:fp8_fp4_paged_mqa_logits -> jit_kernels/impls/smxx_fp8_fp4_paged_mqa_logits.hpp):
#     split_kv = 256 (attention.hpp "constexpr int split_kv = 256"), mma_m 64 on SM90 -> 4 math warpgroups + 128 TMA threads,
#     grid = num_sms, launch_bounds(640, 1) (sm90_fp8_paged_mqa_logits.cuh:29) -> one CTA per SM
#   scheduler (scheduler/paged_mqa_logits.cuh:42-118 metadata, :215-233 fetch_next_task): tasks = sum over rows of
#     ceil(context_len / 256), split into num_sms contiguous ranges of floor/ceil(total / num_sms) tasks
#   per task (cuh:230-330): each math WG takes one 64-token block (kv_idx + kv_group_idx; blocks past num_kv are still
#     computed), wgmma [64 kv x next_n*heads] x 128 fp8, warpgroup_wait<0>, then ReLU * weight, intra-thread sum, 2
#     __shfl_xor rounds, 2 stores; 3-stage KV ring per WG, Q ring 3 stages, never drained across tasks or rows.
#   => one launch unit per CTA (persistent_per_cta), ilp 4 (the 4 WGs drift on different blocks), per WG per block
#      3 dependent on-chip steps (wgmma wait, 2 shuffle rounds); no per-task CTA prologue.
DG_PAGED_R3 = ("sgl-project/DeepGEMM@v0.1.3:csrc/apis/attention.hpp (split_kv 256); "
               "csrc/jit_kernels/impls/smxx_fp8_fp4_paged_mqa_logits.hpp (4 math WGs, grid num_sms); "
               "deep_gemm/include/deep_gemm/impls/sm90_fp8_paged_mqa_logits.cuh:29,143-330; scheduler/paged_mqa_logits.cuh:42-118,215-233")
DG_PAGED_CHAIN = 3.0


def mqa_logits_paged(row, b, next_n, nh, hd, ctx_len, kv_unique_tok, graph, cite, guessed=1, ntask=None):
    """DeepGEMM sm90_fp8_paged_mqa_logits (round 3 structure, DG_PAGED_R3). ntask = scheduler tasks (256-token
    splits summed over rows); default b * ceil(ctx/256) when only a mean context is known. The schedule-metadata
    kernel runs outside the timed call in the kernel-level benches and is omitted (guessed for modules)."""
    row = np.asarray(row)
    n = len(row)
    b = np.broadcast_to(np.asarray(b, float), (n,))
    ctx = np.broadcast_to(np.asarray(ctx_len, float), (n,))
    nh = np.broadcast_to(np.asarray(nh, float), (n,))
    hd = np.broadcast_to(np.asarray(hd, float), (n,))
    nt = b * np.maximum(cdiv(ctx, 256), 1) if ntask is None else np.asarray(ntask, float)
    units, per, skew = persistent_per_cta(nt)
    tc = 2 * nh * hd * 256 * next_n                       # 4 WGs x 64 tokens x (next_n*nh) x hd per task
    cc = 256 * next_n * nh * 3 + 4 * 128 * 12          # per accum: fmax, fmul, fadd; scales, shuffles, stores
    kv_task = 256 * (hd + 4)
    l2 = nt * kv_task + b * next_n * nh * (hd + 4) + nt * 256 * next_n * 4
    hbm = (np.minimum(nt * kv_task, np.asarray(kv_unique_tok, float) * (hd + 4)) + nt * 256 * next_n * 4
           + b * next_n * nh * (hd + 4))
    main = launch.frame(row, name="fp8_paged_mqa_logits", grid=units, occ=1.0, persistent=1, units=units,
                        u_tc_fp8=tc * per, u_cc=cc * per, ilp=4.0, u_chain=DG_PAGED_CHAIN * per, skew=skew,
                        hbm_bytes=hbm, l2_bytes=np.maximum(l2, hbm),
                        graph=graph, guessed=guessed, cite=cite + "; " + DG_PAGED_R3)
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


def c4_row_stats(P, n, K, ratio=4):
    """Over query rows i = 1..n with causal compressed length c = max((P+i)//ratio, 1): (number of rows with c > K,
    sum of c over those rows, max c). Rows with c <= K take the kernels' trivial path."""
    P = np.asarray(P, np.int64); n = np.asarray(n, np.int64); K = np.broadcast_to(np.asarray(K, np.int64), P.shape)
    top = int((P + n).max()) + 1
    j = np.arange(top + 1)
    c = np.maximum(j // ratio, 1)
    nl = np.zeros(len(P)); sl = np.zeros(len(P))
    for k in np.unique(K):
        m = K == k
        big = (c > k) & (j > 0)
        g1 = np.cumsum(big); g2 = np.cumsum(np.where(big, c, 0))
        nl[m] = g1[(P + n)[m]] - g1[P[m]]
        sl[m] = g2[(P + n)[m]] - g2[P[m]]
    return nl, sl, np.maximum((P + n) // ratio, 1).astype(float)


# Round 3: sglang DeepSeek-V4 topk_transform_512 v1 (sglang@v0.5.14:python/sglang/jit_kernel/csrc/deepseek_v4/topk_v1.cuh;
# sglang@v0.5.21:python/sglang/kernels/jit/csrc/deepseek_v4/topk_v1.cuh, same radix body, block 1024 = kMaxTopK at :26).
#   launch :336 (v0.5.21 :348): grid = rows, block = kTopKBlockSize (SGL_TOPK at 0.5.14: 512 Flash / 1024 Pro; 1024 at
#   0.5.21), 64 KB dynamic smem. seq_len <= K: naive_transform (:247-248, one page-table gather + write).
#   radix_topk (:73-228): stage 1 loop over the row (:110-113: load, convert_to_uint8, shared atomicAdd), 8-step
#   __syncthreads cumsum (:90-105), threshold. If the coarse bin settles the top-K (remain 0, the top_last case: the
#   non-selected scores share one or two 8-bit bins) one more pass collects (:126-133). Otherwise (flat: every score in one
#   bin) a second pass that atomically appends every tied index (atomicAdd with return, :142-157) and 4 refine rounds over
#   min(len, 8192) smem-listed indices, each a cumsum plus a gather pass (:161-227), then the page-table transform (:253-259).
#   Each loop iteration of a thread: one global load whose value feeds the shared atomic; the loops have runtime bounds and
#   no unroll pragma (unroll not read from SASS: guessed) -> one dependent L2 round trip per iteration (u_gdep), the
#   returning atomics (:142-157, :199-224) one on-chip dependent step per iteration (u_chain), each cumsum 8 steps.
TOPK_V1_R3 = ("sglang@v0.5.14:python/sglang/jit_kernel/csrc/deepseek_v4/topk_v1.cuh:73-263,336 (radix passes; grid rows, "
              "block SGL_TOPK); sglang@v0.5.21:python/sglang/kernels/jit/csrc/deepseek_v4/topk_v1.cuh:26,84-240,348 (block 1024)")


def topk_v1_dsv4(row, rows, n_long, sum_long, Lmax, K, thr, flat, graph, cite, guessed=1, name="topk_transform_512_v1",
                 buf=8192.0, occ=None, src=TOPK_V1_R3):
    """One CTA per score row (TOPK_V1_R3). rows = all CTAs; n_long / sum_long: rows with length > K and their total
    length (the radix path); the rest take naive_transform. thr = block threads."""
    row = np.asarray(row)
    n = len(row)
    bc = lambda a: np.broadcast_to(np.asarray(a, float), (n,))
    rows, n_long, sum_long, Lmax, K, thr = (bc(a) for a in (rows, n_long, sum_long, Lmax, K, thr))
    flat = np.broadcast_to(np.asarray(flat, bool), (n,))
    rows = np.maximum(rows, 1)
    Ll = np.where(n_long > 0, sum_long / np.maximum(n_long, 1), 0.0)        # mean length of a radix row
    it = np.ceil(Ll / thr)                                                    # loop iterations per thread per pass
    ref = np.ceil(np.minimum(Ll, buf) / thr)                                  # refine-round iterations (flat)
    # per radix row: global passes, returning-atomic iterations, cumsum steps.
    # Round 3: the element loops (topk_v1.cuh @v0.5.14 :110,:126,:142, refine :182,:199; @v0.5.21 same, +9 lines) are
    # `for (idx = tx; idx < length; idx += BLOCK_SIZE)` with a runtime bound and no #pragma unroll; input[idx] depends
    # only on idx (refine: on s_input_idx in smem), never on an earlier iteration's load, and the only stores are
    # st.shared / smem atomics, so loads may be hoisted across iterations, but the source fixes no unroll factor:
    # one exposed load latency per iteration until the SASS shows otherwise. The refine's s_input_idx read is LDS.
    gdep_r = np.where(flat, 2 * it + 4 * ref, 2 * it) + 1                    # + page-table gather of the output
    chain_r = np.where(flat, it + 4 * ref + 8 * 5, 8 + 2)                    # flat: pass-2 + refine returns, 5 cumsums
    elems_r = np.where(flat, 2 * Ll + 4 * np.minimum(Ll, buf), 2 * Ll)
    ops_r = elems_r * 10 + K * 6                                              # cvt/compare/atomic issue per element
    fl = n_long / rows                                                        # fraction of CTAs on the radix path
    u_gdep = fl * gdep_r + (1 - fl) * 1.0
    u_chain = fl * chain_r
    u_cc = fl * ops_r + (1 - fl) * K * 4
    itm = np.ceil(Lmax / thr); refm = np.ceil(np.minimum(Lmax, buf) / thr)
    gdep_max = np.where(Lmax > K, np.where(flat, 2 * itm + 4 * refm, 2 * itm) + 1, 1.0)
    if occ is None:   # v1: 64 KB smem/CTA (3 fit in 228 KB); 2048 threads/SM -> 2 at 1024
        occ = np.where(thr <= 512, 3.0, 2.0)
    occ = np.broadcast_to(np.asarray(occ, float), (n,))
    waves = np.maximum(np.ceil(rows / (SMS * occ)), 1)
    # rows are independent CTAs: the busiest SM runs waves x mean plus one longest row's excess (tail)
    skew = 1 + np.maximum(gdep_max / np.maximum(u_gdep, 1e-9) - 1, 0) / waves
    hbm = sum_long * 4 + rows * K * 4 * 2 + rows * (K / 64) * 4
    l2 = hbm + np.where(flat, sum_long * 4 + n_long * 4 * np.minimum(Ll, buf) * 4, sum_long * 4)
    return [launch.frame(row, name=name, grid=rows, occ=occ, u_cc=u_cc, u_gdep=u_gdep, u_chain=u_chain, skew=skew,
                         hbm_bytes=hbm, l2_bytes=l2, graph=graph, guessed=guessed, cite=cite + "; " + src)]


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
    # Round 3: kBlockM 128 -> 2 consumer warpgroups whose softmax runs under the other's GEMMs (ilp = NWG = 2, FA3_ILP)
    return [launch.frame(row, name="fa3_fwd_causal", grid=units, occ=1.0, u_tc_bf16=fl, u_sfu=128 * kv_avg,
                         u_cc=128 * kv_avg * 4, skew=(prefix + isl) / np.maximum(kv_avg, 1), hbm_bytes=hbm,
                         l2_bytes=l2, graph=graph, guessed=guessed, ilp=2.0, cite=cite + "; " + FA3_ILP)]


# ------------------------------------------------------------------ round 2 kernel builders
FA3 = "vllm-project/flash-attention@506341a1"
# Round 3: FA3 consumer-warpgroup overlap (mainloop identical at 803020a/2c839c3/506341a and the sgl-attn pins).
# NWG = kBlockM/64 (mainloop_fwd_sm90_tma_gmma_ws.hpp:92,127) -> ilp NWG. LargeHeadDimV (d 64, dv 512): WG1 computes
# S (QK + QV, 576 deep), softmax and one dv/2 half of P V, WG2 only the other half, P handed through smem
# (:89,99-103,1120-1132,1343-1395,1452-1530; flash_fwd_kernel_sm90.h:437-450) -> ilp (576+512)/(576+256), 1 handoff/block.
FA3_ILP = ("vllm-project/flash-attention@803020a8:hopper/mainloop_fwd_sm90_tma_gmma_ws.hpp:89,92-103,127,367-371,"
           "1120-1132,1343-1395,1452-1530; flash_fwd_kernel_sm90.h:437-450")


def _fa3_num_splits_static(total_mblocks, num_n_blocks, num_m_blocks, size_one_kv_head, causal, sms=SMS, max_splits=128):
    """FA3 num_splits_heuristic (FA3:hopper/heuristics.h:31-63), scalar."""
    if total_mblocks >= 0.8 * sms:
        if size_one_kv_head > 50 * 1024 * 1024 and num_m_blocks >= sms * 2 and not causal:
            return min(-(-size_one_kv_head // (50 * 1024 * 1024)), max_splits)
        return 1
    if num_n_blocks <= 4:
        return 1
    ms = min(max_splits, sms, num_n_blocks)
    eff = []
    for s in range(1, ms + 1):
        w = total_mblocks * s / sms
        eff.append(w / np.ceil(w))
    best = max(eff)
    for s in range(1, ms + 1):
        if eff[s - 1] >= 0.85 * best:
            return s
    return 1


def fa3_sparse_mla(row, T, H, valid, topk, kv_unique_tok, graph, cite, guessed=0):
    """FlashAttention-3 Hopper fwd as called for sparse MLA: one query token per 'sequence'
    (cu_seqlens_q = arange, max_seqlen_q = 1), q = q_rope (d = 64), q_v = q_nope (dv = 512),
    one KV head, page table = top-k slots with page size 1, seqused_k = valid count.
      tile: tile_size_fwd_sm90(64, 512) = 64 x 64 (FA3:hopper/tile_size.h:15-18)
      page size 1 % kBlockN != 0 -> paged-KV non-TMA (cp.async row gather) and PackGQA on
        (FA3:hopper/flash_api.cpp:464-480): the H query heads of a token fill ceil(H/64) m-blocks
      splits: static upper bound from num_splits_heuristic with total_mblocks = h_k*m_blocks (varlen
        sets num_splits_dynamic_ptr, flash_api.cpp:1054-1060, :498-531), then per-batch dynamic
        splits in prepare_varlen_num_blocks (FA3:hopper/flash_prepare_scheduler.cu:143-163);
        batches > 992 force num_splits = 1 (flash_api.cpp:1068-1069)
      + combine kernel when split (flash_api.cpp:440-460)."""
    row = np.asarray(row)
    n = len(row)
    T = np.broadcast_to(np.asarray(T, float), (n,))
    H = np.broadcast_to(np.asarray(H, float), (n,))
    valid = np.maximum(np.broadcast_to(np.asarray(valid, float), (n,)), 1)
    graph = np.broadcast_to(np.asarray(graph), (n,))
    mb = np.maximum(cdiv(H, 64), 1)
    nb = np.maximum(cdiv(valid, 64), 1)
    nb_static = int(np.ceil(topk / 64))
    stat = {m: _fa3_num_splits_static(int(m), nb_static, int(m), int(topk * 576 * 2), True) for m in np.unique(mb)}
    s_static = np.array([stat[m] for m in mb], float)
    total = T * mb * nb
    bps = np.ceil(total * 1.1 / SMS)          # num_head = h_k = 1 with PackGQA
    s_dyn = np.clip(cdiv(nb, np.maximum(bps, 1)), 1, s_static)
    split = np.where((T <= 992) & (s_static > 1), s_dyn, 1.0)
    units = T * mb * split
    keys = nb * 64 / split
    fl = 2 * 64 * keys * (576 + 512)
    gath = units * keys * 1152
    uniq = np.minimum(gath, np.asarray(kv_unique_tok, float) * 1152)
    out_b = np.where(split > 1, T * H * 512 * 4 * split + T * H * 4 * split, T * H * 512 * 2)
    hbm = uniq + T * H * 576 * 2 + out_b + T * valid * 4
    out = [launch.frame(row, name="fa3_prepare_varlen_num_blocks", grid=1, occ=1, u_cc=np.maximum(T, 32) * 20,
                        hbm_bytes=T * 16, dep=2, graph=graph, guessed=guessed,
                        cite=FA3 + ":hopper/flash_prepare_scheduler.cu:47-210 (1 CTA for b <= 992); " + cite),
           launch.frame(row, name="fa3_fwd_sparse_mla", grid=np.minimum(units, SMS), occ=1.0, persistent=1, units=units,
                        u_tc_bf16=fl, u_sfu=64 * keys, u_cc=64 * keys * 4, skew=1.0,
                        ilp=(576 + 512) / (576 + 256), u_chain=keys / 64,
                        hbm_bytes=hbm, l2_bytes=np.maximum(gath, hbm), graph=graph, guessed=guessed,
                        cite=FA3 + ":hopper/{tile_size.h:15-18,flash_api.cpp:464-531,1054-1069}; " + FA3_ILP + "; " + cite)]
    sp = split > 1
    if sp.any():
        out.append(launch.frame(row[sp], name="fa3_fwd_combine", grid=cdiv(T[sp] * H[sp], 32), occ=4.0,
                                u_cc=32 * 512 * split[sp] * 2, hbm_bytes=(T * H * (512 * 4 + 4) * split + T * H * 512 * 2)[sp],
                                graph=graph[sp], guessed=guessed, cite=FA3 + ":hopper/flash_api.cpp:440-460 (dv > 64 -> 128 tile); " + cite))
    return out


def topk_per_row(row, rows, L, topk, graph, cite, name, guessed=0, steps=1.0):
    """One 512-thread CTA per score row, 2048-bin (11-bit) histogram passes over the row (each pass
    reads the row from global twice: histogram + collect), final sort of <= 2048 candidates in smem;
    rows with length <= topk only write indices. vLLM csrc/libtorch_stable/sampler.cu:330-545,
    728-750 (top_k_per_row_prefill); TRT cpp/tensorrt_llm/kernels/indexerTopK.cu:47,707,1126-1140 (same kernel)."""
    row = np.asarray(row)
    rows = np.maximum(np.asarray(rows, float), 1)
    L = np.maximum(np.asarray(L, float), 1)
    short = L <= topk
    rd = np.where(short, 0.0, 2.0 * steps)       # each histogram step reads the row twice (histogram + collect)
    cc = np.where(short, topk, L * 6 * rd / 2 + 2048 * 11 * 4 * steps)
    hbm = rows * np.where(short, 0, L) * 4 + rows * topk * 4
    return [launch.frame(row, name=name, grid=rows, occ=4.0, u_cc=cc, hbm_bytes=hbm,
                         l2_bytes=hbm + rows * L * 4 * np.maximum(rd - 1, 0), dep=np.where(short, 1.0, 1.0 + 2.0 * steps),
                         graph=graph, guessed=guessed, cite=cite)]


def topk_cooperative(row, rows, L, topk, graph, cite, cs):
    """vLLM cooperative_topk: grid (rows, CS) clusters of CS CTAs splitting each row, DSMEM
    histogram merge (vllm@v0.24.0:csrc/libtorch_stable/cooperative_topk.cu:16-42,94-100)."""
    row = np.asarray(row)
    rows = np.maximum(np.asarray(rows, float), 1)
    L = np.maximum(np.asarray(L, float), 1)
    cs = np.broadcast_to(np.asarray(cs, float), rows.shape)
    return [launch.frame(row, name="cooperative_topk", grid=rows * cs, occ=1.0, u_cc=L / cs * 6 + 4096 * 4,
                         hbm_bytes=rows * L * 4 + rows * topk * 4, dep=4.0, graph=graph, guessed=0, cite=cite)]


def convert_index(row, T, topk, graph, cite, name="convert_req_index_to_global", guessed=0):
    """Triton per-token index remap request-local -> global KV slot (+ valid count): grid
    (T, topk/128), reads top-k ids + block table entries, writes slots.
    vLLM vllm/v1/attention/backends/mla/sparse_utils.py triton_convert_req_index_to_global_index (BLOCK_N=128)."""
    row = np.asarray(row)
    T = np.asarray(T, float)
    return [launch.frame(row, name=name, grid=T * np.ceil(topk / 128), occ=8.0, u_cc=128 * 8,
                         hbm_bytes=T * topk * 4 * 3 + T * 8, dep=1.0, graph=graph, guessed=guessed, cite=cite)]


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


SGL_IDX_TOPK = "SGL@v0.5.14:sgl-kernel/csrc/elementwise/topk.cu:24,94-98 (fast_topk_transform_fused)"
VLLM_IDX_24 = "vllm@v0.24.0:vllm/model_executor/layers/sparse_attn_indexer.py"
VLLM_FMS = "vllm@v0.24.0:vllm/v1/attention/backends/mla/flashmla_sparse.py"
TRT_DSA = "TensorRT-LLM@v1.3.0rc20:tensorrt_llm/_torch/attention_backend/sparse/dsa.py"
TRT_ATT = "TensorRT-LLM@v1.3.0rc20:tensorrt_llm/_torch/modules/attention.py"
# SGLang DSA metadata in the timed loop (prefix > 65536, use_module_eager_dsa_context):
# AIC@e23be5a79 collect_mla_module.py:1459-1469,1828-1837 (AISim@5c0f54a5 :1517,1888-1897) call
# DeepseekSparseAttnBackend.init_forward_metadata each iteration; extend branch at
# sglang@v0.5.14:python/sglang/srt/layers/attention/dsa_backend.py:620-895,897-971.
SGL_META = "SGL@v0.5.14:python/sglang/srt/layers/attention/dsa_backend.py:620-971 (init_forward_metadata, extend)"
# SGLang decode CUDA-graph coverage mirrored by the collector (_generation_cuda_graph_enabled_for_tokens,
# AIC@e23be5a79 collect_mla_module.py:213-228,2118-2120): max_bs = 256 on H200 at tp_size < 4
# (sglang@v0.5.14 server_args.py:3187-3196; v0.5.21 arg_groups/memory_hook.py:150-158).
SGL_DECODE_MAX_BS = 256
SGL_BE_R3 = "SGL@v0.5.14:python/sglang/srt/layers/attention/dsa_backend.py"
SGL_MHA_R3 = "SGL@v0.5.14:python/sglang/srt/models/deepseek_common/attention_forward_methods/forward_mha.py"
# Framework ops on the host path of one eager DSA module call that do not launch a kernel
# (views/splits/rearrange, metadata getters, data_ptr guards, the torch.compile'd head-gate call),
# counted from sglang@v0.5.14 deepseek_common/attention_forward_methods/forward_mla.py:150-300 and
# dsa/dsa_indexer.py:468-545,600-700,1370-1560 (count approximate -> guessed=1).
SGL_BODY_HOSTOPS_IDX = 22.0
SGL_BODY_HOSTOPS_SKIP = 8.0


def _sgl_meta_launches(rows, bs, ragged, fmla_kv, mha8):
    """GPU ops + host ops of DSA init_forward_metadata (extend, prefix > 0), one tiny launch per op:
    to(int32) 1, compute_cu_seqlens 2 (cumsum+pad, dsa_backend_mtp_precompute.py:52-57), page-table
    gather 1, seqlens_expanded bs aranges + cat, cu_seqlens_q 3, _cal_indexer_k_start_end 4/request
    + 3 cats, compute_dsa_seqlens clamp 1 + cu 2, _transform_table_1_to_real 3 (page 64);
    + page_table_1_flattened cat (RAGGED or MHA fp8), + repeat_interleave (RAGGED, 2),
    + get_mla_metadata (flashmla_kv). Host ops: 2x seq_lens_cpu.max().item(), sum(), 2x tolist(),
    one .item() per request (dsa_backend.py:633,741-755,932-934; set_dsa_prefill_impl :2445-2446)."""
    rows = np.asarray(rows)
    nk = 17 + 5 * bs + (ragged | mha8) * 1 + ragged * 2 + fmla_kv * 1
    nk = nk.astype(int)
    rr = np.repeat(rows, nk)
    parts = ew(rr, 4096.0, "dsa_metadata_small_op", 0, SGL_META, guessed=0)
    parts[0]["host_ops"] = 0.0
    first = ~parts[0]["row"].duplicated()
    parts[0].loc[first, "host_ops"] = (5 + bs).astype(float)
    return parts


def dsa_module(df, phase):
    """Whole DSA attention layer forward (projections + indexer + sparse attention + o_proj)."""
    n = len(df)
    r = np.arange(n)
    fw = df["fw"].to_numpy()
    coll = df["collection"].astype(str).to_numpy()
    ks = df["kernel_source"].astype(str).to_numpy()
    op = df["op_name"].astype(str).to_numpy()
    gt = df["gemm_type"].astype(str).to_numpy()
    kvd = df["kv_cache_dtype"].astype(str).to_numpy()
    H = df["num_heads"].to_numpy(float)
    bs = df["batch_size"].to_numpy(float)
    isl = df["isl"].to_numpy(float) if phase == "context" else np.ones(n)
    step = df["step"].to_numpy(float)
    # round 2: sglang decode prefix = step (the collector appends one token to a step-token request
    # and decodes at position step: AIC@e23be5a79 collect_mla_module.py:2096-2109)
    prefix = step
    T = bs * isl
    kvlen = prefix + isl
    sg = fw == "sglang"
    # timing: sglang context eager (collect_mla_module.py:1551-1558); sglang decode graph only for
    # bs <= max_bs (round 2); vLLM / TRT-LLM graph
    if phase == "context":
        graph = np.where(sg, 0, 1)
    else:
        graph = np.where(sg & (bs > SGL_DECODE_MAX_BS), 0, 1)
    # the dual-stream overlaps run only under model_capture_mode (graph rows)
    dual = sg & (graph == 1) & (phase == "generation")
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
        kss, ops, kv8, fws, cols, duals = ks[sel], op[sel], kvd[sel] == "fp8", fw[sel], coll[sel], dual[sel]
        sgs, vls, trs = fws == "sglang", fws == "vllm", fws == "trtllm"
        dense = np.char.find(kss.astype(str), "dense_mha") >= 0
        skip = np.char.find(ops.astype(str), "skip_indexer") >= 0
        cite = f"{SGL_MLA}; AIC collector/{{sglang,vllm,trtllm}}/collect_mla_module.py"
        # 1. fused q_a + kv_a projection, norms
        p0 = len(parts)
        parts += _lin(rs, Ts, ql + kl + rope, hid, gs, g, "fused_qkv_a_proj", cite)
        parts += ew(rs, Ts * (ql + kl) * 2 * 2, "q_a_kv_a_rmsnorm", g, cite)
        qb = _lin(rs, Ts, Hs * (nope + rope), ql, gs, g, "q_b_proj", cite)
        # sglang decode under capture: q_b_proj on alt_stream, overlapped with the indexer
        # (sglang@v0.5.14 deepseek_common/attention_forward_methods/forward_mla.py:239-275)
        parts += _on_stream(qb, rs[duals], 1)
        # 2. indexer (full unless skip; k-only on dense one-shot)
        # Round 3: sglang extend with max kv_len <= index_topk takes _forward_cuda_k_only (k path + index-K store, then
        # topk_transform over a zeros [T, topk] dummy): no wq_b / head gate / q quant / logits
        # (SGL@v0.5.14:python/sglang/srt/layers/attention/dsa/dsa_indexer.py:1393-1414, :990-1020)
        sk = sgs & (phase == "context") & ~skip & ~dense & (kvl <= topk)
        full_idx = ~skip & ~dense & ~sk
        k_only = ~skip & (dense | sk)
        anyidx = full_idx | k_only
        if (anyidx & trs).any():
            # round 3: TRT pre_indexer_proj (TensorRT-LLM@v1.3.0rc20:tensorrt_llm/_torch/attention_backend/sparse/dsa.py:2426-2484;
            # rc29 sparse/dsa/indexer.py:2030-2046): hidden -> fp32 cast, ONE fused wk|weights_proj F.linear in fp32 (TF32),
            # N = index_head_dim + index heads, then indexer_k -> bf16; replaces idx_wk + idx_weights_proj below
            a = anyidx & trs
            ci_t = TRT_DSA + ":2426-2484 pre_indexer_proj (fused wk|weights_proj, fp32/TF32)"
            parts += ew(rs[a], Ts[a] * hid * (2 + 4), "idx_hidden_to_fp32", g[a], ci_t, guessed=0)
            fw_ = gemm(rs[a], Ts[a], idd + ih, hid, False, g[a], "idx_wk_weights_proj_tf32", ci_t)
            for fr_ in fw_:
                fr_["u_tc_tf32"] = fr_["u_tc_bf16"]; fr_["u_tc_bf16"] = 0.0
                fr_["hbm_bytes"] = fr_["hbm_bytes"] * 2; fr_["l2_bytes"] = fr_["l2_bytes"] * 2
            parts += fw_
            parts += ew(rs[a], Ts[a] * idd * (4 + 2), "idx_k_to_bf16", g[a], ci_t, guessed=0)
        if (anyidx & ~trs).any():
            a = anyidx & ~trs
            ci = SGL_DSA + ":470-580 (_get_q_k_bf16: wq_b, wk, k_norm, rope, hadamard), :1259 (_store_index_k_cache)"
            # Round 3: vLLM fuses wk and weights_proj into one MergedColumnParallelLinear, N = index_head_dim + index heads
            # (vllm@v0.24.0:vllm/model_executor/models/deepseek_v2.py:636-642,692,706)
            av = a & vls
            kp = []
            if (a & ~vls).any():
                kp += _lin(rs[a & ~vls], Ts[a & ~vls], idd, hid, gs[a & ~vls], g[a & ~vls], "idx_wk", ci)
            if av.any():
                kp += _lin(rs[av], Ts[av], idd + ih, hid, gs[av], g[av], "idx_wk_weights_proj",
                           "vllm@v0.24.0:vllm/model_executor/models/deepseek_v2.py:636-642,692,706")
        if anyidx.any():
            a = anyidx
            ci = SGL_DSA + ":470-580 (_get_q_k_bf16: wq_b, wk, k_norm, rope, hadamard), :1259 (_store_index_k_cache)"
            kp = [] if not (anyidx & ~trs).any() else kp
            kp += ew(rs[a], Ts[a] * idd * 2 * 3, "idx_k_norm_rope_hadamard", g[a], ci, ops_per_elem=8)
            sa = a & sgs
            if sa.any():   # Round 3: sglang _get_k_bf16 is k_norm, rotary_emb, rotate_activation: 3 launches, not 1
                kp += ew(np.repeat(rs[sa], 2), np.repeat(Ts[sa] * idd * 2 * 2, 2), "idx_k_rope_hadamard_split",
                         np.repeat(g[sa], 2), SGL_DSA + ":562-579 (_get_k_bf16: k_norm, rotary_emb, rotate_activation)", guessed=0)
            kp += ew(rs[a], Ts[a] * idd * 2 + Ts[a] * (idd + 4), "idx_k_quant_store", g[a], ci)
            # dual stream: wk + k_norm + k hadamard + index-K store on alt_stream
            # (sglang@v0.5.14 dsa/dsa_indexer.py:477-503,519-528,1383-1440; DUAL_STREAM_TOKEN_THRESHOLD 1024 :99)
            parts += _on_stream(kp, rs[a & duals], 1)
            vc = a & vls & (phase == "context")
            if vc.any():  # vLLM prefill gathers the index-K cache before the ragged logits
                parts += ew(rs[vc], bss[vc] * kvl[vc] * (idd + 4) * 2, "cp_gather_indexer_k_quant_cache", g[vc],
                            VLLM_IDX_24 + ":192-203 (v0.30.0: :523-531)", elem_bytes=1, guessed=0)
        if sk.any():
            ck = SGL_DSA + ":1007-1020 (_forward_cuda_k_only dummy logits + topk_transform)"
            parts += ew(rs[sk], Ts[sk] * topk * 4, "idx_dummy_logits_zeros", g[sk], ck, elem_bytes=4, guessed=0)
            parts += topk_radix(rs[sk], Ts[sk], np.minimum(kvl[sk], topk), topk, g[sk], SGL_IDX_TOPK + "; " + ck)
        sfc = full_idx & sgs & (phase == "context")
        if sfc.any():
            # Round 3, sglang full indexer at extend (eager): fp8 x -> bf16 for the head gate (:1490-1505, fp8 rows), the
            # torch.compile'd _get_logits_head_gate pointwise (:455-462), topk_result torch.full(-1) (_get_topk_ragged
            # :846), GetKAndS index-K gather over every request's kv (memory_pool.py:2624-2652), topk_result[:q] copy (:904)
            cr = SGL_DSA + ":794-905 (_get_topk_ragged)"
            f8x = sfc & (gs != "bfloat16")
            if f8x.any():
                parts += ew(rs[f8x], Ts[f8x] * hid * 3, "idx_gate_x_to_bf16", g[f8x], SGL_DSA + ":1490-1505", elem_bytes=1, guessed=0)
            parts += ew(rs[sfc], Ts[sfc] * ih * 4 * 3, "idx_head_gate_pointwise", g[sfc], SGL_DSA + ":455-462 (torch.compile)", guessed=0)
            parts += ew(rs[sfc], Ts[sfc] * topk * 4, "idx_topk_result_fill", g[sfc], cr, elem_bytes=4, guessed=0)
            parts += ew(rs[sfc], bss[sfc] * kvl[sfc] * (idd + 4) * 2, "idx_get_k_and_s_gather", g[sfc],
                        "SGL@v0.5.14:python/sglang/srt/mem_cache/memory_pool.py:2624-2652 (GetKAndS Triton)", elem_bytes=1, guessed=0)
            parts += ew(rs[sfc], Ts[sfc] * topk * 4 * 2, "idx_topk_result_copy", g[sfc], cr, elem_bytes=4, guessed=0)
        if full_idx.any():
            f = full_idx
            ci = SGL_DSA + ":470-560, :590-740 (_get_topk_paged), :794-975 (_get_topk_ragged)"
            parts += _lin(rs[f], Ts[f], ih * idd, ql, gs[f], g[f], "idx_wq_b", ci)
            nf = f & ~trs & ~vls   # TRT: fused into the TF32 wk GEMM; vLLM: fused into wk_weights_proj (above)
            if nf.any():
                parts += gemm(rs[nf], Ts[nf], ih, hid, False, g[nf], "idx_weights_proj", ci)
            parts += ew(rs[f], Ts[f] * ih * idd * 2 * 2, "idx_q_rope_hadamard", g[f], ci, ops_per_elem=8)
            parts += ew(rs[f], Ts[f] * ih * (idd * 3 + 8), "idx_q_quant_gate", g[f], ci)
            # round 3: TRT skip_indexer_for_short_seqs (default True; TensorRT-LLM@v1.3.0rc20:tensorrt_llm/llmapi/llm_args.py:739,860,
            # rc29 :1103; attention_backend/sparse/dsa.py:1040-1056 prepare): max kv_len <= index_topk -> no scoring / top-k,
            # the dense [T, 2048] int32 index buffer is copied instead
            tskip = f & trs & (kvl <= topk)
            if tskip.any():
                parts += ew(rs[tskip], Ts[tskip] * topk * 4 * 2, "dense_topk_index_copy", g[tskip],
                            TRT_DSA + ":1040-1056 (skip_indexer_for_short_seqs)", elem_bytes=4, guessed=0)
            f = f & ~tskip
        if full_idx.any() and f.any():
            ci = SGL_DSA + ":470-560, :590-740 (_get_topk_paged), :794-975 (_get_topk_ragged)"
            if phase == "context":
                ct = f & trs & np.isin(cols, ["trtllm/1.3.0rc20", "trtllm/1.3.0rc23"])
                if ct.any():
                    # rc20/rc23 call fp8_mqa_logits without clean_logits -> pybind default True: smxx_clean_logits writes -inf
                    # over every column outside [ks, ke) of the [T, align(sum kv + 256, 64)] logits (DeepGEMM@245dc5d6
                    # csrc/apis/attention.hpp:468,485; TRT rc20 dsa.py indexer chunk <= 32768 tokens, llm_args.py:858); rc29
                    # passes clean_logits=False (sparse/dsa/indexer.py:1602,1641)
                    width = bss[ct] * kvl[ct] + 256
                    causal = pre[ct] + (isls[ct] + 1) / 2
                    parts += ew(rs[ct], Ts[ct] * np.maximum(width - causal, 0) * 4, "smxx_clean_logits", g[ct],
                                "deepseek-ai/DeepGEMM@245dc5d6:csrc/apis/attention.hpp:468,485; deep_gemm/include/deep_gemm/impls/"
                                "smxx_clean_logits.cuh (grid num_sms, bulk stores)", elem_bytes=4, guessed=0)
                pairs = bss[f] * (isls[f] * pre[f] + isls[f] * (isls[f] + 1) / 2)
                parts += mqa_logits_ragged(rs[f], Ts[f], ih, idd, pairs, pairs, g[f], DG + ":csrc/jit_kernels/impls/smxx_fp8_mqa_logits.hpp:93-98; " + ci,
                                            kv_unique_tok=bss[f] * kvl[f])
                L = pre[f] + (isls[f] + 1) / 2
            else:
                parts += mqa_logits_paged(rs[f], bss[f], 1, ih, idd, kvl[f], bss[f] * kvl[f], g[f],
                                          DG + ":csrc/jit_kernels/impls/smxx_fp8_paged_mqa_logits.hpp:57-62,177-181; " + ci)
                L = kvl[f]
            # top-k: per engine (round 2)
            fs, fv, ft = sgs[f], vls[f], trs[f]
            Tf, gf = Ts[f], g[f]
            if fs.any():
                parts += topk_radix(rs[f][fs], Tf[fs], L[fs], topk, gf[fs], SGL_IDX_TOPK)
            if fv.any() and phase == "context":
                parts += topk_per_row(rs[f][fv], Tf[fv], L[fv], topk, gf[fv],
                                      VLLM_IDX_24 + ":247-256 ops.top_k_per_row_prefill (v0.30.0: :617); "
                                      "vllm@v0.24.0:csrc/libtorch_stable/sampler.cu:330-545,728-750", "top_k_per_row_prefill")
            if fv.any() and phase == "generation":
                v30 = cols[f][fv] == "vllm/0.30.0"
                nrow = Tf[fv]
                lim = np.where(v30, 64, 32)   # v0.24.0 sparse_attn_indexer.py:337-343; v0.30.0 indexer_topk.py:208-236
                coop = nrow <= lim
                rv, Lv, gv = rs[f][fv], L[fv], gf[fv]
                if coop.any():
                    cs = np.where(nrow[coop] <= 8, 8, 4)   # H200: no cluster-16 (cooperative_topk.cu:94-100)
                    parts += topk_cooperative(rv[coop], nrow[coop], Lv[coop], topk, gv[coop],
                                              "vllm@v0.24.0:csrc/libtorch_stable/cooperative_topk.cu:16-42,94-100; "
                                              + VLLM_IDX_24 + ":337-364 (v0.30.0 indexer_topk.py:208-236)", cs)
                if (~coop).any():
                    parts += topk_per_row(rv[~coop], nrow[~coop], Lv[~coop], topk, gv[~coop],
                                          "vllm@v0.24.0:csrc/libtorch_stable/topk.cu:36-44 persistent_topk -> FilteredTopKRaggedTransform "
                                          "(rows > 32, >=128 KB smem); one CTA per row (filter kernel internals not read: guessed)",
                                          "filtered_topk", guessed=1)
            if ft.any() and phase == "context":
                # round 3: indexerTopK prefill: grid rows, 512 threads, 2048-bin histogram, up to 4 steps that each re-read
                # the row (TensorRT-LLM@v1.3.0rc20:cpp/tensorrt_llm/kernels/indexerTopK.cu:173-380,483-508; step count on
                # the collector's random logits not derived: all 4 assumed, guessed)
                parts += topk_per_row(rs[f][ft], Tf[ft], L[ft], topk, gf[ft],
                                      TRT_DSA + ":2073-2132 torch.ops.trtllm.indexer_topk_prefill; TensorRT-LLM@v1.3.0rc20:"
                                      "cpp/tensorrt_llm/kernels/indexerTopK.cu:173-380,483-508,707", "indexer_topk_prefill",
                                      guessed=1, steps=4.0)
            if ft.any() and phase == "generation":
                # round 3: indexer_topk_decode (indexerTopK.cu:775-980): blocks per row bp = 10 when cols >= 200000; rows < 66:
                # the bp <= min(10, cols/2048) that minimises waves; else min(2, cols/2048). bp > 1: a multi-block kernel on
                # grid (rows, bp) and a merge kernel on grid rows
                rt, Lt, gt_ = rs[f][ft], L[ft], gf[ft]
                nrow = np.maximum(Tf[ft], 1)
                cap = np.maximum(np.floor(Lt / 2048), 1)
                bp_small = np.clip(np.floor(SMS / nrow), 1, np.minimum(10, cap))
                bp = np.where(Lt >= 200000, 10.0, np.where(nrow < 66, bp_small, np.minimum(2, cap)))
                cdec = (TRT_DSA + ":2300-2345 torch.ops.trtllm.indexer_topk_decode; TensorRT-LLM@v1.3.0rc20:"
                        "cpp/tensorrt_llm/kernels/indexerTopK.cu:775-980")
                parts += topk_per_row(rt, nrow * bp, Lt / bp, topk, gt_, cdec + " (multi-block part)", "indexer_topk_decode",
                                      guessed=1)
                mb = bp > 1
                if mb.any():
                    parts += topk_per_row(rt[mb], nrow[mb], (bp * topk)[mb], topk, gt_[mb], cdec + " (merge)",
                                          "indexer_topk_decode_merge", guessed=1)
        # 3. absorbed q_nope (W_UK) bmm, rope, kv-cache store
        # Round 3: vLLM 0.30 prefill with prefill_max_seq_len <= index_topk runs dense MHA (MLA common forward_mha) in place
        # of sparse MQA; the indexer still runs under graph capture (its dense-MHA early return needs a non-capturing
        # stream): vllm@v0.30.0:vllm/model_executor/layers/attention/sparse_mla_attention.py:130-138,405-421;
        # mla_attention.py:1186-1211; model_executor/layers/sparse_attn_indexer.py:457-472
        # (not for the fp8 mixed batch below 32 heads, nor for 1-token queries: those are decode tokens, no prefill
        # metadata; guessed for the threshold)
        vden = vls & (cols == "vllm/0.30.0") & (phase == "context") & (kvl <= topk) & ~dense & ~(kv8 & (Hs < 32)) & (isls > 1)
        sp = ~dense & ~vden
        if sp.any():
            parts += gemm(rs[sp], Ts[sp], kl, nope, False, g[sp], "w_uk_bmm", cite, batch=Hs[sp])
        parts += ew(rs, Ts * (Hs * rope * 2 * 2 + (kl + rope) * 2 * 2), "rope_kv_cache_store", g, cite, ops_per_elem=6)
        # 4. attention core
        valid = np.minimum(topk, kvl)
        sx = sgs & sp & (phase == "context") & (np.char.find(kss.astype(str), "flashmla_") >= 0)
        if sx.any():
            # Round 3, sglang DSA forward_extend MLA path (SGL_BE_R3 :1596-1680): concat_mla_absorb_q_general; top-k index
            # transform (RAGGED = fp8 store + flashmla_sparse + EXTEND: mask, add, where; else PAGED:
            # transform_index_page_table_prefill, :2488-2503); RAGGED kv: dequantize_k_cache_paged over every request's
            # kv when any prefix (else cat(k, k_rope)); head padding to 64 (flashmla_sparse :1938-1949) / to the
            # flashmla_kv head count (:1988-1995): new_zeros + copy
            isp = np.char.find(kss.astype(str), "flashmla_sparse") >= 0
            rag = sx & kv8 & isp
            pg = sx & ~rag
            parts += ew(rs[sx], Ts[sx] * Hs[sx] * (kl + rope) * 2 * 2, "concat_mla_absorb_q", g[sx], SGL_BE_R3 + ":1661,1685", guessed=0)
            if rag.any():
                parts += _trt_small(rs[rag], np.full(rag.sum(), 3), Ts[rag] * topk * 4 * 2, "topk_ragged_offset_where",
                                    SGL_BE_R3 + ":1620-1632")
                rp = rag & (pre > 0)
                if rp.any():
                    parts += ew(rs[rp], bss[rp] * kvl[rp] * (656 + 1152), "dequantize_k_cache_paged", g[rp],
                                SGL_BE_R3 + ":1666-1672; dsa/dequant_k_cache.py:168-289", elem_bytes=1, guessed=0)
                r0 = rag & (pre <= 0)
                if r0.any():
                    parts += ew(rs[r0], Ts[r0] * (kl + rope) * 2 * 2, "kv_cat_k_rope", g[r0], SGL_BE_R3 + ":1673", guessed=0)
            if pg.any():
                parts += ew(rs[pg], Ts[pg] * topk * 4 * 3, "transform_index_page_table_prefill", g[pg], SGL_BE_R3 + ":1633-1640",
                            elem_bytes=4, guessed=0)
            padh = sx & ((Hs % 64) != 0)
            if padh.any():
                parts += _trt_small(rs[padh], np.full(padh.sum(), 2), Ts[padh] * 64 * (kl + rope) * 2, "q_head_pad_64",
                                    SGL_BE_R3 + ":1938-1949")
        fa_v = sp & (kss == "FLASH_ATTN_MLA_SPARSE")
        fa_s = sp & sgs & (np.char.find(kss.astype(str), "_fa3") >= 0) & ~dense
        # Round 3: vLLM FLASHMLA_SPARSE with an fp8 cache and fewer than MIN_HEADS_FOR_BF16_PREFILL = 32 heads per rank
        # runs prefill as a mixed batch through the fp8 decode kernel, no upconvert (vllm@v0.24.0:
        # vllm/v1/attention/backends/mla/flashmla_sparse.py:52-63,515-520)
        vmix = (kss == "FLASHMLA_SPARSE") & kv8 & (Hs < 32)
        isprefill_kernel = sp & ~fa_v & ~fa_s & ((np.char.find(kss.astype(str), "flashmla_sparse") >= 0) |
                                                  ((kss == "FLASHMLA_SPARSE") & (((phase == "context") & ~vmix) | ~kv8)) | trs)
        kvkern = sp & ~fa_v & ~fa_s & ~isprefill_kernel
        # index remap request-local -> global slots (vLLM triton_convert_req_index_to_global_index,
        # flashmla_sparse.py:610-672, flashattn_mla_sparse.py:286-296; TRT
        # transform_local_topk_and_prepare_pool_view, modules/attention.py:2893-2901)
        cv = sp & vls
        if cv.any():
            parts += convert_index(rs[cv], Ts[cv], topk, g[cv],
                                   VLLM_FMS + ":610-672 / flashattn_mla_sparse.py:286-296 -> vllm@v0.24.0:vllm/v1/attention/backends/mla/sparse_utils.py")
        ct = sp & trs
        if ct.any():
            parts += convert_index(rs[ct], Ts[ct], topk, g[ct],
                                   TRT_ATT + ":2893-2901 transform_local_topk_and_prepare_pool_view (kernel body not read)",
                                   name="transform_local_topk_to_pool", guessed=1)
        if trs.any():  # round 3: latent_cache torch.concat [T, 576] and q_concat torch.cat [T, H, 576]
            # (TensorRT-LLM@v1.3.0rc20:tensorrt_llm/_torch/modules/attention.py:1847-1905 forward_dsa_proj, :2803-2943)
            ts_ = trs & sp
            parts += ew(rs[trs], Ts[trs] * (kl + rope) * 2 * 2, "latent_cache_concat", g[trs], TRT_ATT + ":1847-1905", guessed=0)
            if ts_.any():
                parts += ew(rs[ts_], Ts[ts_] * Hs[ts_] * (kl + rope) * 2 * 2, "q_concat_cat", g[ts_], TRT_ATT + ":2803-2943", guessed=0)
        if trs.any():  # SM90: pad q heads to a multiple of 64 (new_empty + copy) and slice-copy the output
            pad = trs & sp & (np.mod(Hs, 64) != 0)
            if pad.any():
                Hp = cdiv(Hs[pad], 64) * 64
                parts += ew(rs[pad], Ts[pad] * Hs[pad] * 576 * 2 * 2, "q_head_pad_copy", g[pad], TRT_ATT + ":2870-2890", guessed=0)
                parts += ew(rs[pad], Ts[pad] * Hs[pad] * kl * 2 * 2, "attn_out_contiguous", g[pad], TRT_ATT + ":2912-2917", guessed=0)
        if isprefill_kernel.any():
            p = isprefill_kernel
            # fp8 KV feeding the bf16 sparse prefill kernel: gather+dequant to a bf16 workspace first
            dq = p & kv8 & ~trs & ~(sgs & (phase == "context"))   # sglang extend: dequantize_k_cache_paged above (SGL_BE_R3)
            if dq.any():
                vdq = vls[dq]
                parts += ew(rs[dq], bss[dq] * kvl[dq] * (656 + (kl + rope) * 2), "kv_dequant_bf16", g[dq],
                            np.where(vdq, VLLM_FMS + ":712-730 ops.cp_gather_and_upconvert_fp8_kv_cache",
                                     "SGL@v0.5.14:python/sglang/srt/layers/attention/dsa/dequant_k_cache.py"), guessed=0)
            # Round 3: vLLM passes topk_length (valid counts from triton_convert_req_index_to_global_index,
            # vllm@v0.24.0:vllm/v1/attention/backends/mla/flashmla_sparse.py:618-633,845-851), so each query loops
            # ceil(len/64) blocks (vllm-project/FlashMLA@a6ec2ba7:csrc/sm90/prefill/sparse/phase1.cuh:80-81);
            # mean causal length over the step's queries
            vlen = np.minimum(float(topk), pre + (isls + 1) / 2)
            parts += fmla_sparse_prefill(rs[p], Ts[p], Hs[p], np.where(vls[p], np.ceil(vlen[p] / 64) * 64, float(topk)), kl + rope, g[p],
                                         FMLA + ":csrc/sm90/prefill/sparse/{config.h:23-27,phase1.cuh:46-47,81}",
                                         # Round 3: TRT calls flash_mla_sparse_fwd without topk_length (rc20
                                         # _torch/modules/attention.py:2904; rc29 attention/backends/sparse/dsa/module.py:561-563;
                                         # FlashMLA@1408756a flash_mla_interface.py:82-88 has none): every query loops all
                                         # topk/64 blocks, the -1 pads (dsa.py:2094,2143) included
                                         valid_k=np.where(trs[p], float(topk), valid[p]), guessed=1, kv_unique_tok=bss[p] * kvl[p])
        if kvkern.any():
            k_ = kvkern
            parts += fmla_sparse_decode(rs[k_], Ts[k_], 1, Hs[k_], topk, kl + rope, np.where(kv8[k_], 656, 1152), g[k_],
                                        FMLA + ":csrc/sm90/decode/sparse_fp8/{config.h:20-34,splitkv_mla.cuh:770}; api/sparse_decode.h:62",
                                        guessed=1, kv_unique_tok=np.minimum(bss[k_] * kvl[k_], Ts[k_] * valid[k_]))
        if fa_v.any():  # vLLM 0.30 FLASH_ATTN_MLA_SPARSE: FA3 varlen (round 2)
            q = fa_v
            parts += fa3_sparse_mla(rs[q], Ts[q], Hs[q], valid[q], topk, np.minimum(bss[q] * kvl[q], Ts[q] * valid[q]), g[q],
                                    "vllm@v0.30.0:vllm/v1/attention/backends/mla/flashattn_mla_sparse.py:286-327 (fa_version=3)", guessed=0)
        if fa_s.any():  # sglang fa3 decode impl: the same FA3 Hopper kernel through sgl-kernel (pin not read)
            q = fa_s
            parts += fa3_sparse_mla(rs[q], Ts[q], Hs[q], valid[q], topk, np.minimum(bss[q] * kvl[q], Ts[q] * valid[q]), g[q],
                                    "SGL@v0.5.14:python/sglang/srt/layers/attention/dsa_backend.py (fa3 decode impl, page_size=1 "
                                    "top-k page table; sgl-kernel FA3 build assumed = upstream hopper heuristics)", guessed=1)
        if sp.any():
            parts += gemm(rs[sp], Ts[sp], vd, kl, False, g[sp], "w_uv_bmm", cite, batch=Hs[sp])
        if dense.any():
            d = dense
            ntok = bss[d] * kvl[d]
            # Round 3 (MHA_ONE_SHOT, SGL_MHA_R3): forward_normal_prepare runs kv_a_layernorm apart from q_a_layernorm,
            # rotary_emb then the q[..., nope:] = q_pe write-back, then set_mla_kv_buffer (3 launches where the
            # common list has one rope_kv_cache_store)
            Td = Ts[d]
            parts += ew(rs[d], Td * kl * 2 * 2, "kv_a_layernorm", g[d], SGL_MHA_R3 + ":232", guessed=0)
            parts += ew(rs[d], Td * Hs[d] * rope * 2 * 2, "q_pe_writeback", g[d], SGL_MHA_R3 + ":254-255", guessed=0)
            parts += ew(rs[d], Td * (kl + rope) * 2 * 2, "set_mla_kv_buffer", g[d], SGL_MHA_R3 + ":257,455-470", guessed=0)
            # prefix > 0: the whole prefix + extend latent is fetched back from the pool (:258-279)
            hp = d & (pre > 0)
            f8 = hp & kv8
            b16 = hp & ~kv8
            if f8.any():   # fp8 DSA cache (656 B/token) -> bf16 (1152 B/token), then kv_a .contiguous() (:504-528, :525)
                nt8 = bss[f8] * kvl[f8]
                parts += ew(rs[f8], nt8 * (656 + 1152), "dequantize_k_cache_paged", g[f8],
                            "SGL@v0.5.14:python/sglang/srt/layers/attention/dsa/dequant_k_cache.py:168-289", elem_bytes=1, guessed=0)
                parts += ew(rs[f8], nt8 * kl * 2 * 2, "kv_a_contiguous", g[f8], SGL_MHA_R3 + ":525", guessed=0)
            if b16.any():  # fetch_mha_one_shot_kv_indices: zeros, cumsum, slice copy, triton kv-indices; get_mla_kv_buffer
                nt16 = bss[b16] * kvl[b16]
                parts += _trt_small(rs[b16], np.full(b16.sum(), 3), 4096.0, "mha_one_shot_indptr",
                                    "SGL@v0.5.14:python/sglang/srt/model_executor/forward_batch_deepseek_mha_mixin.py:189-215")
                parts += ew(rs[b16], nt16 * 4 * 2, "create_flashinfer_kv_indices_triton", g[b16],
                            "SGL@v0.5.14:python/sglang/srt/model_executor/forward_batch_deepseek_mha_mixin.py:203-211", elem_bytes=4, guessed=0)
                parts += ew(rs[b16], nt16 * (kl + rope) * 2 * 2, "get_mla_kv_buffer", g[b16], SGL_MHA_R3 + ":481-490", guessed=0)
            parts += _lin(rs[d], ntok, Hs[d] * (nope + vd), kl, gs[d], g[d], "kv_b_proj_all_tokens", cite)
            # _concat_and_cast_mha_k (:530-570): H 128 / nope 128 / rope 64 -> concat_mla_k; all powers of 2 ->
            # concat_and_cast_mha_k_triton; else new_empty + two slice copies (GLM-5 nope 192)
            ispow = lambda x: (x > 0) & ((x.astype(np.int64) & (x.astype(np.int64) - 1)) == 0)
            two = ~(ispow(Hs[d]) & ispow(np.full(d.sum(), float(nope))) & ispow(np.full(d.sum(), float(rope))))
            parts += ew(rs[d], ntok * Hs[d] * (nope * 2 * 2 + np.where(two, 0, rope * 2)) + np.where(two, 0, ntok * rope * 2), "k_concat_rope", g[d],
                        SGL_MHA_R3 + ":530-570")
            if two.any():
                parts += ew(rs[d][two], (ntok * Hs[d] * rope * 2 * 2)[two], "k_rope_slice_copy", g[d][two],
                            SGL_MHA_R3 + ":566-568 (fallback slice copies)", guessed=0)
            parts += fa3_dense_causal(rs[d], bss[d], isls[d], pre[d], Hs[d], nope + rope, vd, g[d],
                                      "flash-attention hopper varlen fwd via sgl-kernel flash_attn_varlen_func (sglang fa3 backend; "
                                      "sgl-kernel FA3 pin not read), tile guessed")
        if vden.any():
            q = vden
            cv = "vllm@v0.30.0:vllm/model_executor/layers/attention/mla_attention.py:3141-3260 (forward_mha)"
            parts += _lin(rs[q], Ts[q], Hs[q] * (nope + vd), kl, gs[q], g[q], "kv_b_proj_new_tokens", cv)
            parts += ew(rs[q], Ts[q] * Hs[q] * ((nope + rope) * 2 + nope * 2), "concat_k_nope_k_pe", g[q], cv, guessed=0)
            hp = q & (pre > 0)
            if hp.any():   # _compute_prefill_context: gather (+ fp8 upconvert), kv_b_proj, concat, FA with lse, merge
                ntp = bss[hp] * pre[hp]
                parts += ew(rs[hp], ntp * (np.where(kv8[hp], 656, 1152) + (kl + rope) * 2), "gather_and_maybe_dequant_cache",
                            g[hp], cv, elem_bytes=1, guessed=0)
                parts += _lin(rs[hp], ntp, Hs[hp] * (nope + vd), kl, gs[hp], g[hp], "kv_b_proj_context", cv)
                parts += ew(rs[hp], ntp * Hs[hp] * ((nope + rope) * 2 + nope * 2), "concat_k_context", g[hp], cv, guessed=0)
                parts += ew(rs[hp], Ts[hp] * Hs[hp] * vd * 4 * 3, "merge_attn_states", g[hp], cv, guessed=0)
            if (q & ~hp).any():
                n0 = q & ~hp
                parts += ew(rs[n0], Ts[n0] * Hs[n0] * vd * 2 * 2, "output_copy", g[n0], cv, guessed=0)
            parts += fa3_dense_causal(rs[q], bss[q], isls[q], pre[q], Hs[q], nope + rope, vd, g[q],
                                      cv + "; FA3 varlen new tokens (causal) + context chunks (with lse)")
        # 5. output projection
        parts += _lin(rs, Ts, hid, Hs * vd, gs, g, "o_proj", cite)
        # 6. sglang eager rows: framework ops on the host path (round 2)
        eg = sgs & (g == 0)
        if eg.any():
            _host_ops_on(parts[p0:], rs[eg], np.where(skip[eg], SGL_BODY_HOSTOPS_SKIP, SGL_BODY_HOSTOPS_IDX))
            for fr in parts[p0:]:
                fr.loc[fr["row"].isin(rs[eg]) & (fr["host_ops"] > 0), "guessed"] = 1
        if phase == "context":
            mt = sgs & (pre > 65536)
            if mt.any():
                impl_sparse = np.char.find(kss.astype(str), "flashmla_sparse") >= 0
                ragged = mt & kv8 & impl_sparse
                parts += _sgl_meta_launches(rs[mt], bss[mt], ragged[mt].astype(int),
                                            (np.char.find(kss.astype(str), "flashmla_kv") >= 0)[mt].astype(int),
                                            (dense & kv8)[mt].astype(int))
    return _recite(cat(parts), df, "sparse_attention")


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
    return _recite(cat(mqa_logits_ragged(r, bs * isl, 32, 128, pairs, pairs, 1,
                                 DG + ":csrc/jit_kernels/impls/smxx_fp8_mqa_logits.hpp:93-98; " + AIC_GLM5 + ":199-260",
                                 kv_unique_tok=bs * (pre + isl))), df, "sparse_attention")


def glm5_topk(df):
    """sgl_kernel.fast_topk_transform_fused (SGLANG_DSA_FUSE_TOPK default): one CTA per query row,
    row length = causal kv length (glm5_dsa_sparse_modules.py:300-470). flat = all-zero scores."""
    r = np.arange(len(df))
    bs, isl, pre = (df[c].to_numpy(float) for c in ("batch_size", "isl", "step"))
    flat = df["score_mode"].astype(str).to_numpy() == "flat"
    # round 3: the same radix body as DSV4 v1 (sglang@v0.5.14:sgl-kernel/csrc/elementwise/topk.cu:90-252, adapted from
    # TileLang topk_selector): TopK 2048, kThreadsPerBlock 1024 (:23-24), refine buffer kSmem/8 = 4096 per round (:38,96);
    # topk_transform_prefill_kernel / _decode_kernel (:300-350 / :269-298), grid = rows (:65), 2 CTAs/SM (1024 threads).
    # Row lengths = past + i + 1 per request (AIC glm5_dsa_sparse_modules.py:266-272); score chunking above 8e6
    # elements (:183-208) splits only shapes beyond the 0.2 x free-memory budget and is not modelled (guessed).
    nl, sl, lm = c4_row_stats(pre + 1, isl, 2048, ratio=1)
    return _recite(cat(topk_v1_dsv4(r, bs * isl, nl * bs, sl * bs, lm, 2048, 1024, flat, 1,
                                    "SGL@v0.5.14:sgl-kernel/csrc/elementwise/topk.cu:23-24,38,65,90-252,300-350; " + AIC_GLM5 + ":259-470",
                                    name="fast_topk_transform_fused", buf=4096.0, occ=2.0,
                                    src="sglang@v0.5.14:sgl-kernel/csrc/elementwise/topk.cu (radix as topk_v1)")), df, "sparse_attention")


def glm5_dsa_attn(df):
    """flash_mla_sparse_fwd: q [M,64,576] bf16, kv bf16 [bs*seg,1,576], indices [M,1,2048] padded -1,
    no topk_length -> kernel iterates all 2048 (glm5_dsa_sparse_modules.py:475-505)."""
    r = np.arange(len(df))
    bs, isl, pre = (df[c].to_numpy(float) for c in ("batch_size", "isl", "step"))
    valid = np.minimum(2048, pre + isl)
    return _recite(cat(fmla_sparse_prefill(r, bs * isl, 64, 2048, 576, 1,
                                   FMLA + ":csrc/sm90/prefill/sparse/{config.h:23-27,phase1.cuh:46-47,81}; " + AIC_GLM5 + ":475-505",
                                   valid_k=valid, guessed=0, kv_unique_tok=bs * valid)), df, "sparse_attention")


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
    # round 3: exact scheduler task count from the collectors' context_lens (sglang per request, vLLM packed rows)
    nt = np.where(vl, paged_c4_tasks(pre, M), bs * paged_c4_tasks(pre, isl))
    return _recite(cat(mqa_logits_paged(r, M, 1, 64, 128, ctx, uniq, 1,
                                DG + ":csrc/jit_kernels/impls/smxx_fp8_paged_mqa_logits.hpp:57-62,177-181; " + AIC_DSV4K + ":428-487",
                                ntask=nt)), df, "sparse_attention")


def topk_v2_dsv4(ri, R, Lv, Lm, tk, fl, g21, cite2):
    """sglang topk_transform_512_v2 / topk_transform_paged_v2 frames (rows R, mean row length Lv, max Lm, topk tk,
    all-tie rows fl, 0.5.21 rows g21). Shared by the calibration table and the DSV4 modules."""
    parts = []
    short = Lm <= 16384
    if short.any():
        # round 3: RegisterTopK::run (sglang@v0.5.14:python/sglang/jit_kernel/include/sgl_kernel/deepseek_v4/topk/
        # register.cuh:39-294; launch_bounds(1024, 2) topk_v2.cuh:61): 16 scores per thread held in registers (4
        # independent float4 loads, :67-74), 12-bit histogram by shared atomics (:87-98), block scan (warp shuffles
        # + 2 __syncthreads, :111-149), one scatter pass (:153-215), page transform (:296-299). When the threshold
        # bin overflows K (need_tiebreak, :156: every flat row) and num_ties = min(num_equal, kMaxTies 1024) > 64,
        # the block-level path (:276-293) has each of the 32 warps rank num_ties/32 targets against all num_ties
        # ties (smem reads + compares, then a 5-round warp reduce_sum per target): O(num_ties^2) work at any length.
        # 0.5.21 rewrote v2 (topk_v2.cuh +829/-346): same structure assumed there, guessed=1.
        q = short
        # tie-break only when the tied threshold bin overflows K: need_tiebreak = num_equal + num_above > K (kMaxTolerance 0,
        # register.cuh:19,156); a row with length <= K takes the trivial path (topk_v2.cuh:238,302,330)
        nt_ = np.where(fl[q] & ~g21[q] & (Lv[q] > tk[q]), np.minimum(Lv[q], 1024.0), 0.0)
        # per inner iteration: LDS.64 tie, 2 FSETP + ISETP + select (is_greater), add, loop IADD/ISETP/BRA ~ 10 issue slots.
        # Round 3: u_cc is in FP32 ops with FMA = 2 (SCHEMA.md u_cc; priced against the 67 TF FMA peak, launch.py:137), so one
        # issued lane-instruction is 2 ops: the block tie loop (register.cuh:276-293) is num_ties^2 lane-iterations x 10
        # instructions = 20 ops each (the earlier count priced it at half the issue rate)
        tie_cc = nt_ * nt_ * 10 * 2 + nt_ * 5 * 2 * 2
        tie_chain = np.where(nt_ > 64, nt_ / 32 * 5, 0.0)    # per warp: targets x 5 dependent shuffle rounds
        parts.append(launch.frame(ri[q], name="topk_v2_short", grid=R[q], occ=2.0,
                                  u_cc=Lv[q] * 10 + tk[q] * 4 + tie_cc, u_gdep=2.0, u_chain=2.0 + tie_chain,
                                  hbm_bytes=R[q] * (Lv[q] * 4 + tk[q] * 8 + tk[q] / 64 * 4),
                                  graph=1, guessed=g21[q].astype(int),
                                  cite=cite2 + " (topk_short_transform); sglang@v0.5.14:python/sglang/jit_kernel/include/"
                                       "sgl_kernel/deepseek_v4/topk/register.cuh:39-299 (register top-k, tie path :156,276-293)"))
    lg = ~short
    if lg.any():
        cs = 8.0
        fused = lg & (R <= 15)
        if fused.any():
            q = fused
            parts.append(launch.frame(ri[q], name="topk_v2_fused_cluster", grid=R[q] * cs, occ=1.0,
                                      u_cc=Lv[q] / cs * 6, hbm_bytes=R[q] * Lv[q] * 4 + R[q] * tk[q] * 8, dep=4.0,
                                      graph=1, guessed=g21[q].astype(int), cite=cite2 + " (topk_fused_transform, cluster 8)"))
        st = lg & ~fused
        if st.any():
            q = st
            parts.append(launch.frame(ri[q], name="topk_v2_plan", grid=1, occ=1.0, u_cc=R[q] * 20, hbm_bytes=R[q] * 20,
                                      dep=2.0, graph=1, guessed=g21[q].astype(int), cite=cite2 + " (plan kernel :119-210)"))
            parts.append(launch.frame(ri[q], name="topk_v2_stage1_cluster", grid=15 * cs, occ=1.0, persistent=1,
                                      units=R[q] * cs, u_cc=Lv[q] / cs * 6, hbm_bytes=R[q] * Lv[q] * 4, dep=4.0,
                                      graph=1, guessed=g21[q].astype(int), cite=cite2 + " (topk_combine_preprocess, 15 clusters x 8)"))
            parts.append(launch.frame(ri[q], name="topk_v2_stage2", grid=R[q], occ=2.0, u_cc=8192.0,
                                      hbm_bytes=R[q] * tk[q] * 8 * 2, dep=2.0, graph=1, guessed=g21[q].astype(int),
                                      cite=cite2 + " (topk_combine_transform)"))
    return parts


def dsv4_topk_calib(df):
    """sglang topk_transform_512 (v1, context) / _v2 (decode), rows = bs*isl, row length = causal//4,
    topk = index_topk (512 Flash / 1024 Pro) (AIC deepseekv4_sparse_modules.py:1094-1215). Rows with
    c4 <= topk are 0 and dropped by load. Round 2, from the kernels of each collection:
    v1: one CTA per row; CTA = SGL_TOPK threads at 0.5.14 (topk_v1.cuh:14-19 kTopKBlockSize=SGL_TOPK),
        1024 threads at 0.5.21 (kernels/jit/csrc/deepseek_v4/topk_v1.cuh:26,348); 64 KB smem -> 3 CTAs/SM
        at 512 threads, 2 at 1024.
    v2 (0.5.14 topk_v2.cuh:440-490): max_len <= 16384 (Register kMax1PassLength = 4*4*1024,
        register.cuh:16-22): topk_short_transform, one 1024-thread CTA per row (2/SM); else rows <= 15:
        fused cluster kernel grid (rows, 8); else persistent 15 clusters x 8 (stage 1) + per-row stage 2.
        0.5.21 v2 was rewritten (cluster 16 for small batch, topk_v2.cuh:764-790): same three-path
        structure assumed, guessed=1."""
    r = np.arange(len(df))
    bs, isl, pre = (df[c].to_numpy(float) for c in ("batch_size", "isl", "step"))
    sm = df["score_mode"].astype(str).to_numpy()
    ks = df["kernel_source"].astype(str).to_numpy()
    coll = df["collection"].astype(str).to_numpy()
    flat = np.char.find(sm.astype(str), "flat") >= 0
    topk = np.where(df["model"].astype(str).str.contains("Pro").to_numpy(), 1024, 512)
    # Round 3: the row length is causal // 4 (integer, per the docstring's collector reading), so the longest row is
    # floor((pre + isl) / 4): step 65536 decode rows have length 16384 = kMax1PassLength and take the short path
    Lmax = np.maximum(np.floor((pre + isl) / 4), 1)
    L = np.minimum(np.maximum((pre + (isl + 1) / 2) / 4, 1), Lmax)
    rows = bs * isl
    v21 = coll == "sglang/0.5.21"
    parts = []
    v1 = ks == "topk_transform_v1"
    if v1.any():
        # round 3: per-row radix structure (topk_v1_dsv4); row lengths per request from the collector's seq_lens
        thr = np.where(v21[v1], 1024, topk[v1])
        nl, sl, lm = c4_row_stats(pre[v1], isl[v1], topk[v1])
        parts += topk_v1_dsv4(r[v1], rows[v1], nl * bs[v1], sl * bs[v1], lm, topk[v1], thr, flat[v1], 1,
                              AIC_DSV4K + ":1094-1215 (rows bs*isl, seq_lens causal//4 per request, page_size 64)")
    v2 = ~v1
    if v2.any():
        ri, R, Lv, Lm, tk, fl, g21 = r[v2], rows[v2], L[v2], Lmax[v2], topk[v2], flat[v2], v21[v2]
        cite2 = "SGL@v0.5.14:python/sglang/jit_kernel/csrc/deepseek_v4/topk_v2.cuh:440-490; register.cuh:16-22; " + AIC_DSV4K + ":1094-1215"
        parts += topk_v2_dsv4(ri, R, Lv, Lm, tk, fl, g21, cite2)
    return _recite(cat(parts), df, "sparse_attention")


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


def _projections(r, T, Hq, kvh, nidx, gfp8, graph, fw, pre, coll=None):
    """qkv(+index) projection, qk-norm+rope(+cache insert), o_proj; pre=True: before attention.
    Round 2, per engine (audit msa FIX entries):
      vLLM     one fused qkv|index_q|index_k GEMM + fused Gemma qk-norm/rope/insert
               (vllm@v0.24.0:vllm/models/minimax_m3/nvidia/model.py:176-230)
      sglang   qkv_proj N=(Hq+2kvh)*128 and index_qkv_proj N=(nidx+1)*128, both at gemm_type
               (sglang@v0.5.16:python/sglang/srt/models/minimax_m3.py:523-565), fused qk-norm+rope
      TRT rc23 qkv_proj at gemm_type + bf16 index_q_proj N=4*128 + bf16 index_k_proj N=128
               (quant_config=None, TensorRT-LLM@v1.3.0rc23:tensorrt_llm/_torch/models/modeling_minimaxm3.py:720-740),
               separate RMSNorms (q, k, index_q, index_k) and RoPE launches (q/k, index q/k)
      TRT rc29 qkv_proj + one bf16 index_qk_proj N=(4+1)*128
               (TensorRT-LLM@v1.3.0rc29:tensorrt_llm/_torch/models/modeling_minimaxm3.py:1065-1090), separate norm/rope"""
    out = []
    coll = np.full(len(r), "", object) if coll is None else np.asarray(coll)
    sg, vl, tr = fw == "sglang", fw == "vllm", fw == "trtllm"
    t23 = tr & (coll == "trtllm/1.3.0rc23")
    t29 = tr & ~t23
    cite = C_AIC.format(fw="sglang") + "; sglang@v0.5.16:python/sglang/srt/models/minimax_m3.py:523-565 (qkv_proj + index_qkv_proj)"
    C_V = "vllm@v0.24.0:vllm/models/minimax_m3/nvidia/model.py:176-230 (fused qkv|index proj, fused qk-norm rope insert)"
    C_T23 = "TensorRT-LLM@v1.3.0rc23:tensorrt_llm/_torch/models/modeling_minimaxm3.py:720-740"
    C_T29 = "TensorRT-LLM@v1.3.0rc29:tensorrt_llm/_torch/models/modeling_minimaxm3.py:1065-1090"
    Nqkv = (Hq + 2 * kvh) * M3_HD
    Nidx = (nidx + 1) * M3_IDX_D
    if pre:
        q8 = gfp8
        if q8.any():
            out += ew(r[q8], T[q8] * M3_HIDDEN * 3, "act_quant_fp8", graph[q8], cite + " (per-token-group fp8 quant)")
        if vl.any():
            out += _gemm(r[vl], T[vl], (Nqkv + Nidx)[vl], M3_HIDDEN, gfp8[vl], graph[vl], "qkv_index_proj", C_V)
            out += ew(r[vl], (T * (Nqkv + Nidx) * 2 * 2)[vl], "qknorm_rope_insert", graph[vl], C_V, ops_per_elem=8)
        if sg.any():
            out += _gemm(r[sg], T[sg], Nqkv[sg], M3_HIDDEN, gfp8[sg], graph[sg], "qkv_proj", cite)
            out += _gemm(r[sg], T[sg], Nidx[sg], M3_HIDDEN, gfp8[sg], graph[sg], "index_qkv_proj", cite)
            out += ew(r[sg], (T * (Nqkv + Nidx) * 2 * 2)[sg], "qknorm_rope", graph[sg], cite + " (fused qk-norm rope)", ops_per_elem=8)
        if tr.any():
            out += _gemm(r[tr], T[tr], Nqkv[tr], M3_HIDDEN, gfp8[tr], graph[tr], "qkv_proj",
                         np.where(t23[tr], C_T23, C_T29)[0] if (t23[tr].all() or t29[tr].all()) else C_T23 + " / " + C_T29)
            nf = np.zeros(len(r), bool)
            if t23.any():
                out += _gemm(r[t23], T[t23], 4 * M3_IDX_D + 0 * T[t23], M3_HIDDEN, nf[t23], graph[t23], "index_q_proj_bf16", C_T23)
                out += _gemm(r[t23], T[t23], M3_IDX_D + 0 * T[t23], M3_HIDDEN, nf[t23], graph[t23], "index_k_proj_bf16", C_T23)
            if t29.any():
                out += _gemm(r[t29], T[t29], 5 * M3_IDX_D + 0 * T[t29], M3_HIDDEN, nf[t29], graph[t29], "index_qk_proj_bf16", C_T29)
            ct = np.where(t23, C_T23, C_T29)[tr]
            for nm, w in (("q_rmsnorm", Hq * M3_HD), ("k_rmsnorm", kvh * M3_HD), ("index_q_rmsnorm", 4 * M3_IDX_D),
                          ("index_k_rmsnorm", M3_IDX_D)):
                out += ew(r[tr], (T * w * 2 * 2 + 0 * T)[tr], nm, graph[tr], ct[0] + " (separate norm)")
            out += ew(r[tr], (T * (Hq + kvh) * M3_HD * 2 * 2)[tr], "qk_rope", graph[tr], ct[0] + " (separate rope)", ops_per_elem=6)
            out += ew(r[tr], (T * 5 * M3_IDX_D * 2 * 2 + 0 * T)[tr], "index_qk_rope", graph[tr], ct[0] + " (separate rope)", ops_per_elem=6)
        store = ~vl
        if store.any():
            out += ew(r[store], T[store] * (2 * kvh[store] * M3_HD + M3_IDX_D) * 2 * 2, "kv_index_cache_store", graph[store],
                      "sglang@v0.5.16:python/sglang/srt/layers/attention/minimax_sparse_backend.py:283-291 set_fused_kv_index_buffer")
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
    out = _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, True, df["collection"].to_numpy()[r])
    nblk = cdiv(L, M3_BLK)
    # 1) index block score: grid (cdiv(max_q, 64), batch*num_idx_heads)
    #    VLLM index_topk.py:678-680 (BLOCK_SIZE_Q=64); SGL prefill/flash_with_topk_idx.py:488-491 (autotuned 64/128)
    nqb = cdiv(isl, 64)
    islp = nqb * 64
    kv_mean = step + (islp + 64) / 2
    kv_max = step + islp
    units = nqb * bs * nidx
    pairs_u = 64 * kv_mean
    coll = df["collection"].astype(str).to_numpy()[r]
    s16 = sg & (coll == "sglang/0.5.16")
    if s16.any():  # Round 3: 0.5.16 eager metadata per forward: 7 ops for cu_seqlens (zeros, to, cumsum, to, cat, 2x
        # .to(int32); backend.py:299-311) + 10 in get_cu_seqblocks (2 zeros_like, diff, 2x(add, floordiv), 2 copies,
        # 2 cumsum_; common/utils.py:163-184, cache keyed on a fresh tensor -> misses). 0.5.21 caches the result per
        # forward_batch (v0.5.21 minimax_sparse_backend.py:1439-1469), reset only in init_forward_metadata (outside the
        # timed loop): no ops. o is already contiguous (backend.py:365): no copy.
        rs = np.repeat(r[s16], 17)
        out += ew(rs, 4096.0, "sparse_meta_small_op", 0, "sglang@v0.5.16:python/sglang/srt/layers/attention/minimax_sparse_backend.py:299-311; "
                    "python/sglang/kernels/ops/attention/minimax_sparse/common/utils.py:163-184", guessed=0)
    if sg.any():  # torch.full(-inf) score [nidx, total_q, max_blocks] fp32 (SGL prefill/flash_with_topk_idx.py:480)
        out += ew(r[sg], (nidx * T * nblk * 4)[sg], "score_fill", g[sg], C_SGL + "/prefill/flash_with_topk_idx.py:480")
    # Round 3: every CTA walks the kv blocks 0 .. its causal limit (BLOCK_SIZE_K 128: the BK=64 configs fail the
    # static_assert at :118 and autotune drops them); per trip the slot ids load and then the K gather that depends
    # on them (:186-201): 2 dependent global round trips per trip; DISABLE_INDEX_VALUE (collector) -> no V
    trips = kv_mean / 128.0
    out.append(launch.frame(r, name="index_block_score", grid=units, occ=2.0, units=units,
                            u_tc_bf16=2 * pairs_u * M3_IDX_D, u_cc=pairs_u * 4, u_gdep=2 * trips, skew=kv_max / kv_mean,
                            hbm_bytes=bs * L * M3_IDX_D * 2 + T * nidx * M3_IDX_D * 2 + nidx * T * nblk * 4,
                            l2_bytes=units * kv_mean * M3_IDX_D * 2 + nidx * T * nblk * 4,
                            graph=g, guessed=1,
                            cite=np.where(sg, C_SGL + "/prefill/flash_with_topk_idx.py:487-491", C_VLLM + "/index_topk.py:678-680")))
    # 2) top-k over blocks: grid (max_query_len, batch, num_idx_heads); bitonic in Triton
    units = isl * bs * nidx
    if sg.any():
        out += ew(r[sg], (nidx * T * M3_TOPK * 4)[sg], "topk_idx_fill", g[sg], C_SGL + "/prefill/flash_with_topk_idx.py:535")
    # Round 3 (C_SGL/prefill/flash_with_topk_idx.py:276-292,350-397; common/utils.py:233-262): one CTA per (token, head),
    # trips = cdiv(valid blocks, BK), each trip a full bitonic sort of BK scores, log2(BK)(log2(BK)-1)/2 + 2 log2(BK)
    # compare-exchange rounds, each a cross-warp exchange (barrier). The autotune key is BLOCK_SIZE_T only, so the config
    # is fixed at the first (smallest) shape the collector sweeps: BK = 64 (2 warps) assumed -> 27 rounds/trip (guessed)
    vb = cdiv(step + isl / 2 + M3_BLK, M3_BLK)
    tk_trips = cdiv(vb, 64)
    out.append(launch.frame(r, name="block_topk", grid=units, occ=8.0, units=units,
                            u_cc=tk_trips * 64 * 27 * 6, u_chain=tk_trips * 27, skew=cdiv(nblk, 64) / tk_trips,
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
                            # Round 3: min(16, valid) trips, each top-k index -> slot ids -> K/V gather (topk_sparse.py:181-230)
                            u_gdep=3 * ksel_mean / M3_BLK,
                            skew=ksel_max / ksel_mean, hbm_bytes=hbm, l2_bytes=gath + hbm, graph=g, guessed=1,
                            cite=np.where(sg, C_SGL + "/prefill/topk_sparse.py:305-312", C_VLLM + "/sparse_attn.py:466-467")))
    # Round 3: each sglang prefill Triton kernel is issued through @triton.heuristics -> @triton.autotune -> @triton.jit
    # (sglang@v0.5.16 prefill/flash_with_topk_idx.py:12,19,61 and :276,277,293; topk_sparse.py:12,27,43; v0.5.21
    # :25,32,74 / :304,305,321; topk_sparse.py:25,41,75): Heuristics.run and Autotuner.run are two Python dispatch
    # layers above the JITFunction launch (eager rows: host_ops 2 each)
    for fr in out:
        m = fr["name"].isin(["index_block_score", "block_topk", "sparse_gqa_fwd"]).to_numpy() & np.isin(fr["row"].to_numpy(), r[sg])
        if m.any():
            fr.loc[m, "host_ops"] = fr.loc[m, "host_ops"].to_numpy() + 2.0
    out += _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, False, df["collection"].to_numpy()[r])
    return out


def _triton_decode(r, df, graph):
    fw, Hq, kvh, nidx, bs, isl, step, L, T, ekv, gfp8 = [a[r] for a in _geom_msa(df, "generation")]
    g = graph[r]
    ks = df["kernel_source"].to_numpy().astype(str)[r]
    sg = fw == "sglang"
    out = _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, True, df["collection"].to_numpy()[r])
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
    out += _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, False, df["collection"].to_numpy()[r])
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
    out = _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, True, df["collection"].to_numpy()[r])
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
    out += _projections(r, T, Hq, kvh, nidx, gfp8, g, fw, False, df["collection"].to_numpy()[r])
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
    return _recite(_lower(df, "context"), df.reset_index(drop=True), "msa")


def msa_generation(df):
    return _recite(_lower(df, "generation"), df.reset_index(drop=True), "msa")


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
    cite = (VLLM_FM + ":237-347 (_forward_prefill)") if fw == "vllm" else \
        "sglang@v0.5.21:python/sglang/srt/layers/attention/deepseek_v4_backend.py (_forward_prefill_sparse)"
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
    # Round 3: the sglang 0.5.21 collector's TP simulation does not reach the model. _tp_load_model_patch sets
    # ps._TP.world_size and dp_attention._ATTN_TP_SIZE (AISimulate@5c0f54a5 collector/sglang/collect_dsv4_attn.py:564-627),
    # but sglang 0.5.21 DeepseekV4 attention reads get_parallel().attn_tp_size (models/deepseek_v4.py:766-782), which
    # resolves from the published parallel config / process-group stamp (runtime_context.py:375-405), not from
    # _ATTN_TP_SIZE; the ServerArgs carry tp_size=1 (collect_dsv4_attn.py:890). So n_local_heads = n_heads and
    # wq_b / wo_a / wo_b are built unsharded (:863-913) at every persisted num_heads (= native // tp, :1257-1276, whose
    # cross-check reads n_heads and cannot see it). At 0.5.14 get_parallel().attn_tp_size reads
    # get_attn_tensor_model_parallel_world_size() = get_attn_tp_group().world_size live at construction
    # (runtime_context.py@v0.5.14:85-87,152-153; distributed/parallel_state.py@v0.5.14:2277-2279), inside the patched
    # load_model (the 0.5.14 rows scale with num_heads; the 0.5.21 rows do not, 0.5.21 Flash 113 us / Pro 205 us bf16 at
    # every num_heads, bs <= 8, step <= 1024).
    full = (fw == "sglang") & (coll == "sglang/0.5.21")
    h = np.where(full, g["Hn"], h)
    tp = np.where(full, 1.0, tp)
    r = df["compress_ratio"].to_numpy(float)
    fp8 = (df["gemm_type"].to_numpy() == "fp8_block")
    gl = np.maximum(np.floor(g["G"] / tp), 1)        # local o_groups
    Hq = np.where(h <= 64, 64.0, 128.0)              # FlashMLA h_q pad (sglang deepseek_v4.py:957-961; vllm flashmla.py:59-66)
    pmean, swa, extra, c4 = _lens(P, isl, r, g["K"], g["W"])
    csa = r == 4
    # round 2: side streams. vLLM (every phase): attn_gemm_parallel_execute puts the compressor kv-score,
    # indexer weights_proj and indexer compressor kv-score GEMMs on aux streams 0..2 when T <= 1024
    # (vllm@v0.24.0:vllm/models/deepseek_v4/attention.py:368-431, VLLM_MULTI_STREAM_GEMM_TOKEN_THRESHOLD
    # 1024 envs.py:1817); attention_impl runs the indexer on aux 0 and the compressor on aux 1 while
    # wq_b + kv insert run on the default stream (:433-500). sglang: only under capture (decode) and
    # x.shape[0] <= 64 on H200: indexer and compressor on their own alt streams
    # (sglang@v0.5.14:python/sglang/srt/models/deepseek_v4.py:358-367,555-610,929-938).
    # TRT-LLM: do_multi_stream unset in the collector -> serial (audit).
    vl = fw == "vllm"
    sgms = (fw == "sglang") & gen & (T <= 64)
    gpar = vl & (T <= 1024)
    s_idx = np.where(vl, 1, np.where(sgms, 3, 0))
    s_cmp = np.where(vl & csa, 2, np.where(vl, 1, np.where(sgms, 2, 0)))
    def stream_by(frames, svec):
        for k in np.unique(svec[svec > 0]):
            _on_stream(frames, row[svec == k], int(k))
        return frames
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
    parts += stream_by(lin(allr, T, 2 * coff * 512, g["D"], np.zeros(n, bool), "compressor_wkv_gate",
                           "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/compressor.py:369-380,441-447"),
                       np.where(gpar, 1, np.where(sgms, 2, 0)))
    parts += stream_by(ew(row, T * 2 * coff * 512 * 4 + bs * np.ceil(isl / r + 1) * BPT, "compress_norm_rope_quant_store", 1,
                          "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/compressor.py:455-470 forward_compress (fused Triton/JIT)",
                          elem_bytes=4), s_cmp)
    sgl = fw == "sglang"
    SGL_CMP = "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/compressor.py"
    if sgl.any():   # Round 3: sglang forward_compress = compress_forward, compress_fused_norm_rope_inplace (:147-163), then
        # forward_core_compressor's fused extra-cache store (:166-196): 3 launches where the lowering above has 1
        ncomp = bs * np.ceil(isl / r + 1) * 512 * 4
        parts += _on_stream(ew(np.repeat(row[sgl], 2), np.repeat(ncomp[sgl] * 2, 2), "compress_norm_rope_store_split", 1,
                               SGL_CMP + ":147-163,166-196", elem_bytes=4, guessed=0), row[sgl & (s_cmp == 2)], 2)
    # ---- C4 indexer (CSA only)
    if csa.any():
        s = csa
        rs = row[s]
        p_i0 = len(parts)
        parts += stream_by(lin(s, T, g["IH"], g["D"], np.zeros(n, bool), "indexer_weights_proj",
                               "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/indexer.py:670-677 (bf16)"),
                           np.where(gpar, 2, np.where(sgms, 3, 0)))
        parts += stream_by(lin(s, T, 2 * 2 * g["IHD"], g["D"], np.zeros(n, bool), "indexer_compressor_wkv_gate",
                               "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/indexer.py:678-686 (ratio 4, hd 128)"),
                           np.where(gpar, 3, np.where(sgms, 3, 0)))
        p_i1 = len(parts)
        parts += ew(rs, (T * 4 * g["IHD"] * 4 + bs * np.ceil(isl / 4 + 1) * IDX_BPT)[s], "indexer_compress_store", 1,
                      "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/compressor.py forward_compress (indexer, rotate=True)", elem_bytes=4)
        si = s & sgl
        if si.any():   # Round 3: indexer compressor = compress_forward, fused norm+rope, rotate_activation, store (SGL_CMP:147-164,198-)
            ni = bs * np.ceil(isl / 4 + 1) * g["IHD"] * 4
            parts += ew(np.repeat(row[si], 3), np.repeat(ni[si] * 2, 3), "indexer_compress_split", 1,
                        SGL_CMP + ":147-164,198-230", elem_bytes=4, guessed=0)
        parts += lin(s, T, g["IH"] * g["IHD"], g["QL"], fp8, "indexer_wq_b", "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/indexer.py:662-669,697-711")
        parts += ew(rs, (T * g["IH"] * g["IHD"] * 3)[s], "indexer_q_rope_hadamard_quant", 1,
                    np.where(vl[s] & (coll[s] != "vllm/0.24.0"),
                             "vllm@v0.30.0:vllm/model_executor/layers/sparse_attn_indexer.py:154-275 fused_indexer_q_rope_quant "
                             "(one Triton launch, grid (T, heads))",
                             "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/indexer.py:707-711"))
        p_i2 = len(parts)
        ragged = s & ~gen & (fw != "sglang")       # vLLM/TRT prefill: gather K + fp8_mqa_logits (ragged)
        paged = s & ~ragged                        # sglang all phases, everyone at decode: fp8_paged_mqa_logits
        if paged.any():
            parts += mqa_logits_paged(row[paged], T[paged], 1.0, g["IH"][paged], g["IHD"][paged], c4[paged],
                                        (bs * np.maximum(np.floor(L / 4), 1))[paged], 1,
                                        DG + ":csrc/jit_kernels/impls/smxx_fp8_paged_mqa_logits.hpp; sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/indexer.py:529-566")
        if ragged.any():
            q = ragged
            parts += ew(row[q], (bs * np.floor(L / 4) * IDX_BPT * 2)[q], "cp_gather_indexer_k_quant_cache", 1, VLLM_IDX + ":192-203", elem_bytes=1)
            pairs = (T * _rup64(c4) )[q]
            parts += mqa_logits_ragged(row[q], T[q], g["IH"][q], g["IHD"][q], pairs, pairs, 1,
                                         DG + ":csrc/jit_kernels/impls/smxx_fp8_mqa_logits.hpp:93-98; " + VLLM_IDX + ":233-241")
        # top-k: sglang topk_transform_512 (v1 prefill / v2 decode), vLLM top_k_per_row_{prefill,decode}
        # Round 3: sglang decode takes v2 at both versions: 0.5.14 topk_transform_512_v2 when SGLANG_OPT_USE_TOPK_V2
        # (default True, environ.py:827) and raw_indices is None (indexer.py:576-603; c4_sparse_raw_indices is allocated
        # for prefill only, deepseek_v4_backend.py:360-361); 0.5.21 topk_transform_paged_v2 under the default
        # dsa_topk_backend "sgl-kernel" (indexer.py:913-955; dsa_topk_backend.py:55-56; arg_groups/fields/exec_.py:279-286).
        # The scores are all ties: the collector loads dummy weights (SGLANG_LOAD_FORMAT default "dummy",
        # AIC@e23be5a79 collector/sglang/collect_dsv4_attn.py:837), whose uniform(-1e-3, 1e-3) init collapses the C4
        # logits into a few fp16 bins (its own note, :951-957; the AIC_DSV4_PROPER_INIT re-init is env-gated, :958-960),
        # so v2 takes the tie-break path: the topk_v2_dsv4 flat structure.
        sgen = (fw[s] == "sglang") & gen[s]
        if sgen.any():
            q = sgen
            parts += topk_v2_dsv4(rs[q], T[s][q], c4[s][q], c4[s][q], g["K"][s][q], np.ones(q.sum(), bool),
                                  coll[s][q] == "sglang/0.5.21",
                                  "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/indexer.py:576-603 topk_transform_512_v2; "
                                  "sglang@v0.5.21:python/sglang/srt/layers/attention/dsv4/indexer.py:913-955 topk_transform_paged_v2; "
                                  "AIC@e23be5a79:collector/sglang/collect_dsv4_attn.py:837,951-960 (dummy weights -> tied scores)")
        # Round 3: sglang prefill. 0.5.14: c4_sparse_raw_indices is allocated for prefill (deepseek_v4_backend.py:360-361),
        # so raw_indices is not None and indexer.py:594-611 falls to topk_transform_512 (v1, block SGL_TOPK = K). 0.5.21:
        # topk_transform_paged_v2 for prefill too, raw indices passed through (indexer.py:913-955). Tied scores as at decode
        # (dummy weights). Row-chunking of the 0.5.21 paged indexer (indexer.py:1015-1070) is one launch here.
        sctx = (fw[s] == "sglang") & ~gen[s]
        c14 = sctx & (coll[s] == "sglang/0.5.14")
        if c14.any():
            q = c14
            Kq = g["K"][s][q]
            nl, sl, lm = c4_row_stats(P[s][q], isl[s][q], Kq)
            parts += topk_v1_dsv4(rs[q], T[s][q], nl * bs[s][q], sl * bs[s][q], lm, Kq, Kq, np.ones(q.sum(), bool), 1,
                                  "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/indexer.py:576-611 topk_transform_512 "
                                  "(raw_indices set for prefill); AIC@e23be5a79:collector/sglang/collect_dsv4_attn.py:837,951-960")
        c21 = sctx & (coll[s] == "sglang/0.5.21")
        if c21.any():
            q = c21
            parts += topk_v2_dsv4(rs[q], T[s][q], c4[s][q], np.maximum(np.floor(L[s][q] / 4), 1), g["K"][s][q],
                                  np.ones(q.sum(), bool), np.ones(q.sum(), bool),
                                  "sglang@v0.5.21:python/sglang/srt/layers/attention/dsv4/indexer.py:913-955 topk_transform_paged_v2 "
                                  "(prefill); AISimulate@5c0f54a5:collector/sglang/collect_dsv4_attn.py")
        rest = ~sgen & ~c14 & ~c21
        if rest.any():
            q = rest
            parts += topk_radix(rs[q], T[s][q], c4[s][q], g["K"][s][q], 1,
                                  "sglang@v0.5.14:python/sglang/srt/layers/attention/dsv4/indexer.py:587-610 topk_transform_512[_v2]; "
                                  + VLLM_IDX + ":247,376 (radix select, guessed)")
        # indexer body on its stream (the two input GEMMs keep the GEMM-parallel placement above)
        # vLLM 0.25/0.30: only the indexer input prep runs on aux 0; logits + top-k run on the default
        # stream after the join (vllm@v0.30.0:vllm/models/deepseek_v4/attention.py:583-625)
        stream_by(parts[p_i1:p_i2], s_idx)
        stream_by(parts[p_i2:], np.where(vl & (coll != "vllm/0.24.0"), 0, s_idx))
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
    if trtm.any():   # round 3: TRT-LLM rows get their own launch list (_trt_dsv4), read at v1.3.0rc29
        L_ = L_[~trtm]
        t = fw == "trtllm"
        L_ = cat([L_] + _trt_dsv4(row[t], gen[t], bs[t], isl[t], P[t], h[t], tp[t], r[t], {k: v[t] for k, v in g.items()}))
    return _recite(L_, df, "sparse_attention")


# Round 3: TensorRT-LLM@v1.3.0rc29 DeepseekV4Attention on sm90 (fp8_block GEMMs, fp8_ds_mla pool), read from source.
# Timed by AISimulate@3c6b058f collector/trtllm/collect_dsv4_attn.py:908-917 under a CUDA graph (helper.py:297-311);
# do_multi_stream is unset (_torch/modules/multi_stream_utils.py:8-24) and the collector's aux_stream_dict has no
# compressor/indexer streams (sparse/deepseek_v4/module.py:130-140): every launch is serial on stream 0.
TRT_V4 = "TensorRT-LLM@v1.3.0rc29:tensorrt_llm/_torch"
TRT_V4_MOD = TRT_V4 + "/attention/backends/sparse/deepseek_v4/module.py"
TRT_V4_FM = TRT_V4 + "/attention/backends/sparse/deepseek_v4/flash_mla.py"
TRT_V4_CMP = TRT_V4 + "/attention/backends/sparse/deepseek_v4/compressor.py"
TRT_V4_IDX = TRT_V4 + "/attention/backends/sparse/deepseek_v4/indexer.py"
TRT_V4_CAP = 64    # chunk groups per row: beyond 64 x 512 tokens, chunks are merged (launch count under-counted)


def _trt_fp8_linear(rr, M, N, K, name, cite):
    """sm90 fp8_block Linear: fp8_quantize_1x128 + trtllm.fp8_block_scaling_gemm (modules/linear.py:1325-1330);
    the GEMM's own tiling is not read here (gemm() stand-in, guessed)."""
    out = ew(rr, M * K * 3 + M * K / 128 * 4, name + "_quant_1x128", 1, TRT_V4 + "/modules/linear.py:1325-1330")
    return out + gemm(rr, M, N, K, True, 1, name, TRT_V4 + "/modules/linear.py:1325-1330 fp8_block_scaling_gemm (tile guessed)")


def _trt_small(rr, n_ops, nbytes, name, cite):
    """n_ops eager torch elementwise launches over nbytes each (all replayed in the graph)."""
    k = np.asarray(n_ops, int)
    r2 = np.repeat(rr, k)
    nb = np.repeat(np.broadcast_to(np.asarray(nbytes, float), np.shape(rr)), k)
    return ew(r2, nb, name, 1, cite, guessed=1)


def _trt_bf16_pool(rr, tc, Hp, width, valid, cite):
    """One pool of DeepSeekV4FlashMLA._forward_bf16 per 512-token chunk (flash_mla.py:173-197,313-348): 3 small ops,
    compiled dequant_gather writing one bf16 row (1024 B) per query per slot, arange + masked_fill, then
    flash_mla_sparse_fwd over the padded width with no topk_length (s_q = chunk, h = Hp, d 512)."""
    out = _trt_small(rr, 3, tc * width * 4, "pool_prep", TRT_V4_FM + ":173-197")
    out += ew(rr, tc * width * (BPT + 1024 + 4), "dequant_gather_per_query", 1, TRT_V4_FM + ":173-197 (compiled dequant_gather)")
    out += _trt_small(rr, 2, tc * width * 4, "mask_fill", TRT_V4_FM + ":313-348")
    out += fmla_sparse_prefill(rr, tc, Hp, width, 512.0, 1, cite, valid_k=valid, guessed=1, kv_unique_tok=tc * width)
    return out


def _trt_dsv4(row, gen, bs, isl, P, h, tp, r, g):
    T = bs * isl
    Hp = np.maximum(np.ceil(h / 64), 1) * 64
    D, QL, IH, IHD, K, R, G = g["D"], g["QL"], g["IH"], g["IHD"], g["K"], g["R"], g["G"]
    gl = np.maximum(np.floor(G / tp), 1)
    csa = r == 4
    parts = []
    # 1-3. projections and norms (mla.py:449; module.py:1043-1130)
    parts += _trt_fp8_linear(row, T, QL + 512, D, "kv_a_proj", TRT_V4 + "/attention/mla.py:449")
    parts += ew(row, T * QL * 4, "q_a_rmsnorm", 1, TRT_V4_MOD + ":1043-1071")
    parts += ew(row, T * 512 * 4, "kv_a_rmsnorm", 1, TRT_V4_MOD + ":1043-1071")
    parts += ew(row, T * (QL + 512) * 4, "latent_concat", 1, TRT_V4_MOD + ":1043-1071")
    parts += _trt_fp8_linear(row, T, h * 512, QL, "q_b_proj", TRT_V4_MOD + ":1090-1130")
    parts += ew(row, T * h * 512 * 4, "deepseek_v4_q_norm", 1, TRT_V4_MOD + ":1090-1130")
    # 4. main compressor: bf16 F.linear N = 2*state_dim (2048 CSA overlap / 1024 HCA), reduction, ~35 eager torch ops of
    # the footer-scale postprocess over the compressed rows, Triton quant_scatter (compressor.py:208-275,320-350,365-427)
    ncomp = np.where(gen, bs, bs * np.ceil(isl / r))
    parts += gemm(row, T, np.where(csa, 2048.0, 1024.0), D, False, 1, "compressor_wkv_gate_bf16", TRT_V4_CMP + ":208-275")
    parts += ew(row, T * np.where(csa, 2048.0, 1024.0) * 4 + ncomp * 512 * 4, "compressor_reduction", 1, TRT_V4_CMP + ":320-350", elem_bytes=4)
    parts += _trt_small(row, np.full(len(row), 35), ncomp * 512 * 4, "compressor_postprocess_torch", TRT_V4_CMP + ":365-427 (~35 eager ops)")
    parts += ew(row, ncomp * (BPT + 512 * 4), "quant_scatter", 1, TRT_V4 + "/attention/backends/sparse/deepseek_v4/footer_scale_kv.py:108-150")
    # 5. CSA indexer (indexer.py:107-198,337-354; dsa/indexer.py:1520-1600 context, :1690-1800 decode)
    if csa.any():
        s = csa
        rs = row[s]
        parts += _trt_fp8_linear(rs, T[s], IH[s] * IHD[s], QL[s], "indexer_wq_b", TRT_V4_IDX + ":107-198")
        for nm in ("idx_mla_rope_inplace", "idx_rotate_activation", "idx_quant_1x128_sf_transpose"):
            parts += ew(rs, T[s] * IH[s] * IHD[s] * 2 * 2, nm, 1, TRT_V4_IDX + ":107-198")
        parts += gemm(rs, T[s], IH[s], D[s], False, 1, "indexer_weights_proj_bf16", TRT_V4_IDX + ":107-198")
        parts += _trt_small(rs, np.full(len(rs), 2), T[s] * IH[s] * 4, "idx_weight_scale", TRT_V4_IDX + ":107-198")
        parts += gemm(rs, T[s], np.full(len(rs), 512.0), D[s], False, 1, "indexer_compressor_bf16", TRT_V4_IDX + ":337-354")
        parts += ew(rs, T[s] * 512 * 4 + ncomp[s] * IDX_BPT, "indexer_compressor_postprocess_scatter", 1, TRT_V4_IDX + ":337-354")
        kvl = P[s] + isl[s]
        run = kvl > K[s]                     # skipped when max per-request kv_len <= index_topk (dsa/metadata.py:1504-1524)
        c4m = np.maximum(np.where(gen[s], (P[s] + 1) // 4, (P[s] + (isl[s] + 1) / 2) // 4), 1)
        ctxr = run & ~gen[s]
        if ctxr.any():
            q = ctxr
            parts += ew(rs[q], (bs[s] * np.floor(kvl / 4) * IDX_BPT * 2)[q], "indexer_k_cache_gather", 1,
                        TRT_V4 + "/attention/backends/sparse/dsa/indexer.py:1520-1600", elem_bytes=1)
            parts += mqa_logits_ragged(rs[q], T[s][q], IH[s][q], IHD[s][q], (T[s] * c4m)[q], (T[s] * c4m)[q], 1,
                                       DG_PIN["sglang/0.5.21"] + " fp8_mqa_logits (TRT DeepGEMM pin not resolved); "
                                       + TRT_V4 + "/attention/backends/sparse/dsa/indexer.py:1520-1600",
                                       kv_unique_tok=(bs[s] * np.floor(kvl / 4))[q])
            parts += topk_per_row(rs[q], T[s][q], c4m[q], K[s][q], 1, TRT_V4 + "/attention/backends/sparse/dsa/indexer.py:1520-1600 "
                                  "indexer_topk_prefill; cpp/tensorrt_llm/kernels/indexerTopK.cu", "indexer_topk_prefill")
        gr = run & gen[s]
        if gr.any():
            q = gr
            parts += mqa_logits_paged(rs[q], T[s][q], 1, IH[s][q], IHD[s][q], c4m[q], (bs[s] * c4m)[q], 1,
                                      "DeepGEMM fp8_paged_mqa_logits via " + TRT_V4 + "/attention/backends/sparse/dsa/indexer.py:1690-1800")
            parts += topk_per_row(rs[q], T[s][q], c4m[q], K[s][q], 1, TRT_V4 + "/attention/backends/sparse/dsa/indexer.py:1690-1800 "
                                  "indexer_topk_decode", "indexer_topk_decode")
    # 6. core attention
    parts += ew(row, T * h * 512 * 2 * 2, "q_mla_rope_inplace", 1, TRT_V4_FM + ":262-300")
    parts += ew(row, T * 512 * 2 * 2, "latent_rope_inplace", 1, TRT_V4_FM + ":262-300")
    parts += ew(row, T * 128 * 4 * 2, "local_to_global_slots", 1, TRT_V4 + "/attention/backends/sparse/deepseek_v4/footer_scale_kv.py:239-299")
    parts += ew(row, T * (BPT + 1024), "quant_scatter_swa", 1, TRT_V4 + "/attention/backends/sparse/deepseek_v4/footer_scale_kv.py:239-299")
    # HCA width: pow2ceil(ceil(max_seq/128)), max_seq = max(prefix + isl + 1, 512) (dsa/metadata.py:205-215); CSA: index_topk
    hw = 2.0 ** np.ceil(np.log2(np.maximum(np.ceil(np.maximum(P + isl + 1, 512) / 128), 1)))
    W = np.where(csa, K, hw)
    Wp = np.maximum(np.ceil(W / 128), 1) * 128
    parts += ew(row, T * (128 + W) * 4 * 2, "local_to_global_pool_idx", 1, TRT_V4_FM + ":262-300")
    pad = np.mod(h, 64) != 0
    if pad.any():
        parts += ew(row[pad], (T * Hp * 512 * 2 * 2)[pad], "q_head_pad", 1, TRT_V4_FM + ":300-312")
    fp8dec = gen & csa                     # CSA decode: _forward_fp8 (flash_mla.py:361-461)
    if fp8dec.any():
        s = fp8dec
        ksel = np.minimum(K, np.maximum(np.floor((P + 1) / 4), 1))
        parts += ew(row[s], (T * (128 + ksel) * 4 * 2)[s], "local_to_global_pad64", 1, TRT_V4_FM + ":361-461")
        parts += ew(row[s], (T * Hp * 512 * 2 * 2)[s], "q_pad_sink_cat", 1, TRT_V4_FM + ":361-461")
        parts += ew(row[s], np.full(s.sum(), 4096.0), "get_decoding_sched_meta", 1, FMLA + ":csrc/api/sparse_decode.h:419-511")
        parts += fmla_sparse_decode(row[s], T[s], 1.0, Hp[s], (128 + _rup64(ksel))[s], 512.0, BPT, 1,
                                    FMLA + ":csrc/api/sparse_decode.h:419-511 (MODEL1 fp8 split-KV); " + TRT_V4_FM + ":361-461",
                                    guessed=1, kv_unique_tok=(bs * (np.minimum(P + 1, 128) + ksel))[s])
        parts += ew(row[s], (T * h * 512 * 2 * 2)[s], "output_copy", 1, TRT_V4_FM + ":361-461")
    bf = ~fp8dec                           # context, and HCA decode (no indexer -> _forward_bf16, flash_mla.py:475-496)
    if bf.any():
        rb = row[bf]
        nch = np.maximum(np.ceil(T[bf] / 512), 1)
        k = np.minimum(nch, TRT_V4_CAP).astype(int)
        rr = np.repeat(rb, k)
        rep = lambda a: np.repeat(np.asarray(a, float)[bf], k)
        tc = rep(T) / np.repeat(k, k)      # tokens per chunk group
        hp, Wr, Wpr = rep(Hp), rep(W), rep(Wp)
        swv = np.minimum(rep(P + isl), 128)
        parts += _trt_bf16_pool(rr, tc, hp, np.full(len(rr), 128.0), swv, TRT_V4_FM + ":313-331 (SWA pool, topk 128)")
        small = Wr < 128
        if small.any():
            parts += _trt_small(rr[small], np.full(small.sum(), 2), (tc * 128 * 1024)[small], "pool_pad_newfull_cat", TRT_V4_FM + ":335-341")
        parts += _trt_bf16_pool(rr, tc, hp, Wpr, Wr, TRT_V4_FM + ":335-348 (compressed pool)")
        # _merge_pools: ~35 eager launches, ~10 of them streaming [chunk, Hp, 512] fp32 (flash_mla.py:198-235)
        parts += _trt_small(rr, np.full(len(rr), 10), tc * hp * 512 * 4 * 2, "merge_pools_fp32", TRT_V4_FM + ":198-235")
        parts += _trt_small(rr, np.full(len(rr), 25), tc * hp * 8, "merge_pools_small", TRT_V4_FM + ":198-235")
        parts += ew(rr, tc * hp * 512 * (4 + 2), "output_copy_fp32_bf16", 1, TRT_V4_FM + ":350-359")
    # 7. output (module.py:312-427): inverse rope, bf16 grouped bmm (o_a stays bf16 on sm90, mla.py:166-171), o_b
    parts += ew(row, T * h * 512 * 2 * 2, "inverse_rope", 1, TRT_V4_MOD + ":312-427")
    parts += gemm(row, T, R, h * 512 / gl, False, 1, "o_a_bmm_bf16", TRT_V4_MOD + ":312-427 trtllm.bmm_out", batch=gl)
    parts += _trt_fp8_linear(row, T, D, gl * R, "o_b_proj", TRT_V4_MOD + ":312-427")
    out = cat(parts)
    out["guessed"] = 1
    out["stream"] = 0
    return [out]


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
    return _recite(cat(parts), df, "sparse_attention")


TABLES_DSV4 = {
    ("sparse_attention", "dsv4_csa_context_module"): dsv4_module,
    ("sparse_attention", "dsv4_csa_generation_module"): dsv4_module,
    ("sparse_attention", "dsv4_hca_context_module"): dsv4_module,
    ("sparse_attention", "dsv4_hca_generation_module"): dsv4_module,
    ("sparse_attention", "dsv4_hca_attn_module"): dsv4_hca_attn,
}

TABLES.update(TABLES_DSV4)
