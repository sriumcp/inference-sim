# libsel: library selection code ported as code analysis

## NCCL collective selection (substrate/kernel/libsel/nccl)

Import `github.com/inference-sim/inference-sim/substrate/kernel/libsel/nccl` (standard library only).
A port of NCCL `v2.30.7-1`'s default tuner: `ncclTopoTuneModel`/`ncclTopoGetAlgoTime`
(`src/graph/tuning.cc`) and `updateCollCostTable`/`topoGetAlgoInfo` (`src/enqueue.cc`).

```go
func Select(in Input) (Choice, error)

type Input struct { Op Op; Bytes int64; DataType DataType; RedOp RedOp; NRanks int; Topology Topology }
type Topology struct {
    Version string // "2.30.7" (nccl.Version2307); anything else is an error
    NNodes, RanksPerNode, CompCap int // CompCap e.g. 90, 100
    CPUArch CPUArch; CPUVendor CPUVendor
    CommChannels int          // comm->nChannels
    Ring, Tree, NVLS Graph    // graph-search results (Tree also serves PAT; NVLS also NVLSTree)
    TreePattern TreePattern   // comm->maxTreePattern
    NVLSSupport bool; NVLSChannels int; NetDeviceOffload bool
}
type Graph struct { NChannels int; BwIntra, BwInter float64; TypeIntra, TypeInter PathType; LatencyInterUs float64; SameChannels bool }
type Choice struct {
    Algorithm Algorithm // Tree, Ring, CollNetDirect, CollNetChain, NVLS, NVLSTree, PAT (None on short-circuit)
    Protocol  Protocol  // LL, LL128, Simple
    NCCLEstimatedTimeUs float64 // NCCL's internal estimate it ranks by; NOT a BLIS timing claim
    NChannels, NWarps int
    NoOp, OneRank bool        // count == 0 / nRanks == 1: NCCL runs no selection
    Candidates []Candidate    // full cost table: Enabled, estimate, bus bw, latency per cell
    Citations  []string       // "src/...:line@v2.30.7-1"
}
```

Ops: `AllReduce, AllGather, ReduceScatter, Broadcast, Reduce`; `AllToAll` returns
`ErrNoTunerModel` (NCCL lowers it to send/recv). Invalid input returns an error wrapping
`ErrInvalidInput` (never a default); no enabled cell returns `ErrNoAlgorithm`.
`Bytes` is `count * sizeof(DataType)` as passed to NCCL (per-rank send count for AllGather,
recv count for ReduceScatter). `RedOp` must be `RedOpNone` for AllGather/Broadcast.

**Inputs vs NCCL-internal.** Inputs: everything NCCL measures or negotiates at init (graph
search, channel counts, NVLS multicast support, CPU type, net offload). NCCL-internal and
ported as cited constants: base/hardware latencies, per-arch bandwidth caps, LL/LL128 rules,
NVLS efficiency, tree correction table, thread thresholds, the argmin and channel tuning.
No presets: graph-search outputs cannot be cited; read them from `NCCL_DEBUG_SUBSYS=GRAPH,TUNING`.

**Version coverage.** NCCL 2.30.7 only, which is what both pinned engines load (vLLM 0.35.0 →
torch 2.14.0, SGLang 1.0.0 → torch 2.14.1; both require `nvidia-nccl-cu13==2.30.7`).

**Not modelled** (see `nccl/BASIS.md`): tuner plugins; `NCCL_ALGO`/`NCCL_PROTO` and other env
overrides (all at defaults); CollNet (needs `NCCL_COLLNET_ENABLE` + SHARP), hence no
multi-node NVLS; symmetric-memory, copy-engine and registered-buffer paths; MNNVL; grouped-call
aggregation (one collective per call); heterogeneous GPUs; the graph search itself.

**Behaviour consumers should expect.** The estimate is non-decreasing in bytes for every cell
except Tree AllReduce and NVLSTree AllReduce (sm_100+, x86), which NCCL corrects per size.
The chosen protocol can go Simple → LL/LL128 as bytes grow (PAT/NVLS are Simple-only; tree
correction and ring plateau for AllReduce); for non-AllReduce ops the chosen bandwidth never falls.

## Kernel facts (substrate/kernel/kernelfacts)

TBD by W4a
