// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Work's fields are the numeric launch-schema fields of breadth/launch.py (breadth/SCHEMA.md),
// moved here from the experimental step-IR evaluator's launch record at commit 88021c79a.

// Package motif is Layer 3 of the layered step model: kernel cost. A motif (tiled-GEMM pipeline,
// streaming elementwise or reduction, split and combine, flash-attention tile loop, collective
// steps, scan or convolution) turns a kernel choice, a problem shape, the kernel's compiled facts
// and the chip's spec into the work vector of one launch: counts, bytes, FLOPs, chain lengths,
// waves and structure. It never holds a time (DESIGN_R4 §2.3): Price (package price) multiplies
// the work by θ.
package motif

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/v2/hw"
)

// Work is x, the work vector of one kernel launch: what θ multiplies. Each field is a count,
// a number of bytes or operations, or a 0/1 structure flag (breadth/SCHEMA.md names). It is a
// comparable value, so it can key a memo.
type Work struct {
	// Grid is the launch's CTA count, Occ CTAs resident per SM, Units the work units the waves
	// are counted over.
	Grid, Occ, Units float64
	// TCBF16, TCFP8, TCTF32 are tensor-pipe operations per unit; CC CUDA-core and SFU
	// special-function operations per unit.
	TCBF16, TCFP8, TCTF32, CC, SFU float64
	// Skew multiplies the compute path for uneven units; HBM and L2 are bytes moved; Dep counts
	// dependent global latencies; Graph is 1 when the launch is captured in a CUDA graph.
	Skew, HBM, L2, Dep, Graph float64
	// The communication terms: bytes and protocol steps per fabric.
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
func NewWork() Work {
	return Work{Grid: 1, Occ: 1, Skew: 1, ILP: 1, Graph: 1}
}

// Shape is the extent of one problem a kernel runs: the GEMM-like extents and the batch or group
// count. A motif reads only what its template needs; unused extents are 0.
type Shape struct {
	M, N, K, Batch, Groups int64
	In, Out                hw.DType
}

// Coster is Layer 3's interface: Cost(kernelID, config, shape, KernelFacts, Spec) -> Work. It
// is a pure function of its arguments; it never sees engine settings (Layer 6) or θ (Layer 1).
type Coster interface {
	Cost(kernel facts.KernelID, config facts.ConfigID, s Shape, f facts.KernelFacts, spec *hw.Spec) (Work, error)
}
