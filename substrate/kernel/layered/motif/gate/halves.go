// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package gate

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelHalves is HPC-Ops's gemm_bf16xfp32 (src/gemm/sm90/gemm_bf16xfp32.cu@ab1a4027): a bf16 by fp32 product on compute
// capability 9 whose weight is stored as two bf16 halves, one matrix instruction for each.
const KernelHalves facts.KernelID = 242

// halvesPerProduct is its products of a weight element.
const halvesPerProduct int64 = 2

// Halves (KernelHalves). Shape: M tokens, N, K; FlagGraph. Instance: Tile (token rows, columns of one consumer warp group, depth
// of a step), Warps the consumer warp groups, Stages, Split. One persistent block an SM walks the tiles of rows by the warp
// groups' columns by split; a split K sums its fp32 partials in the same launch.
func Halves(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k := max(s.M, 1), s.N, s.K
	bm, bn, bk, split := int64(inst.Tile[0]), int64(inst.Tile[1])*int64(inst.Warps), int64(inst.Tile[2]), int64(inst.Split)
	if n <= 0 || k <= 0 || bm <= 0 || bn <= 0 || bk <= 0 || split <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("bf16 by fp32 gemm: %d x %d on %+v", n, k, inst)
	}
	units := motifs.Cdiv(m, bm) * motifs.Cdiv(n, bn) * split
	steps := motifs.Cdiv(motifs.Cdiv(k, bk), split)
	w := motif.NewWork()
	w.Units = float64(units)
	w.Grid = float64(min(units, int64(env.SMs)))
	w.TCBF16 = float64(2 * halvesPerProduct * bm * bn * bk * steps)
	read := (m*k + halvesPerProduct*n*k) * bf16
	w.HBM = float64(read + m*n*fp32)
	w.L2 = max(float64(units*steps*bk*(bm+halvesPerProduct*bn)*bf16+m*n*fp32), w.HBM)
	w.Graph = motifs.Graph(&s)
	motifs.Pipelined(&w, int64(inst.Stages), (bm+halvesPerProduct*bn)*bk*bf16)
	dst = append(dst, w)
	if split > 1 {
		r := reduction(&s, m, n, split, fp32)
		r.Within = true
		dst = append(dst, r)
	}
	return dst, nil
}

func init() { motifs.Register(KernelHalves, Halves) }
