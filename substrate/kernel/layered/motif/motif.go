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
	// Skew multiplies the compute path for uneven units; HBM and L2 are bytes moved; Dep counts
	// dependent global round trips; Graph is 1 when the launch is captured in a CUDA graph.
	Skew, HBM, L2, Dep, Graph float64
	// The communication terms: bytes and protocol steps per link class.
	LinkBytes, LinkSteps, NVLSBytes float64
	NetBytes, NetSteps, PCIeBytes   float64
	// PCIeSteps; CommSMs is the SM count a collective is limited to (0: uncapped); MMAV2 is 1
	// when the MMA runs in the pre-Hopper form; ILP the instruction-level parallelism of a unit.
	PCIeSteps, CommSMs, MMAV2, ILP float64
	// HostOps counts framework operations on the host; UChain, UGdep and UMchain are
	// dependent-chain lengths (per unit, global, per-unit memory); Smem is shared-memory bytes.
	HostOps, UChain, UGdep float64
	UMchain, Smem          float64
}

// NewWork is the work of an empty launch with launch.COLS's defaults: one CTA, occupancy, skew,
// ILP and graph capture 1, every amount 0.
func NewWork() Work { return Work{Grid: 1, Occ: 1, Skew: 1, ILP: 1, Graph: 1} }

// Shape is the extent of one problem: GEMM-like extents and the batch or group count, and the
// element types. A motif reads what its template needs; unused extents are 0. A drawn statistic
// a cost depends on (a MoE rank's most loaded expert) is an extent here, so it keys a memo.
type Shape struct {
	M, N, K, Batch, Groups int64
	In, Out                plan.Dtype
}

// Coster is Layer 3's cost: a pure function of its arguments. It never sees engine settings
// (Layer 6) or θ.
type Coster interface {
	Cost(inst facts.Instance, s Shape, f facts.KernelFacts, chip *hardware.Chip) (Work, error)
}

// Priced is one launch's price: its device and host shares in seconds, the resource it
// occupies and the kernel class it reports under.
type Priced struct {
	Device, Host float64
	Resource     kernel.Resource
	Class        kernel.Class
}

// Pricer is Price(Work, θ) -> seconds: the one place a work vector meets θ.
type Pricer interface {
	Price(w Work, chip *hardware.Chip, th *theta.Theta) Priced
}
