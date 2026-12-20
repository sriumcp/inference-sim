# Basis of the NCCL selection port

Two releases are ported, chosen by `Topology.Version`; any other version is an error.

- **2.30.7** — tag `v2.30.7-1` (commit `73cf112295c33aee2b895f329f592f2a9b4b0f97`):
  `src/graph/tuning.cc` (`ncclTopoTuneModel`, `ncclTopoGetAlgoTime`) and `src/enqueue.cc`
  (`taskAppend`, `updateCollCostTable`, `topoGetAlgoInfo`). Citations `src/<file>:<line>@v2.30.7-1`.
- **2.31.2** — tag `v2.31.2-1` (commit `7b83616df3ae082a1f32bb74c27458bfe8153a13`): the tuner
  rewritten as per-algorithm models, `src/tuning/{tuning,cost_model,tuning_general,ring,tree,nvls,pat}.cc`,
  called from `ncclGetAlgoInfo` (`src/enqueue/enqueue.cc:2097-2164`). Citations
  `src/<file>:<line>@v2.31.2-1`. The port is the 2.30.7 code with each difference below guarded
  by the version (`model.v2312`), so 2.30.7 output is unchanged.

Version: vLLM 0.35.0 → torch 2.14.0 and SGLang 1.0.0 → torch 2.14.1; both cu132 wheels require
`nvidia-nccl-cu13==2.30.7` (metadata sha256 `589099233eca…a5dc` and `9bb5d2fd8513…df25`; full
values in `types.go`). That is the pip install. SGLang's release image reinstalls NCCL 2.31.2
(`docker/Dockerfile:23,531-535@c4af57ff`; its CI logs `using nccl==2.31.2`); vLLM's image builds
DeepEP against 2.31.2 (`docker/Dockerfile:33,529-536@3b3ffc97`).

## What changed from 2.30.7 to 2.31.2 (selection path, default configuration)

Each item is pinned by a test in `select2312_test.go` (named D1..D11 there).

| # | 2.30.7 | 2.31.2 |
|---|--------|--------|
| D1 | argmin scans ascending (algo, proto), strict `<`, ties → lowest index; a time `>= 0` counts (`enqueue.cc:2032-2044`) | results pushed to the front of a list in ascending id order, scanned with `<`: ties → **highest** index; only `timeUs > 0` is valid (`tuning/tuning.cc:32-39,130-142,153-167`, `cost_model.cc:476-478`) |
| D2 | Ring/Simple maxThreads 256 when ring `bwIntra*nChannels <= PCI_BW` (`graph/tuning.cc:244-246`) | always `NCCL_SIMPLE_MAX_NTHREADS` 512 (`tuning_general.cc:87-89`) |
| D3 | Ring per-channel bw: `bwIntra` if `nNodes <= 2`, else `bwInter` (`graph/tuning.cc:306`) | `bwIntra` if 1 node, or 2 nodes before sm_100; else `bwInter` (`ring.cc:35-36`, commit d0304f11) |
| D4 | Tree: same rule as D3 (`graph/tuning.cc:306`) | pre-sm_100 unchanged; sm_100+: `min(bwInter, bwIntra)` at every node count (`tree.cc:28-30`) |
| D5 | Ring/Simple latency x1.4 plateau only for multi-node AllReduce (`graph/tuning.cc:647-650`) | also one node, sm_100+, NVLink ring, AllGather/ReduceScatter (`ring.cc:107-115`) |
| D6 | POWER CPUs: PCI Tree/Simple hw latency := Ring's 5.7 (`graph/tuning.cc:277-280`) | no override, 4.0 (`cost_model.cc:141-220,298`) |
| D7 | PAT: one GPU per node; bw `nNodes<=2 ? bwIntra : bwInter`; net latency adds `latencyInter` twice (Simple); ReduceScatter with PreMulSum/SumPostDiv excluded (`graph/tuning.cc:216-223,306,387-391,429-434`; `enqueue.cc:2010-2012`) | one GPU per node as before (multi-RPN PAT: see simplification 16); bw `min(bwInter, bwIntra)`; `latencyInter` once; no Avg exclusion (`pat.cc:15-25,46,66-75,80-100`) |
| D8 | NVLS AllGather/ReduceScatter: `localRanks <= 32` (`enqueue.cc:2004-2007`) | also NVLS graph `nChannels <= NCCL_MAX_NVLS_ARITY` (32) (`nvls.cc:142-151`) |
| D9 | NVLSTree size correction: sm_100+ and x86 (`graph/tuning.cc:643-646`) | also ARM with `minNetBw >= 96`, 4 GPUs/node, and bucket < 23 unless > 2 nodes (`nvls.cc:158-165`); new input `Topology.MinNetBwGBs` |
| D10 | port applies the fp8 x1024 ring penalty to any fp8 op (see note below) | the tuner sees `ncclInt8` for AllGather/Broadcast (`enqueue/enqueue.cc:2745-2749`), so only reductions are penalised (`tuning_general.cc:55-64`) |
| D11 | bus→algo bw `busBw * (float)(1.0*nRanks/nSteps)` (`graph/tuning.cc:377-382`) | `busBw * nRanks / nSteps` in float for Ring and NVLS/NVLSTree AllReduce (`ring.cc:46`, `nvls.cc:104`): last-ulp differences |

