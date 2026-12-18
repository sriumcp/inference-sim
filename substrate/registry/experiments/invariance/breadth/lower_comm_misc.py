"""Breadth-pass lowering, group "comm_misc": comm/*, quantize/*, mlp/*, mhc/* on H200 SXM.

TABLES = {(dir, table): fn(df) -> launches}. See LOWER_comm_misc.md for the per-table kernel lists,
citations, timing protocols and what is guessed.

Three tables cannot be read by common.load as-is (no `latency` column, or `latency` not in ms):
  comm/wideep_deepep_normal, comm/wideep_deepep_ll  (per-phase *_us columns, no latency)
  mlp/wideep_context_mlp, mlp/wideep_generation_mlp (avg_ms, no latency)
  comm/moe_a2a: `latency` is MICROSECONDS (== transmit_us, collector/wideep/vllm/collect_moe_a2a.py:406,
               :664-688 "dispatch_ms * 1000 / runs"), so common.load's t = latency*1e-3 is 1000x too large.
LOADERS[(dir, table)](sku) returns the frame the matching TABLES fn expects, with a correct `t` (s).
Use it instead of common.load for those keys.

Topology tiers (SCHEMA.md "Topology"; every byte charged to the tier it crosses):
  link_bytes  = unicast NVLink (via NVSwitch) bytes in the busiest DIRECTION of one GPU (max of egress
                and ingress), incl. protocol wire overhead (NCCL LL x2, LL128 x128/120).
  nvls_bytes  = NVSwitch multicast / in-switch reduction traffic at the GPU's ports: ld_reduce makes
                every GPU send its copy of a chunk and the reducer receive one reduced chunk; multimem.st
                makes the storer send once and each other GPU receive once. NVLS all-reduce
                (n+1)/n*S, NVLS AG/RS (n-1)/n*S, multicast one-shot (n-1)*S (ingress).
  link_steps  = dependent NVLink round trips: one-shot 1, two-shot 2, NCCL hops x (1 LL/LL128, 2 Simple:
                data + credit), DeepEP LL 2, DeepEP HT 1 + chunks per channel.
  net_bytes / net_steps = per-NIC (rail) RDMA bytes / round trips (DeepEP internode, LL remote nodes).
  pcie_*      = host-mapped polling (DeepEP HT dispatch host wait).
  comm_sms    = SMs driving the transfer (NCCL CTAs after channel trimming, custom-AR blocks, DeepEP sms).
  hbm_bytes   = this GPU's local DRAM traffic of the launch.
"""
from __future__ import annotations

import glob
import math
import os
import sys

import numpy as np
import pandas as pd

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import launch  # noqa: E402

SMS = 132

V = "vllm-project/vllm"
G = "sgl-project/sglang"
T = "NVIDIA/TensorRT-LLM"
N = "NVIDIA/nccl"
FI = "flashinfer-ai/flashinfer"
DE = "deepseek-ai/DeepEP@v1.2.1"
PT = "pytorch/pytorch"
COL = "aisimulate@8ae6b65:python/aisimulate/collector"


