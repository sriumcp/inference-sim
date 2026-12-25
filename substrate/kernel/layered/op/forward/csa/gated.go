// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// The products of a gated hyper-connection at few rows, and the read of an embedding table held in host memory.

package csa

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const (
	// persistentPhases are the products of one persistent kernel (the projection down, then up), and persistentTrips its
	// device-wide waits: the partial sums of the first, their reduction, and the end of the second.
	persistentPhases, persistentTrips = 2, 3
	gemmProducts                      = 1
)

// rowGEMM (RoleRowGEMM): a bf16 product of the step's few rows by a weight of N x K, whose CTAs tile the weight. Shape: Heads
// the weight's rows of a tile, KVHeads the step's rows of a tile, HeadDim the depth of a loop step, Experts the parts K is
// split into, whose partial sums a second launch adds (0: one persistent CTA an SM shares out every tile of both products of the mix, N and K
// then stating the two weights as one), Window the pipeline's stages, M a CTA's threads.
func rowGEMM(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	s := &l.Shape
	n, k, wide, rows, depth, splits := int64(s.N), int64(s.K), int64(s.Heads), int64(s.KVHeads), int64(s.HeadDim), int64(s.Experts)
	if n <= 0 || k <= 0 || wide <= 0 || rows <= 0 || depth <= 0 || splits < 0 || s.M <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): row product entry (layer %d): %d x %d in tiles of %d x %d x %d, %d splits, %d threads", l.Layer, n, k, wide, rows, depth, splits, s.M)
	}
	t := max(o.Padded(c), 1)
	g := forward.GraphFlag(l, c.Launch)
	tiles := cdiv(n, wide) * cdiv(t, rows)
	loop := mcsa.TileLoop{Rows: wide, Cols: rows, Depth: depth, Products: gemmProducts, Threads: int64(s.M), Stages: int64(s.Window),
		StepBytes: (wide + rows) * depth * bf16, Bytes: (n*k + t*k + t*n) * bf16, Dtype: plan.DtypeBF16, Flags: g}
	partial := splits > 1
	if partial {
		loop.Bytes += (splits*fp32 - bf16) * t * n
	}
	if splits == 0 {
		loop.Steps, loop.Longest, loop.Trips = tiles*cdiv(k, depth), persistentPhases, persistentTrips
	} else {
		loop.Units, loop.Longest = tiles*splits, cdiv(cdiv(k, splits), depth)
		loop.Steps = loop.Units * loop.Longest
	}
	var p op.Problem
	p.Row, p.Desc = o.Row(l), dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: loop.Shape()}
	dst = append(dst, p)
	if partial {
		dst = append(dst, ew(o.Row(l), splits*t*n, splits*t*n*fp32, t*n*bf16, 1, 0, g))
	}
	return dst, nil
}

// hostGather (RoleHostGather): Shape.N bytes a token read from a table in host memory over PCIe.
func hostGather(o *forward.Lowerer, l *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
	if l.Shape.N <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): host gather entry (layer %d) states %d bytes a token", l.Layer, l.Shape.N)
	}
	var p op.Problem
	p.Row = o.Row(l)
	p.Desc = dispatch.ProblemDesc{Kind: dispatch.ProblemCopy, Shape: motif.Shape{M: max(o.Padded(c), 1) * int64(l.Shape.N), Flags: forward.GraphFlag(l, c.Launch)}}
	return append(dst, p), nil
}

func init() {
	forward.RegisterRole(plan.RoleRowGEMM, forward.Role{Counts: rowGEMM})
	forward.RegisterRole(plan.RoleHostGather, forward.Role{Counts: hostGather})
}
