// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lowering

import (
	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

// tuneMaxNumTokens is FlashInfer's default tune_max_num_tokens, which vLLM's classes for other formats than MXFP4 leave as it is.
const tuneMaxNumTokens = 8192

// tuneExperts states what FlashInfer's autotuner timed for its experts at start-up (model_executor/warmup/kernel_warmup.py
// flashinfer_autotune): the token counts of FlashInfer's list up to the class's tune_max_num_tokens. A step of more tokens runs
// the largest one's configuration (map_to_tuning_buckets takes the lesser).
func tuneExperts(p *plan.PoolPlan, build engineconfig.Runs) {
	for _, ls := range [][]plan.LoweredLayer{p.Forward, p.DraftLayers} {
		for i := range ls {
			l := &ls[i]
			if l.Role != plan.RoleExperts || (forwardRow{l.Primitive, l.KernelImpl.Library, l.KernelImpl.Variant}) != rowTRTLLMMoE || l.Shape.Heads&(shapeflag.Untuned|shapeflag.MegaMoE) != 0 {
				continue
			}
			switch {
			case build.UntunedExperts:
				l.Shape.Heads |= shapeflag.Untuned
				continue
			case build.TunesPowersOfTwo:
				l.Shape.Heads |= shapeflag.TunedBelow
			default:
				l.Shape.Heads |= shapeflag.TunedAbove
			}
			l.Shape.Window = tuneMaxNumTokens
			if build.TunesToCapture && l.Shape.Format == mxfp4Format && p.Graphs.Ceiling > 0 {
				l.Shape.Window = int(p.Graphs.Ceiling)
			}
		}
	}
}
