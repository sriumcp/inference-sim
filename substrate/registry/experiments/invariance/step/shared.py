"""Lowerings, host counts and step windows shared by the recipes (step/recipes/*.py) and the FPM driver
(step/compose.py). One copy of each: compose.py prices FPM rows through the vLLM 0.25.1 recipe's ops, so the
two agree by construction; the pieces below are the ones both the pin recipe and the version recipes call.

Importing this module changes nothing (no monkeypatching); every function returns launch frames for one key
(row 0) in the breadth SCHEMA.md columns, or plain numbers.

Source refs: V = vllm@v0.25.1 (752a3a504485); P = vllm@3b3ffc977c2a (the pin); torch@v2.11.0 (the 0.25.1 image);
DG = DeepGEMM@a6b593d (vllm@v0.25.1:cmake/external_projects/deepgemm.cmake:33); DYN = dynamo@41882ae9
components/src/dynamo/vllm/instrumented_scheduler.py; AIS = aisimulate@8ae6b658.
"""
from __future__ import annotations

import math
import os
import sys

import numpy as np

HERE = os.path.dirname(os.path.abspath(__file__))
EXP = os.path.dirname(HERE)
for _p in (os.path.join(EXP, "breadth"), EXP, os.path.join(EXP, "lowering")):
    if _p not in sys.path:
        sys.path.insert(0, _p)

import launch  # noqa: E402
import lower_comm_misc as LC  # noqa: E402

V = "vllm@v0.25.1:"
SMS = 132
MiB = 2 ** 20
R0 = np.zeros(1, np.int64)


# ============================================================================ model facts the catalog graph lacks
# Keyed by the graph's derived_from sha256 (the config.json the catalog entry was derived from). A fact here
# belongs in the catalog graph; until it is there, it is read from that exact file (URL, line).
CONFIG_FACTS = {
    "697c30492781d55ac516011f937b5cdec045710b5b0c9ca39a6ea277785df9aa": {
        "rotary_dim": (64, "huggingface.co/MiniMaxAI/MiniMax-M2.7/raw/d494266a4affc0d2995ba1fa35c8481cbd84294b/"
                           "config.json:104 (sha256 697c3049..., = graph.yaml derived_from)"),
    },
}


def model_fact(graph, key, default=None):
    """graph global / config.json value, else CONFIG_FACTS for the graph's source config, else default."""
    for src in (graph.glob, getattr(graph, "config", {}) or {}):
        if key in src:
            return src[key]
    sha = (graph.doc.get("derived_from") or {}).get("sha256")
    hit = CONFIG_FACTS.get(sha, {}).get(key)
    return hit[0] if hit else default


# NCCL linked by vLLM 0.20-0.25 (torch 2.11.0 -> nvidia-nccl 2.28.9; the FPM cell's resolved config lists
# nvidia-nccl-cu13 2.28.9): the pynccl collectives' selection (breadth/nccl_tune.py). The pin (torch 2.14, NCCL
# 2.29.3) decides the same algo/proto on this machine (guessed equal to 2.28.9 here; LOWER_comm_misc.md Round 10).
NCCL_VER = "2.28.9-1"