def _cdiv(a, b):
    return -(-np.asarray(a, dtype=np.int64) // b)


class _B:
    """Accumulate launch rows as dicts, emit one launch.frame."""

    def __init__(self):
        self.rows = []

    def add(self, row, **kw):
        kw["row"] = int(row)
        self.rows.append(kw)

    def frame(self):
        if not self.rows:
            return launch.frame(np.zeros(0, dtype=np.int64))
        df = pd.DataFrame(self.rows)
        kw = {}
        for c in launch.COLS:
            if c in df:
                col = df[c]
                if isinstance(launch.COLS[c], str):
                    kw[c] = col.fillna(launch.COLS[c]).astype(object).to_numpy()
                else:
                    kw[c] = col.astype(float).fillna(np.nan if c in ("units", "l2_bytes") else launch.COLS[c]).to_numpy()
        f = launch.frame(df["row"].to_numpy(), **kw)
        for c in ("alt", "persistent", "graph", "guessed"):
            f[c] = f[c].astype(np.int64)
        return f


# ============================================================================ NCCL model
# Topology of every measured collection (see LOWER_comm_misc.md "Topology"): one HGX H200 node, 8 GPUs,
# each GPU 18 NVLink4 links into the NVSwitch fabric (NCCL fuses the switches into one NVS node),
# NCCL link bw SM90_NVLINK_BW = 20.6 GB/s per link (src/graph/topo.h:17) -> 18 x 20.6 = 370.8 GB/s per GPU.
NVL_LINKS, NVL_LINK_BW = 18, 20.6
NCCL_NVL_TOTAL = NVL_LINKS * NVL_LINK_BW
SM90_SPEEDS = [60.0, 50.0, 40.0, 30.0, 24.0, 20.0, 15.0, 12.0, 11.0, 6.0, 3.0]  # search.cc:918 (2.26.2)
NCCL_CITE = (f"{N}@v<ver>:src/graph/search.cc(ncclTopoCompute,ncclTopoDupChannels),src/graph/connect.cc:452,"
             "src/transport/nvls.cc:144-178,src/graph/tuning.cc(ncclTopoTuneModel),src/enqueue.cc:1734-1770")
LL_MAX = 141.0           # tuning.cc llMaxBws Hopper-N1 (identical 2.23..2.30)
WIRE = {"LL": 2.0, "LL128": 128.0 / 120.0, "Simple": 1.0}
# round trips per algorithm hop: LL/LL128 carry the flag in the data line (one-way, no credit
# handshake); Simple waits for a head/tail credit from the receiver (data + credit = 2).
HOP_RT = {"LL": 1.0, "LL128": 1.0, "Simple": 2.0}
NT = {"LL": 512, "LL128": 640, "Simple": 512}            # include/device.h NCCL_*_MAX_NTHREADS
THR = {"LL": 8, "LL128": 8, "Simple": 64}               # include/device.h:37-39 *_THREAD_THRESHOLD
P2P_LL_THRESHOLD = 16384  # NCCL_P2P_LL_THRESHOLD default (per-peer bytes)


def nccl_graphs(n):
    """Reproduce the graph-search outcome on a single NVSwitch node (search.cc ncclTopoCompute):
    ring/tree: speed = first sm90 speed <= maxBw (370.8); channels = floor(totalBw / speed) (each ring
    consumes `speed` on the GPU<->NVS link) -> 6 x 60; ncclTopoDupChannels (bwIntra >= 50 on sm90 allows
    it) -> 12 x 30; connect.cc:452 doubles comm->nChannels -> 24 CTAs (graph still 12 x 30 for tuning).
    NVLS (n > 2, no NET): min=maxChannels = n (search.cc:975-982), totalBw *= n/(n-1) (:1011),
    speed = first s with s*n <= that -> n=8: 8 x 50, n=4: 4 x 60; kernel uses nvlsChannels = 16
    (nvls.cc:144,176)."""
    sp = next(s for s in SM90_SPEEDS if s <= NCCL_NVL_TOTAL)
    ch = int(NCCL_NVL_TOTAL // sp)
    if sp >= 50.0:  # dup allowed (ccMin>80 forbids only bwIntra<50 with >4 channels)
        ch, sp = ch * 2, sp / 2
    ring = dict(gch=ch, bw=sp, cta=min(64, 2 * ch))
    nvls = None
    if n > 2:
        tot = NCCL_NVL_TOTAL * n / (n - 1)
        s = next(s for s in SM90_SPEEDS if s <= NCCL_NVL_TOTAL and s * n <= tot)
        nvls = dict(gch=n, bw=s, cta=16)
    return ring, nvls


def nccl_choose(op, n, S):
    """(algo, proto, ctas) NCCL picks: argmin lat + nBytes/busBw over tuning.cc's tables (baseLat,
    hwLat NVLINK, Hopper caps; identical in 2.23.4, 2.26.2, 2.29.2, 2.30.7), then enqueue.cc channel
    trimming (while nBytes < nc*nt*threshold: nc--; ring LL threshold *= nRanks, tuning.cc:489-493)."""
    ring, nvls = nccl_graphs(n)
    if op == "alltoall":
        return ("p2p", "LL" if S / n <= P2P_LL_THRESHOLD else "Simple", ring["cta"])
    RB = ring["gch"] * ring["bw"]
    cands = []
    if op == "all_reduce":
        ns = 2 * (n - 1)
        r = n / ns
        cands += [("ring", "LL", 6.6 + ns * 0.6, min(LL_MAX, RB * 0.5) * r),
                  ("ring", "LL128", 14.0 + ns * 1.9, min(RB * 0.92, ring["gch"] * 36.7) * r),
                  ("ring", "Simple", 8.4 + ns * 3.4, RB * r)]
        tb = min(RB * 0.92, ring["gch"] * 38.7)
        cands += [("tree", "LL", 6.8 + 2 * (n - 1) * 0.6, min(tb / 3.8, LL_MAX) * 0.5),
                  ("tree", "LL128", 14.0 + 2 * (n - 1) * 1.25, min(tb * 7 / 9, ring["gch"] * 36.7) * 0.5),
                  ("tree", "Simple", 8.4 + 2 * (n - 1) * 4.0, tb * 0.5)]
        if nvls:
            cands.append(("nvls", "Simple", 25.0, nvls["gch"] * nvls["bw"] * 5.0 / 6.0))
    else:  # all_gather / reduce_scatter (NVLS-tree/CollNet disabled: 1 node, no collnet; PAT needs 1 GPU/node)
        ns = n - 1
        r = n / ns
        cands += [("ring", "LL", 6.6 + ns * 0.6, min(LL_MAX, RB * 0.5) * r),
                  ("ring", "LL128", 14.0 + ns * 1.9, min(RB * 0.92, ring["gch"] * 36.7) * r),
                  ("ring", "Simple", 8.4 + ns * 3.4, RB * r)]
        if nvls:
            cands.append(("nvls", "Simple", 25.0, nvls["gch"] * nvls["bw"]))
    algo, proto, _, _ = min(cands, key=lambda c: c[2] + S / (c[3] * 1e3))
    if algo == "nvls":
        return algo, proto, nvls["cta"]
    nc = ring["cta"]
    thr = THR[proto] * (n if (algo == "ring" and proto == "LL") else 1)
    while S < nc * NT[proto] * thr and nc >= 2:
        nc -= 1
    return algo, proto, nc


def nccl_launch(b, row, op, n, S, graph, alt=0, cite_extra="", ver="2.26.2-1"):
    algo, proto, ctas = nccl_choose(op, n, S)
    f = WIRE[proto]
    link = nv = 0.0
    if op == "all_reduce":
        if algo == "nvls":   # ld_reduce (RS) + multimem.st (AG) through the switch
            nv = (n + 1) / n * S
            steps = 2 * HOP_RT[proto]
        else:
            link = 2 * (n - 1) / n * S * f
            steps = 2 * (n - 1) * HOP_RT[proto]
        hbm = 2 * S + 2 * (n - 1) / n * S
    elif op in ("all_gather", "reduce_scatter"):
        if algo == "nvls":
            nv = (n - 1) / n * S
            steps = HOP_RT[proto]
        else:
            link = (n - 1) / n * S * f
            steps = (n - 1) * HOP_RT[proto]
        hbm = S + S / n + (n - 1) / n * S
    else:  # alltoall: grouped send/recv to all peers concurrently
        link = (n - 1) / n * S * f
        steps = HOP_RT[proto]
        hbm = 2 * S
    b.add(row, alt=alt, name=f"nccl_{op}_{algo}_{proto}", grid=ctas, occ=1, hbm_bytes=hbm,
          graph=graph, link_bytes=link, nvls_bytes=nv, link_steps=steps, link_gpus=n, comm_sms=ctas,
          guessed=1, cite=NCCL_CITE.replace("<ver>", ver) + cite_extra)


# ============================================================================ custom all-reduce kernels
def ca_vllm_kernel(b, row, n, S, graph, name="vllm_ca", cite=""):
    """vLLM/sgl-kernel legacy custom AR: blocks=min(36, ceil(numel/8/512)), 512 threads;
    1-stage if n==2 or (n<=4 and S<512K) or (n<=8 and S<256K), else 2-stage.
    vllm@v0.24.0:csrc/custom_all_reduce.cuh:529-600 (v0.31.0: :238-306);
    sglang@v0.5.10:sgl-kernel/csrc/allreduce/custom_all_reduce.cuh:417-480 (identical rule)."""
    numel = S / 2
    blocks = int(min(36, max(1, math.ceil(numel / 8 / 512))))
    one = n == 2 or (n <= 4 and S < 512 * 1024) or (n <= 8 and S < 256 * 1024)
    if one:
        b.add(row, name=name + "_1stage", grid=blocks, occ=1, hbm_bytes=n * S + S, l2_bytes=n * S + S,
              dep=2, graph=graph, link_bytes=(n - 1) * S, link_steps=1, link_gpus=n, comm_sms=blocks, cite=cite)
    else:
        b.add(row, name=name + "_2stage", grid=blocks, occ=1, hbm_bytes=3 * S + S / n, dep=3,
              graph=graph, link_bytes=2 * (n - 1) / n * S, link_steps=2, link_gpus=n, comm_sms=blocks, cite=cite)


def copy_launch(b, row, S, graph, name, cite, guessed=1, grid=None):
    """Device-to-device copy / clone / elementwise copy of S bytes (read S, write S).
    torch elementwise: 128 threads x 4 elems -> grid ceil(numel/512), occ 16
    (pytorch: aten/src/ATen/native/cuda/CUDALoops.cuh num_threads()=128, thread_work_size 4)."""
    numel = max(S / 2, 1)
    g = grid if grid is not None else max(1, math.ceil(numel / 512))
    b.add(row, name=name, grid=g, occ=16, hbm_bytes=2 * S, graph=graph, guessed=guessed, cite=cite)


# TRT-LLM AUTO lookup table, SM<=90, fusion NONE: [tp_index][hidden_index][log2(tokens)]
# TensorRT-LLM@v1.3.0rc20:cpp/tensorrt_llm/common/customAllReduceUtils.h:126-176 (4=ONESHOT,
# 5=TWOSHOT, 0=NCCL; enum cpp/tensorrt_llm/kernels/customAllReduceKernels.h:53-64).
TRT_TABLE = {
    2: [[4] * 12 + [0] * 3, [4] * 13 + [0] * 2, [4] * 13 + [0] * 2, [4] * 12 + [0] * 3,
        [4] * 12 + [0] * 3, [4] * 12 + [0] * 3, [4] * 12 + [0] * 3],
    4: [[4] * 12 + [0] * 3, [4] * 12 + [0] * 3, [4] * 12 + [0] * 3, [4] * 10 + [5, 5] + [0] * 3,
        [4] * 9 + [5, 5, 5] + [0] * 3, [4] * 8 + [5, 5, 5] + [0] * 4, [4] * 8 + [5] + [0] * 6],
    8: [[4] * 11 + [0] * 4, [4] * 11 + [0] * 4, [4] * 10 + [5, 5] + [0] * 3, [4] * 9 + [0, 5, 5, 5, 0, 0],
        [4] * 8 + [0, 5, 5, 5, 0, 0, 0], [4] * 7 + [0, 5, 5] + [0] * 5, [4] * 6 + [0, 5, 5] + [0] * 6],
}
TRT_CITE = f"{T}@v1.3.0rc20:cpp/tensorrt_llm/thop/allreduceOp.cpp:1382-1440;common/customAllReduceUtils.h:37-176"


def _shape(size):
    """collector/network/collect_all_reduce.py:get_input_shape_and_comm_size (token_dim 4096)."""
    return (1, size) if size <= 4096 else (size // 4096, 4096)


def lower_custom_allreduce(df):
    b = _B()
    for i, r in df.iterrows():
        n, numel = int(r.num_gpus), int(r.message_size)
        S = 2.0 * numel  # bf16
        ks = r.kernel_source
        coll = r.collection
        eager = ks.endswith("_eager")
        g = 0 if eager else 1
        if ks.startswith("vLLM"):
            ver = coll.split("/")[1]
            vt = tuple(int(x) for x in ver.split(".")[:2])
            base = f"{V}@v{ver}:"
            if eager:  # collector clones input every call (collect_all_reduce.py vllm eager loop)
                copy_launch(b, i, S, 0, "clone", COL + "/network/collect_all_reduce.py:745-790")
            ca_max = {2: 64 << 20, 4: 32 << 20, 6: 512 << 10, 8: 256 << 10}[n]
            ca_max = min(ca_max, 8 << 20)
            symm_max = {2: 64 << 20, 4: 32 << 20, 6: 64 << 20, 8: 64 << 20}[n]
            fi_max = {2: 64 << 20, 4: 2 << 20, 8: 512 << 10}.get(n, 0)
            if vt >= (0, 31) and S <= fi_max:
                # FlashInfer MNNVL all-reduce default-on at 0.31 (envs.py:1915-1917), backend auto->mnnvl
                # (flashinfer_all_reduce.py:143-170), sm90 max size FI_ALLREDUCE_FUSION_MAX_SIZE_MB[90]
                # (compilation/passes/fusion/allreduce_rms_fusion.py:104-109); one-shot iff S*n <= 1 MiB
                # (flashinfer@v0.7.0.post1:flashinfer/comm/trtllm_mnnvl_ar.py:44-51).
                one = S * n <= 64 * 1024 * 8 * 2
                cite = base + "vllm/distributed/device_communicators/cuda_communicator.py:335-369;" + \
                    FI + "@v0.7.0.post1:flashinfer/comm/trtllm_mnnvl_ar.py:44-51"
                if eager:
                    copy_launch(b, i, S, 0, "fi_copy_in", cite)
                b.add(i, name="fi_mnnvl_" + ("oneshot" if one else "twoshot"), grid=SMS, occ=1,
                      hbm_bytes=(n + 1) * S if one else 3 * S, dep=1 if one else 2, graph=g,
                      nvls_bytes=(n - 1) * S if one else 2 * (n - 1) / n * S, link_steps=1 if one else 2,
                      link_gpus=n, comm_sms=SMS, guessed=1, cite=cite)
            elif S < ca_max:
                cite = base + "vllm/distributed/device_communicators/custom_all_reduce.py(should_custom_ar);" \
                    "all_reduce_utils.py:31-37;csrc/custom_all_reduce.cuh(allreduce)"
                if eager:  # unregistered: cudaMemcpyAsync input -> IPC buffer before the kernel
                    copy_launch(b, i, S, 0, "ca_copy_to_buffer", cite, grid=SMS)
                ca_vllm_kernel(b, i, n, S, g, cite=cite)
            elif S < symm_max:
                # SymmMemCommunicator.all_reduce: copy in, multimem (n in 4,6,8 on 9.0) or two-shot, copy out
                cite = base + "vllm/distributed/device_communicators/symm_mem.py:117-156;all_reduce_utils.py:48-60"
                copy_launch(b, i, S, g, "symm_copy_in", cite)
                if n in (4, 6, 8):
                    b.add(i, name="symm_multimem_all_reduce", grid=SMS, occ=1, hbm_bytes=S + S / n, dep=2,
                          graph=g, nvls_bytes=(n + 1) / n * S, link_steps=2, link_gpus=n, comm_sms=SMS, guessed=1, cite=cite)
                else:
                    b.add(i, name="symm_two_shot_all_reduce", grid=SMS, occ=1, hbm_bytes=3 * S, dep=2,
                          graph=g, link_bytes=2 * (n - 1) / n * S, link_steps=2, link_gpus=n, comm_sms=SMS, guessed=1, cite=cite)
                copy_launch(b, i, S, g, "symm_copy_out", cite)
            else:
                nccl_launch(b, i, "all_reduce", n, S, g, cite_extra=";" + base + "cuda_communicator.py(pynccl)")
        elif ks.startswith("SGLang"):
            ver = coll.split("/")[1]
            vt = tuple(int(x) for x in ver.split(".")[:3] if x.isdigit())
            base = f"{G}@v{ver}:python/sglang/srt/distributed/device_communicators/"
            if eager:
                copy_launch(b, i, S, 0, "clone", COL + "/network/collect_all_reduce.py:968-1020")
            if vt >= (0, 5, 14):
                # CustomAllReduceV2 default (environ.py:624 SGLANG_OPT_USE_CUSTOM_ALL_REDUCE_V2=True);
                # H200 thresholds custom_all_reduce_v2.py:211-219; max = 16 MB pull (:55-62)
                push = {2: 2 << 20, 4: 384 << 10, 8: 160 << 10}[n]
                pull = {2: 1 << 60, 4: 256 << 10, 8: 160 << 10}[n]
                cite = base + "custom_all_reduce_v2.py:140-175,200-220"
                if S <= max(16 << 20, push):
                    if eager:
                        copy_launch(b, i, S, 0, "ca2_copy_to_buffer", cite, grid=SMS)
                    one = S <= push or S <= pull
                    b.add(i, name="sgl_ca2_" + ("oneshot_push" if S <= push else ("oneshot_pull" if one else "twoshot_pull")),
                          grid=SMS, occ=1, hbm_bytes=(n + 1) * S if one else 3 * S, dep=2 if one else 3, graph=g,
                          link_bytes=(n - 1) * S if one else 2 * (n - 1) / n * S, link_steps=1 if one else 2,
                          link_gpus=n, comm_sms=SMS, guessed=1, cite=cite)
                else:
                    nccl_launch(b, i, "all_reduce", n, S, g, cite_extra=";" + base + "../parallel_state.py(pynccl)")
            else:
                cite = base + "custom_all_reduce.py:54-67,328-345;sgl-kernel/csrc/allreduce/custom_all_reduce.cuh:417-480"
                if S < (8 << 20):
                    if eager:
                        copy_launch(b, i, S, 0, "ca_copy_to_buffer", cite, grid=SMS)
                    ca_vllm_kernel(b, i, n, S, g, name="sgl_ca", cite=cite)
                else:
                    nccl_launch(b, i, "all_reduce", n, S, g, cite_extra=";" + base + "../parallel_state.py(pynccl)")
        else:  # TRTLLM (also the sglang/0.5.6.post2 rows labelled TRTLLM: values identical to trtllm/1.2.0rc5)
            tok, hid = _shape(numel)
            strat = 0
            if S <= 67108864:
                hi = int(math.log2(hid)) - 7
                ti = int(math.log2(tok))
                tab = TRT_TABLE[n]
                if 0 <= hi < len(tab) and 0 <= ti < len(tab[hi]):
                    strat = tab[hi][ti]
            if strat == 0:
                nccl_launch(b, i, "all_reduce", n, S, 1, cite_extra=";" + TRT_CITE)
            else:
                one = strat == 4
                # allReduceFusionKernels (Lamport): one-shot pushes the whole input to every peer,
                # two-shot = reduce-scatter + all-gather (allreduceOp.cpp:680-700)
                b.add(i, name="trtllm_ar_" + ("oneshot" if one else "twoshot"), grid=SMS, occ=1,
                      hbm_bytes=(n + 1) * S if one else 3 * S, dep=1 if one else 2, graph=1,
                      link_bytes=(n - 1) * S if one else 2 * (n - 1) / n * S, link_steps=1 if one else 2,
                      link_gpus=n, comm_sms=SMS, guessed=int(coll != "trtllm/1.3.0rc20"), cite=TRT_CITE)
    return b.frame()


NCCL_TAG = {"nccl/2.23": "2.23.4-1", "nccl/2.26.2": "2.26.2-1", "nccl/2.29.2": "2.29.2-1",
            "nccl/2.30.7": "2.30.7-1"}


def lower_nccl(df):
    b = _B()
    for i, r in df.iterrows():
        n = int(r.num_gpus)
        S = float(r.message_size) * (2 if r.nccl_dtype == "half" else 1)
        op = r.op_name
        if r.kernel_source == "NCCL":
            # nccl-tests (-n iters back to back, -c 0): GPU-bound loop, host launch hidden -> graph=1
            nccl_launch(b, i, op, n, S, 1, cite_extra=";" + COL + "/network/collect_nccl.py:84-130",
                        ver=NCCL_TAG.get(r.collection, "2.26.2-1"))
        else:  # torch.distributed all_reduce from TRT-LLM image (eager)
            nccl_launch(b, i, op, n, S, 0, cite_extra=";torch.distributed eager", ver="2.30.7-1")
    return b.frame()


# ============================================================================ DeepEP
# DeepEP Config(num_sms, nvl_send_chunk, nvl_recv, rdma_send_chunk, rdma_recv) per num_ranks,
# deep_ep/buffer.py:220-270 (v1.2.1): (dispatch, combine)
DEEPEP_CHUNK = {8: ((6, 0), (4, 0)), 16: ((36, 20), (4, 12)), 32: ((32, 32), (1, 8)), 64: ((20, 28), (1, 20))}
# Grouped top-k declared by the measured model recipes (aisimulate model_configs n_group/topk_group,
# routed by collector/wideep/vllm/collect_moe_a2a.py:560-600): DeepSeek-V3/R1 (H 7168, E 256, k 8)
# n_group 8, topk_group 4. All other measured shapes have n_group 1 or none.
GROUPED = {(7168, 256, 8): (8, 4)}


def _distinct_ranks(E, R, k):
    """E[# distinct ranks hit by k distinct experts drawn uniformly from E split evenly over R ranks]."""
    per = E // R
    p_miss = math.exp(math.lgamma(E - per + 1) - math.lgamma(E - per - k + 1)
                      - math.lgamma(E + 1) + math.lgamma(E - k + 1)) if E - per >= k else 0.0
    return R * (1 - p_miss)


def _route(E, R, k, H, grouped):
    """Expected distinct destination ranks per token."""
    g = GROUPED.get((H, E, k)) if grouped else None
    if g:
        ng, tg = g
        if ng % R == 0 or R % ng == 0:   # groups aligned with ranks: tg groups, spread over ranks
            per_rank_groups = max(ng // R, 1)
            return min(R, _distinct_ranks(tg * per_rank_groups, tg, k) if ng > R else tg)
    return _distinct_ranks(E, R, k)


def deepep_ht(b, row, phase, Tk, H, k, E, R, sms, nodes, graph, dtype_bytes, cite, guessed, grouped=False):
    """DeepEP normal (high-throughput).
    Intranode (nodes == 1): dispatch/combine kernel grid = num_sms, 768 threads (intranode.cu:480-504),
    channels = num_sms/2; each token goes once to every distinct destination rank over NVLink;
    chunk = nvl send tokens (buffer.py:233-263); link_steps = 1 + ceil(T / (channels*chunk)).
    Internode (nodes > 1, internode.cu dispatch): one RDMA copy per distinct remote NODE to the
    same-local-index GPU (rail-aligned), then NVLink forwarding to the target ranks there.
    tests/test_internode.py:33-36 limits each token to num_topk_groups nodes (default min(nodes, 4))."""
    if phase == "dispatch":
        tok_bytes = H * dtype_bytes + (H / 128 * 4 if dtype_bytes == 1 else 0) + k * (8 + 4)
        ci = 0
    else:
        tok_bytes = H * 2
        ci = 1
    gpn = R // nodes
    nvl_chunk, rdma_chunk = DEEPEP_CHUNK.get(R, DEEPEP_CHUNK[64])[ci]
    ch = max(sms // 2, 1)
    net = 0.0
    nsteps = 0.0
    if nodes == 1:
        dr = _route(E, R, k, H, grouped)
        nvl = Tk * dr * (R - 1) / R * tok_bytes
        hbm = Tk * tok_bytes + Tk * dr * tok_bytes
    else:
        dn = min(nodes, 4)                           # nodes per token (group-limited)
        dr_in = _distinct_ranks(E * dn // nodes, gpn * dn, k) / dn   # distinct ranks per hit node
        net = Tk * dn * (nodes - 1) / nodes * tok_bytes            # per NIC (rail)
        nvl = (Tk * dn * dr_in) * (gpn - 1) / gpn * tok_bytes       # NVLink forward inside the node
        nsteps = 1 + math.ceil(Tk / (ch * max(rdma_chunk, 1)))
        hbm = Tk * tok_bytes * (1 + dn * dr_in)
    steps = 1 + math.ceil(Tk / (ch * max(nvl_chunk, 1)))
    b.add(row, name=f"deepep_ht_{phase}" + ("_internode" if nodes > 1 else ""), grid=sms, occ=1,
          hbm_bytes=hbm, dep=2, graph=graph, link_bytes=nvl, link_steps=steps, link_gpus=R,
          net_bytes=net, net_steps=nsteps, comm_sms=sms, guessed=guessed, cite=cite)


def deepep_ll(b, row, phase, Tk, H, k, E, R, nodes, graph, fp8, cite, guessed):
    """DeepEP low-latency: one message per (token, expert) selection, no dedup.
    dispatch msg = H (fp8) + H/128*4 scales + 16 header, or 2H+16 bf16; combine msg = 2H (bf16)
    (byte accounting of DeepEP tests/test_low_latency.py, matches the bandwidth columns: 2128 B/sel at
    H=2048). grid = ceil(E / ceil(E/132)) CTAs (internode_ll.cu:351-390, :932-940).
    Same-node peers over NVLink (P2P), other nodes via IBGDA RDMA from this GPU's NIC; two phases
    (send + count/flag signal, receive poll) -> 2 round trips on each tier used."""
    if phase == "dispatch":
        msg = (H + H / 128 * 4 + 16) if fp8 else (2 * H + 16)
    else:
        msg = 2 * H
    sel = Tk * k
    wg = math.ceil(E / SMS)
    grid = math.ceil(E / wg)
    gpn = R // nodes
    nvl = sel * (gpn - 1) / R * msg
    net = sel * (R - gpn) / R * msg
    b.add(row, name=f"deepep_ll_{phase}", grid=grid, occ=1, hbm_bytes=Tk * H * 2 + sel * msg, dep=2,
          graph=graph, link_bytes=nvl, link_steps=2, net_bytes=net, net_steps=2 if nodes > 1 else 0,
          link_gpus=R, comm_sms=grid, guessed=guessed, cite=cite)


def lower_moe_a2a(df):
    """moe_a2a (vLLM 0.24 prepare/finalize around DeepEP; TRT-LLM 1.3.0rc11 DeepEP) -- one node, EP 8.
    Timed with CUDA events around the eager prepare()/finalize() calls
    (collector/wideep/vllm/collect_moe_a2a.py:610-664) -> graph=0.
    HT dispatch (non-cached) has a HOST BUSY-WAIT: notify_dispatch writes the receive counts to
    host-mapped memory and the CPU spins on them before it can size the outputs and launch the
    dispatch kernel (deep_ep/buffer.py dispatch -> runtime intranode_dispatch, csrc/deep_ep.cpp
    'while (true) ... moe_recv_counter'). Represented as pcie_steps = 1 (device->host mapped write
    observed by the CPU) + the dispatch kernel launched eagerly after the sync (graph=0). The CPU
    spin's own duration (Python/allocator work between) is not representable."""
    b = _B()
    for i, r in df.iterrows():
        be, ph = r.comm_backend, r.phase
        H, k, E, Tk, R = int(r.hidden_size), int(r.topk), int(r.num_experts), int(r.num_tokens), int(r.ep_size)
        nodes = int(r.node_num)
        dt = str(r.comm_dtype)
        cite = DE + ":csrc/kernels/intranode.cu,internode_ll.cu;" + COL + "/wideep/vllm/collect_moe_a2a.py:560-690"
        if be.endswith("deepep_ht"):
            sms = int(r.sms) if int(r.sms) > 0 else 20
            if ph == "dispatch":
                b.add(i, name="deepep_get_dispatch_layout", grid=max(1, math.ceil(Tk / 32)), occ=8,
                      hbm_bytes=Tk * k * 8 + Tk * R, graph=0, guessed=1, cite=cite)
                b.add(i, name="deepep_notify_dispatch", grid=1 + R, occ=1, dep=4, hbm_bytes=R * R * 4 + E * 4,
                      graph=0, link_bytes=R * R * 4, link_steps=2, link_gpus=R, comm_sms=1 + R,
                      pcie_bytes=R * 4 + 8, pcie_steps=1, guessed=1,
                      cite=DE + ":csrc/kernels/intranode.cu:121-125;csrc/deep_ep.cpp(intranode_dispatch host wait)")
            dbytes = {"bfloat16": 2, "default": 2, "nvfp4": 0.5, "fp8": 1}.get(dt, 2)
            deepep_ht(b, i, ph, Tk, H, k, E, R, sms, nodes, 0, dbytes if ph == "dispatch" else 2, cite, 1,
                      grouped=True)
        else:
            fp8 = dt in ("fp8", "nvfp4")
            deepep_ll(b, i, ph, Tk, H, k, E, R, nodes, 0, fp8, cite, 1)
    return b.frame()


def lower_deepep_normal(df):
    """SGLang wideep DeepEP normal: DeepEP tests/test_intranode.py timing via bench_kineto (GPU kernel
    time of the dispatch/combine kernel only; 'notify' reported separately) -> graph=1, notify excluded.
    Dispatch payload assumed FP8 (is_sm90_compiled variant comes first: collect_deepep_normal.py:283-291)."""
    b = _B()
    cite = DE + ":csrc/kernels/intranode.cu:480-504;deep_ep/buffer.py:220-270;" + \
        COL + "/wideep/sglang/collect_deepep_normal.py:270-320"
    for i, r in df.iterrows():
        nodes = int(r.node_num)
        R = 8 * nodes
        deepep_ht(b, i, r.phase, int(r.num_token), int(r.hidden_size), int(r.num_topk), int(r.num_experts),
                  R, int(r.sms), nodes, 1, 1 if r.phase == "dispatch" else 2, cite, 1)
    return b.frame()


def lower_deepep_ll(df):
    """SGLang wideep DeepEP LL: DeepEP tests/test_low_latency.py bench_kineto (kernel time) -> graph=1;
    FP8 dispatch (bandwidth columns imply 2128 B/selection at H=2048 = H + H/128*4 + 16)."""
    b = _B()
    cite = DE + ":csrc/kernels/internode_ll.cu:351-390;" + COL + "/wideep/sglang/collect_deepep_ll.py:190-240"
    for i, r in df.iterrows():
        nodes = int(r.node_num)
        deepep_ll(b, i, r.phase, int(r.num_token), int(r.hidden_size), int(r.num_topk), int(r.num_experts),
                  8 * nodes, nodes, 1, True, cite, int(nodes > 1))
    return b.frame()


# ============================================================================ quantize
def _rowkernel(b, row, name, M, K, rd, wr, l2_extra=0.0, ucc=0.0, cite="", guessed=0, threads=256, extra_w=0.0):
    """grid = M rows (one CTA per token), `threads` threads -> occ = 2048/threads (no smem limit)."""
    b.add(row, name=name, grid=M, occ=min(32, 2048 // threads), u_cc=ucc,
          hbm_bytes=M * K * (rd + wr) + extra_w, l2_bytes=M * K * (rd + wr) + l2_extra + extra_w,
          graph=1, guessed=guessed, cite=cite)


def lower_scale_matrix(df):
    """Static per-tensor FP8 quant (the 'scale_matrix' half of the collector's dynamic-static split).
    CUDA graph, warm (benchmark_with_power default use_cuda_graph=True, collector/helper.py:211-260)."""
    b = _B()
    for i, r in df.iterrows():
        M, K = int(r.m), int(r.k)
        fw = r.fw
        if fw == "vllm":
            # static_scaled_fp8_quant: grid(num_tokens), block 256 (vllm@v0.24.0:
            # csrc/libtorch_stable/quantization/w8a8/fp8/common.cu:305-330)
            _rowkernel(b, i, "vllm_static_fp8_quant", M, K, 2, 1, ucc=K / 256 * 2,
                       cite=f"{V}@v0.24.0:csrc/libtorch_stable/quantization/w8a8/fp8/common.cu:305-330")
        elif fw == "trtllm":
            # scaleMatrix vectorised PER_TENSOR: grid = min(ceil(numel/8/256), 65536), block 256
            # (TensorRT-LLM@v1.3.0rc20:cpp/tensorrt_llm/common/cudaFp8Utils.cu:34-45,149-170)
            numel = M * K
            grid = int(max(1, min(math.ceil(numel / 8 / 256), 65536)))
            per = numel / grid
            b.add(i, name="trtllm_scaleMatrix_vec", grid=grid, occ=8, u_cc=per / 256 * 2,
                  hbm_bytes=3 * numel, graph=1, cite=f"{T}@v1.3.0rc20:cpp/tensorrt_llm/common/cudaFp8Utils.cu:34-45,149-170")
        else:
            # sglang collector's static path is torch eager ops inside a CUDA graph:
            # (x/scale) -> clamp -> .to(fp8) -> out.copy_ (collector/sglang/collect_computescale.py:21-24)
            numel = M * K
            cite = COL + "/sglang/collect_computescale.py:21-24;" + PT + ":aten/src/ATen/native/cuda/CUDALoops.cuh"
            g = max(1, math.ceil(numel / 512))
            for nm, rd, wr in (("div", 2, 2), ("clamp", 2, 2), ("to_fp8", 2, 1), ("copy_", 1, 1)):
                b.add(i, name=nm, grid=g, occ=16, hbm_bytes=numel * (rd + wr), u_cc=4, graph=1, guessed=1, cite=cite)
    return b.frame()


def lower_computescale(df):
    """compute_scale = max(0, dynamic - static) latency: a DIFFERENCE of two graphs, not a kernel.
    Lowered as the extra work of the dynamic kernel(s); zero rows are dropped by common.load."""
    b = _B()
    for i, r in df.iterrows():
        M, K = int(r.m), int(r.k)
        fw = r.fw
        if fw == "vllm":
            # dynamic_per_token_scaled_fp8_quant: grid(num_tokens), block min(K,256), row read twice
            # (absmax pass + quant pass), cub::BlockReduce (common.cu:138-180, :393-420). Extra vs static:
            # the second (L2/L1-resident) read and the block reduction + scale write.
            b.add(i, name="vllm_dyn_per_token_extra", grid=M, occ=8, u_cc=K / 256 * 2,
                  hbm_bytes=4 * M, l2_bytes=2 * M * K + 4 * M, graph=1, guessed=1,
                  cite=f"{V}@v0.24.0:csrc/libtorch_stable/quantization/w8a8/fp8/common.cu:138-180,393-420")
        elif fw == "trtllm":
            # dynamic per-tensor: cudaMemsetAsync(scale) + computeFP8QuantizeScale<PER_TENSOR> grid 1024 x
            # 1024 threads (grid-stride absmax, block reduce, one atomicMax per CTA) then the same
            # scaleMatrix as static (cudaFp8Utils.cu:356-420, :536-545).
            numel = M * K
            b.add(i, name="memset_scale", grid=1, occ=1, hbm_bytes=4, graph=1,
                  cite=f"{T}@v1.3.0rc20:cpp/tensorrt_llm/common/cudaFp8Utils.cu:536-541")
            b.add(i, name="computeFP8QuantizeScale_per_tensor", grid=1024, occ=2, u_cc=numel / (1024 * 1024) * 2,
                  hbm_bytes=2 * numel, dep=1, graph=1,
                  cite=f"{T}@v1.3.0rc20:cpp/tensorrt_llm/common/cudaFp8Utils.cu:356-420,536-545")
        else:
            # sgl_per_token_quant_fp8 (one CTA per token) MINUS four eager elementwise ops: the difference
            # has no kernel structure; emit the per-token kernel only (guessed).
            b.add(i, name="sgl_per_token_quant_fp8", grid=M, occ=8, u_cc=K / 256 * 2,
                  hbm_bytes=3 * M * K + 4 * M, l2_bytes=5 * M * K, graph=1, guessed=1,
                  cite=COL + "/sglang/collect_computescale.py:26-38")
    return b.frame()


# ============================================================================ mlp (DeepSeek-V3 shared expert)
def _deepgemm(b, row, M, Nn, K, graph, cite):
    sys.path.insert(0, os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "lowering"))
    try:
        import deepgemm_fp8_block as dg
        c = dg.configs(np.array([M]), np.array([Nn]), np.array([K]), "sglang/0.5.14")
        bm, bn, tiles = int(c["block_m"][0]), int(c["block_n"][0]), int(c["num_tiles"][0])
        hbm = float(c["bytes_a"][0] + c["bytes_b"][0] + c["bytes_sfa"][0] + c["bytes_sfb"][0] + c["bytes_d"][0])
    except Exception:  # fallback: fixed 128x128 tiles
        bm, bn = 128, 128
        tiles = int(_cdiv(M, bm) * _cdiv(Nn, bn))
        hbm = M * K + Nn * K + 2 * M * Nn
    l2 = tiles * (bm * K + bn * K) + 2 * M * Nn
    b.add(row, name="deepgemm_fp8_1d2d", grid=min(tiles, SMS), occ=1, persistent=1, units=tiles,
          u_tc_fp8=2.0 * bm * bn * K, hbm_bytes=hbm, l2_bytes=max(l2, hbm), graph=graph, guessed=1, cite=cite)


def lower_mlp(df):
    """sglang 0.5.6.post2 'deepseek_v3' fp8_block MLP (hidden 7168, intermediate 2048): no collector
    in the repo (op_backend_facts.yaml:4180 backends ['unverified']). Assumed DeepseekV2MLP:
    per-token-group fp8 quant -> DeepGEMM gate_up (N=2*I) -> silu_and_mul -> quant -> DeepGEMM down.
    Eager (graph=0) assumed. All guessed."""
    b = _B()
    cite = f"{G}@v0.5.6.post2:python/sglang/srt/models/deepseek_v2.py(DeepseekV2MLP);deepgemm configs " \
        "via ../lowering/deepgemm_fp8_block.py (SGL013)"
    for i, r in df.iterrows():
        M, H, I = int(r.num_token), int(r.hidden_size), int(r.intermediate_size)
        g = max(1, math.ceil(M * H / 128 / 16))
        b.add(i, name="per_token_group_quant_fp8", grid=g, occ=8, hbm_bytes=3 * M * H + M * H / 128 * 4,
              graph=0, guessed=1, cite=cite)
        _deepgemm(b, i, M, 2 * I, H, 0, cite)
        b.add(i, name="silu_and_mul", grid=M, occ=4, hbm_bytes=M * 2 * I * 2 + M * I * 2, u_sfu=I / 256,
              graph=0, guessed=1, cite=cite)
        b.add(i, name="per_token_group_quant_fp8", grid=max(1, math.ceil(M * I / 128 / 16)), occ=8,
              hbm_bytes=3 * M * I + M * I / 128 * 4, graph=0, guessed=1, cite=cite)
        _deepgemm(b, i, M, H, I, 0, cite)
    return b.frame()


# ============================================================================ mhc
MHC_CITE = f"{V}@v0.24.0:vllm/model_executor/kernels/mhc/tilelang.py:160-258,303-325;" \
    "kernels/mhc/tilelang_kernels.py:31-54,55-100,482-505"


def _mhc_gemm(b, row, Tn, H, hc, graph, guessed, fma=False, name="hc_prenorm_gemm", split=None):
    """tf32_hc_prenorm_gemm (DeepGEMM): D[T, (2+hc)hc] = x[T, hc*H] @ fn^T plus row sum-of-squares;
    block_m 64, block_k 64, split-k = compute_num_split(64, hc*H, ceil(T/64)) (tilelang.py:168-172,
    tilelang_kernels.py:31-40)."""
    K = hc * H
    Nn = (2 + hc) * hc
    mt = int(_cdiv(Tn, 64))
    if split is None:
        split = max(1, min(SMS // mt, (K // 64) // 4))
    units = mt * split
    kk = K / split
    fl = 2.0 * 64 * Nn * kk
    kw = dict(u_cc=fl / 2) if fma else dict(u_tc_tf32=fl)
    b.add(row, name=name + ("_fma" if fma else ""), grid=units, occ=1,
          hbm_bytes=Tn * K * 2 + Nn * K * 4 + split * Tn * (Nn + 1) * 4,
          l2_bytes=Tn * K * 2 + units * Nn * kk * 4 + split * Tn * (Nn + 1) * 4,
          graph=graph, guessed=guessed, cite=MHC_CITE, **kw)
    return split


def _mhc_bigfuse(b, row, Tn, H, hc, split, graph, guessed, iters=20):
    """mhc_pre_big_fuse: T.Kernel(num_tokens, threads=96): reduce split partials, sinkhorn on hc x hc,
    layer_input = sum_j pre_j * residual_j (tilelang_kernels.py:55-100)."""
    b.add(row, name="mhc_pre_big_fuse", grid=Tn, occ=16, u_cc=iters * 2 * hc * hc * 2 + 2 * hc * H / 96,
          u_sfu=hc * hc + iters * 2 * hc, hbm_bytes=Tn * (hc * H * 2 + H * 2 + split * ((2 + hc) * hc + 1) * 4),
          graph=graph, guessed=guessed, cite=MHC_CITE)


def _mhc_post(b, row, Tn, H, hc, graph, guessed, name="mhc_post"):
    """mhc_post_tilelang: T.Kernel(n, threads=128): out[hc,H] = post*x + comb @ residual
    (tilelang_kernels.py:482-540)."""
    b.add(row, name=name, grid=Tn, occ=16, u_cc=2 * hc * hc * H / 128 + 2 * hc * H / 128,
          hbm_bytes=Tn * (2 * hc * H * 2 + H * 2 + (hc * hc + hc) * 4), graph=graph, guessed=guessed, cite=MHC_CITE)


def lower_mhc(df):
    b = _B()
    for i, r in df.iterrows():
        Tn, H, hc = int(r.num_tokens), int(r.hidden_size), int(r.hc_mult)
        sites = int(r.num_sites)
        op, ks, coll = r.op_name, r.kernel_source, r.collection
        guessed = int(not (coll.startswith("vllm/0.2") or coll == "vllm/0.30.0"))
        for _ in range(sites):
            if op == "pre":
                fma = "fma" in ks
                split = 1 if "nosplit" in ks else None
                sp = _mhc_gemm(b, i, Tn, H, hc, 1, guessed, fma=fma, split=split)
                _mhc_bigfuse(b, i, Tn, H, hc, sp, 1, guessed)
            elif op == "post":
                _mhc_post(b, i, Tn, H, hc, 1, guessed)
            elif op == "fused_post_pre":
                if "fused_post_gemm" in ks:
                    # T <= 32: post fused into the split GEMM kernel, n_splits 8 if T<8 and H<=4096 else 4
                    # (vllm@v0.31.0 tilelang.py:814-983, tilelang_kernels.py:57-95)
                    sp = 8 if (Tn < 8 and H <= 4096) else 4
                    _mhc_post(b, i, Tn, H, hc, 1, 1, name="mhc_fused_post")
                    b.rows[-1]["u_tc_tf32"] = 2.0 * Tn * (2 + hc) * hc * hc * H
                    b.rows[-1]["grid"] = max(Tn, 1) * sp
                    _mhc_bigfuse(b, i, Tn, H, hc, sp, 1, 1)
                else:
                    _mhc_post(b, i, Tn, H, hc, 1, 1)
                    sp = _mhc_gemm(b, i, Tn, H, hc, 1, 1)
                    _mhc_bigfuse(b, i, Tn, H, hc, sp, 1, 1)
            elif op == "expand":  # [T,H] -> [T,hc,H]
                copy_launch(b, i, 0, 1, "hc_expand", MHC_CITE)
                b.rows[-1].update(hbm_bytes=Tn * H * 2 * (1 + hc), grid=max(1, math.ceil(Tn * H * hc / 512)))
            elif op == "contract":  # [T,hc,H] -> [T,H]
                copy_launch(b, i, 0, 1, "hc_contract", MHC_CITE)
                b.rows[-1].update(hbm_bytes=Tn * H * 2 * (1 + hc), grid=max(1, math.ceil(Tn * H / 512)))
            else:
                raise KeyError(op)
    return b.frame()


# ============================================================================ loaders
def _data():
    sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
    import common  # the experiment's one data location (env AISIMULATE_DATA or the cache)
    return common.DATA


def _glob(sku, op, table):
    out = []
    for f in sorted(glob.glob(f"{_data()}/{sku}/{op}/*/*/{table}_perf.parquet")):
        fw, ver = f.split("/")[-3:-1]
        if ver.startswith("dev-"):
            continue
        df = pd.read_parquet(f)
        df["collection"], df["fw"] = f"{fw}/{ver}", fw
        out.append(df)
    return pd.concat(out, ignore_index=True)


def load_deepep(sku, table):
    df = _glob(sku, "comm", table)
    if "device" in df:
        df = df[df.device.str.contains("H200")]
    rows = []
    for ph in ("dispatch", "combine"):
        d = df.copy()
        d["phase"] = ph
        if table == "wideep_deepep_ll":
            d["t"] = d[f"{ph}_avg_t_us"] * 1e-6
        else:
            d["sms"] = d[f"{ph}_sms"]
            d["t"] = d[f"{ph}_transmit_us"] * 1e-6
        rows.append(d)
    df = pd.concat(rows, ignore_index=True)
    return df[np.isfinite(df.t) & (df.t > 0)].reset_index(drop=True)


def load_mlp(sku, table):
    df = _glob(sku, "mlp", table)
    df["t"] = df["avg_ms"] * 1e-3
    return df[np.isfinite(df.t) & (df.t > 0)].reset_index(drop=True)


def load_moe_a2a(sku, table="moe_a2a"):
    df = _glob(sku, "comm", table)
    df = df[np.isfinite(df["latency"]) & (df["latency"] > 0)].copy()
    df["t"] = df["latency"] * 1e-6  # microseconds (see module docstring)
    return df.reset_index(drop=True)


LOADERS = {
    ("comm", "wideep_deepep_normal"): lambda sku: load_deepep(sku, "wideep_deepep_normal"),
    ("comm", "wideep_deepep_ll"): lambda sku: load_deepep(sku, "wideep_deepep_ll"),
    ("comm", "moe_a2a"): load_moe_a2a,
    ("mlp", "wideep_context_mlp"): lambda sku: load_mlp(sku, "wideep_context_mlp"),
    ("mlp", "wideep_generation_mlp"): lambda sku: load_mlp(sku, "wideep_generation_mlp"),
}

TABLES = {
    ("comm", "custom_allreduce"): lower_custom_allreduce,
    ("comm", "nccl"): lower_nccl,
    ("comm", "moe_a2a"): lower_moe_a2a,
    ("comm", "wideep_deepep_normal"): lower_deepep_normal,
    ("comm", "wideep_deepep_ll"): lower_deepep_ll,
    ("quantize", "computescale"): lower_computescale,
    ("quantize", "scale_matrix"): lower_scale_matrix,
    ("mlp", "wideep_context_mlp"): lower_mlp,
    ("mlp", "wideep_generation_mlp"): lower_mlp,
    ("mhc", "mhc_module"): lower_mhc,
}


def load(sku, d, t):
    if (d, t) in LOADERS:
        return LOADERS[(d, t)](sku)
    sys.path.insert(0, os.path.dirname(HERE))
    import common
    return common.load(sku, d, t).reset_index(drop=True)


def selfcheck(sku="h200_sxm"):
    import torch
    out = []
    for (d, t), fn in TABLES.items():
        df = load(sku, d, t)
        L = fn(df)
        cov = set(L.row.unique())
        assert len(cov) == len(df), f"{t}: {len(df) - len(cov)} rows without launches"
        num = L[launch.NUM].to_numpy(float)
        assert np.isfinite(num).all(), f"{t}: non-finite launch fields"
        pred = launch.row_time(torch.as_tensor(launch.PRIOR_MU), launch.tensors(L), launch.Chip(), len(df),
                               "waves").numpy()
        ratio = df.t.to_numpy() / pred
        key = df["kernel_source"] if "kernel_source" in df else pd.Series("-", index=df.index)
        key = df["collection"].astype(str) + " " + key.astype(str)
        if t in ("moe_a2a",):
            key = key + " " + df.comm_backend + " " + df.phase
        if t.startswith("wideep_deepep"):
            key = key + " " + df.phase
        if t == "nccl":
            key = key + " " + df.op_name
        g = pd.DataFrame({"k": key, "r": ratio}).groupby("k").r
        s = pd.DataFrame({"n": g.size(), "p10": g.quantile(0.1), "med": g.median(), "p90": g.quantile(0.9)})
        s.insert(0, "table", t)
        s["guessed"] = L.groupby("row").guessed.max().reindex(range(len(df))).groupby(key.to_numpy()).mean()
        out.append(s)
    res = pd.concat(out)
    pd.set_option("display.width", 250)
    pd.set_option("display.max_rows", 500)
    print(res.round(3).to_string())
    return res


if __name__ == "__main__":
    selfcheck()
