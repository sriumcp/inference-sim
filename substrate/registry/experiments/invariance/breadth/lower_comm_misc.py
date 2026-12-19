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

    def harness(self, start, **kw):
        """Set harness fields on every launch added since index `start` (one row's launches)."""
        for r in self.rows[start:]:
            r.update(kw)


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
# Round 10 (nccl@v2.28.9-1/v2.29.2-1:src/device/prims_simple.h:109-116,173-179,293-315): a Simple hop is waitPeer
# (poll the peer's tail) -> copy -> barrier -> postPeer = fence_acq_rel_sys, which waits for the posted NVLink data
# stores to be acknowledged, then st_relaxed_sys of the tail: data out (1) + ack back (1) + tail out (1) = 3. P2P is
# write on sm90 (paths.cc:371), so the data crosses once; the head credit gates only past NCCL_STEPS = 8 slices.
HOP_RT = {"LL": 1.0, "LL128": 1.0, "Simple": 3.0}
# Round 3 (c): single-node NVLS (nccl@v2.26.2-1:src/device/all_reduce.h:388-454; all_gather.h, reduce_scatter.h
# NVLS paths same shape): separate warp groups for scatter, reduce/bcast through the switch and gather, linked
# by Simple-protocol FIFOs whose flag and credit cross NVLink (2 one-way traversals per hand-off), the switch ops
# multimem.ld_reduce (load: 2) and multimem.st (1). Critical path of one chunk:
#   all_reduce      scatter->reducer hand-off 2 + ld_reduce 2 + multimem.st 1 + -> gather hand-off 2 = 7
#   reduce_scatter  scatter->reducer hand-off 2 + ld_reduce 2 + -> gather hand-off 2                  = 6
#   all_gather      scatter->bcast hand-off 2 + multimem.st 1 + -> gather hand-off 2                  = 5
# (guessed=1: the FIFO hand-offs are counted from the primitive structure, not timed)
NVLS_STEPS = {"all_reduce": 7.0, "reduce_scatter": 6.0, "all_gather": 5.0}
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


# Round 10: the NCCL each run linked (tune key of breadth/nccl_tune.py): nccl-tests collections by tag; torch 2.11
# (vLLM 0.20-0.25) ships nvidia-nccl 2.28.9 (pytorch@v2.11.0:.github/scripts/generate_binary_build_matrix.py; the
# FPM cell's resolved config installed_packages nvidia-nccl-cu13 2.28.9); torch 2.14 (vLLM 0.35) 2.29.3 and torch
# 2.13 2.29.3/2.29.7, priced with the 2.29.2 decision (2.29.x tuning/enqueue unchanged for this machine: guessed);
# 2.23.4 with the 2.26.2 decision (same decisions, LOWER_comm_misc.md Round 10).
def _tune_ver(ver):
    v = str(ver).replace("v", "").replace("-1", "")
    if v.startswith("2.29") or v.startswith("2.30"):
        return "2.29.2"
    if v.startswith("2.28"):
        return "2.28.9"
    return "2.26.2"


def nccl_choose(op, n, S, ver="2.26.2-1", graph=False):
    """(algo, proto, ctas) NCCL picks on one HGX H200 node at the version that ran: breadth/nccl_tune.py, a port of
    tuning.cc ncclTopoTuneModel (2.28+ NVLS bw = bwIntra x 0.85 x (nCh-1)/nCh, algBw ratio n/nsteps), enqueue.cc
    topoGetAlgoInfo (argmin, strict <), channel/thread trimming and scheduleCollTasksToPlan's cell split, and the
    graph-capture NVLS channel override (DIVUP(32, nHeads) AR/AG, DIVUP(40, nHeads) RS; nvls.cc:891-907)."""
    import nccl_tune as NT_
    ring, _ = nccl_graphs(n)
    if op == "alltoall":
        return ("p2p", "LL" if S / n <= P2P_LL_THRESHOLD else "Simple", ring["cta"])
    r = NT_.choose(_tune_ver(ver), op, int(n), int(max(S, 2)), bool(graph))
    algo = {"RING": "ring", "NVLS": "nvls", "TREE": "tree"}[r["algo"]]
    proto = {"LL": "LL", "LL128": "LL128", "SIMPLE": "Simple"}[r["proto"]]
    return algo, proto, int(max(1, r["nChannels"]))


def nccl_loops(op, n, S, ver="2.26.2-1", graph=False):
    """Chunk loops one channel runs (the busiest channel of scheduleCollTasksToPlan's split): ring
    ceil(channelBytes / (n x chunk)), NVLS ceil(channelBytes / (nHeads x chunk)) (breadth/nccl_tune.py
    calc_chunking; all_gather.h/reduce_scatter.h/all_reduce.h runRing `for elemOffset ... += chunkCount`,
    all_reduce.h:421-452 NVLS `elemOffset += loopCount = nHeads x chunkSize`)."""
    import nccl_tune as NT_
    if op == "alltoall":
        return 1
    r = NT_.choose(_tune_ver(ver), op, int(n), int(max(S, 2)), bool(graph))
    return int(max(1, r["nLoops"]))


def nccl_launch(b, row, op, n, S, graph, alt=0, cite_extra="", ver="2.26.2-1", capture=None):
    """capture: the call is recorded in a CUDA graph (NVLS user-buffer registration -> fewer NVLS CTAs); defaults
    to `graph`. nccl-tests passes graph=1 (GPU-bound loop, host hidden) with capture=False: it never captures."""
    cap_ = graph if capture is None else capture
    algo, proto, ctas = nccl_choose(op, n, S, ver, cap_)
    loops = nccl_loops(op, n, S, ver, cap_)
    f = WIRE[proto]
    link = nv = 0.0
    chain = 0.0
    if op == "all_reduce":
        if algo == "nvls":   # ld_reduce (RS) + multimem.st (AG) through the switch
            nv = (n + 1) / n * S
            steps = NVLS_STEPS["all_reduce"]
        else:
            link = 2 * (n - 1) / n * S * f
            steps = 2 * (n - 1) * HOP_RT[proto]
        hbm = 2 * S + 2 * (n - 1) / n * S
        ops_send, ops_all = 2 * (n - 1), 2 * n - 1
    elif op in ("all_gather", "reduce_scatter"):
        if algo == "nvls":
            nv = (n - 1) / n * S
            steps = NVLS_STEPS[op]
        else:
            link = (n - 1) / n * S * f
            steps = (n - 1) * HOP_RT[proto]
        hbm = S + S / n + (n - 1) / n * S
        ops_send, ops_all = n - 1, n
    else:  # alltoall: grouped send/recv to all peers concurrently
        link = (n - 1) / n * S * f
        steps = HOP_RT[proto]
        hbm = 2 * S
        ops_send, ops_all = 1, 2
    # Round 11: chunk loops, Simple slices and per-slice sync, from the device code at v2.28.9-1/v2.29.2-1.
    #   Ring Simple (all_gather.h/reduce_scatter.h/all_reduce.h runRing): per chunk loop the rank runs ops_all
    #   primitives (AG: send, n-2 recvCopySend, recv; RS: send, n-2 recvReduceSend, recvReduceCopy; AR: 2n-1),
    #   each ProtoSimple<CHUNKSTEPS/SLICESTEPS = 2, SLICESTEPS> -> SlicePerChunk = 2 sync rounds, empty slices
    #   included (prims_simple.h:299-318: a slice smaller than the data still waits and posts). One round
    #   (prims_simple.h:229-296, :172-179): waitPeer poll (u_gdep 1) -> subBarrier (u_chain 1) -> reduceCopy, whose
    #   first load is a dependent global load (u_gdep 1) -> barrier (u_chain 1) -> postPeer; a sending round's
    #   postPeer is fence_acq_rel_sys + tail store (3 one-way traversals, HOP_RT). The ranks run in lockstep, so
    #   rounds are serial on the critical path: link_steps = loops x 2 x ops_send x 3; u_gdep/u_chain 2 per round.
    #   Was one hop per ring step (no slices, no loops, no barriers): 4x fewer Simple rounds for AR, AG, RS.
    #   LL/LL128 (prims_ll*.h): flag in each line, no slices or barrier per step: hops x loops.
    #   NVLS (all_reduce.h:388-456): scatter/reduce/gather warp groups pipeline over loops through Simple
    #   FIFOs (ProtoSimple<1,1>): first loop the NVLS_STEPS chain, each further loop one FIFO hand-off
    #   (2 traversals) on the slowest stage (guessed=1: stage balance not timed).
    if algo == "nvls":
        hops = (3.0 if op == "all_reduce" else 2.0) + (loops - 1)
        steps = steps + 2.0 * (loops - 1)
    elif proto == "Simple" and op != "alltoall":
        rounds = loops * 2 * ops_all
        steps = loops * 2 * ops_send * HOP_RT[proto]
        hops = rounds * 2.0          # poll + first dependent load per round
        chain = rounds * 2.0         # subBarrier + barrier per round
    else:
        steps = steps * loops
        hops = steps / HOP_RT[proto]
    # Round 3 (d): dependent global loads on one channel's path (u_gdep, priced lat):
    #   prologue: ncclShmem.comm / channel copy (one load round, __syncthreads) then the primitives'
    #     peer-connection pointers read from channel.peers (a second, dependent round)
    #     (nccl@v2.26.2-1:src/device/common.h:295-343; prims_ll.h / prims_simple.h constructors);
    #   one poll load per hop: the receiver spins on a volatile load of its own buffer (LL: the flag in
    #     each 16 B line, readLL; Simple: the tail counter) until the peer's NVLink store lands, so each
    #     hop is the one-way traversal (link_steps) plus the load that observes it. NVLS: one per FIFO
    #     hand-off (3 AR, 2 RS/AG).
    b.add(row, alt=alt, name=f"nccl_{op}_{algo}_{proto}", grid=ctas, occ=1, hbm_bytes=hbm, u_gdep=2.0 + hops,
          u_chain=chain,
          graph=graph, link_bytes=link, nvls_bytes=nv, link_steps=steps, link_gpus=n, comm_sms=ctas,
          guessed=1, cite=NCCL_CITE.replace("<ver>", ver) + cite_extra)