# ============================================================================ all-reduce (CudaCommunicator order)
# sm90 tables, V:vllm/distributed/device_communicators/all_reduce_utils.py:31-60 (same at P:31-37,58-64):
CUSTOM_AR_TABLE = {2: 64 * MiB, 4: 32 * MiB, 6: MiB // 2, 8: MiB // 4}
SYMM_MAX = {2: 64 * MiB, 4: 32 * MiB, 6: 64 * MiB, 8: 64 * MiB}
MULTIMEM_N = (4, 6, 8)          # V:symm_mem.py:25-29 _WORLD_SIZES_MULTIMEM["9.0"]; else two_shot_all_reduce_
# FlashInfer fused AR+RMSNorm max bytes on sm90 by TP (V:vllm/config/vllm.py:128-148; compilation/passes/fusion/
# allreduce_rms_fusion.py:90-95,995-1000,1100-1104; same at the pin and 0.20.2-0.22.0, recipes/_vdiff.py header)
FI_FUSED_MAX = {2: 64 * MiB, 4: 2 * MiB, 8: MiB // 2}


def ca_max(n):
    """Custom AR max bytes with symm-mem up: min(table[n], 8 MiB) (V:custom_all_reduce.py:120-135)."""
    return min(CUSTOM_AR_TABLE.get(n, 0), 8 * MiB)


def ar_choice(S, n, dtype="bf16"):
    """tensor_model_parallel_all_reduce: custom AR if S < max and S % 16 == 0 (V:custom_all_reduce.py:230-242),
    else torch symm-mem if bf16, S % 4 == 0, S <= max (V:symm_mem.py:118-126), else pynccl
    (V:vllm/distributed/device_communicators/cuda_communicator.py:273-333)."""
    if S < ca_max(n) and S % 16 == 0:
        return "custom"
    if dtype == "bf16" and S % 4 == 0 and S <= SYMM_MAX.get(n, 0):
        return "symm"
    return "nccl"


def allreduce(S, n, graph, cite, choice=None, dtype="bf16"):
    """One standalone all-reduce of S bytes over n ranks -> launches (row 0).
    custom: an eager call copies the unregistered input into the IPC buffer first (registered buffers exist only
      under graph capture, V:custom_all_reduce.py:251-262,276-280), then the custom kernel.
    symm: copy into the symmetric buffer, multimem_all_reduce_ (n in 4,6,8 on sm90) else two_shot_all_reduce_,
      copy out (V:symm_mem.py:128-156). multimem launch: at most 8 blocks x 1024 threads, 16-B vectors
      (pytorch@v2.11.0:torch/csrc/distributed/c10d/symm_mem/CUDASymmetricMemoryOps.cu:100-129,162-209; same
      through v2.14.0).
    nccl: pynccl all_reduce (breadth NCCL tuning model)."""
    choice = choice or ar_choice(S, n, dtype)
    b = LC._B()
    g = int(graph)
    if choice == "custom":
        if not g:
            LC.copy_launch(b, 0, S, 0, "ca_copy_to_buffer", cite + "; " + V + "custom_all_reduce.py:251-262 (registered=False)",
                           grid=SMS)
        LC.ca_vllm_kernel(b, 0, n, S, g, cite=cite + "; " + V + "custom_all_reduce.py:123-133,230-242; csrc/custom_all_reduce.cuh:589-597")
    elif choice == "symm":
        cs = cite + "; " + V + "vllm/distributed/device_communicators/symm_mem.py:128-156; " \
            "pytorch@v2.11.0:torch/csrc/distributed/c10d/symm_mem/CUDASymmetricMemoryOps.cu:100-209"
        LC.copy_launch(b, 0, S, g, "symm_copy_in", cs)
        if n in MULTIMEM_N:
            nb = int(min(8, max(1, math.ceil(S / 2 / n / (1024 * 8)))))
            LC._ar_kernel(b, 0, n, S, g, "2shot_mc", nb, "symm_multimem_all_reduce", cs, 1)
        else:
            LC._ar_kernel(b, 0, n, S, g, "2shot", SMS, "symm_two_shot_all_reduce", cs, 1)
        LC.copy_launch(b, 0, S, g, "symm_copy_out", cs)
    else:
        LC.nccl_launch(b, 0, "all_reduce", n, S, g, cite_extra=";" + cite + "; " + V + "cuda_communicator.py:325-333 (pynccl)",
                       ver=NCCL_VER)
    return b.frame()


def fused_ar_norm(T, H, n, graph, cite, guessed=1):
    """FlashInfer trtllm_fused_allreduce_norm, one-shot Lamport (kernel internals not read: priced like the
    TRT-LLM one-shot it ports). Eager (T above the capture ceiling) runs the two-kernel path (twoshot AR +
    rmsNormLamport, allreduce_rms_fusion.py:164-270; flashinfer@v0.6.13 comm/trtllm_mnnvl_ar.py): the second
    kernel is priced as the add+RMSNorm pass it performs (guessed)."""
    S = T * H * 2.0
    f = [launch.frame(R0, name="fi_allreduce_add_rmsnorm_oneshot", grid=SMS, occ=1, hbm_bytes=(n + 1) * S + 2 * S,
                      dep=1, link_bytes=(n - 1) * S, link_steps=1, link_gpus=n, comm_sms=SMS,
                      u_cc=8 * T * H / SMS, graph=int(graph), guessed=guessed, cite=cite)]
    if not graph:
        f.append(ew("fi_rmsnorm_lamport", T * H, T * H * 4, T * H * 4,
                    V + "compilation/passes/fusion/allreduce_rms_fusion.py:164-270 (eager two-kernel path, guessed)",
                    cc=5, guessed=1, graph=0))
    return _concat(f)


def ar_norm(T, H, tp, graph, cite_norm, norm_name="add_rmsnorm_inductor", norm_cc=5, norm_wbytes=4,
            fused_max=None):
    """One hidden-state all-reduce + the following add+RMSNorm (torch.compile path): FlashInfer fused when
    S <= FI_FUSED_MAX[tp]; else ar_choice(S) then the Inductor add+RMSNorm (V:vllm/platforms/cuda.py:686-699).
    tp == 1: the norm only. Returns (frame, pyops kind for eager host counts)."""
    S = T * H * 2.0
    fm = FI_FUSED_MAX if fused_max is None else fused_max
    if tp > 1 and S <= fm.get(tp, 0):
        return fused_ar_norm(T, H, tp, graph, V + "compilation/passes/fusion/allreduce_rms_fusion.py:995-1104"), "ar_fi"
    parts = []
    kind = None
    if tp > 1:
        ch = ar_choice(S, tp)
        parts.append(allreduce(S, tp, graph, V + "cuda_communicator.py:273-333", ch))
        kind = "ar_nccl" if ch == "nccl" else "ar_symm"
    parts.append(ew(norm_name, T * H, T * H * 4, T * H * norm_wbytes, cite_norm, cc=norm_cc, guessed=1, graph=graph))
    return _concat(parts), kind


# ============================================================================ elementwise / small helpers
def ew(name, elems, rbytes, wbytes, cite, cc=2.0, sfu=0.0, guessed=0, graph=1, threads=256, vec=8):
    elems = max(float(elems), 1.0)
    grid = max(1.0, math.ceil(elems / (threads * vec)))
    return launch.frame(R0, name=name, grid=grid, occ=min(32, 2048 // threads), u_cc=cc * elems / grid,
                        u_sfu=sfu * elems / grid, hbm_bytes=float(rbytes) + float(wbytes), graph=int(graph),
                        guessed=guessed, cite=cite)


def _concat(parts):
    import pandas as pd
    parts = [p for p in parts if p is not None and len(p)]
    L = pd.concat(parts, ignore_index=True)
    L["row"] = 0
    return L


# ============================================================================ MiniMax-M2 family pieces (read at V)
def lower_router(M, E, H, graph):
    """GateLinear fp32 weight, fp32 out [H -> E] (V:vllm/model_executor/models/minimax_m2.py:112-119): M <= 32 the
    specialised ops.fp32_router_gemm; else F.linear(x.float(), w) in fp32 = cuBLAS SGEMM on CUDA cores, because
    VLLM_FLOAT32_MATMUL_PRECISION defaults to "highest" (no TF32) (V:envs.py:570-575, v1/worker/gpu_worker.py:
    144-145; router/gate_linear.py:134-170). One 128-thread CTA per expert row for fp32_router_gemm
    (V:csrc/libtorch_stable/fp32_router_gemm.cu:78-86,160-162; occupancy not read: guessed). The SGEMM kernel
    choice is not public: one alt per generic (tile, split-K) candidate, each with the x.float() cast; the op
    price is the min over alts (lower_gemm.py convention for cuBLAS)."""
    import pandas as pd
    M = float(M)
    fl = 2.0 * M * E * H
    w = E * H * 4.0
    g = int(graph)
    if M <= 32:
        return launch.frame(R0, name="fp32_router_gemm", grid=E, occ=8, u_cc=fl / E,
                            hbm_bytes=w + M * H * 2 + M * E * 4, l2_bytes=w + E * M * H * 2 + M * E * 4, graph=g,
                            guessed=1, cite=V + "csrc/libtorch_stable/fp32_router_gemm.cu:78-162; "
                            "vllm/model_executor/layers/fused_moe/router/gate_linear.py:134-170 (M<=32)")
    parts, a = [], 0
    for bm, bn, occ in ((128, 128, 1), (128, 64, 2), (64, 64, 4), (32, 32, 8)):
        for sk in (1, 2, 4, 8, 16):
            tiles = math.ceil(M / bm) * math.ceil(E / bn) * sk
            parts.append(launch.frame(R0, alt=a, name=f"sgemm_router_{bm}x{bn}_sk{sk}", grid=tiles, occ=occ,
                                      u_cc=fl / tiles, hbm_bytes=w + M * H * 4 + M * E * 4 * sk,
                                      l2_bytes=M * H * 4 * math.ceil(E / bn) + w * math.ceil(M / bm), graph=g,
                                      guessed=1, cite=V + "router/gate_linear.py:170 (cuBLAS SGEMM; candidates guessed)"))
            if sk > 1:
                parts.append(launch.frame(R0, alt=a, name="splitk_reduce", grid=math.ceil(M * E / 1024), occ=8,
                                          hbm_bytes=M * E * 4 * (sk + 1), graph=g, guessed=1, cite="cuBLAS splitKreduce (guessed)"))
            c = ew("x_float_cast", M * H, M * H * 2, M * H * 4, V + "vllm/model_executor/layers/fused_moe/router/gate_linear.py:170",
                   cc=1, graph=g)
            c["alt"] = a
            parts.append(c)
            a += 1
    L = pd.concat(parts, ignore_index=True)
    return L


def qknorm_tp(T, tp, w, graph, cite, tp1_fused=True):
    """Full-width RMSNorm on q and k across the TP group (V:vllm/model_executor/layers/minimax_rms_norm/
    rms_norm_tp.py:24-40,175-237,391-395); w = per-rank q+k width:
      tp>1, T<=2048: one Lamport kernel minimax_allreduce_rms_qk (variance all-reduce in-kernel);
      tp>1, T>2048 : Triton variance -> tensor_model_parallel_all_reduce of the flattened fp32 [T,2] (8T bytes;
                     ar_choice: custom for 8T % 16 == 0, else pynccl, symm-mem is bf16 only) -> Triton apply;
      tp=1         : Inductor-fused norm, no comm (tp1_fused) or variance + apply.
    Each kernel reads and writes the local q,k slices (bf16); grids/threads not read: guessed."""
    T = float(T)
    g = int(graph)
    rw = T * w * 2 * 2
    if tp > 1 and T <= 2048:
        return launch.frame(R0, name="minimax_allreduce_rms_qk", grid=max(1, math.ceil(T / 4)), occ=4, u_cc=6 * w * 4,
                            hbm_bytes=rw + tp * T * 8, link_bytes=(tp - 1) * T * 8, link_steps=1, link_gpus=tp,
                            comm_sms=min(SMS, max(1, math.ceil(T / 4))), graph=g, guessed=1,
                            cite=cite + " (Lamport kernel; csrc/libtorch_stable/minimax_reduce_rms_kernel.cu:758-801, grid/threads not read)")
    if tp == 1 and tp1_fused:
        return launch.frame(R0, name="qk_norm_inductor", grid=max(1, T), occ=8, u_cc=6 * w, hbm_bytes=rw, graph=g,
                            guessed=1, cite=cite + " (torch -> Inductor)")
    parts = [launch.frame(R0, name="qk_variance_triton", grid=T, occ=8, u_cc=2 * w, hbm_bytes=rw / 2 + T * 8,
                          graph=g, guessed=1, cite=cite)]
    if tp > 1:
        parts.append(allreduce(T * 8.0, tp, g, cite + " (fp32 [T,2] variance AR)", dtype="fp32"))
    parts.append(launch.frame(R0, name="qk_apply_triton", grid=T, occ=8, u_cc=3 * w, hbm_bytes=rw, graph=g,
                              guessed=1, cite=cite))
    return _concat(parts)


def dp_comm(T, dp, H, topk, graph):
    """DEP (per-rank uniform points): MoEPrepareAndFinalizeNaiveDPEPModular (V:naive_dp_ep.py:112-208). The
    FlashInfer CUTLASS fp8-block experts expect unquantized inputs (flashinfer_cutlass_moe.py:127-128), so
    prepare dispatches bf16 [T,H] + topk_weights fp32 [T,k] + topk_ids int32 [T,k] through EP-group all_gatherv
    (all2all.py:85-123) with uniform sizes; symmetric memory off (VLLM_USE_NCCL_SYMM_MEM default 0), so three
    ncclAllGather calls in one group (pynccl.py:199-221), each priced as its own collective (overlap inside the
    group not modelled: guessed); combine: one ncclReduceScatter of bf16 [dp*T,H] (all2all.py:125-137)."""
    b = LC._B()
    g = int(graph)
    for nbytes in (T * H * 2, T * topk * 4, T * topk * 4):
        LC.nccl_launch(b, 0, "all_gather", dp, dp * nbytes, g, cite_extra=";" + V + "all2all.py:85-123;pynccl.py:199-221",
                       ver=NCCL_VER)
    LC.nccl_launch(b, 0, "reduce_scatter", dp, dp * T * H * 2, g, cite_extra=";" + V + "all2all.py:125-137", ver=NCCL_VER)
    L = b.frame()
    L["guessed"] = 1
    return L


def sfa_copy(M, K, graph, ref="UP_A6B5"):
    """DeepGEMM fp8_gemm_nt brings a column-major [M, K/128] fp32 activation-scale tensor to the TMA-aligned
    layout (stride align(M,4)) with a torch copy_ when M % 4 != 0 (DG:csrc/jit_kernels/impls/smxx_layout.hpp:
    118-128; lowering/deepgemm_fp8_block.py:_sfa_transform 'colmajor'). At V the FlashInfer-DeepGEMM dynamic
    kernel's M >= 32 branch quantises with column_major_scales=True and no tma_aligned_scales
    (V:vllm/model_executor/kernels/linear/scaled_mm/flashinfer.py:277-298; layers/quantization/utils/
    fp8_utils.py:566-620), so its scales are 'colmajor'. -> launches or None."""
    import deepgemm_fp8_block as LD
    kind, grid, nbytes = LD._sfa_transform(np.array([int(M)]), np.array([int(K)]), ref, "colmajor")
    kind, grid, nbytes = int(kind[0]), float(grid[0]), float(nbytes[0])
    if kind == 0:
        return None
    C = "DG@a6b593d:csrc/jit_kernels/impls/smxx_layout.hpp:118-139 (" + ("torch copy_" if kind == 2 else "transpose_fp32") + ")"
    if kind == 2:
        b = LC._B()
        LC.copy_launch(b, 0, nbytes / 2, int(graph), "deepgemm_sfa_copy", C)
        return b.frame()
    return launch.frame(R0, name="deepgemm_sfa_transpose", grid=max(1.0, grid), occ=4, hbm_bytes=nbytes,
                        graph=int(graph), guessed=1, cite=C)


# ============================================================================ eager host work (framework ops)
# Python host work of regions that run without a CUDA graph, counted from code at V (torch 2.11.0, triton 3.6.0,
# flashinfer 0.6.13, DG a6b593d), T above the capture ceiling (CUDAGraphMode.NONE: CUDAGraphWrapper calls the
# runnable, V:vllm/compilation/cuda_graph.py:244-254; PiecewiseBackend runs the Inductor artifact,
# piecewise_backend.py:358-380). Unit: one binding call that launches nothing (allocation, view, size/stride
# query, custom-op dispatch entry, CUDA driver host call) or one Python call frame in library code (C2 convention,
# step/HOST_BOUNDARY.md), each priced at t_pyop. Launches stay t_host each (the lowering's graph=0 rows).
# (binding calls, Python frames) per call:
#   lin       fp8 block linear (torch.ops.vllm.dynamic_flashinfer_deepgemm_blockscale_gemm, V:kernels/linear/
#             scaled_mm/flashinfer.py:191-323; DG sm90_fp8_gemm_1d2d host: 4 cuTensorMapEncodeTiled, JIT-cache
#             lookup): 20 bind + 3 torch, 11 frames
#   qkn       q/k norm tp>1 T>2048 (rms_norm_tp.py:24,175-240): two Python Triton launches (13 frames + 11/23 binds,
#             triton@v3.6.0 runtime/jit.py:695-751, backends/nvidia/driver.py:388-451) + the fp32 AR chain
#   attn      attention split ops (unified_kv_cache_update, unified_attention_with_output, V:attention.py:769-840;
#             flash_attn.py:749-1040), eager under PIECEWISE too
#   ar_symm   tp=4 torch symm-mem (cuda_communicator.py:273-324, symm_mem.py:117-156); ar_fi flashinfer fused
#             allreduce+RMSNorm (allreduce_rms_fusion.py:164-270, flashinfer@v0.6.13 comm/trtllm_mnnvl_ar.py);
#             ar_nccl pynccl
#   router    GateLinear M > 32 (router/gate_linear.py:166)
#   moe_*     runner/moe_runner.py:118-308,792; router/fused_topk_bias_router.py:159; modular_kernel.py: TritonExperts
#             (experts/triton_moe.py:198-460; fused_moe.py:1382 config search; 2 Triton launch stacks); FlashInfer
#             CUTLASS (experts/flashinfer_cutlass_moe.py:376; flashinfer@v0.6.13 fused_moe/core.py:486-814, 2
#             AutoTuner.choose_one cache hits) + 27 CUDA runtime/driver host calls in run_moe (csrc binding.cu:
#             255,816-878; fp8_blockscale_gemm_kernel.cuh:1168,1530-1550; deep_gemm/compiler.cuh:253;
#             tma_utils.cuh:101), counted as binding-equivalents
#   dp        DEP dispatch/combine: 4 pynccl collectives (all2all.py:85-137)
#   piece     per piecewise piece, both PIECEWISE and eager: CUDAGraphWrapper.__call__ 2, PiecewiseBackend.__call__ +
#             range lookup 3, compiled-artifact call chain and split_module glue 8
# Not counted (no unit): C++ host work below the bindings (DeepGEMM config search and FNV hashing, FlashInfer
# run_moe mutex/workspace). Frames are priced at t_pyop (overstates if one frame < t_pyop; the t_frame candidate
# was not adopted, COEFFICIENTS.md section 6). BLIS_FRAME_UNIT scales the frame term for sensitivity only.
EAGER_COUNTS = dict(lin=(23, 11), qkn=(56, 47), attn=(20, 21), ar_symm=(15, 13), ar_fi=(7, 14), ar_nccl=(11, 18),
                    router=(1, 1), moe_triton=(196, 165), moe_fi=(78, 108), dp=(44, 72), piece=(1, 12))
FRAME_UNIT = float(os.environ.get("BLIS_FRAME_UNIT", "1.0"))
# CUDA runtime/driver calls that launch nothing (COEFFICIENTS.md section 8, t_rt candidate, PENDING): moe_fi's 27 are
# inside its binding count; each pynccl collective adds 4 event calls (nccl@v2.26.2-1 enqueue.cc:1419,1592,1595,
# misc/strongstream.cc:325-329), not counted. BLIS_RT_RATIO = t_rt / t_pyop prices them for the sensitivity test
# only (unset: the 27 stay binding-equivalents and pynccl adds none). The env var is not in the lowering-cache key:
# run a variant with its own BLIS_INV_CACHE.
RT_CALLS = dict(moe_fi=(27, True), ar_nccl=(4, False), dp=(16, False))     # (calls, already inside the bind count)
RT_RATIO = os.environ.get("BLIS_RT_RATIO")


def _eager(k, b, f):
    n = b + FRAME_UNIT * f
    if RT_RATIO is not None and k in RT_CALLS:
        c, inside = RT_CALLS[k]
        n += c * float(RT_RATIO) - (c if inside else 0)
    return n


EAGER = {k: _eager(k, b, f) for k, (b, f) in EAGER_COUNTS.items()}


def t_drv(t_host, t_pyop):
    """Driver cost of one cudaGraphLaunch / cudaLaunchKernel: t_host - t_pyop, floored at 5% of t_host (P3,
    COEFFICIENTS.md; breadth/launch.py _t_drv and _harness, the same rule the breadth fit prices graph replays with).
    An eager launch keeps t_host = t_drv + t_pyop (one framework op + one driver launch)."""
    d = t_host - t_pyop
    lo = 0.05 * t_host
    try:
        return max(d, lo)
    except (TypeError, RuntimeError):
        import torch
        return torch.maximum(d, lo)


def add_pyops(L, n):
    """Add n framework ops (t_pyop each) to the first launch of every alt of L (so the min over alts keeps them)."""
    if L is None or not len(L) or not n:
        return L
    L = L.copy()
    first = ~L.duplicated(subset=["row", "alt"], keep="first")
    L.loc[first.to_numpy(), "host_ops"] = L.loc[first.to_numpy(), "host_ops"].to_numpy(float) + float(n)
    return L


def piece_pyops(n_layers):
    """Python glue of a PIECEWISE or eager torch.compile step: 13 per piece, 2*NL + 1 pieces (the split at every
    unified_attention_with_output and unified_kv_cache_update op, V:vllm/config/compilation.py:747-748,1122-1141)."""
    return (2 * n_layers + 1) * EAGER["piece"]


# ============================================================================ the FPM measurement harness
# What one FPM row times (Dynamo InstrumentedScheduler benchmark, DYN:1203-1220,1289-1320,1364-1375; step/compose.py
# docstring): decode rows are the steady step of a two-step point under async scheduling (window max(G, H + chain,
# U_adm)); prefill rows are one step from idle (window serial chain + max(H, G)). Host counts per step + per request
# (framework ops, guessed), read on the code path (dynamo is_2d975ac5 / is_70544474; vllm V scheduler.py, core.py,
# multiproc_executor.py, gpu_model_runner.py):
#   decode chain  per req: _bench_make_steady_step 11, cached-request pickle 1, worker _update_states 1,
#                 _prepare_inputs 1, bookkeeping 2, ModelRunnerOutput 1 -> 17; per step: schedule 10, two RPCs 2x5,
#                 worker update/condense 10, _prepare_inputs + attention metadata 40, sampler eager dispatch 10 -> 80
#   decode update per req: update_from_output loop 4, Dynamo _extract_scheduled 2, msgspec 1 -> 7; per step: EngineCore
#                 loop 5, update tail 10, Dynamo FPM 5, output 5, tolist 2 -> 27
#   prefill serial per req 14, per step 77
# DP (dp > 1, async + MoE): coordinate_batch_across_dp all-reduces over the CPU gloo group (V:vllm/v1/worker/
# dp_utils.py:18-53; V:vllm/config/vllm.py:1047-1057): priced as one RPC (5 framework ops), guessed.
# Sampling: the harness builds SamplingParams(max_tokens=100000) directly (temperature 1.0, no top-k/top-p,
# V:vllm/sampling_params.py:236; generation_config defaults are applied by the serving layer, not here), so the
# sampler takes the plain random path (V:vllm/v1/sample/ops/topk_topp_sampler.py:147-168,191-204).
FPM_HOST_OPS = {"decode_chain": (80.0, 17.0), "decode_update": (27.0, 7.0), "prefill": (77.0, 14.0)}
DP_SYNC_PYOPS = 5.0
# Round 10: the per-request counts above are interpreted-Python statements of the scheduler/update/worker loops
# (allocate_slots, list building, dict updates, msgspec), not framework ops through the torch binding: the unit of
# work is HOST_BOUNDARY.md section 4 C2 (t_pystmt), which is not admitted (its counts are GUESSED op-equivalents).
# Pricing them at t_pyop overstated them ~15x (ITERATIONS.md Round 9 item 2: the pure-tp4 synchronous cell bounds
# the whole serial host at ~0.5 ms per step, 3-5 us per request, vs 24 x 2.95 us = 71 us per request); harmless
# while hidden under G (async), decisive in the synchronous window. They stay counted and are priced 0 (an
# unpriced gap, reported), not at the wrong unit. Per-step counts (RPCs, prepare_inputs torch ops) keep t_pyop.
FPM_PER_REQ_PRICED = 0.0
# CUDA-graph capture sizes the FPM collector passes (AIS:python/aisimulate/collector/fpm_forward/config.py:23,
# 205-225; = the pure-tp4 cell's measurements/provenance/resolved-config-node0.json compilation_config.
# cudagraph_capture_sizes, 99 sizes, max_cudagraph_capture_size 2048)
FPM_CAPTURE = sorted(set([1, 2, 4] + list(range(8, 256, 8)) + list(range(256, 513, 16)) + list(range(544, 2049, 32)) + [2048]))


# DP prefill from idle (ITERATIONS.md Round 4 item 1): with dp > 1 every idle engine-loop iteration runs
# execute_dummy_batch (V:vllm/v1/engine/core.py:1925-1963 DPEngineCoreProc.run_busy_loop; v1/worker/gpu_worker.py:
# 1101-1103: _dummy_run(uniform_decode_query_len, uniform_decode=True), FULL graph, no logits or sampler) while
# engines_running; the harness's idle steps return empty outputs (DYN is_2d975ac5:1804-1807,1843-1880 -> core.py:
# 1300-1317 model_executed False). _dummy_run does not synchronize the device (gpu_model_runner.py:5721-6090, only the
# previous input-prep event), so a prefill point timed from GO (DYN:550-560) queues behind the last dummy forward.
# Priced: one dummy forward's GPU time (count 1, guessed: 0-2 can be in flight) ahead of the step; decode steady
# steps are timed after the admission step and carry none.
DUMMY_SKIP = {"head/lm_head", "head/logits_all_gather", "head/sampler", "head/prepare_inputs"}


def fpm_dp_dummy(workload_kind, cfg):
    return workload_kind != "decode" and int(cfg.get("dp", 1)) > 1 and cfg.get("harness") == "fpm"


def fpm_host_counts(isolated, B, dp=1, async_sched=True):
    """-> dict(chain, update, serial) in framework ops for one FPM row (isolated = prefill point from idle).
    Synchronous scheduling (the cell's logged async_scheduling false): EngineCore.step runs schedule ->
    execute_model (blocking) -> update_from_output in series (DYN is_2d975ac5:12-14), and a steady decode row's
    wall_time is the period between consecutive update_from_output entries (DYN:1948-1960), so the update tail of
    the previous step, this step's schedule and the worker chain are all in the window, none hidden under G:
    serial = chain + update."""
    sync = DP_SYNC_PYOPS if dp > 1 else 0.0
    f = lambda k: FPM_HOST_OPS[k][0] + FPM_HOST_OPS[k][1] * B * FPM_PER_REQ_PRICED
    if isolated:
        return {"chain": 0.0, "update": 0.0, "serial": f("prefill") + sync}
    if not async_sched:
        return {"chain": 0.0, "update": 0.0, "serial": f("decode_chain") + sync + f("decode_update")}
    return {"chain": f("decode_chain") + sync, "update": f("decode_update"), "serial": 0.0}


def window(G, H, host):
    """Step time from device time G, forward-region host issue H and host segments (seconds; scalars or tensors):
    isolated (serial > 0): serial + max(H, G); else async depth 2: max(G, H + chain, update)."""
    if isinstance(G, (int, float)):
        if host.get("serial", 0.0) > 0:
            return host["serial"] + max(H, G)
        return max(G, H + host.get("chain", 0.0), host.get("update", 0.0))
    import torch
    seg = torch.maximum(torch.maximum(G, H + host["chain"]), host["update"])
    return torch.where(host["serial"] > 0, torch.maximum(H, G) + host["serial"], seg)


def balanced(total, n, min1=True):
    """DYN _balanced_partition:201-225: lengths differ by at most one unit (min 1 each)."""
    total, n = int(total), int(n)
    if min1:
        total = max(total, n)
    q, r = divmod(total, n)
    return [q + 1] * r + [q] * (n - r)


def fpm_batch(kind, B, P, KV):
    """An FPM row (balanced_v1) -> the step's [[new, ctx], ...]: decode B requests of 1 new token on balanced
    context (min 1 each); prefill B requests with balanced new tokens (min 1 each) on balanced cached prefix
    (token units; the harness partitions KV reads in hash blocks, priced at the mean either way)."""
    B = int(B)
    if kind == "decode":
        return [[1, c] for c in balanced(KV, B, True)]
    new = balanced(P, B, True)
    ctx = balanced(KV, B, False) if KV > 0 else [0] * B
    return [[a, c] for a, c in zip(new, ctx)]
