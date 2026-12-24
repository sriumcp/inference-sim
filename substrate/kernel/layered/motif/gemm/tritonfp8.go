// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package gemm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// KernelTritonFP8 is SGLang's Triton block-FP8 GEMM on compute capability 10 (_w8a8_block_fp8_matmul,
// layers/quantization/fp8_kernel.py:781@v0.5.12), which its CUTLASS path falls back to for a weight whose sides are not
// multiples of 128.
const KernelTritonFP8 facts.KernelID = 121

// TritonFP8 (KernelTritonFP8). Shape: M tokens, N, K, In fp8, Out bf16; FlagGraph. Each depth step loads both operands,
// multiplies and accumulates before the next begins, so a tile's step is a chain; the running tiles share the load.
func TritonFP8(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k := max(s.M, 1), s.N, s.K
	if s.In != plan.DtypeFP8 || s.Out != plan.DtypeBF16 || n <= 0 || k <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): triton fp8 linear shape %+v", s)
	}
	f := &trtform.TritonFP8
	units := motifs.Cdiv(m, f.Rows) * motifs.Cdiv(n, f.Cols)
	running := min(units, int64(env.SMs)*f.Share)
	step := f.Step + float64(running*(f.Rows+f.Cols)*f.Depth)/f.Load
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = float64(env.SMs), float64(env.SMs), 1, motifs.Graph(&s)
	w.Clocks = float64(motifs.Cdiv(k, f.Depth)) * step * max(1, float64(units)/float64(running))
	w.HBM = float64((m+n)*k + m*n*outBytes)
	w.Dep = f.Trips
	return append(dst, w), nil
}

func init() { motifs.Register(KernelTritonFP8, TritonFP8) }
