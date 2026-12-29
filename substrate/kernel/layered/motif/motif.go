// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2,
// Layer 3). Work's fields are the numeric launch-schema fields of breadth/launch.py
// (breadth/SCHEMA.md), as the round-3 step-IR evaluator's launch record held them at 88021c79a.

// Package motif is Layer 3 of the layered step-pricing core: kernel cost. A motif (tiled-GEMM
// pipeline, streaming elementwise or reduction, split and combine, flash-attention tile loop,
// collective steps, scan) turns a kernel instance, a problem shape, the instance's compiled facts
// and the chip into the work vector of one launch: counts, bytes, operations, chain lengths,
// waves and structure. Price multiplies a work vector by θ: x·w(θ), maximized over regimes.
// Neither holds a time constant (DESIGN_R4 §2.3): every second comes from a θ term.
package motif

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/exceptions"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// Work is x, the work vector of one kernel launch: what θ multiplies. Each field is a count,
// a number of bytes or operations, or a 0/1 structure flag. It is a comparable value.
type Work struct {
	// Grid is the launch's CTA count, Occ CTAs resident per SM, Units the work units the waves
	// are counted over.
	Grid, Occ, Units float64
	// TCBF16, TCFP8, TCTF32 are tensor-pipe operations per unit; CC CUDA-core and SFU
	// special-function operations per unit.
	TCBF16, TCFP8, TCTF32, CC, SFU float64
	// TCSync is bf16 tensor operations whose instruction's own published speed prices them, stated as the operations
	// the GPU's published peak runs in that time: no achieved fraction applies.
	TCSync float64
	// Skew multiplies the compute path for uneven units; HBM and L2 are bytes moved; Dep counts
	// dependent global round trips; Graph is 1 when the launch is captured in a CUDA graph.
	Skew, HBM, L2, Dep, Graph float64
	// Outside is the exception whose measured number the launch uses beyond the sizes it was tested on, or nil.
	Outside *exceptions.Exception
	// The communication terms: bytes and protocol steps per link class.
	LinkBytes, LinkSteps, NVLSBytes float64
	// Barriers is the times the ranks meet: each writes a flag to every other and waits for theirs (theta.TBarrier).
	Barriers float64
	// Remote is the round trips to other ranks' memory a thread makes one after the other (theta.TRemote), by the bytes
	// one trip of the whole launch moves; a trip takes the longer of its wait and its bytes over the link.
	Remote [2]RemoteTrips
	// LocalTrips is the round trips to the GPU's own memory a thread makes between them (theta.TLocal), BodyTrips those
	// it makes while the launch's own memory traffic runs.
	LocalTrips, BodyTrips float64
	// Fences is the peers a system-scope fence between two stages waits for (theta.TFence).
	Fences                        float64
	NetBytes, NetSteps, PCIeBytes float64
	// PCIeSteps; CommSMs is the SM count a collective is limited to (0: uncapped); MMAV2 is 1
	// when the MMA runs in the pre-Hopper form; ILP the instruction-level parallelism of a unit.
	PCIeSteps, CommSMs, MMAV2, ILP float64
	// HostOps counts framework operations on the host; UChain, UGdep and UMchain are
	// dependent-chain lengths (per unit, global, per-unit memory); Smem is shared-memory bytes.
	HostOps, UChain, UGdep float64
	UMchain, Smem          float64
	// UClocks is the SM clocks on a unit's latency path, which the other units its SM holds hide.
	UClocks float64
	// HostViews and HostFrames are host tensor-metadata bindings and Python frames, the two other
	// host action classes beside HostOps (attribution A2); Replays counts CUDA-graph replays the host
	// issues. HostChannel is where the host share runs: HostStep (0, the step's launch issue,
	// overlapping its device work), HostUpdate (the previous step's output processing, overlapping
	// this step) or HostSerial (in series with the step).
	HostViews, HostFrames, Replays, HostChannel float64
	// HostUnrecorded is the operations a pass without a graph issues, priced beside HostOps (theta.TUnrecorded).
	HostUnrecorded float64
	// MemSerial is the fraction (0..1) of the launch's memory time that lies on each unit's
	// latency path: operand loads a unit issues only once its previous tile is done and waits for
	// before computing (a pipeline that drains at every work tile), so its own compute cannot hide
	// them. 0: the loads are prefetched ahead of the compute that consumes them.
	MemSerial float64
	// HitsQueue marks reads that queue in one path: the bytes L2 already holds follow the ones HBM serves, so the
	// launch's memory time is the sum of the two and not the longer.
	HitsQueue bool
	// InFlight is the bytes one resident CTA keeps in flight from HBM (its memory-level
	// parallelism: a TMA kernel's pipeline stages times the stage's tile bytes). 0 states no limit
	// beyond the per-SM cap; otherwise the launch's HBM rate is at most its resident CTAs x InFlight
	// over the dependent round-trip latency (Little's law; COEFFICIENTS.md P7, DECODE_GAP §18).
	InFlight float64
	// SerialChain, SerialTrips and SerialSmem are a unit's lockstep serial path (PREREG3 amendment M):
	// barrier rounds, dependent global round trips and shared-memory bytes that every co-resident unit
	// runs at the same moment, so a second resident unit does not hide them. Only a persistent grid
	// with an equal-work partition states them (its CTAs start together and reach each pipeline
	// restart and drain together); they add to each wave instead of entering the latency path.
	SerialChain, SerialTrips, SerialSmem float64
	// SerialHBM is the launch's DRAM bytes that move while none of its tensor work does, beside their share of HBM.
	SerialHBM float64
	// Clocks is SM clocks one unit's compute takes, where the kernel ships as a compiled binary with no
	// source and its step rate is read from public measurements (DESIGN_R4 §2.7.2: a measured surface
	// belongs to Layer 3). It is a rate per loop step times the steps the kernel's own launch rule gives,
	// in clocks, so it carries across the chips of one architecture. 0: the unit's operations are counted.
	Clocks float64
	// A unit that is a pipeline of its own (DESIGN_R4 §2.3): Tiles work tiles one after another (0: one), each a stream
	// and then a final stage. The stream takes the longer of Clocks and of Load, the bytes its SM reads from L2, at the
	// chip's L2 rate shared over its SMs. The final stage is Tail SM clocks, TailTrips dependent round trips and
	// TailLoad bytes, and the next tile's stream runs under it. Once is the clocks a unit spends once, whatever its tiles.
	Tiles, Load, Tail, TailTrips, TailLoad, Once float64
	// Tensor is SM clocks of bf16 tensor work at the published peak that a barrier puts after Clocks, not under them; the
	// chip's eps_bf16 slows it.
	Tensor float64
	// Products is the tensor operations of the whole launch that Clocks holds, in 16-bit ones: with TCBF16 and TCFP8, what
	// draws the GPU's power (theta.TensorRate).
	Products float64
	// OwnStart is whether a block's start is the kernel's own (Once), where its library's code cannot be read, not θ's.
	OwnStart bool
	// Linked is whether the launch is a dependent launch behind the kernel whose output it reads (CUDA's programmatic
	// dependent launch, stated by both kernels' code): the front end prepares it while that kernel runs, so it adds only
	// what of its launch time that kernel does not outlast.
	Linked bool
	// Within is whether the work is a phase of the launch before it, with no launch time of its own.
	Within bool
	// Overlapped is whether the launch exchanges its bytes while its units compute, so that they share its time as the paths do.
	Overlapped bool
	// Fetches is the depth steps of that stream whose operands come from HBM, each no shorter than theta.TFetch.
	Fetches float64
}

