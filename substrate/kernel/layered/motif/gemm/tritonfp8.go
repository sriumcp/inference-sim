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

// TritonFP8 (KernelTritonFP8). Shape: M tokens, N, K, In fp8, Out bf16; FlagGraph. The compiled loop drains its
// asynchronous copies before each product, so a tile's depth step is a chain: the tiles of an SM share its load rate, the
// last copy comes from the far die, and the loop's own clocks follow. Every tile reads its operands again, and the running
// tiles together no faster than memory.
func TritonFP8(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k := max(s.M, 1), s.N, s.K
	if s.In != plan.DtypeFP8 || s.Out != plan.DtypeBF16 || n <= 0 || k <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): triton fp8 linear shape %+v", s)
	}
	f := &trtform.TritonFP8Loop
	sms, tiles, depth := int64(env.SMs), motifs.Cdiv(m, f.Rows)*motifs.Cdiv(n, f.Cols), motifs.Cdiv(k, f.Depth)
	share := min(motifs.Cdiv(tiles, sms), f.Share)
	steps := float64(depth) * max(1, float64(tiles)/float64(sms*share))
	load := (f.Rows + f.Cols) * f.Depth
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = float64(env.SMs), float64(env.SMs), 1, motifs.Graph(&s)
	w.Tail, w.TailLoad, w.TailTrips = steps*(f.Step+trtform.FarDie), steps*float64(share*load), steps
	w.HBM = float64(max((m+n)*k, tiles*depth*load) + m*n*outBytes)
	return append(dst, w), nil
}

func init() { motifs.Register(KernelTritonFP8, TritonFP8) }