# ============================================================================ custom all-reduce kernels
# Round 3: dependent NVLink traversals (link_steps) per kernel, from the flag/data protocol at the version
# that ran. Unit = one one-way NVLink traversal on the critical path (a posted store or flag arriving at a
# peer, observed by its poll); a remote LOAD costs 2 (request + response); a release fence after remote
# stores waits for their acks (+1). This is the unit ring hops already use (2(n-1) one-way hops).
#   legacy CA 1-stage  barrier_at_start (flag st + poll: 1) + pull loads of n-1 peers (2)
#                      + barrier_at_end<final_sync> (1)                                    = 4
#   legacy CA 2-stage  start (1) + RS pull (2) + barrier_at_end release/acquire (1) + AG pull (2) = 6
#   (vllm@v0.24.0:csrc/custom_all_reduce.cuh:199-242 barriers, :298-365 kernels; v0.31.0 same code)
#   Lamport one-shot push (TRT-LLM allreduce_fusion_kernel_oneshot_lamport, SGLang V2 push, FlashInfer
#                      mnnvl one-shot): posted stores into every peer's buffer, local poll on the -0
#                      sentinel                                                           = 1
#   SGLang V2 pull 1-shot: ctrl.sync<start> (1) + pull loads (2) + ctrl.sync<end> (1)      = 4
#   SGLang V2 pull 2-shot / TRT-LLM twoshot_sync / NCCL symk RSxLD(MC)_AGxST(MC): start barrier (1)
#                      + RS loads (2) + AG stores (1) + release fence ack (1) + end flag (1) = 6
#   NCCL symk AGxLL(MC)_R: LL bcast + local recvReduce, one traversal per 512-pack epoch
CA_STEPS = {"legacy_1stage": 4, "legacy_2stage": 6, "push": 1, "pull_1shot": 4, "pull_2shot": 6, "sync_2shot": 6}
CA_STEPS_CITE = ("vllm@v0.24.0:csrc/custom_all_reduce.cuh:199-365;"
                 "sglang@v0.5.14:python/sglang/jit_kernel/csrc/distributed/custom_all_reduce_push.cuh:105-190,"
                 "custom_all_reduce_pull.cuh:71-129,include/sgl_kernel/distributed/common.cuh:49-90;"
                 "TensorRT-LLM@v1.3.0rc20:cpp/tensorrt_llm/kernels/communicationKernels/allReduceFusionKernels.cu:28-160,447-590;"
                 "nccl@v2.30.7-1:src/device/symmetric/all_reduce.cuh:393-575")


def ca_vllm_kernel(b, row, n, S, graph, name="vllm_ca", cite=""):
    """vLLM/sgl-kernel legacy custom AR: blocks=min(36, ceil(numel/8/512)), 512 threads;
    1-stage if n==2 or (n<=4 and S<512K) or (n<=8 and S<256K), else 2-stage.
    vllm@v0.24.0:csrc/custom_all_reduce.cuh:529-600 (v0.31.0: :238-306);
    sglang@v0.5.10:sgl-kernel/csrc/allreduce/custom_all_reduce.cuh:417-480 (identical rule).
    Round 3: link_steps from the barrier/pull protocol (CA_STEPS); the latency of the remote loads is in
    link_steps, so no local dep term (round 2 had dep 2/3 standing in for it)."""
    numel = S / 2
    blocks = int(min(36, max(1, math.ceil(numel / 8 / 512))))
    one = n == 2 or (n <= 4 and S < 512 * 1024) or (n <= 8 and S < 256 * 1024)
    cite = cite + ";" + CA_STEPS_CITE
    if one:
        b.add(row, name=name + "_1stage", grid=blocks, occ=1, hbm_bytes=n * S + S, l2_bytes=n * S + S,
              graph=graph, link_bytes=(n - 1) * S, link_steps=CA_STEPS["legacy_1stage"], link_gpus=n,
              comm_sms=blocks, cite=cite)
    else:
        b.add(row, name=name + "_2stage", grid=blocks, occ=1, hbm_bytes=3 * S + S / n,
              graph=graph, link_bytes=2 * (n - 1) / n * S, link_steps=CA_STEPS["legacy_2stage"], link_gpus=n,
              comm_sms=blocks, cite=cite)


# ---------------------------------------------------------------------------- Round 2 (audit FIX)
# Producing collectors (audit/audit_moe_sparse_comm.json), cited per collection instead of AISim HEAD.
AISIM_AR = "aisimulate@71650b7c8:python/aisimulate/collector/network/collect_all_reduce.py"
AIC = "ai-dynamo/aiconfigurator"
_MB, _KB = 1 << 20, 1 << 10


def _ar_kernel(b, row, n, S, graph, algo, grid, name, cite, guessed, comm_sms=None, alt=0, **hk):
    """One all-reduce kernel, bytes by algorithm (SCHEMA.md topology). Busiest direction of one GPU:
    one-shot (push or pull, LL all-gather) (n-1)S; two-shot (RS + AG through loads/stores) 2(n-1)/n S;
    multicast two-shot (multimem.ld_reduce: the GPU's copy of every chunk out + its reduced chunk in;
    multimem.st: its chunk out once + every chunk in) (n+1)/n S; multicast one-shot (multimem.st
    all-gather) (n-1)S ingress. `wire` x2 for LL packing (8 B data + 8 B flag per 16 B line).
    Round 3: link_steps per protocol (CA_STEPS); Lamport push local DRAM: input read S, own copy S,
    peers' pushes (n-1)S, poll reads nS, output S, clear of the previous epoch's nS buffer = (3n+2)S."""
    wire = 2.0 if "LL" in algo else 1.0
    cite = cite + ";" + CA_STEPS_CITE
    if algo in ("1shot_push", "lamport_1shot"):
        kw = dict(hbm_bytes=(3 * n + 2) * S, link_bytes=(n - 1) * S, link_steps=CA_STEPS["push"])
    elif algo == "1shot_pull":
        kw = dict(hbm_bytes=(n + 1) * S, link_bytes=(n - 1) * S, link_steps=CA_STEPS["pull_1shot"])
    elif algo == "AGxLL_R":
        ep = math.ceil(S / 8 / max(grid, 1) / 512)
        kw = dict(hbm_bytes=(n + 1) * S, link_bytes=(n - 1) * S * wire, link_steps=ep)
    elif algo == "AGxLLMC_R":
        ep = math.ceil(S / 8 / max(grid, 1) / 512)
        kw = dict(hbm_bytes=(n + 1) * S, nvls_bytes=(n - 1) * S * wire, link_steps=ep)
    elif algo in ("2shot_mc", "RSxLDMC_AGxSTMC"):
        # multimem.ld_reduce / multimem.st: this GPU's DRAM is read and written by the switch on behalf of
        # the multicast op (remote-initiated), not by SM loads; the SM-issued traffic is the nvls_bytes,
        # capped by comm_sms. hbm_bytes = 0 so the per-SM DRAM cap does not price it a second time.
        kw = dict(hbm_bytes=0.0, nvls_bytes=(n + 1) / n * S, link_steps=CA_STEPS["sync_2shot"])
    else:  # 2shot pull, RSxLD_AGxST, TRT twoshot_sync
        kw = dict(hbm_bytes=3 * S, link_bytes=2 * (n - 1) / n * S, link_steps=CA_STEPS["sync_2shot"])
    b.add(row, alt=alt, name=name, grid=grid, occ=1, graph=graph, link_gpus=n,
          comm_sms=grid if comm_sms is None else comm_sms, guessed=guessed, cite=cite, **kw, **hk)


# Round 3 (c): PDL (programmatic dependent launch) as a prologue overlapped with the predecessor's tail:
# pdl = 1 when the kernel is launched with the PDL attribute and waits in-kernel (griddepcontrol.wait /
# cudaGridDependencySynchronize at entry); pdl_tail = share of the predecessor's work after its trigger
# (griddepcontrol.launch_dependents), which the dependent's dispatch overlaps (launch.py _launch).
#   TRT-LLM: PDL on by default on sm90 (cpp/tensorrt_llm/common/envUtils.cpp:234-258 getEnvEnablePDL);
#     oneshot_lamport: wait at entry, trigger at end when trigger_completion_at_end (default True,
#     tensorrt_llm/functional.py:3952 AllReduceParams; passed at _torch/distributed/ops.py:911-927);
#     twoshot_sync: trigger at end -> pdl_tail 0 (no overlap beyond the implicit exit trigger)
#   SGLang V2 JIT (is_arch_support_pdl: arch major >= 9, sglang@v0.5.14:python/sglang/jit_kernel/utils.py:419-422):
#     push: PDLWaitPrimary at entry, PDLTriggerSecondary after the pushes, before the -0 poll (push.cuh:105-190):
#       tail = the poll, ~1/2 of a small push kernel (guessed);
#     pull 1-shot: trigger after the reduce, before ctrl.sync<end> (1 of 4 steps) -> 0.25;
#     pull 2-shot: trigger before the fenced end sync (2 of 6 steps) -> 1/3 (pull.cuh:71-129).
TRT_PDL_CITE = ("TensorRT-LLM@v1.3.0rc20:cpp/tensorrt_llm/common/envUtils.cpp:234-258,"
                "tensorrt_llm/functional.py:3952,tensorrt_llm/_torch/distributed/ops.py:911-927")
SGL_PDL_CITE = ("sglang@v0.5.14:python/sglang/jit_kernel/utils.py:419-422,"
                "jit_kernel/csrc/distributed/custom_all_reduce_push.cuh:105-190,custom_all_reduce_pull.cuh:71-129")
SGL_PDL = {"1shot_push": dict(pdl=1.0, pdl_tail=0.5), "1shot_pull": dict(pdl=1.0, pdl_tail=0.25),
           "2shot_pull": dict(pdl=1.0, pdl_tail=1.0 / 3.0), "2shot_mc": {}}


