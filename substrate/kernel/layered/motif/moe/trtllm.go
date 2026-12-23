// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). FlashInfer's TRT-LLM generated routed experts on compute
// capability 10, cited at flashinfer v0.7.6.post1.

package moe

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// trtRate is the generated kernel's step rate for one operand format, in SM clocks: Step for one 128 x n x depth
// tensor instruction with n at most 32 token rows, Wide the factor at 64 rows, CTA a work tile's fixed cost, Fixed
// the routing and permutation launches of the layer. Depth is the instruction's depth in elements, which the
// cubins' names state (m128xNx16 for bf16 activations, m128xNx32 for fp8).
type trtRate struct {
	Depth                  int64
	Step, Wide, CTA, Fixed float64
}

// The rates are fitted on B200 rows only (AISimulate, vllm 0.25.0 moe_perf, balanced routing, commit 8ae6b658:
// 324, 3537 and 324 rows); the other Blackwell chips are predicted (h100-zero-refit/trt4.py). fixed is in
// microseconds there; here in clocks at the 1.965 GHz the fit used.
var trtRates = map[plan.Dtype]map[plan.Dtype]trtRate{
	plan.DtypeMXFP4: {
		plan.DtypeBF16: {Depth: 16, Step: 32.55, Wide: 3.47, CTA: 2172, Fixed: 8901},
		plan.DtypeFP8:  {Depth: 32, Step: 5.70, Wide: 8.00, CTA: 376, Fixed: 23207},
	},
	plan.DtypeFP8: {plan.DtypeFP8: {Depth: 32, Step: 12.24, Wide: 7.18, CTA: 10, Fixed: 12026}},
}

// TRTTuned, in the instance's Algo, is a launch FlashInfer's autotuner chose. The untuned rows the rates are
// fitted on run a one-CTA configuration whose 64-row step is Wide times a 32-row one. The tuner times every
// configuration, two-CTA ones included. No public row measures one, so it is priced by assumption: no slower than
// Step, and the tensor pipe at its peak.
const TRTTuned = 1

// TRTTunedTile is the tile the tuner's timing prefers among candidates: the least total compute, each tile's step
// the longer of the fixed Step and its rows at the tensor pipe's peak operations per clock.
func TRTTunedTile(r Routing, in, out plan.Dtype, opsPerClock float64, candidates []int64) int64 {
	rate, best, cost := trtRates[in][out], candidates[0], math.Inf(1)
	for _, n := range candidates {
		if c := r.Tiles(n) * max(rate.Step, float64(2*trtTileM*n*16)/opsPerClock); c < cost {
			best, cost = n, c
		}
	}
	return best
}

func roundUpTo(x, m int64) int64 { return (x + m - 1) / m * m }

// trtTileM is the output rows of a work tile (the cubins' t128xNx256).
const trtTileM = 128

// TRTLLM is the routed experts as FlashInfer launches them (csrc/trtllm_fused_moe_runner.cu Runner::run): routing,
// the gate-up GEMM, the down GEMM, the reduction. Shape: M tokens, N the per-rank intermediate, K the hidden size,
// Batch top_k, Groups experts, In the weight type, Out the activation type. Instance: Tile[1] the token rows of a
// work tile. A tile rereads its expert's weights through L2; HBM is read once per active expert.
func TRTLLM(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	n := int64(inst.Tile[1])
	rate, ok := trtRates[s.In][s.Out]
	if !ok || n <= 0 || s.N <= 0 || s.K <= 0 || s.Batch <= 0 || s.Groups <= 0 {
		return dst, fmt.Errorf("trtllm experts: tile %d, weight %q, activation %q, shape %+v", n, s.In, s.Out, s)
	}
	r := Routing{T: max(s.M, 1), E: s.Groups, L: s.Groups / max(EPOf(s.Flags), 1), K: s.Batch, A: s.Alike, Spread: s.Spread}
	bytes := 1.0
	if s.In == plan.DtypeMXFP4 {
		num, den, err := weightBytes(s.In)
		if err != nil {
			return dst, err
		}
		bytes = float64(num) / float64(den)
	}
	tiles, active, sms, graph := r.Tiles(n), r.Active(), float64(env.SMs), motifs.Graph(&s)
	step := rate.Step
	if n > 32 && inst.Algo != TRTTuned {
		step *= rate.Wide
	}
	head := motif.NewWork()
	head.Grid, head.Units, head.Occ, head.Clocks, head.Graph = 1, 1, 1, rate.Fixed, graph
	dst = append(dst, head)
	for _, g := range [2][2]int64{{2 * s.N, s.K}, {s.K, s.N}} { // output rows, depth
		units := tiles * float64(motifs.Cdiv(g[0], trtTileM))
		w := motif.NewWork()
		w.Grid, w.Units, w.Occ, w.Graph = max(units, 1), max(units, 1), 1, graph
		w.Clocks = float64(motifs.Cdiv(g[1], rate.Depth))*step + rate.CTA
		if inst.Algo == TRTTuned {
			// The tuned configuration is bounded by the tensor pipe at its datasheet rate (θ's efficiency).
			ops := float64(2 * trtTileM * n * roundUpTo(g[1], rate.Depth))
			if s.Out == plan.DtypeFP8 {
				w.TCFP8 = ops
			} else {
				w.TCBF16 = ops
			}
		}
		// The expected tile count is an average, so the last wave is charged by its fill.
		w.Skew = max(units/sms, 1) / math.Ceil(max(units/sms, 1))
		w.HBM = active * float64(g[0]*g[1]) * bytes
		dst = append(dst, w)
	}
	// The intermediate rows written and read, the output rows written and gathered.
	tail := motif.NewWork()
	tail.Grid, tail.Units, tail.Occ, tail.Graph = sms, sms, 1, graph
	tail.HBM = r.LocalPairs() * float64(s.K*3*bf16+s.N*2*bf16)
	return append(dst, tail), nil
}