// SerialPath is whether the motifs price each kernel's serial latency path (the dependent global
// round trips and synchronising reduction rounds its code performs) and its bytes in flight
// (DECODE_GAP §18). Off by default: the θ of record (r11a) and the amendment-9 θ were both fitted
// without it, and at either it does not recover the e2e dev score (§18), so it waits for a refit.
var SerialPath = serialBuild == "1"

// serialBuild turns SerialPath on in an experiment build (-ldflags
// "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif.serialBuild=1").
var serialBuild string

// The host channels of Work.HostChannel.
const (
	HostStep   = 0
	HostUpdate = 1
	HostSerial = 2
)

// Runs reports whether w is a launch at all. The zero Work is no launch: a motif states a launch
// that does not run at this shape (a split-K reduction with one split, a combine with one split)
// as the zero Work, and it prices to nothing. A Work with Grid 0 and host actions is host work
// with no device launch (graph replays, Python glue, scheduler actions).
func (w *Work) Runs() bool { return w.Grid > 0 }

// RemoteTrips is Count dependent round trips to other ranks' memory, each moving Bytes.
type RemoteTrips struct{ Count, Bytes float64 }

// NewWork is the work of an empty launch with launch.COLS's defaults: one CTA, occupancy, skew,
// ILP and graph capture 1, every amount 0.
func NewWork() Work { return Work{Grid: 1, Occ: 1, Skew: 1, ILP: 1, Graph: 1} }