Unchanged (verified line by line): base/hw latency, llMaxBws, perChMax* and tree-correction tables
(`cost_model.cc:141-226` vs `graph/tuning.cc:139-211,623-627`); NVLS efficiency
(`nvls.cc:12-17`); LL128 enable rule (`cost_model.cc:116-138,357-361` vs `graph/tuning.cc:518-536`);
Ring/Tree LL/LL128 refinements and Tree `.85`/`.5` factors (`ring.cc:38-42`, `tree.cc:32-43`);
ring/tree/NVLS latencies (`ring.cc:52-87`, `tree.cc:48-58`, `nvls.cc:108-122`); net overhead
(`ring.cc:14-19`); thread thresholds (`tuning_general.cc:106-113`); channel/warp tuning for
Ring/Tree/NVLS (`tuning_general.cc:140-198` vs `enqueue.cc:2070-2115`); nBytes, nvlsSupport and the
short-circuits (`enqueue/enqueue.cc:485-486,2100-2101,3259,3269-3275,3282-3284`). On the sm_90
fixtures (1x8 and 2x8 NVSwitch) only D11 applies, and no choice changes.

**Note on the 2.30.7 port (D10).** NCCL 2.30.7 also stores AllGather/Broadcast tasks as `ncclInt8`
(`src/enqueue.cc:2733-2737@v2.30.7-1`), so its fp8 penalty never applies to them either. The 2.30.7
port penalised any fp8 op; it now exempts AllGather/Broadcast as both releases do (issue #3177), so
D10 is no longer a difference between the releases.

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
16. **2.31.2 multi-RPN PAT not modelled.** `ncclPatEnable` now enables PAT with several GPUs per
    node on ≥ 2 nodes with NVLS (`pat.cc:19-22@v2.31.2-1`), but the model returns `FLT_MAX/2`
    ("opt-in only", `pat.cc:91-95`) and gates on `nvls.nHeads` (`pat.cc:47-58`). It can only be
    chosen if every other cell exceeds `FLT_MAX/2`; Ring is always enabled for AllGather/
    ReduceScatter, so the port leaves the cell disabled rather than add the `nHeads` input.
17. **2.31.2 default path only.** `ncclGetAlgoInfo` masks the tuning to general kernels
    (`NCCL_TUNING_MASK_GENERAL_KERNELS`, `enqueue/enqueue.cc:2106`); symmetric kernels, CE
    collectives, per-call `algSelection` and the EFFICIENCY CTA policy (`tuning.cc:234-292`) need
    registered windows or non-default config, as in item 8.
18. **Broadcast.** In both releases a plain Broadcast is batched as AllGatherV by default
    (`NCCL_ALLGATHERV_ENABLE` 1; `src/enqueue.cc:2703@v2.30.7-1`, `src/enqueue/enqueue.cc:2711-2714@v2.31.2-1`);
    the port prices it with the Ring Broadcast model of the tuner.

## Facts of NCCL's own model the tests pin (not port artefacts)

- The estimate is not monotone in bytes for Tree AllReduce, nor NVLSTree AllReduce on sm_100+
  x86 (2.31.2: also the ARM case of D9): the per-size correction table (`tuning.cc:623-646`) can
  lower it at a power-of-two edge.
- The selected protocol can move Simple → LL/LL128: PAT and NVLS are Simple-only and can win
  small sizes before Ring/LL (`tuning.cc:301-304,337`); the tree correction and the ring
  plateau (`tuning.cc:647-650`) reorder protocols within Tree and Ring for AllReduce. What holds
  for all non-AllReduce collectives is the lower-envelope law: the chosen bandwidth never falls —
  except, in 2.31.2, AllGather/ReduceScatter on one sm_100+ node with an NVLink ring, where the
  D5 plateau can move the choice off Ring/Simple (`TestSelect2312_PlateauCanLowerChosenBandwidth`).
- 2.31.2 ties go to the higher (algorithm, protocol) index (D1).

## Equivalent rules (mutation testing)

Two source rules are redundant under the defaults above, so removing them changes no output:
NVLSTree's single-node disable (`tuning.cc:502`; `perChMaxNVLSTreeBws` N1 is 0 on Hopper and
Blackwell, `tuning.cc:209-210`, so its bandwidth is already 0) and the enqueue-side multi-node
NVLS gate (`enqueue.cc:2008`; already disabled at `tuning.cc:505`). Both are kept for fidelity.
