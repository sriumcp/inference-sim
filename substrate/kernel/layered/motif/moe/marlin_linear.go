// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelMarlinLinear is the dense Marlin GEMM.
const KernelMarlinLinear facts.KernelID = 174

// MarlinLinear is one launch of marlin_gemm (vLLM 93d8f834 csrc/libtorch_stable/quantization/marlin/marlin.cu and
// marlin_template.h, the template of the grouped GEMM without its experts): the weight's tiles over one persistent CTA an
// SM. Shape: M rows, N, K, In fp8 with FlagMicroscaled; FlagGraph. Instance: Tile (block rows, thread_n, thread_k), Warps.
func MarlinLinear(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	bsm, tn, tk := int64(inst.Tile[0]), int64(inst.Tile[1]), int64(inst.Tile[2])
	if bsm <= 0 || tn <= 0 || tk <= 0 || s.M <= 0 || s.N <= 0 || s.K <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("marlin linear: shape %+v on instance %+v, or no SMs", s, inst)
	}
	if s.In != plan.DtypeFP8 {
		return dst, fmt.Errorf("marlin linear: weight type %q has no lowering", s.In)
	}
	num, den, ccNum, ccDen, err := marlinWeight(&s)
	if err != nil {
		return dst, err
	}
	g := grouped{tiles: float64(motifs.Cdiv(s.M, bsm)), active: 1, bm: bsm, rows: bsm, bn: tn, n: s.N, k: s.K,
		aRows: s.M, pairs: s.M, wNum: num, wDen: den, ccNum: ccNum, ccDen: ccDen}
	g.eval()
	w := motif.NewWork()
	if _, err := g.stripes(&w, inst, s.In.Bits(), float64(motifs.Cdiv(s.K, tk)), float64(env.SMs)); err != nil {
		return dst, err
	}
	f, err := g.issued(inst, s.In, true)
	if err != nil {
		return dst, err
	}
	w.CC *= f
	w.HBM, w.L2, w.MMAV2 = g.hbm, max(g.l2, g.hbm), 1
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

func init() { motifs.Register(KernelMarlinLinear, MarlinLinear) }
