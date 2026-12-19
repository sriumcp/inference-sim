# Basis of the NCCL selection port

Source: NCCL tag `v2.30.7-1` (commit `73cf112295c33aee2b895f329f592f2a9b4b0f97`):
`src/graph/tuning.cc` (`ncclTopoTuneModel`, `ncclTopoGetAlgoTime`) and `src/enqueue.cc`
(`taskAppend`, `updateCollCostTable`, `topoGetAlgoInfo`). Every constant and branch in the Go
code cites `src/<file>:<line>@v2.30.7-1`.

Version: vLLM 0.35.0 → torch 2.14.0 and SGLang 1.0.0 → torch 2.14.1; both cu132 wheels require
`nvidia-nccl-cu13==2.30.7` (metadata sha256 `589099233eca…a5dc` and `9bb5d2fd8513…df25`; full
values in `types.go`). That is the pip install. SGLang's release image reinstalls NCCL 2.31.2
(`docker/Dockerfile:23,531-535@c4af57ff`; its CI logs `using nccl==2.31.2`), and 2.31 rewrote this
tuner (`src/tuning/*`). So this port is 2.30.7's: `Select` refuses any other `Topology.Version`, and a
2.31.2 port is not done (`../INTERFACE.md`).

## Simplifications, each with its reason

1. **Graph-search outputs are inputs.** `Graph` fields (nChannels, bwIntra/bwInter, typeIntra/
   typeInter, latencyInter, sameChannels), `CommChannels`, `NVLSChannels`, `TreePattern` and
   `NVLSSupport` come from `ncclTopoCompute` (`search.cc:1074-1300`), the cross-rank reduction
   (`init.cc:1435-1459`), `ncclTopoPostset` (`connect.cc:460-505`) and `ncclNvlsInit/Tuning`
   (`nvls.cc:202-276`). The search is a timed heuristic over the machine's XML topology; porting it
   would need that XML. Obtain the values from a real run with `NCCL_DEBUG=INFO
   NCCL_DEBUG_SUBSYS=GRAPH,TUNING` (graph lines and the tuning table) or `NCCL_GRAPH_DUMP_FILE`.
2. **No presets.** NCCL's per-link constants (`topo.h:17-35`, e.g. `SM90_NVLINK_BW 20.6`) and speed
   arrays (`search.cc:1050-1065`) feed the search but do not fix its result, so H200/B200/IB
   preset values could not be cited. Test fixtures are labelled hypothetical.
3. **CollNet not modelled.** `NCCL_COLLNET_ENABLE` is unset by default and needs a SHARP-capable
   CollNet plugin; with `collnetEnable == 0` NCCL disables CollNetDirect, CollNetChain and
   multi-node NVLS (`tuning.cc:504-506`, `enqueue.cc:1999,2008`). The port disables them the same
   way and does not compute their bandwidth (which needs `collNetHeadsNum`, the support matrix).
4. **No tuner plugin** (`comm->tuner == NULL`, `enqueue.cc:2140-2151`); plugin overrides of
   algorithm, protocol or nChannels (`enqueue.cc:2178`) are not modelled.
5. **Environment at defaults.** `NCCL_ALGO`, `NCCL_PROTO` unset (`tuning.cc:453-462`);
   `NCCL_NTHREADS`, `NCCL_LL128_NTHREADS` (-2), `NCCL_THREAD_THRESHOLDS`, `NCCL_NET_OVERHEAD`
   (-2), `NCCL_PAT_ENABLE` (2), `NCCL_LL128_C2C` (1). Channel-count knobs act through the
   `CommChannels`/`NVLSChannels` inputs.
6. **Homogeneous ranks**: one compute capability (`minCompCap == maxCompCap`) and the same GPU
   count per node (`localRanks == maxLocalRanks`). Mixed-GPU communicators are out of scope.
7. **One collective, no aggregation**: `numPipeOps = 1`. NCCL aggregates same-type calls within 4×
   size in a group (`enqueue.cc:430-441`), which changes the latency count and sizes.
8. **Default buffer path only.** Symmetric-memory kernels (`enqueue.cc:401-403`), copy-engine
   collectives (`enqueue.cc:3047-3056`), the efficiency CTA policy (`enqueue.cc:2153-2175`) and
   MNNVL cross-clique paths need registered windows/buffers or non-default config.
9. **CUDA 13 build**: the `CUDART_VERSION == 11080` LL128 exception (`tuning.cc:534`) never fires.
10. **AllToAll has no model**: NCCL lowers it to send/recv (`enqueue.cc:3070-3083`); Select errors.
11. **Short-circuits**: `count == 0` → `NoOp` (`enqueue.cc:3024`); `nRanks == 1` → `OneRank`, no
    algorithm (`enqueue.cc:3039-3041`); fp8 reductions below sm_90 → error (`enqueue.cc:3026-3031`).
12. **Float precision**: NCCL keeps bandwidths/latencies/times in `float` and some refinements in
    `double`; the port follows each expression's type (float32/float64). Exact ties at the last
    ulp could still differ from a given compiler's output.
13. **CPU vendor**: `CPUVendorOther` stands for a vendor NCCL has no constant for (e.g. ARM); it
    takes NCCL's non-Intel/non-AMD branches (`tuning.cc:232,269-271`).
14. **Ported quirks kept**: `intraHw` compares a *path* type with `LINK_NVL` (`tuning.cc:285`), so
    `PATH_NVB` or `PATH_LOC` graphs get PCI latencies; PAT's maxThreads is never set (0).
15. **Validation bounds** (bandwidth ≤ 1e6 GB/s, ≤ 4096 GPUs/node, ≤ 2^20 nodes, compute
    capability 60..199) are sanity limits of the port, not NCCL rules.

## Facts of NCCL's own model the tests pin (not port artefacts)

- The estimate is not monotone in bytes for Tree AllReduce, nor NVLSTree AllReduce on sm_100+
  x86: the per-size correction table (`tuning.cc:623-646`) can lower it at a power-of-two edge.
- The selected protocol can move Simple → LL/LL128: PAT and NVLS are Simple-only and can win
  small sizes before Ring/LL (`tuning.cc:301-304,337`); the tree correction and the ring
  plateau (`tuning.cc:647-650`) reorder protocols within Tree and Ring for AllReduce. What holds
  for all non-AllReduce collectives is the lower-envelope law: the chosen bandwidth never falls.

## Equivalent rules (mutation testing)

Two source rules are redundant under the defaults above, so removing them changes no output:
NVLSTree's single-node disable (`tuning.cc:502`; `perChMaxNVLSTreeBws` N1 is 0 on Hopper and
Blackwell, `tuning.cc:209-210`, so its bandwidth is already 0) and the enqueue-side multi-node
NVLS gate (`enqueue.cc:2008`; already disabled at `tuning.cc:505`). Both are kept for fidelity.