// Collective is a collective problem's group as the plan states it (plan.Collective) and whether
// the group's NVLink domain offers NVLink SHARP: typed inputs a collective motif reads
// (W2 review finding 10). Whether NVLS is used is the Layer 4 choice (facts.Instance.Algo); that
// it is available is a Layer 1 hardware fact, which Layer 5 copies here. The zero value is a
// problem that is not a collective.
type Collective struct {
	// Group is the number of ranks; Bytes the message each rank contributes.
	Group int32
	Bytes int64
	// CrossesNodes is true when the group spans more than one node (it then crosses the fabric).
	CrossesNodes bool
	// NVLS is true when the group's NVLink domain supports NVLink SHARP.
	NVLS bool
}

// Shape is the extent of one problem: GEMM-like extents and the batch or group count, the
// element types, the variant bits a rule and a motif read (causal, paged, transposed, a launch
// count, ...) and, for a collective, its group. A motif reads what its template needs; unused
// extents are 0. A drawn statistic a cost depends on (a MoE rank's most loaded expert,
// kernel.Batch.ExpertRankTokens) is an extent here, so it keys a memo. Shape is comparable: it
// is part of every dispatch and price key.
type Shape struct {
	M, N, K, Batch, Groups int64
	In, Out                plan.Dtype
	Flags                  uint32
	Coll                   Collective
	// Wide are a varlen call's call-wide extents, which a kernel that chooses its launch once per
	// call reads beside the problem's own group: the longest query and key rows and the requests of
	// the whole call (an attention problem). On a TRT-LLM expert GEMM the first is the tokens its configuration was
	// tuned at, on Marlin's experts and their alignment the tokens the block size is picked at, where that is not M; on a
	// block-sparse Triton kernel it is the longest CTA's steps. 0 elsewhere.
	Wide [3]int64
	// HostFrames is the Python frames of the host work riding on the problem (motifs.Host,
	// motifs.KVStore), kept apart from its operations and views so that θ can price them apart
	// (t_frame, an optional HostCPU term; PREREG3 amendment 4).
	HostFrames int64
	// HostViews is the tensor-metadata and view bindings of that work, apart for the same reason (t_view).
	HostViews int64
	// HostUnrecorded is the operations of that work in a pass that replays no graph (t_unrecorded).
	HostUnrecorded int64
	// Alike are the rows of M that carry one input and so route alike, one top-k pattern (a
	// grouped expert GEMM over a data-parallel group's dummy rows, kernel.Batch.GroupAlikeTokens;
	// 0 elsewhere): the experts see M − Alike independent tokens and one pattern of Alike rows.
	Alike int64
	// AlikePicks is how many of that pattern's top-k picks fall on the experts of the busiest expert-parallel rank, in
	// thousandths of a pick (moe.MostPicks where the ranks share them by chance); 0 prices the mean rank's share.
	AlikePicks int64
	// Spread is how unevenly the experts are used, in thousandths (plan.PrimitiveShape.Spread; a grouped
	// expert GEMM's, 0 is uniform), and SpreadGrowth how fast it grows with the tokens.
	Spread, SpreadGrowth int64
	// Fresh is how many of a grouped expert GEMM's M tokens pick their experts independently, in thousandths (moe.Routing.Fresh;
	// 0 is all of them).
	Fresh int64
	// Busy is the busiest expert-parallel rank's load, stated as the tokens at which an evenly loaded rank
	// would receive its rows (M or less, and 0: every rank evenly loaded). The step waits for that rank.
	Busy int64
	// Own is how many of M this rank reads itself, where the launch carries its rows to the experts and back
	// (DeepGEMM's MegaMoE); 0 is the mean rank's share.
	Own int64
	// Sink is how many of a grouped expert GEMM's Batch picks a token the engine sends to the rank's first expert with a zero
	// weight, in place of a scored expert that computes nothing (moe.Routing.Sink; 0 elsewhere).
	Sink int64
	// Linked is whether the problem's first launch is a dependent one behind the problem before it (plan.LoweredLayer.Linked).
	Linked bool
	// Within is whether the problem's first launch is a phase of the launch before it (motif.Work.Within).
	Within bool
}

