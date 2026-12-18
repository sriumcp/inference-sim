"""Step-level (FPM) composition: one FPM row -> the GPU launches of one vLLM 0.25.1 forward step of
MiniMax-M2.7 on H200, built from the breadth lowerings (../breadth/lower_*.py) on synthetic per-op
rows that carry the same columns as the AISimulate op tables, plus step-only launches.

DEVELOPMENT SET ONLY (GATES.md amendment 6): MiniMax-M2.7 / vLLM 0.25.1 / H200, every mode.

What one FPM row times (dev data: manifest.json aisim_commit f2a2b61b, an internal AISimPlayground
collection not in the public clone; the public collector at aisimulate@8ae6b658 writes the same
schema, collector/fpm_forward/database.py:259-343, and its runtime pins Dynamo's scheduler):
  - Timing: Dynamo InstrumentedScheduler benchmark wall_time = monotonic at schedule() return
    (after the attention-DP GO barrier) -> monotonic at update_from_output() entry on the
    EngineCore (DYN:1203-1220,1289-1320,1364-1375): executor broadcast, worker prepare-inputs +
    H2D, the forward (graph / piecewise / eager), logits, sampler, D2H, result return. One FPM per
    point (DYN:2942-2980), no repeats (measurement_repeats 1, warmup 5 = 1 prefill + 5 decode steps
    before the sweep, DYN:2729-2741). latency_ms = max over DP ranks (database.py:335).
  - DP: every rank builds the same grid and runs the SAME point with batch_size requests
    (DYN:287-300, native_artifact.py:680-720), so dep rows are per-rank coordinates.
  - Batch: balanced_v1 = DYN _balanced_partition:201-225 (prefill new tokens, min 1 each; prefill
    KV reads in hash-block units; decode context lengths, min 1 each).
  - Content (pre-declared routing, fixed before scoring round 2): the kv_seed_regime labels exist
    only from dynamo@2d975ac541 (#14029, the commit that added kv-warm), which also made synthetic
    prompts salted random token ids (_bench_synthetic_token_ids, is_2d975ac5:3594-3630; DYN still
    used zeros). Prefill and fake_fallback decode therefore route independent random ids, which
    Dynamo itself notes "draw an unnaturally flat expert distribution" (DYN2:3632-3636); real_kv
    decode routes real-text chains (DYN2 _kvwarm_inject_borrowed:5581-5640), for which no
    collector-derived distribution exists; MiniMax-M2 is trained with aux-loss-free bias balancing
    (e_score_correction_bias, use_routing_bias in config.json), so the same i.i.d. uniform top-k
    is declared for it. Declared: uniform_random for every row; balanced and power_law_1.2
    (AISimulate's op-level default) are sensitivity only. Routing is the real router on those
    tokens, so per-expert load is a distribution, not reproducible from the row. EPLB off in
    every row (enable_eplb column, resolved config).
  - vLLM settings of the run (measurements/provenance/resolved-config-*.json): O2, cudagraph_mode
    default (FULL_AND_PIECEWISE), capture sizes 1..2048, async_scheduling unset (None) in the
    self-benchmark configs (tep4) -> vLLM 0.25.1 enables it (vllm/config/vllm.py:992-1040; the
    pure-tp4/dep4 'async False' configs belong to static-serving runs, not FPM), prefix caching
    on, max_num_batched_tokens 8192, all2all allgather_reducescatter, kv fp8, moe/linear auto.

Composition rule (exact for identical layers): a row's time = sum over ops of rep x op time, where
op time = min over the op's alts of the series sum of its launches. Per-layer ops are priced once
and multiplied by the 62 layers; every op is lowered once per unique shape.

Nothing is fitted here. Structure guessed rather than read from code carries guessed=1.
"""
from __future__ import annotations

import functools
import math
import os
import sys
import zlib

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
EXP = os.path.dirname(HERE)
BREADTH = os.path.join(EXP, "breadth")
for p in (BREADTH, EXP, os.path.join(EXP, "lowering")):
    if p not in sys.path:
        sys.path.insert(0, p)

import launch  # noqa: E402
import lower_attention as LA  # noqa: E402
import lower_comm_misc as LC  # noqa: E402
import lower_gemm as LG  # noqa: E402
import lower_moe as LM  # noqa: E402

# ------------------------------------------------------------------ model (catalog graph.yaml, config.json)
# substrate/catalog/models/minimax-m2.7/graph.yaml; rotary_dim 64, sigmoid routing + bias, no shared
# expert from the model's config.json (vllm@v0.25.1:vllm/model_executor/models/minimax_m2.py:98-110,196-205)
H, NL, HQ, HKV, D, E, TOPK, INTER, VOCAB, ROT = 3072, 62, 48, 8, 128, 256, 8, 1536, 200064, 64
SMS = 132
V = "vllm@v0.25.1:"
DYN = "dynamo@41882ae9:components/src/dynamo/vllm/instrumented_scheduler.py"
DYN2 = "dynamo@b83b1d93:components/src/dynamo/vllm/instrumented_scheduler.py"

# CUDA-graph capture sizes the FPM run used (measurements/provenance/resolved-config-node0.json,
# compilation_config.cudagraph_capture_sizes; = aisimulate collector/fpm_forward/config.py:205-224)
CAPTURE = sorted(set([1, 2, 4] + list(range(8, 256, 8)) + list(range(256, 513, 16)) + list(range(544, 2049, 32)) + [2048]))
MAX_CAPTURE = 2048

# Collections whose lowering configs stand in for vLLM 0.25.1 (nearest measured release, same kernels)
GEMM_COLL, ATTN_COLL, MOE_VER, CA_COLL = "vllm/0.25.0", "vllm/0.25.0", "0.25.0", "vllm/0.24.0"

# Step-context L2: each layer has its own weights, so no weight stays L2-resident between launches
# (unlike the collector's replayed single GEMM). Override the protocol copy model (gemm.copies).
LG.copies = lambda df: (np.full(len(df), 1e6), np.ones(len(df), bool))


def pad_tokens(t):
    """Token count a captured graph replays at: the smallest capture size >= t."""
    for c in CAPTURE:
        if c >= t:
            return c
    return t


# ------------------------------------------------------------------ MoE routing (busiest EP rank)
_ORIG_WORKLOAD = LM.workload