def trt_ar_grid(tok, hid, oneshot, n, sms=SMS):
    """allreduce_fusion_kernel_launcher grid on sm90 (TensorRT-LLM@v1.3.0rc20 and v1.2.0rc5 identical on
    sm90: cpp/tensorrt_llm/kernels/communicationKernels/allReduceFusionKernels.cu:627-700): cluster_num =
    tokens (oneshot) or ceil(tokens/n) (twoshot); threads_per_token = hidden/8; cluster 8 halved until it
    divides, block = tpt/cluster doubled (cluster halved) while < 128 or cluster_num*cluster > SMs;
    grid = (min(SMs, cluster_num*cluster)//cluster)*cluster."""
    cn = tok if oneshot else -(-tok // n)
    tpt = hid // 8
    cs = 8
    while tpt % cs and cs > 1:
        cs //= 2
    tpb = tpt // cs
    while tpb < 128 and cs >= 2:
        tpb, cs = tpb * 2, cs // 2
    while cn * cs > sms and cs > 1 and tpb <= 512:
        tpb, cs = tpb * 2, cs // 2
    return max(1, (min(sms, cn * cs) // cs) * cs), tpb


# NCCL symmetric-memory kernels (ncclSymkPickKernel), NCCL 2.30.7 (the NCCL of torch 2.13.0+cu130, the
# vLLM 0.31.0 image; audit nccl/2.30.7 entry). Reproduces sym_kernels.cc queryModel_lsa + the pick loop:
# sm90 (cudaArch < 1000) baseLat LL 4.5 / else 7.8 us; smBw 65 GiB/s (AR); peakBw 480 GiB/s for
# RSxLDMC_AGxSTMC else 320; busBytes LL n*S*9 (LL_BusFactor), RSxLD 2S(n-1)/n, RSxLDMC S/n+S with
# busMultiplier n and nMaxBlocks divUp(16, n); nMaxBlocks 64 (ncclSymkMaxBlocks, sym_kernels.h:25);
# least blocks within 2.5% of the max-block time; pick argmin time*(1+0.025*blocks). TMA kernels need
# compCap >= 100 (ncclSymkMask), multicast (LLMC/LDMC) needs NVLS and n > 2 (ncclSymkInitOnce
# hasLsaMultimem; NCCL_NVLS_ENABLE=1 in the collection env). Both windows registered
# (symm_input/symm_output from nccl_symm_mem_context) -> ncclSymSendRegRecvReg: no legacy fallback
# (scheduler/symmetric_sched.cc:158-160).
NCCL_SYMK_CITE = ("NVIDIA/nccl@v2.30.7-1:src/sym_kernels.cc:151-165,337-421,539-640;src/include/sym_kernels.h:25-27;"
                  "src/scheduler/symmetric_sched.cc:86-160")


def _softmin(x, c, s):
    return c - s * math.log1p((math.exp(c / s) - 1) * math.exp(-x / s))


def _softplus(x, s):
    z = x / s
    return x if z >= 100 else s * math.log1p(math.exp(z))


def symk_pick(n, S, multicast=True):
    """-> (kernel, nBlocks, busMultiplier) per NCCL 2.30.7 ncclSymkPickKernel on sm90."""
    gbps = (1 << 30) / 1e6
    ks = ["AGxLL_R", "RSxLD_AGxST"] + (["AGxLLMC_R", "RSxLDMC_AGxSTMC"] if multicast and n > 2 else [])
    best = None
    for k in ks:
        mul, nmax = 1.0, 64
        if k == "AGxLL_R":
            bus = n * S * 9
        elif k == "AGxLLMC_R":
            bus, mul = n * S * 9, 1.1
        elif k == "RSxLD_AGxST":
            bus = 2 * S * (n - 1) / n
        else:
            bus, mul, nmax = S / n + S, float(n), -(-16 // n)
        lat = 4.5 if "LL" in k else 7.8
        peak = (480 if k == "RSxLDMC_AGxSTMC" else 320) * gbps
        f = lambda nb: lat + _softplus(bus / _softmin(nb * 65 * gbps * mul, peak, 65 * gbps) - 1, 1)
        t, nb = f(nmax), nmax
        for bn in range(1, nmax):
            if f(bn) <= 1.025 * t:
                t, nb = f(bn), bn
                break
        score = t * (1 + 0.025 * nb)
        if best is None or score < best[0]:
            best = (score, k, nb, mul)
    return best[1], best[2], best[3]


def vllm31_nccl_symm(b, row, n, S, graph, cite, alt=0):
    """vllm@v0.31.0 all_reduce_symmetric_with_copy (pynccl.py:73-79): empty_like x2 inside the symm-mem
    pool (no launch), symm_input.copy_(input) (contiguous same-dtype -> cudaMemcpyAsync, pytorch@v2.13.0
    aten/src/ATen/native/cuda/Copy.cu memcpy_eligible), then ncclAllReduce on the registered windows ->
    one symmetric kernel (symk_pick); output returned as is (no copy out). comm_sms = blocks x NCCL's
    busMultiplier (sym_kernels.cc:162-165: a multimem block moves busMultiplier x a unicast block)."""
    copy_launch(b, row, S, graph, "symm_copy_in", cite, guessed=0, alt=alt)
    k, nb, mul = symk_pick(n, S)
    _ar_kernel(b, row, n, S, graph, k, nb, "nccl_symk_" + k, cite + ";" + NCCL_SYMK_CITE, 1,
               comm_sms=nb * mul)
    if alt:
        b.rows[-1]["alt"] = alt


# SGLang CustomAllReduceV2 sm90 configs at v0.5.20 (graph context): (1shot push <=, 1shot pull <=,
# 2shot pull <=, multicast Range) ; push grid = num_sm, pull grid 64, mc grid 128//n (n >= 4), 512 threads
# (sglang@v0.5.20:python/sglang/srt/distributed/device_communicators/configs/custom_all_reduce_v2.py:233-279).
# Every threshold clipped to the 16 MiB workspace (SGLANG_CUSTOM_ALL_REDUCE_V2_MAX_SIZE_KB, environ.py:1287;
# custom_all_reduce_v2.py:145-189 + configs Heuristic.clip :64-70).
SGL20_GRAPH = {2: (16 * _MB, 128 * _MB, 128 * _MB, None), 4: (384 * _KB, 384 * _KB, 128 * _MB, None),
               8: (128 * _KB, 128 * _KB, 32 * _MB, (512 * _KB, 128 * _MB))}
SGL20_MAX = 16 * _MB


def sgl20_pick(n, S):
    """custom_all_reduce_v2.py:335-347 (_pick_config) in graph context after the 16 MiB clip; None = NCCL."""
    push, pull, two, mc = SGL20_GRAPH[n]
    push, pull, two = min(push, SGL20_MAX), min(pull, SGL20_MAX), min(two, SGL20_MAX)
    if S <= push:
        return "1shot_push"
    if S <= pull:
        return "1shot_pull"
    if mc is not None and min(mc[0], SGL20_MAX) <= S <= min(mc[1], SGL20_MAX):
        return "2shot_mc"
    if S <= two:
        return "2shot_pull"
    return None


# TRT-LLM 1.2.0rc5 AUTO: selectImplementation -> NCCL if bytes > getMaxRequiredWorkspaceSize (16e6 for
# n <= 2, 8e6 otherwise), else selectStrategyLookUpTable[SM90][tp][fusion NONE][hidden][log2 tokens]
# (TensorRT-LLM@v1.2.0rc5:cpp/tensorrt_llm/thop/allreduceOp.cpp:927-987;
# cpp/tensorrt_llm/common/customAllReduceUtils.h:34-44,125-160 lookup, :162-210 SM90 table, Fusion=NONE rows).
TRT_TABLE_RC5 = {
    2: [[4, 4, 4, 4, 4, 5, 5, 5, 5, 5, 4, 4, 0, 0, 0], [4, 4, 4, 4, 4, 4, 5, 4, 4, 4, 4, 4, 4, 0, 0],
        [4, 4, 5, 4, 4, 5, 5, 5, 4, 5, 4, 4, 4, 0, 0], [4, 4, 4, 4, 5, 4, 5, 4, 4, 4, 4, 4, 0, 0, 0],
        [4, 4, 4, 4, 4, 5, 5, 5, 5, 4, 4, 5, 0, 0, 0], [4, 5, 4, 5, 4, 4, 4, 4, 4, 4, 4, 0, 0, 0, 0],
        [4, 4, 5, 5, 4, 4, 4, 4, 4, 4, 0, 0, 0, 0, 0]],
    4: [[4, 4, 4, 4, 5, 4, 4, 5, 4, 5, 4, 4, 0, 0, 0], [4, 4, 4, 4, 4, 5, 5, 5, 5, 5, 4, 0, 0, 0, 0],
        [4, 4, 4, 4, 5, 4, 5, 5, 5, 4, 4, 5, 0, 0, 0], [4, 4, 4, 4, 4, 5, 5, 4, 5, 4, 5, 5, 0, 0, 0],
        [4, 4, 4, 4, 4, 4, 4, 5, 4, 5, 5, 0, 0, 0, 0], [4, 4, 4, 5, 5, 5, 5, 4, 5, 5, 0, 0, 0, 0, 0],
        [4, 4, 4, 4, 4, 5, 4, 5, 5, 0, 0, 0, 0, 0, 0]],
    8: [[4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 0, 0, 0, 0], [4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 5, 5, 0, 0, 0],
        [4, 4, 4, 4, 4, 4, 4, 4, 4, 5, 5, 5, 5, 0, 0], [4, 4, 4, 4, 4, 4, 4, 4, 4, 5, 5, 5, 0, 0, 0],
        [4, 4, 4, 4, 4, 4, 4, 5, 5, 5, 5, 0, 0, 0, 0], [4, 4, 4, 4, 4, 4, 5, 5, 5, 5, 0, 0, 0, 0, 0],
        [4, 4, 4, 4, 4, 5, 5, 5, 5, 0, 0, 0, 0, 0, 0]],
}
TRT_CITE_RC5 = (f"{T}@v1.2.0rc5:cpp/tensorrt_llm/thop/allreduceOp.cpp:927-987;"
                "cpp/tensorrt_llm/common/customAllReduceUtils.h:34-44,125-210;"
                f"{AIC}@13669a172:collector/collect_all_reduce.py(benchmark_trtllm_allreduce)")


def copy_launch(b, row, S, graph, name, cite, guessed=1, grid=None, alt=0):
    """Device-to-device copy / clone / elementwise copy of S bytes (read S, write S).
    torch elementwise: 128 threads x 4 elems -> grid ceil(numel/512), occ 16
    (pytorch: aten/src/ATen/native/cuda/CUDALoops.cuh num_threads()=128, thread_work_size 4)."""
    numel = max(S / 2, 1)
    g = grid if grid is not None else max(1, math.ceil(numel / 512))
    b.add(row, name=name, grid=g, occ=16, hbm_bytes=2 * S, graph=graph, guessed=guessed, cite=cite, alt=alt)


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
            if vt >= (0, 31) and not eager:
                # Round 2 (audit FIX vllm/0.31.0): CudaCommunicator.all_reduce order at v0.31.0
                # (cuda_communicator.py:335-404): FlashInfer AR if its workspace came up and S fits
                # -> else NCCL symmetric memory when should_nccl_symm_mem_allreduce (the collection ran
                # VLLM_USE_NCCL_SYMM_MEM=1; all_reduce_utils.py:109-156: n >= 4 and S <= 16 KiB or
                # S >= 512 KiB (n=4) / 128 KiB (n=8)) -> custom AR -> torch symm-mem -> pynccl.
                # Whether the FI workspace initialised is not recorded (collector warms eagerly, failure
                # memoised): FI is alt 1 (guessed), the non-FI chain alt 0.
                cite = base + "vllm/distributed/device_communicators/cuda_communicator.py:335-404;" \
                    "all_reduce_utils.py:31-37,48-60,86-156;" + AISIM_AR + ":531-785"
                lo, hi = {4: (16 * _KB, 512 * _KB), 8: (16 * _KB, 128 * _KB)}.get(n, (None, None))
                if lo is not None and (S <= lo or S >= hi):
                    vllm31_nccl_symm(b, i, n, S, g, cite + ";" + base + "vllm/distributed/device_communicators/"
                                     "pynccl.py:73-79")
                elif S < ca_max:
                    ca_vllm_kernel(b, i, n, S, g, cite=cite + ";csrc/custom_all_reduce.cuh(allreduce)")
                elif S < symm_max:
                    cs = cite + ";vllm/distributed/device_communicators/symm_mem.py(all_reduce)"
                    copy_launch(b, i, S, g, "symm_copy_in", cs)
                    _ar_kernel(b, i, n, S, g, "2shot_mc" if n in (4, 6, 8) else "2shot", SMS,
                               "symm_" + ("multimem" if n in (4, 6, 8) else "two_shot") + "_all_reduce", cs, 1)
                    copy_launch(b, i, S, g, "symm_copy_out", cs)
                else:
                    nccl_launch(b, i, "all_reduce", n, S, g, cite_extra=";" + cite + ";pynccl.py(all_reduce)",
                                ver="2.30.7-1")
                if S <= fi_max:
                    # FlashInfer MNNVL all-reduce (VLLM_ALLREDUCE_USE_FLASHINFER default 1, envs.py:1915-1917;
                    # backend auto -> mnnvl, flashinfer_all_reduce.py:143-170; sm90 max size from
                    # PassConfig.default_fi_allreduce_fusion_max_size_mb, :390-412); one-shot iff S*n <= 1 MiB
                    # (flashinfer@v0.7.0.post1:flashinfer/comm/trtllm_mnnvl_ar.py:44-51). No staging copy.
                    one = S * n <= 64 * 1024 * 8 * 2
                    cf = base + "vllm/distributed/device_communicators/flashinfer_all_reduce.py:390-462;" + \
                        FI + "@v0.7.0.post1:flashinfer/comm/trtllm_mnnvl_ar.py:44-51"
                    b.add(i, alt=1, name="fi_mnnvl_" + ("oneshot" if one else "twoshot"), grid=SMS, occ=1,
                          hbm_bytes=(3 * n + 2) * S if one else 3 * S, graph=g,
                          nvls_bytes=(n - 1) * S if one else 2 * (n - 1) / n * S, link_steps=1 if one else 2,
                          link_gpus=n, comm_sms=SMS, guessed=1, cite=cf)
            elif vt >= (0, 31) and S <= fi_max:
                # eager rows: audit EXCLUDE (host-bound loop); breadth structure kept for reference
                one = S * n <= 64 * 1024 * 8 * 2
                cite = base + "vllm/distributed/device_communicators/cuda_communicator.py:335-369;" + \
                    FI + "@v0.7.0.post1:flashinfer/comm/trtllm_mnnvl_ar.py:44-51"
                if eager:
                    copy_launch(b, i, S, 0, "fi_copy_in", cite)
                b.add(i, name="fi_mnnvl_" + ("oneshot" if one else "twoshot"), grid=SMS, occ=1,
                      hbm_bytes=(3 * n + 2) * S if one else 3 * S, graph=g,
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
                    b.add(i, name="symm_multimem_all_reduce", grid=SMS, occ=1, hbm_bytes=0.0,
                          graph=g, nvls_bytes=(n + 1) / n * S, link_steps=CA_STEPS["sync_2shot"], link_gpus=n, comm_sms=SMS, guessed=1, cite=cite)
                else:
                    b.add(i, name="symm_two_shot_all_reduce", grid=SMS, occ=1, hbm_bytes=3 * S,
                          graph=g, link_bytes=2 * (n - 1) / n * S, link_steps=CA_STEPS["sync_2shot"], link_gpus=n, comm_sms=SMS, guessed=1, cite=cite)
                copy_launch(b, i, S, g, "symm_copy_out", cite)
            else:
                nccl_launch(b, i, "all_reduce", n, S, g, cite_extra=";" + base + "cuda_communicator.py(pynccl)")
        elif ks.startswith("SGLang"):
            ver = coll.split("/")[1]
            vt = tuple(int(x) for x in ver.split(".")[:3] if x.isdigit())
            base = f"{G}@v{ver}:python/sglang/srt/distributed/device_communicators/"
            if eager:
                copy_launch(b, i, S, 0, "clone", COL + "/network/collect_all_reduce.py:968-1020")
            if vt >= (0, 5, 20) and not eager:
                # Round 2 (audit FIX sglang/0.5.20): CustomAllReduceV2 rewritten. Graph capture runs inside
                # graph_capture() -> ca_comm.capture() (parallel_state.py:593-615), so _pick_config uses the
                # graph heuristic (custom_all_reduce_v2.py:320-347). Kernel launch per algo
                # (python/sglang/kernels/jit/csrc/distributed/custom_all_reduce.cuh:300-412):
                #   1shot_push: one kernel, grid num_push_blocks = num_sm, writes a fresh output;
                #   1shot_pull / 2shot_pull with use_graph: reduce over registered inputs, no staging copy
                #     (2shot in place), grid num_pull_blocks = 64;
                #   multicast 2shot (use_graph False): copy-in (PDL memcpy kernel 128 thr x 16 B when
                #     S <= 8 MB, else cudaMemcpyAsync), MC kernel grid 128//n x 512 threads, copy-out.
                # Above every threshold: in-place pynccl (_all_reduce_in_place, parallel_state.py:1023-1035).
                algo = sgl20_pick(n, S)
                cite = base + "configs/custom_all_reduce_v2.py:233-279;custom_all_reduce_v2.py:145-189,320-347;" \
                    "python/sglang/kernels/jit/csrc/distributed/custom_all_reduce.cuh:300-412;" + AISIM_AR + ":787-1000"
                if algo is None:
                    nccl_launch(b, i, "all_reduce", n, S, g, ver="2.30.7-1",
                                cite_extra=";" + base + "../parallel_state.py:1023-1035")
                elif algo == "2shot_mc":
                    cg = max(1, math.ceil(S / 16 / 128)) if S <= 8 * _MB else None
                    copy_launch(b, i, S, g, "ca2_copy_in", cite, guessed=0, grid=cg)
                    _ar_kernel(b, i, n, S, g, "2shot_mc", 128 // n, "sgl_ca2_2shot_mc", cite, 1)
                    copy_launch(b, i, S, g, "ca2_copy_out", cite, guessed=0, grid=cg)
                else:
                    grid = SMS if algo == "1shot_push" else 64
                    _ar_kernel(b, i, n, S, g, algo, grid, "sgl_ca2_" + algo, cite + ";" + SGL_PDL_CITE, 0,
                               **SGL_PDL[algo])
            elif vt >= (0, 5, 14):
                # CustomAllReduceV2 default (environ.py:624 SGLANG_OPT_USE_CUSTOM_ALL_REDUCE_V2=True);
                # H200 thresholds custom_all_reduce_v2.py:211-219; max = 16 MB pull (:55-62)
                push = {2: 2 << 20, 4: 384 << 10, 8: 160 << 10}[n]
                pull = {2: 1 << 60, 4: 256 << 10, 8: 160 << 10}[n]
                cite = base + "custom_all_reduce_v2.py:140-175,200-220"
                if S <= max(16 << 20, push):
                    if eager:
                        copy_launch(b, i, S, 0, "ca2_copy_to_buffer", cite, grid=SMS)
                    # Round 3: same JIT kernels as 0.5.20 (sglang@v0.5.14:python/sglang/jit_kernel/csrc/distributed/
                    # custom_all_reduce_{push,pull}.cuh): push grid = m_max_num_cta_push, pull grid 64 (read at
                    # 0.5.20, guessed here); algorithm from _determine_algo (custom_all_reduce_v2.py:162-173)
                    algo = "1shot_push" if S <= push else ("1shot_pull" if S <= pull else "2shot_pull")
                    _ar_kernel(b, i, n, S, g, algo, SMS if algo == "1shot_push" else 64, "sgl_ca2_" + algo,
                               cite + ";" + base + "custom_all_reduce_v2.py:162-173;" + SGL_PDL_CITE, 1,
                               **SGL_PDL[algo])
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
            rc5 = coll in ("trtllm/1.2.0rc5", "sglang/0.5.6.post2")
            ws = (16e6 if n <= 2 else 8e6) if rc5 else 67108864
            if S <= ws:
                hi = int(math.log2(hid)) - 7
                ti = int(math.log2(tok))
                tab = (TRT_TABLE_RC5 if rc5 else TRT_TABLE)[n]
                if 0 <= hi < len(tab) and 0 <= ti < len(tab[hi]):
                    strat = tab[hi][ti]
            tcite = TRT_CITE_RC5 if rc5 else TRT_CITE
            if coll == "trtllm/1.3.0rc10":
                # audit UNVERIFIABLE: TLLM_DISABLE_ALLREDUCE_AUTOTUNE unset -> tunable_allreduce tactic not
                # recorded (TensorRT-LLM@v1.3.0rc10:tensorrt_llm/_torch/distributed/ops.py:834-850); rc20 table
                # kept as the best guess, every row guessed=1.
                tcite += f";{T}@v1.3.0rc10:tensorrt_llm/_torch/distributed/ops.py:834-850(UNVERIFIABLE)"
            if strat == 0:
                nccl_launch(b, i, "all_reduce", n, S, 1, cite_extra=";" + tcite)
            else:
                # TWOSHOT needs tokens >= tp, else ONESHOT (allreduceOp.cpp@v1.3.0rc20:1417-1422, @v1.2.0rc5:963-966)
                one = strat == 4 or tok < n
                # Round 3: runFusionAllReduce -> ar_fusion::allreduce_fusion_op (allreduceOp.cpp:299-301,647-824):
                # ONESHOT = allreduce_fusion_kernel_oneshot_lamport (push to every peer's Lamport buffer, local
                # -0 poll, clear of the previous epoch's buffer), TWOSHOT = allreduce_fusion_kernel_twoshot_sync
                # (copy-in, barrier, RS loads, AG stores, barrier); grid from the cluster launcher (trt_ar_grid).
                grid, _ = trt_ar_grid(tok, hid, one, n)
                kc = tcite + f";{T}@v1.3.0rc20:cpp/tensorrt_llm/kernels/communicationKernels/" \
                    "allReduceFusionKernels.cu:447-590,627-700"
                _ar_kernel(b, i, n, S, 1, "lamport_1shot" if one else "2shot_sync", grid,
                           "trtllm_ar_" + ("oneshot" if one else "twoshot"), kc + ";" + TRT_PDL_CITE,
                           int(coll not in ("trtllm/1.3.0rc20", "trtllm/1.2.0rc5")), pdl=1.0, pdl_tail=0.0)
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
                        ver=NCCL_TAG.get(r.collection, "2.26.2-1"), capture=False)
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


def deepep_ht(b, row, phase, Tk, H, k, E, R, sms, nodes, graph, dtype_bytes, cite, guessed, grouped=False,
              chunks=None, alt=0):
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
    nvl_chunk, rdma_chunk = chunks if chunks is not None else DEEPEP_CHUNK.get(R, DEEPEP_CHUNK[64])[ci]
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
    b.add(row, alt=alt, name=f"deepep_ht_{phase}" + ("_internode" if nodes > 1 else ""), grid=sms, occ=1,
          hbm_bytes=hbm, dep=2, graph=graph, link_bytes=nvl, link_steps=steps, link_gpus=R,
          net_bytes=net, net_steps=nsteps, comm_sms=sms, guessed=guessed, cite=cite)


# Round 3 (c): one eager cached-handle call (DeepEP@v1.2.1 9af0e0d csrc/deep_ep.cpp intranode_dispatch /
# intranode_combine) is ONE Python op that issues two launches from C++ (cached_notify_*, then the kernel):
# the notify launch carries py_ops = 0. Its other host work (7 / 2 torch::empty, 2 stream_wait) is C++ ATen
# allocation on the caching allocator, not a Python op, so it is not priced at t_pyop (no coefficient for it).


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


def _cached_notify(b, row, phase, Tk, H, k, E, R, sms, graph, cite, alt):
    """Cached-handle notify launched before each timed intranode kernel (deep_ep.cpp:405-418 dispatch,
    :585-590 combine @v1.2.1).
    cached_notify_dispatch: grid 1 x 128 threads; barrier_block before and after copying the R x R rank
      prefix matrix and zeroing channels*R*4 ints (intranode.cu:130-161) -> 2 cross-rank signal round trips.
    cached_notify_combine: grid 1 + channels; block 0 = barrier, memset channels*R*2 ints, barrier; block
      c+1 walks its channel's received tokens backwards 32 at a time, each step a 32-long __shfl_sync
      chain (intranode.cu:509-575) -> u_chain = tokens per channel, u_gdep = ceil(tokens/32)."""
    ch = max(sms // 2, 1)
    if phase == "dispatch":
        b.add(row, alt=alt, name="deepep_cached_notify_dispatch", grid=1, occ=1, hbm_bytes=4 * (R * R + ch * R * 4),
              graph=graph, link_steps=2, link_gpus=R, comm_sms=1, guessed=0, py_ops=0.0,
              cite=cite + ";" + DE + ":csrc/kernels/intranode.cu:130-161")
    else:
        recv = Tk * _distinct_ranks(E, R, k)
        tpc = recv / ch
        b.add(row, alt=alt, name="deepep_cached_notify_combine", grid=1 + ch, occ=1,
              hbm_bytes=4 * ch * R * 2 + 4 * recv * R * 2, u_chain=tpc, u_gdep=math.ceil(tpc / 32),
              graph=graph, link_steps=2, link_gpus=R, comm_sms=1, guessed=0, py_ops=0.0,
              cite=cite + ";" + DE + ":csrc/kernels/intranode.cu:509-575")


# Chunk sizes the collectors sweep; the recorded value is the best over them (an autotune min -> alts).
#   intranode (sglang 0.5.12, AIC@0c746cba2 collector/wideep/sglang/deepep/test_intranode.py:309-319,377-396):
#     dispatch nvl_chunk 4..32 step 2, combine 1..16
#   internode (sglang 0.5.6.post2, AIC@85bee563e collector/deep_collector/test_internode.py:262-266,315-317):
#     dispatch nvl 4..44 step 4 x rdma 4..32 step 4; combine nvl 1..7 x rdma (12 if 2 nodes else 8)..32 step 4
def _chunk_grid(phase, nodes):
    if nodes == 1:
        return [(c, 0) for c in (range(4, 33, 2) if phase == "dispatch" else range(1, 17))]
    if phase == "dispatch":
        return [(nv, rd) for nv in range(4, 45, 4) for rd in range(4, 33, 4)]
    return [(nv, rd) for nv in range(1, 8) for rd in range(12 if nodes == 2 else 8, 33, 4)]


def lower_deepep_normal(df):
    """SGLang wideep DeepEP normal (high-throughput), per collection (Round 2, audit FIX):
    sglang/0.5.12 (intranode, 8 GPUs): AIC@0c746cba2 collector/wideep/sglang/collect_deepep_normal.py:470-510 ->
      deepep/test_intranode.py:286-410 -> utils.bench (utils.py:101-126): CUDA events around each eager call,
      back to back -> graph=0. Each timed buffer.dispatch/combine with a cached handle launches
      cached_notify_* then the kernel (deep_ep.cpp:417,506 / :596,619 @v1.2.1; DeepEP 9af0e0d = v1.2.1 per
      sglang@v0.5.12:docker/Dockerfile:11). Dispatch payload FP8 (x_e4m3 first; the metric keeps the first).
    sglang/0.5.6.post2 (internode, 2-8 nodes): AIC@85bee563e collector/deep_collector/test_internode.py
      bench_kineto(('dispatch','notify')) -> kernel time of the dispatch/combine kernel only (graph=1, notify
      excluded); DeepEP unpinned (Dockerfile.deepep clones main) -> guessed=1.
    Both record the best over the swept chunk sizes: one alt per chunk setting (_chunk_grid)."""
    b = _B()
    for i, r in df.iterrows():
        nodes = int(r.node_num)
        R = 8 * nodes
        intra = nodes == 1
        if intra:
            cite = DE + ":csrc/kernels/intranode.cu:480-504;csrc/deep_ep.cpp:405-425,585-625;" + \
                AIC + "@0c746cba2:collector/wideep/sglang/deepep/test_intranode.py:286-410,utils.py:101-126"
            graph, guessed = 0, 1
        else:
            cite = "deepseek-ai/DeepEP@main(unpinned):csrc/kernels/internode.cu;" + \
                AIC + "@85bee563e:collector/deep_collector/test_internode.py:240-330"
            graph, guessed = 1, 1
        Tk, H, k, E, sms = int(r.num_token), int(r.hidden_size), int(r.num_topk), int(r.num_experts), int(r.sms)
        for a, ck in enumerate(_chunk_grid(r.phase, nodes)):
            if intra:
                _cached_notify(b, i, r.phase, Tk, H, k, E, R, sms, graph, cite, a)
            deepep_ht(b, i, r.phase, Tk, H, k, E, R, sms, nodes, graph, 1 if r.phase == "dispatch" else 2,
                      cite, guessed, chunks=ck, alt=a)
    return b.frame()


DE_LL = "deepseek-ai/DeepEP@v1.2.1:csrc/kernels/internode_ll.cu"


def deepep_ll_gdep(phase, Tk, H, k, E, fp8):
    """Dependent global-memory round trips on one CTA's critical path of a fused SEND|RECV DeepEP LL
    launch (v1.2.1). Launch: num_wg = ceil(E/132) warp groups of wpg = 32/num_wg warps, grid = ceil(E/num_wg)
    (internode_ll.cu:349-357; combine :930-938 with grid >= ceil(T/ceil(T/132))).
    DISPATCH send (:93-176): each CTA walks tokens token_idx = sm_id, += num_sms serially (bar.sync per token):
      read + FP8 cast of the row (1), atomicAdd for the destination slot the copy needs (1), then the warp copy
      of the message (UNROLLED_WARP_COPY 8 int4/lane: ceil(msg/16/256) dependent ld->st rounds).
    grid sync between phases (cg::this_grid().sync(), :253): arrive + poll = 2.
    DISPATCH recv (:255-334): per (local expert, source rank) warp group, sub-warp i copies tokens i, i+wpg..:
      per token the src-info load (1) + UNROLLED_WARP_COPY(7) of the row (ceil(H*b/16/224)) + scales (fp8: 1).
      Tokens per group under uniform routing: T*k/E.
    COMBINE send (:663-751): per (expert, destination) group, per token src-info load (1), first TMA load (1),
      tma_store_wait (1); then the clean-flag poll (1). grid sync (:781) 2. COMBINE recv (:783-916): 2 decode
      groups per CTA (kMaxNumGroups, :784) reduce tokens sm_id + num_sms*g serially: k TMA loads through a
      3-stage ring (ceil(k/3)) + the output store wait (1)."""
    nwg = math.ceil(E / SMS)
    wpg = max(32 // nwg, 1)
    grid = math.ceil(E / nwg)
    per_grp = Tk * k / E
    if phase == "dispatch":
        msg = (H + H / 128 * 4 + 16) if fp8 else (2 * H + 16)
        send = math.ceil(Tk / grid) * (2 + math.ceil(msg / 16 / 256))
        recv = math.ceil(per_grp / wpg) * (1 + math.ceil(H * (1 if fp8 else 2) / 16 / 224) + (1 if fp8 else 0))
        # Round 3 (d), the count-send / receive hand-off (:176-233, :276-290): the send warp's
        # atomic_add_release on the finish counter (1), the responsible warp's ld_acquire poll of it (1),
        # the counting warp's topk read + release add that the poll also needs (1); receive: the returning
        # atomicAdd on packed_recv_count before the copy (1).
        send += 3
        recv += 1
    else:
        grid = max(grid, math.ceil(Tk / max(math.ceil(Tk / SMS), 1)))
        send = math.ceil(per_grp / wpg) * 3 + 1
        recv = math.ceil(Tk / (grid * 2)) * (math.ceil(k / 3) + 1)
        # Round 3 (d): SM 0 clears the next buffer then releases atomic_clean_flag (:604-613), which every
        # sender polls before its flag store (:742): + 1 on the path.
        send += 1
    return grid, send + 2 + recv


def lower_deepep_ll(df):
    """SGLang wideep DeepEP LL: test_low_latency.py bench_kineto with return_recv_hook=False (AIC@0c746cba2
    collector/wideep/sglang/deepep/test_low_latency.py:232-300; 0.5.6.post2: AIC@85bee563e
    collector/deep_collector/test_low_latency.py:219-240) -> kernel time of one fused SEND|RECV launch per
    phase, graph=1. FP8 dispatch (use_fp8=True, :240), bf16 combine. Per-message structure as u_gdep
    (deepep_ll_gdep, Round 2). sglang/0.5.6.post2: DeepEP commit unknown (audit UNVERIFIABLE) -> guessed=1."""
    b = _B()
    for i, r in df.iterrows():
        nodes = int(r.node_num)
        old = r.collection == "sglang/0.5.6.post2"
        col = (AIC + "@85bee563e:collector/deep_collector/test_low_latency.py:219-240") if old else \
            (AIC + "@0c746cba2:collector/wideep/sglang/deepep/test_low_latency.py:232-300")
        cite = DE_LL + ":93-176,253-393,554-938;" + col
        Tk, H, k, E = int(r.num_token), int(r.hidden_size), int(r.num_topk), int(r.num_experts)
        R = 8 * nodes
        ph = r.phase
        fp8 = ph == "dispatch"
        msg = (H + H / 128 * 4 + 16) if ph == "dispatch" else 2 * H
        sel = Tk * k
        gpn = R // nodes
        grid, gd = deepep_ll_gdep(ph, Tk, H, k, E, fp8)
        # link_steps: data puts land, then the count/flag store with st_release_sys (:233 / :748): the .sys
        # release waits for the acks of this GPU's earlier NVLink puts (+1) before the store's one-way
        # traversal, then the receiver's poll observes it -> 3 (Round 3 (d); was 2)
        b.add(i, name=f"deepep_ll_{ph}", grid=grid, occ=1, hbm_bytes=Tk * H * 2 + sel * msg, u_gdep=gd,
              graph=1, link_bytes=sel * (gpn - 1) / R * msg, link_steps=3, net_bytes=sel * (R - gpn) / R * msg,
              net_steps=2 if nodes > 1 else 0, link_gpus=R, comm_sms=grid, guessed=int(old or nodes > 1), cite=cite)
    return b.frame()


# ============================================================================ quantize
_CUBIN = None


def cubin_occ(family, pkg, threads, stat="median"):
    """CTAs/SM from the shipped binary's register count (lowering/cubin_facts.yaml kernels.<family>.<pkg>,
    following same_as) through lowering/occupancy.py (smem 0: these kernels use none or ~1 KB static)."""
    global _CUBIN
    import yaml
    lw = os.path.join(os.path.dirname(HERE), "lowering")
    if _CUBIN is None:
        _CUBIN = yaml.safe_load(open(os.path.join(lw, "cubin_facts.yaml")))["kernels"]
    e = _CUBIN[family][pkg]
    while "same_as" in e:
        e = _CUBIN[family][e["same_as"]]
    sys.path.insert(0, lw)
    import occupancy
    return int(occupancy.max_active_blocks_per_sm(threads, int(e["regs"][stat]))["blocks"])


def _rowkernel(b, row, name, M, K, rd, wr, l2_extra=0.0, ucc=0.0, cite="", guessed=0, threads=256, extra_w=0.0):
    """grid = M rows (one CTA per token), `threads` threads -> occ = 2048/threads (no smem limit)."""
    b.add(row, name=name, grid=M, occ=min(32, 2048 // threads), u_cc=ucc,
          hbm_bytes=M * K * (rd + wr) + extra_w, l2_bytes=M * K * (rd + wr) + l2_extra + extra_w,
          graph=1, guessed=guessed, cite=cite)


SCALE_COL = {"vllm/0.24.0": AIC + "@d5bad971c:collector/vllm/collect_computescale.py",
             "vllm/0.30.0": "aisimulate@ee219cc60:python/aisimulate/collector/vllm/collect_computescale.py",
             "trtllm/1.3.0rc20": AIC + "@dec5f4cd2:collector/trtllm/collect_computescale.py",
             "trtllm/1.3.0rc29": "aisimulate@3c6b058f2:python/aisimulate/collector/trtllm/collect_computescale.py",
             "sglang/0.5.14": AIC + "@e23be5a79:collector/sglang/collect_computescale.py:22-25",
             "sglang/0.5.21": "aisimulate@5c0f54a55:python/aisimulate/collector/sglang/collect_computescale.py"}
# installed torch per SGLang collection (sglang@v<ver>:python/pyproject.toml pins)
SGL_TORCH = {"sglang/0.5.14": "v2.11.0", "sglang/0.5.21": "v2.13.0"}


def lower_scale_matrix(df):
    """Static per-tensor FP8 quant (the 'scale_matrix' half of the collector's dynamic-static split).
    CUDA graph of 5 calls / 5, warm (benchmark_with_power, collector/helper.py). Cites per collection
    (Round 2, audit FIX: collector and engine at the producing commit / installed version)."""
    b = _B()
    for i, r in df.iterrows():
        M, K = int(r.m), int(r.k)
        fw, coll = r.fw, r.collection
        col = SCALE_COL.get(coll, COL + "/" + fw + "/collect_computescale.py")
        if fw == "vllm":
            # static_scaled_fp8_quant: grid(num_tokens), block 256; kernel identical v0.24.0 / v0.30.0
            ver = coll.split("/")[1]
            _rowkernel(b, i, "vllm_static_fp8_quant", M, K, 2, 1, ucc=K / 256 * 2,
                       cite=f"{V}@v{ver}:csrc/libtorch_stable/quantization/w8a8/fp8/common.cu:305-330;" + col +
                       ";lowering/cubin_facts.yaml:vllm_scaled_fp8_quant(24-32 regs)")
            b.rows[-1]["occ"] = cubin_occ("vllm_scaled_fp8_quant", "vllm-" + ver,
                                          256, "max")
        elif fw == "trtllm":
            # scaleMatrix vectorised PER_TENSOR: grid = min(ceil(numel/8/256), 65536), block 256 (static path
            # unchanged rc20 -> rc29)
            ver = coll.split("/")[1]
            numel = M * K
            grid = int(max(1, min(math.ceil(numel / 8 / 256), 65536)))
            per = numel / grid
            b.add(i, name="trtllm_scaleMatrix_vec", grid=grid, occ=8, u_cc=per / 256 * 2,
                  hbm_bytes=3 * numel, graph=1, pdl=1.0, pdl_tail=0.0,   # GDS at entry, trigger at exit
                  cite=f"{T}@v{ver}:cpp/tensorrt_llm/common/cudaFp8Utils.cu:34-45,149-170;" + col)
        else:
            # out.copy_((x / scale).clamp(fp8 min, max).to(fp8)) inside the CUDA graph (Round 2, from the
            # installed torch's TensorIterator dispatch, pytorch@<SGL_TORCH>:aten/src/ATen/native/cuda/CUDALoops.cuh):
            #  div: x bf16 [M,K] / scale fp32 [1] (dimensioned -> result fp32); scale broadcasts (stride 0) so the
            #    iterator is non-contiguous and needs dynamic casting -> gpu_kernel_impl cast branch,
            #    launch_legacy_kernel_manual_unroll<128, 4>: grid ceil(N/512); reads 2 B, writes 4 B.
            #  clamp (fp32 -> fp32, contiguous, no cast) -> launch_vectorized_kernel: 128 threads x
            #    elems_per_thread<io_size=8> = 8 -> grid ceil(N/1024).
            #  .to(fp8) (float -> e4m3, contiguous) -> vectorized, io_size 5 -> 8 elems/thread, grid ceil(N/1024).
            #  out.copy_ (same dtype, contiguous) -> cudaMemcpyAsync (Copy.cu memcpy_eligible).
            numel = M * K
            tv = SGL_TORCH.get(coll, "v2.11.0")
            pt = f"{PT}@{tv}:aten/src/ATen/native/cuda/"
            cite = col + ";" + pt + "CUDALoops.cuh(gpu_kernel_impl,launch_vectorized_kernel,elems_per_thread);" + \
                pt + "thread_constants.h:18-22"
            for nm, g, rd, wr, ept in (("div_bf16_by_fp32", math.ceil(numel / 512), 2, 4, 4),
                                       ("clamp_fp32", math.ceil(numel / 1024), 4, 4, 8),
                                       ("to_fp8", math.ceil(numel / 1024), 4, 1, 8)):
                b.add(i, name=nm, grid=max(1, g), occ=16, hbm_bytes=numel * (rd + wr), u_cc=2 * ept,
                      graph=1, guessed=0, cite=cite)
            b.add(i, name="copy_memcpy", grid=max(1, math.ceil(numel / 16384)), occ=16, hbm_bytes=2 * numel, graph=1,
                  guessed=1, cite=col + ";" + pt + "Copy.cu(memcpy_eligible)")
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
            b.add(i, name="vllm_dyn_per_token_extra", grid=M,
              occ=cubin_occ("vllm_dynamic_per_token_fp8_quant", "vllm-0.24.0", 256, "max"), u_cc=K / 256 * 2,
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
DG_SGL0319 = "sgl-project/DeepGEMM@ffe2b6b97420a9f8c58268ca55755168e6e2f360"   # sgl-kernel 0.3.19 bundle


def _dg_ffe2b6b9_config(M, N):
    """DeepGEMM sm90 normal fp8 GEMM (Kernel1D2D, bf16 out) config at the commit sgl-kernel 0.3.19 bundles
    (sglang@v0.5.6.post2:sgl-kernel/CMakeLists.txt:55-62): get_best_config
    (DG_SGL0319:csrc/jit_kernels/heuristics/common.hpp:152-288): block_m in {64,128,256}, block_n 16..256
    step 16 (sm90.hpp:14-21) legal iff (block_n <= 128 or in {144,160,192}) and (block_m <= 128 or
    block_n <= 128) (sm90.hpp:44-72); minimise waves, then maximise last-wave utilisation, then the
    tie-breaks of common.hpp:199-210; grid = ceil(blocks / waves) (should_minimize_num_sms, sm90.hpp:83-85);
    multicast 2 when M >= 512 and legal (common.hpp:223-235); 128 + (1 or 2) x 128 threads (sm90.hpp:102-105)."""
    best = None
    for bm in (64, 128, 256):
        for bn in range(16, 257, 16):
            if bn > 128 and bn not in (144, 160, 192):
                continue
            if not (bm <= 128 or bn <= 128):
                continue
            nb = -(-M // bm) * -(-N // bn)
            w = -(-nb // SMS)
            lu = nb % SMS or SMS
            if best is None or w < best[2]:
                ok = True
            elif w == best[2]:
                ok = lu > best[3]
                if lu == best[3]:
                    ok |= bm == best[0] and bn < best[1]
                    ok |= bn == best[1] and bm < best[0]
                    ok |= bm != best[0] and bn > best[1] and bn <= N and bm <= M
            else:
                ok = False
            if ok:
                best = (bm, bn, w, lu)
    bm, bn, w, _ = best
    nb = -(-M // bm) * -(-N // bn)
    # normal GEMM: divisibility not required, 132 % 2 == 0 -> legal on both sides (sm90.hpp:87-100)
    mc = 2 if M >= 512 else 1
    return bm, bn, nb, -(-nb // w), mc


def _deepgemm(b, row, M, Nn, K, graph, cite):
    """One DeepGEMM fp8 1D2D GEMM (persistent: grid = min-SM count, units = output tiles)."""
    bm, bn, tiles, grid, mc = _dg_ffe2b6b9_config(M, Nn)
    hbm = M * K + Nn * K + M * (K / 128) * 4 + (Nn / 128) * (K / 128) * 4 + 2 * M * Nn
    l2 = tiles * (bm * K + bn * K) / mc + 2 * M * Nn
    b.add(row, name="deepgemm_fp8_1d2d", grid=grid, occ=1, persistent=1, units=tiles,
          u_tc_fp8=2.0 * bm * bn * K, hbm_bytes=hbm, l2_bytes=max(l2, hbm), graph=graph, guessed=0,
          cite=cite + ";" + DG_SGL0319 + ":csrc/jit_kernels/heuristics/common.hpp:152-288,sm90.hpp:14-105")


def lower_mlp(df):
    """sglang 0.5.6.post2 'deepseek_v3' fp8_block shared-expert MLP (hidden 7168, intermediate 2048).
    Collector (Round 2, audit FIX): AIC@85bee563e collector/sglang/collect_wideep_mlp.py:156-240 builds
    DeepseekV2MLP(Fp8Config block [128,128], tp 1) and times it with collector/helper.py:162-280
    benchmark_with_power: CUDA-graph capture (raises on failure, :233-245), replay timing -> graph=1.
    Kernels (sglang@v0.5.6.post2 DeepseekV2MLP): per-token-group fp8 quant -> DeepGEMM fp8 gate_up
    (N = 2I) -> silu_and_mul -> quant -> DeepGEMM down; DeepGEMM is the sgl-kernel 0.3.19 bundle
    (ENABLE_JIT_DEEPGEMM on sm90, deep_gemm_wrapper/configurer.py:9-22). Quant / activation grids guessed."""
    b = _B()
    cite = f"{G}@v0.5.6.post2:python/sglang/srt/models/deepseek_v2.py(DeepseekV2MLP);" \
        f"{AIC}@85bee563e:collector/sglang/collect_wideep_mlp.py:156-240,collector/helper.py:162-280"
    for i, r in df.iterrows():
        M, H, I = int(r.num_token), int(r.hidden_size), int(r.intermediate_size)
        g = max(1, math.ceil(M * H / 128 / 16))
        # Round 3: sgl-kernel per_token_group_quant_8bit, 16 groups x 16 threads = 256 threads/CTA
        # (sglang@v0.5.6.post2:sgl-kernel/csrc/gemm/per_token_group_quant_8bit.cu:135-161); registers from the
        # nearest shipped binary (sglang-kernel 0.4.4, median 34 -> 6 CTAs/SM; 0.3.19 not extracted)
        occ_q = cubin_occ("sgl_per_token_group_quant", "sglang-kernel-0.4.4", 256)
        qc = cite + ";sglang@v0.5.6.post2:sgl-kernel/csrc/gemm/per_token_group_quant_8bit.cu:135-161;" \
            "lowering/cubin_facts.yaml:sgl_per_token_group_quant"
        b.add(i, name="per_token_group_quant_fp8", grid=g, occ=occ_q, hbm_bytes=3 * M * H + M * H / 128 * 4,
              graph=1, guessed=1, cite=qc)
        _deepgemm(b, i, M, 2 * I, H, 1, cite)
        b.add(i, name="silu_and_mul", grid=M, occ=4, hbm_bytes=M * 2 * I * 2 + M * I * 2, u_sfu=I / 256,
              graph=1, guessed=1, cite=cite)
        b.add(i, name="per_token_group_quant_fp8", grid=max(1, math.ceil(M * I / 128 / 16)), occ=occ_q,
              hbm_bytes=3 * M * I + M * I / 128 * 4, graph=1, guessed=1, cite=qc)
        _deepgemm(b, i, M, H, I, 1, cite)
    return b.frame()


# ============================================================================ mhc
MHC_CITE = f"{V}@v0.24.0:vllm/model_executor/kernels/mhc/tilelang.py:160-258,303-325;" \
    "kernels/mhc/tilelang_kernels.py:31-54,55-100,482-505"
# Round 2 (audit FIX): one cite set per collection, at the engine tag and the producing collector.
_SGL_MHC = {
    "sglang/0.5.14": f"{G}@v0.5.14:python/sglang/srt/layers/mhc.py:489-494(_compute_num_split_for_mhc_pre),"
                     "563-700(mhc_pre_big_fuse_with_norm_tilelang),786-975(_mhc_pre_impl),988-1056(mhc_post);"
                     "python/sglang/srt/models/deepseek_v4.py:1279-1343(hc_pre norm=fused);"
                     "DeepGEMM tf32_hc_prenorm_gemm bundled in sglang-kernel 0.4.4 (version unpinned);" + AIC + "@e23be5a79:collector/sglang/collect_mhc_module.py:237-300",
    "sglang/0.5.21": f"{G}@v0.5.21:python/sglang/kernels/ops/layernorm/mhc.py:859-866(_compute_num_split_for_mhc_pre),"
                     "936-(mhc_pre_big_fuse_with_norm_tilelang),1311-1385(mhc_post);"
                     "python/sglang/srt/models/deepseek_v4.py:2800-2850(hc_pre norm=fused);"
                     "DeepGEMM tf32_hc_prenorm_gemm bundled in sglang-kernel 0.4.7 (version unpinned);"
                     "aisimulate@5c0f54a55:python/aisimulate/collector/sglang/collect_mhc_module.py",
    "sglang/0.5.20": f"{G}@v0.5.20:python/sglang/kernels/ops/layernorm/mhc.py:738-746,815-860,980-1186,1188-1262,"
                     "1762-1767(hc_expand/hc_contract);aisimulate@71650b7c8:collector/sglang/collect_mhc_module.py"
                     "(nearest; producing collector 572c7ba absent)",
}
_VLLM_MHC = {
    "vllm/0.30.0": f"{V}@v0.30.0:vllm/model_executor/kernels/mhc/tilelang.py:22-41(_hc_prenorm_gemm_outputs),"
                   "540-653(mhc_pre_tilelang),789-811(mhc_post_tilelang);kernels/mhc/tilelang_kernels.py;"
                   "aisimulate@7716512440:python/aisimulate/collector/vllm/collect_mhc_module.py",
    "vllm/0.31.0": f"{V}@v0.31.0:vllm/model_executor/kernels/mhc/tilelang.py:22-41,542-655,791-813,814-984;"
                   "kernels/mhc/tilelang_kernels.py:45-66,121-171,299-353,789-810;"
                   "vllm/model_executor/layers/mhc.py:969-976;aisimulate@71650b7c8:collector/vllm/collect_mhc_module.py"
                   "(nearest; producing collector 572c7ba absent)",
}
_TRT_MHC = (f"{T}@v<ver>:tensorrt_llm/_torch/modules/mhc/mhc_cuda.py(MhcPreMappingRunner.get_valid_tactics,forward;"
            "_DG_NUM_SPLITS=16;mhc_post_mapping_cuda);cpp/tensorrt_llm/kernels/mhcKernels/mhcKernels.cu"
            "(mhcBigFuseLaunch grid M x block_size; mhcGemmSqrsumFmaKernel grid (M, N/tile_n) x 256;"
            "mhcPostMappingKernel grid B x 256);<col>")
_TRT_COL = {"trtllm/1.3.0rc20": AIC + "@8cb6658da:collector/trtllm/collect_mhc_module.py:121-192",
            "trtllm/1.3.0rc29": "aisimulate@3c6b058f2:python/aisimulate/collector/trtllm/collect_mhc_module.py"}


def mhc_cite(coll):
    if coll in _SGL_MHC:
        return _SGL_MHC[coll]
    if coll in _VLLM_MHC:
        return _VLLM_MHC[coll]
    if coll in _TRT_COL:
        return _TRT_MHC.replace("<ver>", coll.split("/")[1]).replace("<col>", _TRT_COL[coll])
    return MHC_CITE


def _mhc_gemm(b, row, Tn, H, hc, graph, guessed, fma=False, name="hc_prenorm_gemm", split=None, cite=MHC_CITE, alt=0):
    """tf32_hc_prenorm_gemm (DeepGEMM): D[T, (2+hc)hc] = x[T, hc*H] @ fn^T plus row sum-of-squares;
    block_m 64, block_k 64, split-k = compute_num_split(64, hc*H, ceil(T/64)) (tilelang.py:168-172,
    tilelang_kernels.py:31-40; SGLang _compute_num_split_for_mhc_pre is the same formula)."""
    K = hc * H
    Nn = (2 + hc) * hc
    mt = int(_cdiv(Tn, 64))
    if split is None:
        split = max(1, min(SMS // mt, (K // 64) // 4))
    units = mt * split
    kk = K / split
    # Round 3 (DeepGEMM at the pins that ran: vLLM v0.24/v0.25 891d57b4 / a6b593d2, v0.30/v0.31 e1f418c2,
    # identical kernel: deepseek-ai/DeepGEMM@e1f418c2:csrc/jit_kernels/impls/sm90_tf32_hc_prenorm_gemm.hpp:20-40,
    # deep_gemm/include/deep_gemm/impls/sm90_tf32_hc_prenorm_gemm.cuh:170-245):
    #  - block_n = align(N, 16): the wgmma is m64 n32 k8 tf32 for N = 24 (hc 4), so the tensor pipe does
    #    2*64*32*K per CTA, 32/24 of the useful FLOPs (round 2 counted N = 24: a 1.33x UNDER-count);
    #  - A is bf16 in smem: every math thread loads its m64n8 A fragment with scalar LDS, converts bf16 -> fp32
    #    on the CUDA cores and accumulates the row sum of squares (mul + fma + add per 2 elements: 2 FP32 ops
    #    per element of the 64 x kk A tile) before issuing the RS wgmma (A from registers);
    #  - warpgroup_wait<0> sits after that conversion, so converting stage s overlaps the in-flight wgmma of
    #    stage s-1: CUDA-core and tensor work overlap (ilp 2), not add.
    #  1 CTA/SM (smem_size = smem_capacity, :78). No other tensor/CUDA-core work in the kernel.
    bn = -(-Nn // 16) * 16
    fl = 2.0 * 64 * bn * kk
    kw = dict(u_cc=2.0 * 64 * Nn * kk / 2) if fma else dict(u_tc_tf32=fl, u_cc=2.0 * 64 * kk, ilp=2.0)
    b.add(row, alt=alt, name=name + ("_fma" if fma else ""), grid=units, occ=1,
          hbm_bytes=Tn * K * 2 + Nn * K * 4 + split * Tn * (Nn + 1) * 4,
          l2_bytes=Tn * K * 2 + units * Nn * kk * 4 + split * Tn * (Nn + 1) * 4,
          graph=graph, guessed=guessed, cite=cite, **kw)
    return split


def _mhc_bigfuse(b, row, Tn, H, hc, split, graph, guessed, iters=20, norm=False, threads=96, cite=MHC_CITE,
                 name="mhc_pre_big_fuse", alt=0):
    """mhc_pre_big_fuse: T.Kernel(num_tokens, threads=96): reduce split partials, sinkhorn on hc x hc,
    layer_input = sum_j pre_j * residual_j (tilelang_kernels.py:55-100). norm=True: the *_with_norm variant
    (Round 2: vLLM 0.31 tilelang_kernels.py:299-353, SGLang mhc_pre_big_fuse_with_norm_tilelang) stashes the
    unnormalised output, takes its sum of squares (one block reduction) and writes rsqrt(ss/H+eps)*w*out:
    + 2 passes over H per token, + the norm weight read, + one block-reduction chain (log2(threads) rounds)."""
    ucc = iters * 2 * hc * hc * 2 + 2 * hc * H / threads
    hbm = Tn * (hc * H * 2 + H * 2 + split * ((2 + hc) * hc + 1) * 4)
    kw = {}
    # Round 3 (c): occupancy from the kernel's shared memory (TileLang, no MMA: pass configs
    # TL_DISABLE_WARP_SPECIALIZED / TL_DISABLE_TMA_LOWER, T.Pipelined num_stages=2 -> cp.async double buffer;
    # vllm@v0.31.0 tilelang_kernels.py:299-500, vllm/tilelang_utils/__init__.py:55-60; v0.24.0 :43-49,55-100):
    # xs (hc, hidden_block) bf16 x 2 stages + mixes; with_norm adds output_shared[H] bf16 and w_shared x 2 stages;
    # hidden_block = gcd(1024, H) (norm) / gcd(512, H). Registers unknown (JIT cubin not shipped): not bounded.
    hb = math.gcd(1024 if norm else 512, int(H))
    smem = 2 * hc * hb * 2 + hc * (2 + hc) * 4 + hc * 4 + ((H * 2 + 2 * hb * 2) if norm else 0)
    lw = os.path.join(os.path.dirname(HERE), "lowering")
    if lw not in sys.path:
        sys.path.insert(0, lw)
    import occupancy
    occ = int(occupancy.max_active_blocks_per_sm(threads, 32, static_smem=smem)["blocks"])
    if norm:
        ucc += 4 * H / threads
        kw = dict(u_chain=math.ceil(math.log2(threads)), l2_bytes=hbm + Tn * H * 2 + H * 2)
        hbm += H * 2
        name += "_with_norm"
    b.add(row, alt=alt, name=name, grid=Tn, occ=max(1, occ), u_cc=ucc,
          u_sfu=hc * hc + iters * 2 * hc, hbm_bytes=hbm, graph=graph, guessed=guessed, cite=cite, **kw)


def _mhc_post(b, row, Tn, H, hc, graph, guessed, name="mhc_post", threads=128, cite=MHC_CITE, alt=0):
    """mhc_post_tilelang: T.Kernel(n, threads=128): out[hc,H] = post*x + comb @ residual
    (tilelang_kernels.py:482-540; SGLang mhc_post_tilelang n_thr=128, h_blk 1024; TRT mhcPostMappingKernel
    grid B x 256)."""
    b.add(row, alt=alt, name=name, grid=Tn, occ=max(1, 2048 // threads),
          u_cc=2 * hc * hc * H / threads + 2 * hc * H / threads,
          hbm_bytes=Tn * (2 * hc * H * 2 + H * 2 + (hc * hc + hc) * 4), graph=graph, guessed=guessed, cite=cite)


def _mhc_fused_post_gemm(b, row, Tn, H, hc, cite):
    """Round 3: vLLM 0.31 fused mHC post + pre-norm GEMM for T <= 32 (vllm@v0.31.0:vllm/model_executor/kernels/
    mhc/tilelang.py:814-983, the fused_config branch :914-926). Config (tilelang_kernels.py:63-95
    mhc_fused_post_pre_split_config, used as the compile key by MhcFusedTileLangKernel.dispatch :1675-1691):
    n_thr 128; (tile_n, n_splits) = (2, 8) if T < 16 else (6, 8); tile_n shrinks until it divides
    hc(hc+2), n_splits halves until H % (n_splits*128) == 0. Kernel mhc_fused_tilelang (:667-786):
    T.Kernel(T, hc(hc+2)/tile_n, n_splits, threads=128) -> one CTA per (token, projection tile, k-slice).
    Each thread owns h_iters = (H/n_splits)/128 hidden positions; per position it rebuilds the hc new
    residual values (pm*x + sum_k cm[k,j]*res[k]: hc(hc+1) FMAs, recomputed by every projection-tile CTA),
    the i_nt == 0 CTA also writes residual_out and accumulates its sum of squares (hc FMAs), then tile_n*hc
    FP32 FMAs into acc (:740-756). No tensor cores: the GEMM is CUDA-core FMA (the round-2 lowering put the
    whole T x hc(hc+2) x hc*H GEMM as tf32 tensor FLOPs on every CTA). Then a warp_reduce_sum per output
    (5 shuffle rounds), a shared-memory cross-warp sum after one barrier (:758-784).
    Bytes: residual_in and x are re-read by every projection-tile CTA (L2), the fp32 weight slice
    tile_n x hc x H/n_splits by every token's CTA; unique DRAM = residual_in + x + weight + residual_out +
    the split partials (yp, rp) + post/comb mixes."""
    n_thr = 128
    tile_n, sp = (2, 8) if Tn < 16 else (6, 8)
    mix = hc * (hc + 2)
    while tile_n > 1 and mix % tile_n:
        tile_n -= 1
    while sp > 1 and H % (sp * n_thr):
        sp //= 2
    n_tiles = mix // tile_n
    hs = H / sp                                     # hidden positions per k-slice (all threads of one CTA)
    ucc_mean = hs * (2.0 * hc * (hc + 1) + 2.0 * tile_n * hc) + hs * 2.0 * hc / n_tiles
    ucc_max = hs * (2.0 * hc * (hc + 1) + 2.0 * tile_n * hc + 2.0 * hc)
    grid = max(Tn, 1) * n_tiles * sp
    hbm = (Tn * hc * H * 2 + Tn * H * 2 + mix * hc * H * 4 + Tn * hc * H * 2
           + sp * Tn * (mix + 1) * 4 + Tn * (hc * hc + hc) * 4)
    l2 = (n_tiles * Tn * (hc * H * 2 + H * 2) + Tn * mix * hc * H * 4 + Tn * hc * H * 2
          + sp * Tn * (mix + 1) * 4 + grid * (hc * hc + hc) * 4)
    b.add(row, name="mhc_fused_post_gemm_fma", grid=grid, occ=min(16, 2048 // n_thr), u_cc=ucc_mean,
          skew=ucc_max / ucc_mean, hbm_bytes=hbm, l2_bytes=max(l2, hbm), u_chain=5 + 1 + 1, graph=1, guessed=1,
          cite=f"{V}@v0.31.0:vllm/model_executor/kernels/mhc/tilelang.py:814-983; "
               "kernels/mhc/tilelang_kernels.py:63-95,667-786,1660-1691; " + cite)
    return sp


def _trt_pre(b, row, Tn, H, hc, ks, cite, guessed):
    """TRT-LLM MhcPreMappingRunner.forward (rc20 / rc29, identical tactic space): the collector autotunes
    (collect_mhc_module.py _autotune_pre) and records the backend only; tile_n / tile_m (fma) and the big-fuse
    block size are the autotuner's pick -> one alt per valid tactic of the recorded backend (get_valid_tactics:
    N = (2+hc)hc; fma tile_n in {1,2,3,4,6,8,12,24} dividing N (+ (8, tile_m 2)), bigfuse bs {128,256,512}).
    dg_splitk: DeepGEMM tf32_hc_prenorm_gemm with num_splits = _DG_NUM_SPLITS = 16; dg_nosplit: 1.
    fma: mhcGemmSqrsumFmaKernel<TN> grid (M, N/TN) x 256 threads, each CTA a K-long dot for TN outputs
    (+ the row sum of squares in the n_start == 0 CTAs) on CUDA cores. Then mhcBigFuseKernel grid M x bs."""
    K, Nn = hc * H, (2 + hc) * hc
    if "fma" in ks:
        gem = [(tn, tm) for tn in (1, 2, 3, 4, 6, 8, 12, 24) if Nn % tn == 0 for tm in (1,)] + \
            ([(8, 2)] if Nn % 8 == 0 else [])
    else:
        gem = [None]
    a = 0
    for g in gem:
        for bs in (128, 256, 512):
            if g is None:
                sp = 16 if "splitk" in ks else 1
                _mhc_gemm(b, row, Tn, H, hc, 1, guessed, split=sp, cite=cite, alt=a)
            else:
                tn, tm = g
                gy = Nn // tn
                b.add(row, alt=a, name=f"mhcGemmSqrsumFma_tn{tn}", grid=Tn * gy, occ=8, u_cc=2.0 * K * tn + 2.0 * K / gy,
                      hbm_bytes=Tn * K * 2 + Nn * K * 4 + Tn * (Nn + 1) * 4,
                      l2_bytes=Tn * gy * K * 2 + Tn * Nn * K * 4 + Tn * (Nn + 1) * 4, u_chain=math.ceil(math.log2(256)),
                      graph=1, guessed=guessed, cite=cite)
                sp = 1
            _mhc_bigfuse(b, row, Tn, H, hc, sp, 1, guessed, threads=bs, cite=cite, name="mhcBigFuse", alt=a)
            a += 1


def lower_mhc(df):
    b = _B()
    for i, r in df.iterrows():
        Tn, H, hc = int(r.num_tokens), int(r.hidden_size), int(r.hc_mult)
        sites = int(r.num_sites)
        op, ks, coll = r.op_name, r.kernel_source, r.collection
        cite = mhc_cite(coll)
        # guessed: collections whose producing collector is absent (vLLM 0.31, SGLang 0.5.20) keep guessed=1
        guessed = int(coll in ("vllm/0.31.0", "sglang/0.5.20"))
        trt = coll.startswith("trtllm")
        sgl = coll.startswith("sglang")
        # fused RMSNorm in pre: SGLang hc_pre passes the layer norm (all three SGLang collections);
        # vLLM 0.31 rows say norm=fused; TRT collector measures pre_mapping without the norm fold.
        norm = sgl or "norm=fused" in ks
        for _ in range(sites):
            if op == "pre":
                if trt:
                    _trt_pre(b, i, Tn, H, hc, ks, cite, guessed)
                    continue
                sp = _mhc_gemm(b, i, Tn, H, hc, 1, guessed, cite=cite)
                _mhc_bigfuse(b, i, Tn, H, hc, sp, 1, guessed, norm=norm, cite=cite)
            elif op == "post":
                if trt:
                    _mhc_post(b, i, Tn, H, hc, 1, guessed, name="mhcPostMapping", threads=256, cite=cite)
                else:
                    _mhc_post(b, i, Tn, H, hc, 1, guessed, cite=cite)
            elif op == "fused_post_pre":
                if "fused_post_gemm" in ks:
                    sp = _mhc_fused_post_gemm(b, i, Tn, H, hc, cite)
                    _mhc_bigfuse(b, i, Tn, H, hc, sp, 1, 1, norm=norm, cite=cite)
                else:
                    _mhc_post(b, i, Tn, H, hc, 1, 1, cite=cite)
                    sp = _mhc_gemm(b, i, Tn, H, hc, 1, 1, cite=cite)
                    _mhc_bigfuse(b, i, Tn, H, hc, sp, 1, 1, norm=norm, cite=cite)
            elif op == "expand":  # [T,H] -> [T,hc,H]: one copy of a stride-0 (expand / repeat) view
                copy_launch(b, i, 0, 1, "hc_expand", cite)
                b.rows[-1].update(hbm_bytes=Tn * H * 2 * (1 + hc), grid=max(1, math.ceil(Tn * H * hc / 512)))
            elif op == "contract":  # [T,hc,H] -> [T,H] mean over the hc axis (reduction kernel, grid guessed)
                copy_launch(b, i, 0, 1, "hc_contract", cite)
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
