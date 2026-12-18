"""GEMM in the launch schema, from the v4/v5 lowerings (../gemm_hw.py, ../lowering/).

Rows whose config is read from code: one alt. cuBLAS / cuBLASLt rows (selection not public,
lowering/cublas_bf16.md): one alt per legal generic candidate, min taken (autotuner stand-in).

Round 1 (ITERATIONS.md), each from source:
- overlap of block-scale promotion with MMA, from lowering/descriptors/:
    CUTLASS blockwise cooperative and ping-pong: wait<0> then promote, mainloops exclusive -> ilp 1
      (cutlass_sm90.md table rows 4a/4b); FFMA per accumulator element per k-block -> 2 ops.
    DeepGEMM 1d2d: math WGs not lockstep, may drift S-1 k-blocks -> ilp = #math WGs
      (deepgemm_family.md); FlashInfer / TRT-LLM ports: same drift bound -> ilp = BLOCK_M/64.
    Triton block fp8: wait 0 after each dot, FMUL+FFMA on acc (3 ops), 3 CTAs/SM interleave
      -> ilp = occupancy (triton_quant.md).
- TMA multicast from each lowered config's cluster (cluster_m shares the B tile, cluster_n the A
  tile; DeepGEMM multicast_on_a), generic cuBLAS candidates 2x1 for large tiles (cublas_bf16.md).
- vLLM per-token activation quant = the Inductor-generated kernel the collector runs
  (lowering/inductor_fp8_quant.md): grid, threads, x read twice, extra split kernels.
- L2 residency the timing protocol creates: the weight copies cycled per replay (gemm.copies,
  collectors cited there); a working set inside the 50 MB L2 (hopper_facts.md) is served from L2
  across replays (smooth threshold, no coefficient).
"""
from __future__ import annotations

import os
import sys

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, os.path.dirname(HERE))
sys.path.insert(0, os.path.join(os.path.dirname(HERE), "lowering"))
sys.path.insert(0, HERE)
import launch  # noqa: E402
import gemm_hw  # noqa: E402
from gemm import BYTES, copies  # noqa: E402
from common import chip as _chip  # noqa: E402
import deepgemm_fp8_block as LD  # noqa: E402
import inductor_fp8_quant as LQ  # noqa: E402
import sglang_trtllm_fp8 as LS  # noqa: E402
import vllm_fp8_linear as LV  # noqa: E402

L2_BYTES = 50e6  # H200 L2 (lowering/hopper_facts.md)
HINT_M_INNER_MAX = 132 * 64 - 1   # largest M hint that keeps the INNER (single-config) reduction hint
SWEEP_K_MAX = 65536               # K of the collector's first (largest) GEMM case