@functools.lru_cache(maxsize=None)
def _uniform_random(T, E_, topk, ep, draws=5):
    """Per-token top-k of distinct experts drawn uniformly (salted random token ids at prefill,
    DYN2 _bench_synthetic_token_ids; a stand-in for real-text routing at decode, guessed). Expert
    placement linear (resolved config expert_placement_strategy=linear, EPLB off in every row):
    rank r owns experts [r*E/ep, (r+1)*E/ep). The step waits for the busiest rank, so the stats
    are those of the rank with the most token-expert pairs, averaged over draws."""
    rng = np.random.default_rng(zlib.crc32(repr((T, E_, topk, ep, "urand")).encode()))
    El = E_ // ep
    acc_s, acc_c = [], []
    for _ in range(draws):
        sel = np.argpartition(rng.random((T, E_), dtype=np.float32), topk, axis=1)[:, :topk]
        cnt = np.bincount(sel.ravel(), minlength=E_)
        r = int(cnt.reshape(ep, El).sum(1).argmax())
        loc = (sel >= r * El) & (sel < (r + 1) * El)
        cl = cnt[r * El:(r + 1) * El]
        tok0 = int(loc.any(1).sum())
        acc_s.append(LM._stats(cl, tok0, topk))
        acc_c.append(LM._stats(cl, tok0, topk, clamp_extra=int(tok0 * topk - cl.sum())))
    out = {k: float(np.mean([a[k] for a in acc_s])) for k in acc_s[0]}
    out.update({k + "_c": float(np.mean([a[k] for a in acc_c])) for k in acc_c[0]})
    return out


def _workload(T, E_, topk, ep, dist, draws=5):
    if dist == "uniform_random":
        return _uniform_random(int(T), int(E_), int(topk), int(ep))
    return _ORIG_WORKLOAD(T, E_, topk, ep, dist, draws)


LM.workload = _workload   # lower_moe._rowstats resolves `workload` at call time