// Load is what a context problem (attention) reads of the step's contexts: the exact totals and
// bounded sums of kernel.DecodeTotals over the problem's requests, and the longest context. It
// is never part of a dispatch key (it is unbounded); Layer 3 reads it, every step (DESIGN_R4 §3).
// Bounded is aligned with the bounds the operators declared (op.Lowerer.DecodeBounds) and shared
// with the step's scratch: read-only.
type Load struct {
	Context, Longest int64
	Bounded          []int64
}

// Env is the hardware a problem runs on: the catalog's chip, the fabric (nil on one node) and the
// SMs the step may use (kernel.Batch.SMBudget, or the chip's count). It is fixed for a step.
type Env struct {
	Chip   *hardware.Chip
	Fabric *hardware.Fabric
	SMs    int
}

// Coster is Layer 3's cost: a pure function of its arguments. It never sees engine settings
// (Layer 6) or θ.
type Coster interface {
	Cost(inst facts.Instance, s Shape, ld Load, f facts.KernelFacts, env *Env) (Work, error)
}

// BoundPricer is an optional Pricer: PriceUnder is Price, or false where the price (device plus host)
// and before, the prices summed ahead of it, certainly total more than limit, found without pricing
// it in full. A price it returns is Price's to the bit; one that is not a number is returned, never
// bounded away.
type BoundPricer interface {
	PriceUnder(w *Work, env *Env, th *theta.View, before, limit float64) (Priced, bool)
	// PriceRange is a lower and an upper bound on the price (device plus host) of every launch whose
	// fields each lie between lo's and hi's, or false where before and the lower bound total more than
	// limit.
	PriceRange(lo, hi *Work, env *Env, th *theta.View, before, limit float64) (least, most float64, under bool)
}

// MultiCoster is a Coster whose motif runs several launches for one problem (a split and its
// combine, a GEMM and its split-K reduction, a routing sequence): CostAll appends each launch's work
// to dst in launch order. The core prices each and sums them (launches in series on one stream).
// Zero Works (no launch) may be appended; they price to nothing.
type MultiCoster interface {
	CostAll(inst facts.Instance, s Shape, ld Load, f facts.KernelFacts, env *Env, dst []Work) ([]Work, error)
}

// Priced is one launch's price: its device and host shares in seconds, the resource it
// occupies and the kernel class it reports under.
type Priced struct {
	// Host runs on HostChannel (Work.HostChannel).
	Device, Host float64
	// SM is the launch's hold on the device's SMs, in seconds of the whole device: its device time
	// beyond the per-launch floor times the fraction of the SMs its resident CTAs occupy
	// (min(1, Grid / (Occ x SMs))). Launches on concurrent streams share the SMs, so a region of
	// lanes costs at least the sum of its launches' SM (the composer's resource bound).
	SM float64
	// Launch is the part of Device the launch holds the command front end for, before any CTA runs. One front end serves
	// every stream, so a launch does not hide under another stream's.
	Launch      float64
	HostChannel uint8
	Resource    kernel.Resource
	Class       kernel.Class
}

// Pricer is Price(Work, θ) -> seconds: the one place a work vector meets θ. It reads θ through
// th, which records the terms it read: the step's Trust is over those (DESIGN_R4 §4).
type Pricer interface {
	Price(w Work, env *Env, th *theta.View) Priced
}

// SurfaceKey is what a measured correction surface is keyed by (DESIGN_R4 §2.7.2): a kernel's
// full Layer 2 identity and the hardware, never a model or an engine.
type SurfaceKey struct {
	Row      facts.Row
	Hardware string
}

// Surface is one kernel's measured correction (DESIGN_R4 §2.7.2): multiplicative on the θ
// model's device price, fitted on that kernel's rows and interpolated over the problem's shape.
// Factor answers only inside the hull of the measured shapes; outside it, inside is false and the
// θ model stands alone.
type Surface interface {
	Factor(s Shape, ld Load) (factor float64, inside bool)
	// Trust is the surface entry's own trust, which a price it corrected carries.
	Trust() kernel.Trust
}

// Surfaces is the registry's measured surfaces. Nil, the default, is none: every price is the θ
// model's alone.
type Surfaces interface {
	Surface(k SurfaceKey) (Surface, bool)
}