def _struct(df):
    """Per-row structure from the lowerings: ilp, promotion ops/element/k-block, multicast."""
    n = len(df)
    ilp = np.ones(n); pops = np.zeros(n); mcA = np.ones(n); mcB = np.ones(n)
    M = df["m"].to_numpy(); N = df["n"].to_numpy(); K = df["k"].to_numpy()
    ks = df["kernel_source"].to_numpy(); coll = df["collection"].to_numpy(); dt = df["gemm_dtype"].to_numpy()
    for c in np.unique(coll):
        v = c.split("/")[1]
        for src in np.unique(ks[coll == c]):
            i = np.where((coll == c) & (ks == src))[0]
            Mi, Ni, Ki = M[i], N[i], K[i]
            r = None
            if src == "CutlassFP8ScaledMMLinearKernel":
                r = LV.cutlass_fp8_configs(Mi, Ni, Ki, v)
            elif src == "CutlassFp8BlockScaledMMKernel":
                r = LV.cutlass_fp8_block_configs(Mi, Ni, Ki, v); pops[i] = 2
            elif src == "FlashInferFp8BlockScaledMMKernel":
                r = LV.flashinfer_fp8_block_configs(Mi, Ni, Ki, v); pops[i] = 2
                ilp[i] = np.maximum(np.asarray(r["BM"]) // 64, 1)
            elif src in ("DeepGemmFp8BlockScaledMMKernel", "sglang_deepgemm_gemm_nt_f8f8bf16"):
                d = LD.configs(Mi, Ni, Ki, c); pops[i] = 2
                ilp[i] = np.asarray(d["num_math_threads"], float) / 128
                mult = np.asarray(d["multicast"], float); on_a = np.asarray(d["multicast_on_a"], bool)
                mcA[i] = np.where(on_a, mult, 1); mcB[i] = np.where(on_a, 1, mult)
            elif src == "sglang_sgl_kernel_fp8_scaled_mm":
                r = LS.sgl_fp8_scaled_mm_configs(Mi, Ni, Ki, v)
            elif src == "sglang_triton_w8a8_block_fp8":
                pops[i] = 3
                # Round 2: ilp = resident CTAs/SM computed per config (gemm_hw._lowered_v5:
                # SMEM_PER_SM // (stages*(BM+BN)*BK + 1024)), not a fixed 3 (triton_quant.md)
                rt = LS.sgl_triton_block_fp8_configs(Mi, Ni, Ki, v)
                smem = np.asarray(rt["stages"]) * (np.asarray(rt["BM"]) + np.asarray(rt["BN"])) * np.asarray(rt["BK"])
                ilp[i] = np.clip(gemm_hw.SMEM_PER_SM // (smem + 1024), 1, 16)
            elif src == "torch_flow":
                fb = i[dt[i] == "fp8_block"]
                if len(fb):
                    rr = LS.trtllm_fp8_block_configs(M[fb], N[fb], K[fb], v); pops[fb] = 2
                    ilp[fb] = np.maximum(np.asarray(rr["BM"]) // 64, 1)
                    if "cluster_m" in rr:
                        mcB[fb] = np.asarray(rr["cluster_m"], float); mcA[fb] = np.asarray(rr.get("cluster_n", 1), float)
            if r is not None and "cluster_m" in r:
                mcB[i] = np.asarray(r["cluster_m"], float); mcA[i] = np.asarray(r["cluster_n"], float)
    return ilp, pops, np.maximum(mcA, 1), np.maximum(mcB, 1)


# Pipeline roles per kernel (form cycle, SCHEMA.md pro_hidden / epi_hidden), from the descriptors:
#   CUTLASS sm90 KernelTmaWarpSpecialized (schedule 0, non-persistent, one consumer WG): one tile per CTA,
#     nothing to overlap fill or drain with inside the CTA (resident CTAs overlap via occ) -> (0, 0)
#   Cooperative (2, 3): persistent; after mma_tail the producer warp prefetches the next tile's first
#     stages during the epilogue; both WGs run the epilogue -> (1, 0)
#     (descriptors/cutlass_sm90_KernelTmaWarpSpecializedCooperative*.yaml epilogue.overlap)
#   Pingpong (1, 4): persistent; the two consumer WGs own alternate tiles and one WG's epilogue runs
#     under the other's mainloop -> (1, 1) (descriptors/cutlass_sm90_KernelTmaWarpSpecializedPingpong*.yaml)
#   DeepGEMM 1d2d: stage ring continuous across tiles, the TMA store's wait deferred to the next tile's
#     epilogue -> (1, 1); FlashInfer / TRT-LLM ports (5, 6; TRT-LLM fp8 block): ring restarts per tile,
#     store waited immediately, producer prefetch only -> (1, 0) (descriptors/deepgemm_family.md table)
#   Triton block fp8 (cp.async, non-persistent): (0, 0), in-flight depth num_stages - 1 (prefetch
#     distance, AssignLatencies.cpp:80; descriptors/triton_w8a8_block_fp8_sm90.yaml numBuffers)
#   cuBLAS generic candidates (guessed): persistent candidates (1, 0), else (0, 0)
_ROLES = {0: (0.0, 0.0), 1: (1.0, 1.0), 2: (1.0, 0.0), 3: (1.0, 0.0), 4: (1.0, 1.0), 5: (1.0, 0.0), 6: (1.0, 0.0)}


def _roles(df):
    """Per-row (pro_hidden, epi_hidden, stage-depth offset) of the source-lowered GEMM kernel."""
    n = len(df)
    ph = np.zeros(n); eh = np.zeros(n); doff = np.zeros(n)
    M = df["m"].to_numpy(); N = df["n"].to_numpy(); K = df["k"].to_numpy()
    ks = df["kernel_source"].to_numpy(); coll = df["collection"].to_numpy(); dt = df["gemm_dtype"].to_numpy()

    def put(i, sched):
        sched = np.asarray(sched, int)
        ph[i] = [_ROLES.get(int(x), (0.0, 0.0))[0] for x in sched]
        eh[i] = [_ROLES.get(int(x), (0.0, 0.0))[1] for x in sched]
    for c in np.unique(coll):
        v = c.split("/")[1]
        for src in np.unique(ks[coll == c]):
            i = np.where((coll == c) & (ks == src))[0]
            Mi, Ni, Ki = M[i], N[i], K[i]
            if src == "CutlassFP8ScaledMMLinearKernel":
                put(i, LV.cutlass_fp8_configs(Mi, Ni, Ki, v)["schedule"])
            elif src == "CutlassFp8BlockScaledMMKernel":
                put(i, LV.cutlass_fp8_block_configs(Mi, Ni, Ki, v)["schedule"])
            elif src == "FlashInferFp8BlockScaledMMKernel":
                put(i, LV.flashinfer_fp8_block_configs(Mi, Ni, Ki, v)["schedule"])
            elif src in ("DeepGemmFp8BlockScaledMMKernel", "sglang_deepgemm_gemm_nt_f8f8bf16"):
                ph[i] = 1.0; eh[i] = 1.0
            elif src == "sglang_sgl_kernel_fp8_scaled_mm":
                put(i, LS.sgl_fp8_scaled_mm_configs(Mi, Ni, Ki, v)["schedule"])   # 0/1/2 as CUTLASS above
            elif src == "sglang_triton_w8a8_block_fp8":
                doff[i] = -1.0
            elif src == "torch_flow":
                fb = i[dt[i] == "fp8_block"]
                ph[fb] = 1.0
    return ph, eh, doff


def gemm(df):
    m = gemm_hw.HardwareGemmV5(_chip("h200_sxm"))
    X = m.phi(df)
    lo, known = gemm_hw._lowered_v5(df)
    n = X["_n"]
    valid = X["valid"]
    r, c = np.nonzero(valid)
    BM, BN, BK, nk = (X[k][r, c] for k in ("BM", "BN", "BK", "nk"))
    M = df["m"].to_numpy(float)[r]; N = df["n"].to_numpy(float)[r]; K = df["k"].to_numpy(float)[r]
    fp8 = X["isfp8"][r, 0] > 0
    gen = ~X["known"][r]
    gen_split = np.asarray([g[2] for g in [(bm, bn, s, ps) for bm, bn in gemm_hw.GEN_TILES
                                           for s in gemm_hw.GEN_SPLITS for ps in (0, 1)]], float)
    tiles = np.where(gen, np.ceil(M / BM) * np.ceil(N / BN), lo["tiles"][r])
    split = np.where(gen, gen_split[c], np.nan_to_num(lo["split"][r], nan=1.0))
    units = tiles * split
    flops = 2 * BM * BN * BK * nk
    eb = X["eb"][r, 0]
    occ = np.where(gen, 1.0, np.nan_to_num(lo["occ"][r], nan=1.0))
    ilp_r, pops_r, mcA_r, mcB_r = _struct(df)
    ilp = np.where(gen, 1.0, ilp_r[r]); pops = np.where(gen, 0.0, pops_r[r])
    big = (BM >= 128) & (BN >= 128)
    mcA = np.where(gen, 1.0, mcA_r[r]); mcB = np.where(gen, np.where(big, 2.0, 1.0), mcB_r[r])
    # protocol L2 residency (copies cycled per replay)
    cp, shared = copies(df)
    dt = df["gemm_dtype"].to_numpy()
    ebr = np.array([BYTES[d][0] for d in dt], float)
    Mr, Nr, Kr = (df[k].to_numpy(float) for k in ("m", "n", "k"))
    wset = cp * Kr * Nr * ebr + np.where(shared, 1, cp) * (Mr * Kr * ebr + Mr * Nr * 2)
    hit = 1.0 / (1.0 + (wset / L2_BYTES) ** 8)
    hbm = X["U2"][r, c] * (1 - hit[r])
    l2 = units * (BM / mcA + BN / mcB) * BK * nk * eb + M * N * 2
    # pipeline fields (form cycle): one k-block per iteration; stage = the A and B tiles this CTA
    # issues (multicast share, as l2 above); stages from the lowered config (generic: GEN_STAGES);
    # epilogue = the output tile (bf16; split-K partials fp32) and its scaling (fp8: 2 FMUL/elem)
    ph_r, eh_r, doff_r = _roles(df)
    gen_ps = np.asarray([ps for bm, bn in gemm_hw.GEN_TILES for s in gemm_hw.GEN_SPLITS for ps in (0, 1)], float)
    ph = np.where(gen, gen_ps[c], ph_r[r]); eh = np.where(gen, 0.0, eh_r[r])
    stg = np.maximum(X["ST"][r, c] + np.where(gen, 0.0, doff_r[r]), 1.0)
    pipe = dict(n_iter=nk, st_bytes=(BM / mcA + BN / mcB) * BK * eb, stages=stg,
                epi_bytes=BM * BN * np.where(split > 1, 4.0, 2.0), epi_cc=np.where(fp8, 2.0, 1.0) * BM * BN,
                pro_hidden=ph, epi_hidden=eh)
    main = launch.frame(r, alt=c, name="gemm", grid=units, occ=occ, units=units, ilp=ilp, **pipe,
                        u_tc_bf16=np.where(fp8, 0, flops), u_tc_fp8=np.where(fp8, flops, 0),
                        u_cc=pops * BM * BN * nk,
                        # wait<0> on every k-block before promotion drains the wgmma pipeline:
                        # one dependent step per k-block (descriptors: CUTLASS 4a/4b, DeepGEMM,
                        # FlashInfer/TRT-LLM ports, Triton block fp8 pendings=0)
                        u_chain=np.where(pops > 0, nk, 0.0),
                        # Triton block fp8 loads a_s/b_s with plain synchronous loads each k-block
                        # (descriptors/triton_quant.md, Part A): one dependent global round trip
                        u_gdep=np.where(df["kernel_source"].to_numpy()[r] == "sglang_triton_w8a8_block_fp8", nk, 0.0),
                        hbm_bytes=hbm, l2_bytes=np.maximum(l2, X["U2"][r, c]),
                        guessed=gen.astype(int),
                        cite=np.where(gen, "UNVERIFIABLE (audit/audit_dense.json): cuBLAS(Lt) closed heuristic "
                                      "picks the kernel; generic candidates (lowering/cublas_bf16.md)",
                                      "lowering/*.md, descriptors/"))
    parts = [main]
    sk = split > 1
    if sk.any():
        g = np.ceil(M[sk] * N[sk] / 4096)
        parts.append(launch.frame(r[sk], alt=c[sk], name="splitk_reduce", grid=g, occ=8,
                                  hbm_bytes=M[sk] * N[sk] * (4 * split[sk] + 2), u_cc=M[sk] * N[sk] * split[sk] / g,
                                  cite="lowering/cublas_bf16.md (splitKreduce_kernel)", guessed=1))
    # activation quant: Inductor kernel for vLLM per-token (the collector's path), else quant_pass
    ks = df["kernel_source"].to_numpy(); coll = df["collection"].to_numpy()
    q_bytes = lo["q_bytes"].copy(); q_grid = lo["q_grid"].copy(); q_thr = lo["q_threads"].copy(); q_k = lo["q_kernels"].copy()
    q_gdep = np.zeros(len(df)); q_chain = np.zeros(len(df)); q_guess = np.zeros(len(df))
    for cn in np.unique(coll[ks == "CutlassFP8ScaledMMLinearKernel"]):
        i = np.where((ks == "CutlassFP8ScaledMMLinearKernel") & (coll == cn))[0]
        # Round 5: the kernel config is the one compiled at the FIRST call of the worker, not at the queried
        # shape. QuantFP8 is compiled by torch.compile(forward_native, dynamic=True, backend="inductor",
        # options={"graph_partition": False}) (vllm@v0.30.0 vllm/model_executor/custom_op.py:233-266,
        # vllm/model_executor/utils.py:184-188): one dynamic graph whose Triton config is fixed by the size
        # hints of the compiling call; vLLM's max_autotune / coordinate_descent switches apply only to
        # VllmBackend single-size ranges (vllm/compilation/compiler_interface.py:752-759), so torch defaults
        # (off: torch@v2.13.0 torch/_inductor/config.py:514,756). The collector's sweep runs token counts,
        # N and K in descending order (aisim collector/case_generator.py:1702-1704), so the compiling call is
        # M = 32768, K = 65536: R0_BLOCK 2048, XBLOCK 1 and, since M_hint >= 132*64 (ir.py:1495), the DEFAULT
        # hint -> 6 configs benchmarked at the first launch (triton_heuristics.py:4326-4351). Stand-in: the
        # contiguous config (XBLOCK 1, R0 2048, 16 warps; the INNER pick at that K_hint), guessed.
        q = LQ.quant_launch(df["m"].to_numpy()[i], df["k"].to_numpy()[i], cn.split("/")[1],
                            hint_M=HINT_M_INNER_MAX, hint_K=SWEEP_K_MAX)
        q_bytes[i] = q["bytes_read"] + q["bytes_written"]; q_grid[i] = q["grid_ctas"]
        q_thr[i] = q["threads_per_cta"]; q_k[i] = q["kernels_launched"]; q_guess[i] = 1
        # num_stages = 1: loads not pipelined (triton@v3.6.0 Pipeliner/AssignLatencies.cpp:241-247); per CTA the
        # amax r-loop then the quant r-loop, one dependent global load per R0 block each, and one block
        # reduction (5 warp-shuffle rounds + smem barrier + log2(num_warps) rounds + scale broadcast barrier)
        rit = np.ceil(np.asarray(df["k"].to_numpy()[i], float) / np.maximum(np.asarray(q["r0_block"], float), 1))
        q_gdep[i] = 2.0 * np.maximum(rit, 1.0)
        q_chain[i] = 7.0 + np.log2(np.maximum(np.asarray(q["num_warps"], float), 1.0))
    # Round 2: CUTLASS fp8-block rows -> Inductor group-128 quant (lowering/inductor_fp8_quant.py
    # group_quant_launch): compulsory bytes to HBM, the looped variant's re-read to L2, and the
    # scale-transpose clone as its own launch (fusion unresolved -> guessed).
    q_l2 = q_bytes.copy(); q_cite = np.full(len(df), "lowering/vllm_fp8_linear.md, sglang_trtllm_fp8.md", object)
    q_cite[ks == "CutlassFP8ScaledMMLinearKernel"] = "lowering/inductor_fp8_quant.md (per-token, Inductor)"
    tr = {}
    for cn in np.unique(coll[ks == "CutlassFp8BlockScaledMMKernel"]):
        i = np.where((ks == "CutlassFp8BlockScaledMMKernel") & (coll == cn))[0]
        g = LQ.group_quant_launch(df["m"].to_numpy()[i], df["k"].to_numpy()[i], cn.split("/")[1])
        q_bytes[i] = g["bytes_read"] + g["bytes_written"]; q_l2[i] = g["bytes_read_issued"] + g["bytes_written"]
        q_grid[i] = g["grid_ctas"]; q_thr[i] = g["threads_per_cta"]; q_k[i] = 1; q_guess[i] = 1
        q_cite[i] = ("lowering/inductor_fp8_quant.py group_quant_launch: QuantFP8._quantize_group_native "
                     "under Inductor (vllm@" + cn.split("/")[1] + " input_quant_fp8.py; config runtime-tuned)")
        for j, ii in enumerate(i):
            tr[ii] = (g["t_grid"][j], g["t_bytes"][j])
    # Round 3k: TRT per-tensor dynamic quant reads the input twice (amax, then apply); the amax read is now its own
    # launch (_trt_per_tensor_dynamic_extra), so act_quant keeps the apply's read + write only
    tpt = (ks == "torch_flow") & (df["gemm_dtype"].to_numpy() == "fp8")
    q_bytes[tpt] = np.maximum(q_bytes[tpt] - df["m"].to_numpy(float)[tpt] * df["k"].to_numpy(float)[tpt] * 2.0, 0.0)
    q_l2[tpt] = q_bytes[tpt]
    qb = q_bytes[r]
    q = qb > 0
    if q.any():
        thr = np.maximum(q_thr[r][q], 32)
        parts.append(launch.frame(r[q], alt=c[q], name="act_quant", grid=np.maximum(q_grid[r][q], 1),
                                  occ=np.clip(np.floor(2048 / thr), 1, 32), hbm_bytes=qb[q],
                                  l2_bytes=np.maximum(q_l2[r][q], qb[q]), guessed=q_guess[r][q],
                                  u_gdep=q_gdep[r][q], u_chain=q_chain[r][q],
                                  cite=q_cite[r][q]))
        extra = q_k[r][q] - 1
        e = extra > 0
        if e.any():
            parts.append(launch.frame(r[q][e], alt=c[q][e], name="quant_extra_launch", grid=1,
                                      hbm_bytes=1.0, cite="quant kernels_launched"))
    parts += _trt_per_tensor_dynamic_extra(df, r, c)
    if tr:
        tm = np.isin(r, list(tr))
        tg = np.array([tr[x][0] for x in r[tm]], float); tb = np.array([tr[x][1] for x in r[tm]], float)
        parts.append(launch.frame(r[tm], alt=c[tm], name="scale_transpose_clone", grid=tg, occ=16,
                                  hbm_bytes=tb, guessed=1,
                                  cite="lowering/inductor_fp8_quant.py group_quant_launch: scales.transpose()"
                                       ".contiguous() clone; fusion under loop_ordering_after_fusion unresolved"))
    out = pd.concat(parts, ignore_index=True)
    # UNVERIFIABLE rows (audit/audit_dense.json: cuBLAS/cuBLASLt closed heuristic picks the kernel):
    # every launch of a row without a source-lowered GEMM config is guessed
    unk = ~known
    out.loc[unk[out["row"].to_numpy()], "guessed"] = 1
    return out


C_TRT_PT_DYN = ("TRT@v1.3.0rc20/rc29:tensorrt_llm/_torch/modules/linear.py (rc20 :641-651, rc29 :753-763 dynamic "
                "quantize_e4m3_per_tensor, then cur_input_scale.to(torch.float32)); cpp/tensorrt_llm/thop/fp8Op.cpp:40-65,96-148 "
                "(e4m3_dynamic_quantize -> invokeComputeScalesAndQuantizeMatrix); cpp/tensorrt_llm/common/cudaFp8Utils.cu "
                "rc20:536-545 / rc29:597-626 (PER_TENSOR: cudaMemsetAsync(scale) + amax kernel + invokeQuantizeMatrix); amax "
                "rc20 computeFP8QuantizeScale<PER_TENSOR> grid 1024 x block 1024 (:409-420), rc29 "
                "computeFP8QuantizeScalePerTensorVec grid scaleMatrixVecGridSize x 256 (:425-460); bf16 atomicMaxExtd = load "
                "+ atomicCAS loop (rc20 :335-350); blockReduceMax (reduceKernelUtils.cuh:130: warp shuffles, smem, barrier, "
                "warp shuffles)")


def _trt_per_tensor_dynamic_extra(df, r, c):
    """TRT torch_flow fp8 (per-tensor, dynamic): the three launches of quantize_e4m3_per_tensor besides the apply
    kernel (act_quant). Round 3k: quant_pass reports them as n_kernels = 4, but gemm_hw reads kernels_launched,
    so they were dropped. memset node (2 B), amax kernel (its own grid: rc20 a fixed 1024 x 1024-thread grid,
    i.e. ceil(1024 / (2 x 132)) = 4 waves however small the input), scale cast (1 element)."""
    ks = df["kernel_source"].to_numpy(); dt = df["gemm_dtype"].to_numpy(); coll = df["collection"].to_numpy()
    sel = (ks[r] == "torch_flow") & (dt[r] == "fp8")
    if not sel.any():
        return []
    rr, cc = r[sel], c[sel]
    M = df["m"].to_numpy(float)[rr]; K = df["k"].to_numpy(float)[rr]
    MK = M * K
    v20 = np.array([str(x).endswith("rc20") for x in coll[rr]])
    vec = np.maximum(1, np.minimum(np.ceil(np.floor(MK / 8) / 256), 65536))   # scaleMatrixVecGridSize
    grid = np.where(v20, 1024.0, vec)
    thr = np.where(v20, 1024.0, 256.0)
    # per thread: grid-stride element loads (rc20 scalar, rc29 one float4 per 8 elements), then the block reduce
    per_thr = np.where(v20, np.ceil(MK / (1024.0 * 1024.0)), np.ceil(MK / 8.0 / (vec * 256.0)))
    warps = thr / 32
    # chain: warp shuffle max (5) + smem store/barrier (2) + warp-0 shuffle max (5) = 12 on-chip steps
    # gdep: element load rounds (unrolled loop body issues one load per trip) + the bf16 atomicMaxExtd
    # (plain load of the scale, then atomicCAS whose return value the loop condition needs) = 2
    out = [launch.frame(rr, alt=cc, name="quant_scale_memset", grid=1, occ=16, hbm_bytes=2.0, cite=C_TRT_PT_DYN),
           launch.frame(rr, alt=cc, name="quant_amax", grid=grid, occ=np.floor(2048 / thr),
                        hbm_bytes=MK * 2.0, u_cc=MK * 2.0 / grid + warps * 12,
                        u_gdep=np.maximum(per_thr, 1.0) + 2.0, u_chain=12.0, cite=C_TRT_PT_DYN),
           launch.frame(rr, alt=cc, name="quant_scale_cast_f32", grid=1, occ=16, hbm_bytes=6.0, u_cc=1.0,
                        u_gdep=1.0, cite=C_TRT_PT_DYN)]
    return out


TABLES = {("gemm", "gemm"): gemm}