# ------------------------------------------------------------------ FA3 decision with the run's split rule
def fa3_decide(b, sq, sk, Hq, Hkv, total_tokens):
    """lower_attention._fa3_decide for vLLM, except the static split cap: vLLM 0.25.1 passes
    max_num_splits = flash_attn_max_num_splits_for_cuda_graph (32, resolved config) whenever
    num_actual_tokens <= max_cudagraph_capture_size (2048 in this run), else 0 = FA3 heuristic
    (vllm@v0.25.1:vllm/v1/attention/backends/flash_attn.py:376-400,470-480). The collector's cap
    min(2b, 512, 8192) in the breadth lowering is its own config, not this run's."""
    d = dv = D
    g = Hq // Hkv
    elem = 1                                    # fp8 KV cache -> fp8 Q too (static per-tensor QuantFP8)
    causal = True
    dr = int(LA.round_hd(d)); dvr = dr
    if sq == 1 and not (64 < dr <= 128):
        causal = False
    one_wg = (dr in (64, 128)) and sq * g <= 64
    page = 64                                   # FA backend preferred block size max(16, 64), flash_attn.py:82-85
    BM0, BN0 = LA.fa3_tile("vllm", dr, dvr, causal, False, elem, False, one_wg)
    nontma = not ((page % BN0 == 0) and sq * g > BM0)
    BM, BN = LA.fa3_tile("vllm", dr, dvr, causal, False, elem, nontma, one_wg)
    static = 32 if total_tokens <= MAX_CAPTURE else 0
    nb = -(-sk // BN)
    mb = -(-(sq * g) // BM)
    if static == 0:
        static = LA.splits_heuristic(Hkv * mb, nb, mb, sk * (d + dv) * elem, causal)
    pack = bool(nontma or static > 1 or g > 1)
    splits = 1
    if static > 1 and b <= 992:
        nb_full = -(-sk // BN)
        mbp = -(-(sq * (g if pack else 1)) // BM)
        nh = Hkv if pack else Hq
        bps = math.ceil(b * mbp * nb_full * 1.1 * nh / SMS)
        splits = max(min(-(-nb_full // bps), static), 1)
    ovl = LA.fa3_overlap("vllm", dr, dvr, False, elem, nontma, one_wg)   # IntraWGOverlap (tile_size.h)
    return dict(BM=BM, BN=BN, splits=splits, pack=pack, causal=causal, wl=-1, nontma=nontma, ovl=ovl)


def lower_attn(u):
    """u: unique (b, sq, sk, Hq, Hkv, tot). FA3 varlen with AOT scheduler metadata + kv write + Q quant."""
    n = len(u)
    o = {k: np.empty(n) for k in ("BM", "BN", "splits", "pack", "causal", "wl", "nontma", "ovl")}
    for i, r in enumerate(u.itertuples(index=False)):
        dd = fa3_decide(int(r.b), int(r.sq), int(r.sk), int(r.Hq), int(r.Hkv), int(r.tot))
        for k in o:
            o[k][i] = dd[k]
    o.update(b=u.b.to_numpy(np.int64), sq=u.sq.to_numpy(np.int64), sk=u.sk.to_numpy(np.int64),
             H=u.Hq.to_numpy(np.int64), Hkv=u.Hkv.to_numpy(np.int64), d=np.full(n, D), dv=np.full(n, D),
             elem=np.ones(n, np.int64), W=np.zeros(n, np.int64), tokens=u.b.to_numpy() * u.sq.to_numpy())
    idx = np.arange(n)
    out = [LA.kv_store(idx, tokens=o["b"] * o["sq"], Hkv=o["Hkv"], d=o["d"], dv=o["dv"], elem_kv=o["elem"],
                       name="reshape_and_cache_flash", cite=V + "vllm/v1/attention/backends/flash_attn.py:1009-1033")]
    q = o["b"] * o["sq"] * o["H"] * D
    out.append(LA.elementwise(idx, "q_scaled_fp8_quant", q, q * 3.0,
                              V + "vllm/model_executor/layers/attention/attention.py:466-521 (+quant_fp8 custom op)", ops_per_elem=3))
    out += LA.fa3_main_and_tail(idx, o, LA.VFA[ATTN_COLL], tail_zero=np.ones(n, bool), two_level=True)
    return pd.concat(out, ignore_index=True)


# ------------------------------------------------------------------ step-only launches
def ew_frame(u, name, elems, rbytes, wbytes, cite, cc=2.0, sfu=0.0, guessed=0, threads=256, vec=8):
    idx = np.arange(len(u))
    elems = np.maximum(np.asarray(elems, float), 1.0)
    grid = np.maximum(1.0, np.ceil(elems / (threads * vec)))
    return launch.frame(idx, name=name, grid=grid, occ=min(32, 2048 // threads), u_cc=cc * elems / grid,
                        u_sfu=sfu * elems / grid, hbm_bytes=np.asarray(rbytes, float) + wbytes, guessed=guessed, cite=cite)


def lower_router(u):
    """GateLinear fp32 weight, fp32 out [H -> E] (models/minimax_m2.py:112-119): M <= 32 the
    specialised ops.fp32_router_gemm; else F.linear(x.float(), w) in fp32 = cuBLAS SGEMM on CUDA
    cores, because VLLM_FLOAT32_MATMUL_PRECISION defaults to "highest" (no TF32) (envs.py:570-575,
    v1/worker/gpu_worker.py:144-145; router/gate_linear.py:134-170). SGEMM tile not read: guessed."""
    M = u.M.to_numpy(float)
    idx = np.arange(len(u))
    small = M <= 32
    fl = 2.0 * M * E * H
    w = E * H * 4.0
    # one 128-thread CTA per expert row, each re-reads the M token rows (fp32_router_gemm.cu:78-86,
    # 160-162: __launch_bounds__(128,1), gridDim = kNumExperts); occupancy not read (registers): guessed
    parts = [launch.frame(idx[small], name="fp32_router_gemm", grid=E, occ=8, u_cc=fl[small] / E,
                          hbm_bytes=w + M[small] * H * 2 + M[small] * E * 4,
                          l2_bytes=w + E * M[small] * H * 2 + M[small] * E * 4, guessed=1,
                          cite=V + "csrc/libtorch_stable/fp32_router_gemm.cu:78-162; "
                          "vllm/model_executor/layers/fused_moe/router/gate_linear.py:134-170 (M<=32)")]
    big = ~small
    if big.any():
        # cuBLAS SGEMM kernel choice is not public: one alt per generic (tile, split-K) candidate,
        # min taken (the breadth convention for cuBLAS, lower_gemm.py docstring); split-K adds a reduce
        a = 0
        for bm, bn, occ in ((128, 128, 1), (128, 64, 2), (64, 64, 4), (32, 32, 8)):
            for sk in (1, 2, 4, 8, 16):
                tiles = np.ceil(M[big] / bm) * np.ceil(E / bn) * sk
                parts.append(launch.frame(idx[big], alt=a, name=f"sgemm_router_{bm}x{bn}_sk{sk}", grid=tiles, occ=occ,
                                          u_cc=fl[big] / tiles, hbm_bytes=w + M[big] * H * 4 + M[big] * E * 4 * sk,
                                          l2_bytes=M[big] * H * 4 * np.ceil(E / bn) + w * np.ceil(M[big] / bm),
                                          guessed=1, cite=V + "router/gate_linear.py:170 (cuBLAS SGEMM; candidates guessed)"))
                if sk > 1:
                    parts.append(launch.frame(idx[big], alt=a, name="splitk_reduce", grid=np.ceil(M[big] * E / 1024), occ=8,
                                              hbm_bytes=M[big] * E * 4 * (sk + 1), guessed=1, cite="cuBLAS splitKreduce (guessed)"))
                parts.append(ew_frame(u[big], "x_float_cast", M[big] * H, M[big] * H * 2, M[big] * H * 4,
                                      V + "vllm/model_executor/layers/fused_moe/router/gate_linear.py:170", cc=1))
                parts[-1]["row"] = idx[big][parts[-1]["row"].to_numpy()]
                parts[-1]["alt"] = a
                a += 1
    return pd.concat(parts, ignore_index=True)


def lower_qknorm(u):
    """Full-width RMSNorm on q (6144) and k (1024) across the TP group
    (vllm@v0.25.1:vllm/model_executor/layers/minimax_rms_norm/rms_norm_tp.py:24-40,175-237,391-395):
      tp>1, T<=2048: one Lamport kernel minimax_allreduce_rms_qk (variance all-reduce in-kernel);
      tp>1, T>2048 : Triton variance -> custom AR of fp32 [T,2] -> Triton apply;
      tp=1         : Inductor-fused norm, no comm.
    Each kernel reads and writes the local q,k slices (bf16)."""
    T = u["T"].to_numpy(float); tp = u["tp"].to_numpy(float); g = u["graph"].to_numpy()
    w = (HQ + HKV) * D / tp
    rw = T * w * 2 * 2
    idx = np.arange(len(u))
    parts = []
    lam = (tp > 1) & (T <= 2048)
    parts.append(launch.frame(idx[lam], name="minimax_allreduce_rms_qk", grid=np.maximum(1, np.ceil(T[lam] / 4)), occ=4,
                              u_cc=6 * w[lam] * 4, hbm_bytes=rw[lam] + tp[lam] * T[lam] * 8, link_bytes=(tp[lam] - 1) * T[lam] * 8,
                              link_steps=1, link_gpus=tp[lam], comm_sms=np.minimum(SMS, np.maximum(1, np.ceil(T[lam] / 4))), guessed=1,
                              cite=V + "csrc/libtorch_stable/minimax_reduce_rms_kernel.cu:758-801 (grid/threads not read)"))
    tri = (tp > 1) & (T > 2048)
    if tri.any():
        parts.append(launch.frame(idx[tri], name="qk_variance_triton", grid=T[tri], occ=8, u_cc=2 * w[tri],
                                  hbm_bytes=rw[tri] / 2 + T[tri] * 8, guessed=1, cite=V + "rms_norm_tp.py:175-190"))
        # _all_reduce_variance: tensor_model_parallel_all_reduce of the flattened fp32 [T,2] (8T bytes),
        # eager (T > 2048 > max capture). CudaCommunicator.all_reduce order (cuda_communicator.py:273-333):
        # custom AR needs a 16-byte multiple (custom_all_reduce.py:230-242) -> even T only, unregistered
        # input copied into the IPC buffer first (:251-262, 276-280); torch symm-mem takes bf16 only
        # (symm_mem.py:118-126) -> odd T falls through to pynccl all_reduce.
        S = T[tri] * 8.0
        b = LC._B()
        for j, i in enumerate(idx[tri]):
            n = int(tp[i])
            if int(T[i]) % 2 == 0:
                LC.copy_launch(b, i, S[j], 0, "ca_copy_to_buffer", V + "custom_all_reduce.py:251-262 (registered=False)", grid=SMS)
                LC.ca_vllm_kernel(b, i, n, S[j], 0, cite=V + "rms_norm_tp.py:24-40 (custom AR fp32 [T,2]); custom_all_reduce.py:230-242")
            else:
                LC.nccl_launch(b, i, "all_reduce", n, S[j], 0,
                               cite_extra=";" + V + "rms_norm_tp.py:24-40; custom_all_reduce.py:230-235 (8T % 16 != 0); symm_mem.py:118-126 (bf16 only) -> pynccl")
        parts.append(b.frame())
        parts.append(launch.frame(idx[tri], name="qk_apply_triton", grid=T[tri], occ=8, u_cc=3 * w[tri],
                                  hbm_bytes=rw[tri], guessed=1, cite=V + "rms_norm_tp.py:200-204"))
    one = tp == 1
    parts.append(launch.frame(idx[one], name="qk_norm_inductor", grid=np.maximum(1, T[one]), occ=8, u_cc=6 * w[one],
                              hbm_bytes=rw[one], guessed=1, cite=V + "rms_norm_tp.py:391-395 (torch -> Inductor)"))
    L = pd.concat(parts, ignore_index=True)
    L["graph"] = g[L["row"].to_numpy()]
    return L


# torch symm-mem all-reduce max bytes on sm90 (vllm@v0.25.1:all_reduce_utils.py:48-60)
SYMM_MAX = {2: 64 * 2**20, 4: 32 * 2**20, 6: 64 * 2**20, 8: 64 * 2**20}


def lower_ar_norm(u):
    """Hidden-state all-reduce after o_proj and after the MoE, with the next add+RMSNorm.
    tp>1: FlashInfer trtllm_fused_allreduce_norm when T <= 64 MiB/(H*2) (tp2) or 2 MiB/(H*2) (tp4)
    (vllm@v0.25.1:vllm/compilation/passes/fusion/allreduce_rms_fusion.py:90-95,995-1000,1100-1104;
    vllm/config/vllm.py:128-148,1848-1870): one Lamport one-shot kernel (kernel internals not read,
    priced like the TRT-LLM one-shot it ports: guessed); else vLLM custom AR (custom_all_reduce.py:
    123-133, csrc/custom_all_reduce.cuh:589-597) or symm-mem/pynccl above 8 MiB, then an Inductor
    add+RMSNorm. tp=1 (dep): the add+RMSNorm only (the MoE combine is a reduce_scatter, separate op)."""
    T = u["T"].to_numpy(float); tp = u["tp"].to_numpy(int); g = u["graph"].to_numpy()
    idx = np.arange(len(u))
    S = T * H * 2.0
    fmax = np.where(tp == 2, 64 * 2**20, np.where(tp == 4, 2 * 2**20, 0)) / (H * 2)
    fused = (tp > 1) & (T <= fmax)
    b = LC._B()
    for i in idx[fused]:
        n = int(tp[i])
        b.add(i, name="fi_allreduce_add_rmsnorm_oneshot", grid=SMS, occ=1, hbm_bytes=(n + 1) * S[i] + 2 * S[i], dep=1,
              link_bytes=(n - 1) * S[i], link_steps=1, link_gpus=n, comm_sms=SMS, u_cc=8 * T[i] * H / SMS, guessed=1,
              cite=V + "compilation/passes/fusion/allreduce_rms_fusion.py:995-1104 (flashinfer trtllm_fused_allreduce_norm)")
    for i in idx[(tp > 1) & ~fused]:
        n, s = int(tp[i]), S[i]
        if s < 8 * 2**20:
            if g[i] == 0:
                LC.copy_launch(b, i, s, 0, "ca_copy_to_buffer", V + "custom_all_reduce.py (unregistered input, eager)", grid=SMS)
            LC.ca_vllm_kernel(b, i, n, s, int(g[i]), cite=V + "custom_all_reduce.py:123-133; csrc/custom_all_reduce.cuh:589-597")
        elif s <= SYMM_MAX.get(n, 0):
            # torch symmetric memory (VLLM_ALLREDUCE_USE_SYMM_MEM default 1, envs.py:233,1708; custom AR
            # capped at min(32 MiB, 8 MiB) when symm-mem is up, custom_all_reduce.py:120-135,
            # all_reduce_utils.py:31-60): copy into the symm buffer, multimem_all_reduce_ (n in 4,6,8 on
            # sm90, symm_mem.py:25-29,128-156), copy out. torch@v2.11.0 (the image's torch)
            # CUDASymmetricMemoryOps.cu:100-129,162-209: max_num_blocks 8 x 1024 threads, 16-B vectors.
            cs = V + "vllm/distributed/device_communicators/symm_mem.py:128-156; " \
                "pytorch@v2.11.0:torch/csrc/distributed/c10d/symm_mem/CUDASymmetricMemoryOps.cu:100-209"
            gi = int(g[i])
            LC.copy_launch(b, i, s, gi, "symm_copy_in", cs)
            nb = int(min(8, max(1, math.ceil(s / 2 / n / (1024 * 8)))))
            LC._ar_kernel(b, i, n, s, gi, "2shot_mc", nb, "symm_multimem_all_reduce", cs, 1)
            LC.copy_launch(b, i, s, gi, "symm_copy_out", cs)
        else:
            LC.nccl_launch(b, i, "all_reduce", n, s, int(g[i]), cite_extra=";" + V + "cuda_communicator.py:325-333 (pynccl)")
    L = [b.frame()]
    un = (tp == 1) | ~fused
    L.append(ew_frame(u[un], "add_rmsnorm_inductor", T[un] * H, T[un] * H * 4, T[un] * H * 4,
                      V + "vllm/platforms/cuda.py:686-699 (native IR norm -> Inductor)", cc=5, guessed=1))
    L[-1]["row"] = idx[un][L[-1]["row"].to_numpy()]
    L = pd.concat(L, ignore_index=True)
    L["graph"] = g[L["row"].to_numpy()]
    return L


def lower_dp_comm(u):
    """DEP: MoEPrepareAndFinalizeNaiveDPEPModular (naive_dp_ep.py:112-208). The FlashInfer CUTLASS
    fp8-block experts expect unquantized inputs (flashinfer_cutlass_moe.py:127-128), so prepare
    defers quantisation and dispatches bf16 [T,H] + topk_weights fp32 [T,8] + topk_ids int32 [T,8]
    (naive_dp_ep.py:16-53,158) through EP-group all_gatherv (all2all.py:85-123). Every DP rank runs
    the same point, so sizes are uniform -> sizes=None (cuda_communicator.py all_gatherv); symmetric
    memory is off (VLLM_USE_NCCL_SYMM_MEM default 0, envs.py:256,1821; not set in the resolved
    config), so the list path issues THREE ncclAllGather calls inside one ncclGroupStart/End
    (cuda_communicator.py all_gatherv list branch -> pynccl.py:199-221), each priced as its own NCCL
    collective (grouping shares one kernel launch; whether NCCL overlaps the three latencies inside
    the group is not modelled: guessed=1). combine: reduce_scatterv with uniform sizes ->
    one ncclReduceScatter of bf16 [dp*T,H] (cuda_communicator.py reduce_scatterv; pynccl.py
    reduce_scatter). NCCL algorithm/protocol: the breadth NCCL 2.26.2 tuning model (the 0.25.1 wheel's
    NCCL version not checked: guessed)."""
    b = LC._B()
    for i, r in enumerate(u.itertuples(index=False)):
        n, T = int(r.dp), float(r.T)
        for nbytes in (T * H * 2, T * TOPK * 4, T * TOPK * 4):
            LC.nccl_launch(b, i, "all_gather", n, n * nbytes, int(r.graph), cite_extra=";" + V + "all2all.py:85-123;pynccl.py:199-221")
        LC.nccl_launch(b, i, "reduce_scatter", n, n * T * H * 2, int(r.graph), cite_extra=";" + V + "all2all.py:125-137")
    L = b.frame()
    L["guessed"] = 1
    return L


def lower_head(u):
    """Once per step: embedding gather (+ AR when tp>1, vocab_parallel_embedding.py:472-491), final
    add+RMSNorm, lm_head bf16 GEMM on the B sampled rows, logits all_gather across TP
    (logits_processor.py:75-86), random sampler, full-width block-table upload. Logits, sampler and
    upload run outside the graph."""
    T = u["T"].to_numpy(float); B = u["B"].to_numpy(float); tp = u["tp"].to_numpy(int); g = u["graph"].to_numpy()
    idx = np.arange(len(u))
    P = [ew_frame(u, "embedding_gather", T * H, T * H * 2 + T * 8, T * H * 2, V + "vocab_parallel_embedding.py:472-491", cc=1)]
    P[-1]["graph"] = g
    b = LC._B()
    for i in idx[tp > 1]:
        LC.ca_vllm_kernel(b, i, int(tp[i]), T[i] * H * 2, int(g[i]), cite=V + "vocab_parallel_embedding.py:491 (tensor_model_parallel_all_reduce)")
    for i in idx[tp > 1]:
        LC.nccl_launch(b, i, "all_gather", int(tp[i]), B[i] * VOCAB * 2, 0, cite_extra=";" + V + "logits_processor.py:75-86 (guessed pynccl)")
    if b.rows:
        P.append(b.frame())
    f = ew_frame(u, "final_add_rmsnorm", T * H, T * H * 4, T * H * 4, V + "models/minimax_m2.py:410", cc=5)
    f["graph"] = g
    P.append(f)
    # Sampler: SamplingParams(max_tokens=100000) keeps temperature 1.0 (sampling_params.py:236), no
    # top-k/top-p, so TopKTopPSampler.forward_cuda falls back to forward_native (topk_topp_sampler.py:
    # 147-168): softmax fp32, exponential_ noise, probs.div(q).argmax (:191-204, 437-443), after the
    # fp32 logits cast and temperature division (sampler.py:72-120). Eager, outside the graph.
    BV = B * VOCAB
    for nm, rb, wb, cc, sfu in (("logits_to_fp32", 2, 4, 1, 0), ("apply_temperature", 4, 4, 1, 0),
                                ("softmax_fp32", 8, 4, 5, 1), ("exponential_noise", 0, 4, 20, 1),
                                ("probs_div_q", 8, 4, 1, 0), ("argmax", 4, 0, 2, 0)):
        sm = ew_frame(u, nm, BV, BV * rb, BV * wb, V + "vllm/v1/sample/ops/topk_topp_sampler.py:123-204,437-443",
                      cc=cc, sfu=sfu, guessed=1 if nm in ("logits_to_fp32", "apply_temperature") else 0)
        sm["graph"] = 0
        P.append(sm)
    # Block table: commit_block_table uploads num_reqs x max_num_blocks_per_req int32, full width, each
    # step (gpu_model_runner.py:1933; v1/worker/block_table.py:166); max_model_len auto -> model max
    # 204800 (config.json), block 64 -> 3200 entries per request (block size assumed: guessed)
    P.append(launch.frame(idx, name="block_table_h2d", grid=1, occ=1, pcie_bytes=B * 3200 * 4.0, pcie_steps=1,
                          hbm_bytes=B * 3200 * 4.0, graph=0, guessed=1,
                          cite=V + "vllm/v1/worker/gpu_model_runner.py:1933; vllm/v1/worker/block_table.py:166"))
    L = pd.concat(P, ignore_index=True)
    # lm_head: vocab-parallel bf16 linear (fp8 method returns None for ParallelLMHead, fp8.py:175-222)
    gd = pd.DataFrame({"m": B.astype(np.int64), "n": (VOCAB // tp).astype(np.int64), "k": H,
                       "gemm_dtype": "bfloat16", "kernel_source": "torch.nn.functional.linear",
                       "collection": GEMM_COLL, "fw": "vllm", "version": "0.25.0"})
    G = LG.gemm(gd)
    G["graph"] = 0
    # the lm_head GEMM's cuBLAS candidates are alternatives (min over alts); every other head launch
    # runs whatever candidate is chosen, so it is repeated in every alt (found by step/oracle.py)
    alts = np.unique(G["alt"].to_numpy())
    L = pd.concat([L.assign(alt=a) for a in alts], ignore_index=True)
    return pd.concat([L, G], ignore_index=True)


# ------------------------------------------------------------------ the composition
def row_geometry(df):
    """Per FPM row: tokens on the rank, graph mode, attention geometry (balanced_v1 partition,
    DYN _balanced_partition:201-225: lengths differ by at most one unit; priced at the mean)."""
    g = pd.DataFrame(index=df.index)
    dec = (df.workload_kind == "decode").to_numpy()
    B = df.batch_size.to_numpy(np.int64)
    P = df.total_prefill_tokens.to_numpy(np.int64)
    KV = df.total_kv_read_tokens.to_numpy(np.int64)
    T = np.where(dec, B, P)
    g["B"], g["T"] = B, T
    g["tp"], g["dp"], g["ep"], g["mtp"] = (df[c].to_numpy(np.int64) for c in ("tp", "dp", "moe_ep", "moe_tp"))
    # decode: uniform decode batch -> FULL graph (FULL_AND_PIECEWISE at O2, vllm/config/vllm.py:235-253,361);
    # prefill: PIECEWISE (attention + kv update outside the graph, compilation.py:1122-1141) when
    # T <= max capture; above it everything eager (torch.compile code, no graph)
    capt = T <= MAX_CAPTURE
    g["graph"] = capt.astype(int)
    g["attn_graph"] = (dec & capt).astype(int)
    g["Tp"] = np.where(capt, [pad_tokens(int(t)) for t in T], T)
    # attention: decode sq=1, sk = ctx+1 (fake/borrowed request with ctx computed, DYN _bench_inject_fake_decode);
    # prefill sq = new tokens per request, sk = kv_read + new
    g["sq"] = np.where(dec, 1, np.maximum(1, np.round(P / B))).astype(np.int64)
    g["sk"] = np.where(dec, np.round(KV / B) + 1, np.round((KV + P) / B)).astype(np.int64)
    return g


def compose(df, dist="uniform_random"):
    """-> (ops, launches): ops = DataFrame(fpm_row, op, uid, rep); launches = {op: frame with row=uid}."""
    df = df.reset_index(drop=True)
    g = row_geometry(df)
    n = len(df)
    tp = g.tp.to_numpy(); dp = g.dp.to_numpy(); ep = g.ep.to_numpy(); mtp = g.mtp.to_numpy()
    Hq = HQ // tp; Hk = np.maximum(HKV // tp, 1)
    Tp = g.Tp.to_numpy(); graph = g.graph.to_numpy()
    tables = {}

    def add(op, cols, fn, rep, mask=None):
        key = pd.DataFrame(cols)
        mask = np.ones(n, bool) if mask is None else mask
        codes = np.full(n, -1)
        c, uniq = pd.factorize(pd.MultiIndex.from_frame(key[mask]))
        codes[mask] = c
        u = pd.DataFrame(list(uniq), columns=key.columns)
        tables[op] = (u, fn, codes, rep)

    # per layer --------------------------------------------------------------
    # QKV / O projections: FlashInferFp8DeepGEMMDynamicBlockScaledKernel switches on M
    # (vllm@v0.25.1:vllm/model_executor/kernels/linear/scaled_mm/flashinfer.py:282-304):
    # M < 32 FlashInfer fp8_blockscale_gemm_sm90 (swapAB, internal quant); M >= 32 per_token_group
    # quant + DeepGEMM fp8_gemm_nt. Labels of the vLLM 0.25.0 op tables with the same kernels.
    ks = np.where(Tp < 32, "FlashInferFp8BlockScaledMMKernel", "DeepGemmFp8BlockScaledMMKernel")
    for op, N_, K_ in (("qkv_proj", (Hq + 2 * Hk) * D, np.full(n, H)), ("o_proj", np.full(n, H), Hq * D)):
        add(op, {"m": Tp, "n": N_, "k": K_, "kernel_source": ks, "graph": graph}, "gemm", NL)
    add("qk_norm", {"T": Tp, "tp": tp, "graph": graph}, lower_qknorm, NL)
    # neox rope on 64 of 128 dims, forward_native -> Inductor (minimax_m2.py:196-205), q and k slices
    add("rope", {"T": Tp, "Hq": Hq, "Hk": Hk, "graph": graph}, "rope", NL)
    add("attention", {"b": g.B.to_numpy(), "sq": g.sq.to_numpy(), "sk": g.sk.to_numpy(), "Hq": Hq, "Hkv": Hk,
                      "tot": g["T"].to_numpy(), "graph": g.attn_graph.to_numpy(), "pg": graph}, "attn", NL)
    add("ar_norm", {"T": Tp, "tp": tp, "graph": graph}, lower_ar_norm, 2 * NL)
    add("router", {"M": Tp, "graph": graph}, "router", NL)
    moe_T = Tp * dp                                   # dep: every rank's experts see the gathered tokens
    mks = np.where(ep > 1, "vllm_fp8moe_flashinfer_cutlass_flashinferexperts", "vllm_fp8moe_triton_tritonexperts")
    add("moe", {"num_tokens": moe_T, "moe_tp_size": mtp, "moe_ep_size": ep, "kernel_source": mks, "graph": graph}, "moe", NL)
    if (dp > 1).any():
        add("dp_comm", {"T": Tp, "dp": dp, "graph": graph}, lower_dp_comm, NL, mask=dp > 1)
    add("head", {"T": Tp, "B": g.B.to_numpy(), "tp": tp, "graph": graph}, lower_head, 1)

    launches, ops = {}, []
    for op, (u, fn, codes, rep) in tables.items():
        L = _lower_op(op, u, fn, dist)
        if isinstance(fn, str):
            # the breadth lowerings hard-code graph=1 (their collectors replay graphs); the step's mode decides
            L["graph"] = u["graph"].to_numpy()[L["row"].to_numpy()]
            if fn == "attn":
                # the q quant runs in Attention.forward before the unified_attention_with_output split
                # op, i.e. inside the traced piece (captured under PIECEWISE), not in the eager op
                q = (L["name"] == "q_scaled_fp8_quant").to_numpy()
                L.loc[q, "graph"] = u["pg"].to_numpy()[L["row"].to_numpy()[q]]
        launches[op] = L
        m = codes >= 0
        ops.append(pd.DataFrame({"fpm_row": np.arange(n)[m], "op": op, "uid": codes[m],
                                 "rep": np.broadcast_to(np.asarray(rep, float), (n,))[m]}))
    ops = pd.concat(ops, ignore_index=True)
    ops = ops[ops.rep > 0].reset_index(drop=True)
    # CUDA-graph replays the host issues per step: FULL (uniform decode) one; PIECEWISE the model
    # split at every unified_attention_with_output and unified_kv_cache_update op
    # (vllm@v0.25.1:vllm/config/compilation.py:747-748,1122-1141) -> 2 NL + 1 pieces; eager none
    dec = (df.workload_kind == "decode").to_numpy()
    ops.attrs["graph_replays"] = np.where(graph == 1, np.where(dec, 1, 2 * NL + 1), 0).astype(float)
    ops.attrs["eager_pyops"], ops.attrs["eager_extra_launches"] = eager_host_counts(df, g)
    return ops, launches, g


# ------------------------------------------------------------------ Python host work of eager regions
# Counted from code at the versions that ran (vllm v0.25.1 = 752a3a50, torch 2.11.0, triton 3.6.0,
# flashinfer 0.6.13, DeepGEMM a6b593d = vllm cmake/external_projects/deepgemm.cmake:33), T > 2048
# (CUDAGraphMode.NONE: CUDAGraphWrapper calls the runnable, cuda_graph.py:244-254; PiecewiseBackend
# picks the compile range and runs the Inductor artifact, piecewise_backend.py:358-380). Unit: one
# framework op = one torch/pybind binding call that launches nothing (allocation, view, size/stride
# query, custom-op dispatch entry, CUDA driver host call) or one Python call frame in library code
# (C2 convention, HOST_BOUNDARY.md); each priced at t_pyop. Launches stay t_host each (lowering).
# Per call:
#   fp8 block linear (torch.ops.vllm.dynamic_flashinfer_deepgemm_blockscale_gemm, kernels/linear/
#     scaled_mm/flashinfer.py:191-323; DeepGEMM sm90_fp8_gemm_1d2d host: 4 cuTensorMapEncodeTiled,
#     JIT-cache hash lookup): 20 bind + 11 frame + 3 torch = 34; +1 launch (TMA-aligned scale copy_)
#     when T % 4 != 0 (deepgemm@a6b593d:csrc/jit_kernels/impls/smxx_layout.hpp:118-128)
#   q/k norm, tp>1, T>2048 (rms_norm_tp.py:24,175-240): two Python Triton launches (13 frames + 11/23
#     binds each, triton@v3.6.0 runtime/jit.py:695-751, backends/nvidia/driver.py:388-451) + the fp32
#     all-reduce chain: 52 bind + 47 frame + 4 torch = 103
#   attention split ops (unified_kv_cache_update, unified_attention_with_output, attention.py:769-840;
#     flash_attn.py:749-1040): 10 + 31 = 41 (also eager under PIECEWISE)
#   hidden all-reduce: tp=4 torch symm-mem (cuda_communicator.py:273-324, symm_mem.py:117-156)
#     15 bind + 13 frame = 28; tp=2 flashinfer fused allreduce+RMSNorm (allreduce_rms_fusion.py:164-270,
#     flashinfer@v0.6.13 comm/trtllm_mnnvl_ar.py) 7 + 14 = 21 and +1 launch (twoshot + rmsNormLamport);
#     pynccl (S > symm max) 11 + 18 = 29
#   router GateLinear M > 32 (router/gate_linear.py:166): 2
#   MoE (runner/moe_runner.py:118-308,792; router/fused_topk_bias_router.py:159; modular_kernel.py):
#     TritonExperts (experts/triton_moe.py:198-460; fused_moe.py:1382 config search; 2 Triton launch
#     stacks) 136 bind + 60 specialisation calls + 165 frame = 361; FlashInfer CUTLASS
#     (experts/flashinfer_cutlass_moe.py:376; flashinfer@v0.6.13 fused_moe/core.py:486-814, 2
#     AutoTuner.choose_one cache hits, autotuner.py:940-1095) 51 + 108 = 159; ep-independent
#   DP dispatch/combine (dep): 4 pynccl collectives x 29 = 116 (all2all.py:85-137)
#   per piece: CUDAGraphWrapper.__call__ (2), PiecewiseBackend.__call__ + range lookup (3), the
#     compiled-artifact call chain and split_module glue (8) = 13, every piece, both modes
#   FlashInfer run_moe C++ side (flashinfer@v0.6.13 csrc binding.cu:255,816-878; cutlass_fused_moe_kernels.cuh;
#     fp8_blockscale_gemm_kernel.cuh:1168,1530-1550; deep_gemm/compiler.cuh:253; tma_utils.cuh:101): 27 CUDA
#     runtime/driver host calls (cudaGetDevice, 2x per GEMM: 2 cudaFuncSetAttribute, getSMVersion's 3 calls,
#     4 x (cudaGetDriverEntryPointByVersion + cuTensorMapEncodeTiled)) counted as binding-equivalents (+27)
# Not counted (no unit for them): C++ host work below the binding (DeepGEMM config search, source
# formatting and FNV hashing per GEMM; FlashInfer run_moe mutex, workspace and 11 C++-side launches).
# (binding calls, Python frames) per call. Frames are priced at t_pyop (the C2 convention of
# HOST_BOUNDARY.md: statements as framework-op equivalents; overstates if one frame < t_pyop).
# BLIS_FRAME_UNIT scales the frame term for sensitivity only (0 = binding calls alone).
_EB = dict(lin=(23, 11), qkn=(56, 47), attn=(20, 21), ar_symm=(15, 13), ar_fi=(7, 14), ar_nccl=(11, 18),
           router=(1, 1), moe_triton=(196, 165), moe_fi=(78, 108), dp=(44, 72), piece=(1, 12))
FRAME_UNIT = float(os.environ.get("BLIS_FRAME_UNIT", "1.0"))
EAGER = {k: b + FRAME_UNIT * f for k, (b, f) in _EB.items()}


def eager_host_counts(df, g):
    """-> (pyops, extra eager launches) per row, for the Python host work above (guessed counts)."""
    dec = (df.workload_kind == "decode").to_numpy()
    T = g["T"].to_numpy(); tp = g.tp.to_numpy(); dp = g.dp.to_numpy(); ep = g.ep.to_numpy()
    eager = g["graph"].to_numpy() == 0
    S = T * H * 2.0
    fmax = np.where(tp == 2, 64 * 2**20, np.where(tp == 4, 2 * 2**20, 0)) / (H * 2)
    fused = (tp > 1) & (T <= fmax)
    symm = np.array([SYMM_MAX.get(int(n), 0) for n in tp])
    ar = np.where(tp == 1, 0, np.where(fused, EAGER["ar_fi"], np.where(S <= symm, EAGER["ar_symm"], EAGER["ar_nccl"])))
    per_layer_eager = (2 * EAGER["lin"] + np.where(tp > 1, EAGER["qkn"], 0) + 2 * ar
                       + np.where(T > 32, EAGER["router"], 0)
                       + np.where(ep > 1, EAGER["moe_fi"], EAGER["moe_triton"]) + np.where(dp > 1, EAGER["dp"], 0))
    extra = np.where(eager, NL * (2 * (T % 4 != 0) + 2 * fused), 0)
    pieces = np.where(dec & ~eager, 0, 2 * NL + 1)          # FULL decode replays one graph, no pieces
    py = np.where(eager, NL * per_layer_eager, 0) + np.where(dec & ~eager, 0, NL * EAGER["attn"]) + pieces * EAGER["piece"]
    return py.astype(float), extra.astype(float)


def _lower_op(op, u, fn, dist):
    if fn == "gemm":
        gd = pd.DataFrame({"m": u.m.astype(np.int64), "n": u.n.astype(np.int64), "k": u.k.astype(np.int64),
                           "gemm_dtype": "fp8_block", "kernel_source": u.kernel_source, "collection": GEMM_COLL,
                           "fw": "vllm", "version": "0.25.0"})
        return LG.gemm(gd)
    if fn == "attn":
        return lower_attn(u)
    if fn == "rope":
        T = u["T"].to_numpy(float); el = T * (u.Hq.to_numpy() + u.Hk.to_numpy()) * ROT
        return ew_frame(u, "rope_neox_inductor", el, el * 2 + T * ROT * 4, el * 2,
                        V + "vllm/model_executor/models/minimax_m2.py:196-205 (rotary forward_native -> Inductor)",
                        cc=4, guessed=1)
    if fn == "router":
        return lower_router(u)
    if fn == "moe":
        md = pd.DataFrame({"kernel_source": u.kernel_source, "version": MOE_VER, "moe_dtype": "fp8_block",
                           "num_tokens": u.num_tokens.astype(np.int64), "hidden_size": H, "inter_size": INTER,
                           "topk": TOPK, "num_experts": E, "moe_tp_size": u.moe_tp_size.astype(np.int64),
                           "moe_ep_size": u.moe_ep_size.astype(np.int64), "distribution": dist,
                           "collection": "vllm/" + MOE_VER, "fw": "vllm"})
        L = LM.lower_moe_table(md)
        # ep>1: the FlashInfer CUTLASS path, block-fp8 runner (flashinfer_cutlass_moe.py:376-398);
        # topk_sigmoid+bias replaces topk_softmax (fused_topk_bias_router.py:211-219): same launch shape
        return L
    return fn(u)


# ------------------------------------------------------------------ host work outside the forward region
# Scheduling mode of the FPM collection: async. The self-benchmark resolved configs (tep4
# provenance/resolved-config-mm_tep4_{decode,prefill}_base.json) leave async_scheduling None, which
# vLLM 0.25.1 resolves to True for an mp executor without spec decode (vllm/config/vllm.py:992-1040);
# max_concurrent_batches is then 2 and EngineCore runs step_with_batch_queue (core.py:196-202,519-600).
# The other modes' FPM files carry no config; the same collector is assumed (guessed). Consequences:
#   decode (two-step point): the steady step is scheduled and dispatched while the admission step is
#     on the GPU (Dynamo docstring is_70544474:12-29 and :1410-1416); its window is admission arrival
#     -> steady arrival. In it the GPU runs the steady forward, while (a) the chain that must finish
#     before the steady forward can start -- engine schedule of the steady step, the execute_model and
#     sample_tokens RPCs, worker _update_states/_prepare_inputs, DP gloo sync, the launch stream --
#     ran concurrently with the admission forward, and (b) the engine's update_from_output of the
#     admission step runs concurrently with the steady forward. The worker returns an async output
#     (no host sync on the sampled tokens; next input ids are scattered on the GPU,
#     gpu_model_runner _prepare_input_ids async path). So step = max(G, H_chain, U_adm), not a sum.
#   prefill (single step from idle, narrow window schedule stamp -> update_from_output entry,
#     is_70544474:_iteration_wall_time): nothing to overlap with: pre-launch chain in series, then the
#     forward region max(H_launch, G), then the D2H/output hop.
# DP sync (dp>1): with async scheduling and an MoE model, disable_nccl_for_dp_synchronization
#   resolves True (vllm/config/vllm.py:1047-1057) -> coordinate_batch_across_dp all-reduces a
#   4 x dp int32 tensor over the CPU gloo group (vllm/v1/worker/dp_utils.py:18-53): host work on the
#   worker chain, no GPU sync. No gloo coefficient exists: priced as one RPC (5 t_pyop), guessed.
# Counts are framework calls at t_pyop granularity read from the code path (dynamo is_2d975ac5 /
# is_70544474; vllm v0.25.1 scheduler.py, core.py, multiproc_executor.py, gpu_model_runner.py).
# Per-element pure-Python work has no coefficient (named missing term, priced 0). All guessed=1.
#   decode H_chain  per req: _bench_make_steady_step 11, cached-request pickle 1, worker
#                   _update_states 1, _prepare_inputs 1, bookkeeping 2, ModelRunnerOutput 1 -> 17;
#                   per step: schedule bookkeeping 10, two RPCs 2x5, worker update/condense 10,
#                   _prepare_inputs + attention metadata 40, sampler eager dispatch 10 -> 80
#                   (+ the launch stream H of the forward region)
#   decode U_adm    per req: update_from_output loop 4, Dynamo _extract_scheduled 2, msgspec 1 -> 7;
#                   per step: EngineCore loop 5, update tail 10, Dynamo FPM 5, output 5, tolist 2 -> 27
#   prefill serial  per req 14, per step 77 (previous breakdown, unchanged)
HOST_OPS = {"decode_chain": (80.0, 17.0), "decode_update": (27.0, 7.0), "prefill": (77.0, 14.0)}
DP_SYNC_PYOPS = 5.0


def host_terms(df, th):
    """Per-row host seconds: dict(chain, update, serial). decode rows fill chain/update (overlapped
    with the GPU); prefill rows fill serial (in series)."""
    import torch
    e = torch.exp(th[launch.NAMES.index("t_pyop")])
    dec = (df.workload_kind == "decode").to_numpy()
    B = df.batch_size.to_numpy(float)
    dp = df.dp.to_numpy(int) if "dp" in df else np.ones(len(df), int)
    sync = np.where(dp > 1, DP_SYNC_PYOPS, 0.0)
    f = lambda k: HOST_OPS[k][0] + HOST_OPS[k][1] * B
    out = {"chain": np.where(dec, f("decode_chain") + sync, 0.0),
           "update": np.where(dec, f("decode_update"), 0.0),
           "serial": np.where(dec, 0.0, f("prefill") + sync)}
    return {k: torch.as_tensor(v) * e for k, v in out.items()}


def host_serial(df, th):
    """Round-2 form (sum): every host term in series."""
    h = host_terms(df, th)
    return h["chain"] + h["update"] + h["serial"]


# ------------------------------------------------------------------ pricing
SERIAL_OPS = set()   # dp_sync is gloo host work under async scheduling (host_terms)


def price(th, ops, launches, nrows, chip=None, overlap=True, host_serial=None, host=None):
    """Row time (s). Per op: the alt with the least series time (min over alts, as row_time).
    overlap=False: sum of every launch (launch.row_time semantics, the round-2 first table).
    overlap=True : CUDA launches are asynchronous, so in the forward region the CPU issue stream
      and the GPU stream proceed concurrently and the region costs max(H, G) (vLLM issues the
      whole forward without a host sync: the only sync is the sampled-token D2H after the
      sampler, vllm/v1/worker/gpu_model_runner.py; graph replays and eager launches queue on
      one stream). H = per-launch host issue cost: (1 - graph) t_host + host_ops t_pyop, plus
      t_host per CUDA-graph replay (ops 'graph_replays'); G = the rest of each launch's time.
      host_serial (s, per row): host work outside the forward region, added in series.
      host (dict from host_terms): async-scheduling segments: decode max(G, H + chain, update),
      prefill serial + max(H, G)."""
    import torch
    chip = chip or launch.Chip()
    e = {n: torch.exp(th[i]) for i, n in enumerate(launch.NAMES)}
    Hs = torch.zeros(nrows); Gs = torch.zeros(nrows); Ss = torch.zeros(nrows)
    per_op = {}
    for op, L in launches.items():
        if not len(L):
            continue
        T = launch.tensors(L)
        t = launch.launch_time(th, T, chip, "waves")
        h = (1 - T["graph"]) * e["t_host"] + T["host_ops"] * e["t_pyop"]
        nu = int(L["row"].max()) + 1
        na = int(L["alt"].max()) + 1
        k = T["row"] * na + T["alt"]
        acc = torch.zeros(nu * na).index_add(0, k, t)
        hac = torch.zeros(nu * na).index_add(0, k, h)
        pres = torch.zeros(nu * na).index_add(0, k, torch.ones_like(t)) > 0
        acc = torch.where(pres, acc, torch.full_like(acc, float("inf"))).view(nu, na)
        best = acc.argmin(1)
        tt = acc.gather(1, best[:, None]).squeeze(1)
        hh = hac.view(nu, na).gather(1, best[:, None]).squeeze(1)
        o = ops[ops.op == op]
        rep = torch.as_tensor(o.rep.to_numpy()); uid = torch.as_tensor(o.uid.to_numpy())
        rows = torch.as_tensor(o.fpm_row.to_numpy())
        ht = torch.zeros(nrows).index_add(0, rows, rep * hh[uid])
        gt = torch.zeros(nrows).index_add(0, rows, rep * (tt - hh)[uid])
        per_op[op] = ht + gt
        if op in SERIAL_OPS:
            Ss = Ss + ht + gt
        else:
            Hs = Hs + ht; Gs = Gs + gt
    if "graph_replays" in ops.attrs:
        Hs = Hs + torch.as_tensor(ops.attrs["graph_replays"], dtype=Hs.dtype) * e["t_host"]
    if "eager_pyops" in ops.attrs:
        Hs = Hs + torch.as_tensor(ops.attrs["eager_pyops"], dtype=Hs.dtype) * e["t_pyop"] \
            + torch.as_tensor(ops.attrs["eager_extra_launches"], dtype=Hs.dtype) * e["t_host"]
    tot = (torch.maximum(Hs, Gs) if overlap else Hs + Gs) + Ss
    if host is not None:
        dec = host["chain"] > 0
        seg = torch.maximum(torch.maximum(Gs, Hs + host["chain"]), host["update"]) + Ss
        tot = torch.where(dec, seg, torch.maximum(Hs, Gs) + Ss + host["serial"])
        Hs = torch.where(dec, torch.maximum(Hs + host["chain"], host["update"]), Hs + host["serial"])
    if host_serial is not None:
        tot = tot + host_serial
    return tot, per_op, Hs, Gs


def self_check(launches):
    for op, L in launches.items():
        num = L[launch.NUM].to_numpy(float)
        assert np.isfinite(num).all(), f"{op}: non-finite launch fields"
