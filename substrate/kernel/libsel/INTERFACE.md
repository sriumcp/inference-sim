# libsel: library selection code ported as code analysis

## NCCL collective selection (substrate/kernel/libsel/nccl)

Import `github.com/inference-sim/inference-sim/substrate/kernel/libsel/nccl` (standard library only).
A port of NCCL's default tuner for two releases: `v2.30.7-1` (`ncclTopoTuneModel`/
`ncclTopoGetAlgoTime` in `src/graph/tuning.cc`, `updateCollCostTable`/`topoGetAlgoInfo` in
`src/enqueue.cc`) and `v2.31.2-1` (`src/tuning/*` called from `ncclGetAlgoInfo`,
`src/enqueue/enqueue.cc`).

```go
func Select(in Input) (Choice, error)

type Input struct { Op Op; Bytes int64; DataType DataType; RedOp RedOp; NRanks int; Topology Topology }
type Topology struct {
    Version string // "2.30.7" (nccl.Version2307) or "2.31.2" (nccl.Version2312); else an error
    NNodes, RanksPerNode, CompCap int // CompCap e.g. 90, 100
    CPUArch CPUArch; CPUVendor CPUVendor
    CommChannels int          // comm->nChannels
    Ring, Tree, NVLS Graph    // graph-search results (Tree also serves PAT; NVLS also NVLSTree)
    TreePattern TreePattern   // comm->maxTreePattern
    NVLSSupport bool; NVLSChannels int; NetDeviceOffload bool
    MinNetBwGBs float64       // comm->minNetBw; read by 2.31.2 only (NVLSTree correction on ARM)
}
type Graph struct { NChannels int; BwIntra, BwInter float64; TypeIntra, TypeInter PathType; LatencyInterUs float64; SameChannels bool }
type Choice struct {
    Algorithm Algorithm // Tree, Ring, CollNetDirect, CollNetChain, NVLS, NVLSTree, PAT (None on short-circuit)
    Protocol  Protocol  // LL, LL128, Simple
    NCCLEstimatedTimeUs float64 // NCCL's internal estimate it ranks by; NOT a BLIS timing claim
    NChannels, NWarps int
    NoOp, OneRank bool        // count == 0 / nRanks == 1: NCCL runs no selection
    Candidates []Candidate    // full cost table: Enabled, estimate, bus bw, latency per cell
    Citations  []string       // "src/...:line@v2.30.7-1" or "...@v2.31.2-1", per Version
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

**Version coverage.** NCCL 2.30.7 and 2.31.2: `Topology.Version` must be `"2.30.7"` or
`"2.31.2"`; any other version is an error, never a fallback. 2.30.7 is the NCCL that pip installs
with torch for vLLM 0.35.0 (torch 2.14.0) and SGLang 1.0.0 (torch 2.14.1). The release images differ:

- **SGLang's image** reinstalls NCCL 2.31.2 (`docker/Dockerfile:23,531-535@c4af57ff`). SGLang CI
  near the pin logs `using nccl==2.31.2`.
- **vLLM's image** builds DeepEP against 2.31.2 (`docker/Dockerfile:33,529-536@3b3ffc97`). No log
  at the pin shows which NCCL its runtime loads.

NCCL 2.31 moved and rewrote the tuner (`src/tuning/*`). The selection-relevant changes, each
cited on both sides in `nccl/BASIS.md`: ties go to the higher (algorithm, protocol) index; Ring
and Tree use `bwInter` (Tree: `min(bwInter, bwIntra)`) at 2 nodes on sm_100+ (d0304f11 keeps
pre-Blackwell at `bwIntra`); the Ring/Simple plateau also applies to single-node sm_100+
AllGather/ReduceScatter; Ring/Simple always gets 512 threads; the POWER latency override is gone;
PAT takes `min(bwInter, bwIntra)`, counts the NIC latency once and allows Avg ReduceScatter; NVLS
AllGather/ReduceScatter need ≤ 32 NVLS graph channels; the NVLSTree correction also covers ARM
hosts with ≥ 96 GB/s NICs and 4 GPUs/node (new input `MinNetBwGBs`); fp8 AllGather is not
penalised; and the bus→algorithm bandwidth is rounded differently (last ulp). On the sm_90
NVSwitch fixtures (1 and 2 nodes x 8) no choice changes. Kernel facts for both versions are committed.

**Not modelled** (see `nccl/BASIS.md`): tuner plugins; `NCCL_ALGO`/`NCCL_PROTO` and other env
overrides (all at defaults); CollNet (needs `NCCL_COLLNET_ENABLE` + SHARP), hence no
multi-node NVLS; symmetric-memory, copy-engine and registered-buffer paths; MNNVL; grouped-call
aggregation (one collective per call); heterogeneous GPUs; the graph search itself; 2.31.2
multi-GPU-per-node PAT (opt-in, estimate `FLT_MAX/2`).

**Behaviour consumers should expect.** The estimate is non-decreasing in bytes for every cell
except Tree AllReduce and NVLSTree AllReduce (sm_100+, x86; 2.31.2 also the ARM case), which NCCL
corrects per size. The chosen protocol can go Simple → LL/LL128 as bytes grow (PAT/NVLS are
Simple-only; tree correction and ring plateau for AllReduce); for non-AllReduce ops the chosen
bandwidth never falls, except under 2.31.2 for AllGather/ReduceScatter on one sm_100+ node with an
NVLink ring (the new plateau).

## Kernel facts (substrate/kernel/kernelfacts)

Import `github.com/inference-sim/inference-sim/substrate/kernel/kernelfacts`. It holds the L2
facts of the shipped kernels (compiled resources per kernel), read from pinned wheels in pure Go
(`kernelfacts/cubin`: the fatbin/cubin ELF reader). Facts are data in
`substrate/registry/kernelfacts/*.json.gz`. Nothing embeds them and no run reads them.

```go
func Load(dir string) (*Table, error)              // every <name>.json.gz of dir
func (t *Table) Find(library, version, variant, arch string) []Key
func (t *Table) Lookup(k Key) ([]Kernel, error)
func (t *Table) Keys() []Key
type Key struct { Library, Version, Variant, Arch, CodeHash, Toolchain string } // DESIGN_R4 §2.5.3
type Kernel struct { Name string; Regs, MaxReg, Frame uint32; StaticSmem uint64
    MaxThreads, ReqThreads, Cluster [3]uint32; MBarriers uint32; Arch, Member string; Cubin int }
func DeviceRuns(device, arch string) bool           // sm_90a runs sm_90/sm_90a/compute_90 code, etc.
func CodeHash(library, variant, device string, inputs []string) string // = kernelimpls code_hash
func BinaryHashInputs(w Wheel, members []string) []string // "wheel <file> sha256:<sha>", "member <path>"
func ReadData(path string) ([]byte, error)          // .json.gz aware
func ParseNvjet(name string) (Nvjet, error)         // cuBLAS runtime-generated kernel names
func (n Nvjet) EstimatedSmem() int                   // stages*(TM+TN)*TK*bits/8, halved for 2-CTA
```

**Fields of a key:**

- `Arch` is the device the kernels run on, as kernel_impls rows name it.
- `Kernel.Arch` is the target ptxas compiled for (from `.note.nv.tkinfo`).
- A PTX-only build is keyed by the device that JIT-compiles it, and its facts are a proxy. Marlin
  MoE ships sm_80 SASS and compute_80 PTX only, so its H200 and B200 rows are `estimated`.

**What is committed:**

- `manifest.yaml` (edited by people) names each library version, its wheel URL and sha256, the
  engine pin lines that select it, and the variants as regexes over kernel names.
- `go run ./substrate/tools/kernelfacts -wheels <dir> [-check]` regenerates the facts or checks
  them against the wheels.
- `candidates/cublas-13.4.0.1-nvjet.json.gz` is the candidate set of the closed cuBLAS nvjet
  kernels: 3480 names recorded by public profilers under the pinned cuBLAS. Their tile, stages and
  cluster come from `ParseNvjet`, and their resources are estimated.

**Coverage tables (L2 selection rows per engine):**

- Each engine module holds `kernel_impls_layered.json`, a KernelImplTable with one row per
  (selection, library, variant, arch) on sm_90a and sm_100a. Each row carries `selected_by` cites
  (`file:line@commit8`) and a `code_hash` over facts, wheel sha256 or source objects.
- The vLLM engine's `kernels/gen_kernel_impls.py coverage` generates both tables (`--check`). Each
  engine's `kernels/BASIS.md` explains the rows and the exclusions.
- `kernels/triton_names.json.gz` lists every Triton kernel of the tree with its `path:line`. For
  vLLM it also records each row's delta between OperatorX's 8ca76632 and the pin.
- Each engine's `kernel_coverage_test.go` resolves every recorded kernel name (vLLM CI at the pin;
  OperatorX at 8ca76632) and every backend the oracle resolves to a row.
