// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// RowHPCOps is HPC-Ops's bf16 by fp32 product, which the release image builds for compute capability 9.
var RowHPCOps = rules.RowKey{Library: "hpc-ops", Variant: "gemm_bf16xfp32"}

// RowAten is PyTorch's own kernels.
var RowAten = rules.RowKey{Library: "pytorch", Variant: "at"}

// halvesConfig is one configuration of that kernel: the splits of K, the consumer warp groups and the token rows of a tile.
type halvesConfig struct{ split, groups, rows int64 }

// The configurations by the tokens of a product of equal work at 192 experts by 4096 (src/gemm/sm90/entry.cc select_config
// @ab1a4027), each up to its bound; the sizes no band names take 16 rows and halvesSmall's splits.
var halvesBands = []struct {
	above, upTo int64
	halvesConfig
}{
	{624, 832, halvesConfig{2, 1, 64}}, {832, 896, halvesConfig{2, 2, 16}}, {1024, 1088, halvesConfig{1, 2, 16}},
	{1088, 1152, halvesConfig{4, 1, 64}}, {1152, 1536, halvesConfig{1, 1, 64}}, {1536, 2048, halvesConfig{4, 1, 64}}, {2048, 1 << 40, halvesConfig{1, 1, 64}},
}

var halvesSmall = []struct{ upTo, split int64 }{{64, 8}, {144, 4}, {304, 2}, {1 << 40, 1}}

const (
	halvesRefN, halvesRefK int64 = 192, 4096
	halvesColumns          int64 = 64
	halvesTiles            int64 = 64 // the fewest tiles of two warp groups that take two
)

func halvesOf(m, n, k int64) halvesConfig {
	norm := motifs.Cdiv(m*n*halvesRefK, halvesRefN*k)
	for _, b := range halvesBands {
		if norm > b.above && norm <= b.upTo {
			return b.halvesConfig
		}
	}
	c := halvesConfig{groups: 2, rows: 16}
	for _, b := range halvesSmall {
		if norm <= b.upTo {
			c.split = b.split
			break
		}
	}
	if motifs.Cdiv(m, c.rows)*motifs.Cdiv(n, 2*halvesColumns)*c.split < halvesTiles {
		c.groups = 1
	}
	return c
}

// hpcOps is the row's rule.
func hpcOps(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGEMM || s.In != plan.DtypeFP32 || s.Out != plan.DtypeFP32 || s.N%halvesColumns != 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang hpc-ops): only the fp32-weight router over a multiple of %d experts is lowered (kind %d, input %q, %d experts)", halvesColumns, q.Desc.Kind, s.In, s.N)
	}
	c := halvesOf(max(s.M, 1), s.N, s.K)
	i := facts.Instance{Kernel: gate.KernelHalves, Tile: [3]uint16{uint16(c.rows), uint16(halvesColumns), 128}, Warps: uint8(c.groups), Stages: 3, Split: uint16(c.split)}
	if c.rows == 64 {
		if i.Tile[2] = 64; c.split == 4 {
			i.Stages = 5
		}
	}
	return dispatch.NewKernelChoice(i), nil
}
