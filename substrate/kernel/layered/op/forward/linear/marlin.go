// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).

package linear

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mmoe "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// MarlinRow is vLLM's dense Marlin GEMM, over weights stored in microscaled fp8 and bf16 activations.
var MarlinRow = Row{"vllm-csrc", "_C.gptq_marlin_gemm"}

// marlin_gemm runs its rows in launches of whole 64-row tiles, at most 16 of them, or 128 for a weight of at most 4,096
// columns, and what is left in one more (vLLM 93d8f834 csrc/libtorch_stable/quantization/marlin/marlin.cu:421-434).
const (
	marlinTileRows   = 64
	marlinTiles      = 16
	marlinTilesSmall = 128
	marlinSmall      = 4096
)

// Fused is the launches of an m x n GEMM of depth k whose weight's format has an input type (FusedInput): one, or
// Marlin's where the entry names MarlinRow.
func Fused(o *forward.Lowerer, l *plan.LoweredLayer, in plan.Dtype, m, n, k int64, flags uint32, dst []op.Problem) []op.Problem {
	row := o.Row(l)
	run := func(rows int64, flags uint32) {
		dst = append(dst, gemmOn(row, motif.Shape{M: rows, N: n, K: k, In: in, Out: plan.DtypeBF16, Flags: flags}))
	}
	if (Row{l.KernelImpl.Library, l.KernelImpl.Variant}) != MarlinRow {
		run(m, flags)
		return dst
	}
	most := int64(marlinTiles)
	if n <= marlinSmall {
		most = marlinTilesSmall
	}
	for rest := max(m, 1); rest > 0; {
		rows := min(rest/marlinTileRows, most) * marlinTileRows
		if rows == 0 {
			rows = rest
		}
		run(rows, flags|mmoe.FlagMicroscaled)
		rest -= rows
	}
	return dst
}

func gemmOn(row facts.RowID, s motif.Shape) op.Problem {
	return op.Problem{Row: row, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: s}}
}
