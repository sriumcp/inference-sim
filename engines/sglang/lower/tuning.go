// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lower

import (
	"math/bits"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
)

// tuneExperts states what FlashInfer's autotuner timed for its experts at start-up. One dummy decode of as many requests as may
// run fills the tuner's cache up to the power of two at or above its tokens (model_runner.py _flashinfer_autotune and
// _dummy_run, tune_max_num_tokens=next_power_of_2 in moe_runner/flashinfer_trtllm.py), so a prompt's chunk of more tokens finds
// nothing and runs the default configuration. The cache is keyed by the formats, and the target alone is tuned: a drafter's
// experts are served from it where they have the target's format.
func tuneExperts(p *plan.PoolPlan, a *config.ServerArgs, rel config.Release) {
	tuned := map[units.QuantFormat]bool{}
	state := func(ls []plan.LoweredLayer, target bool) {
		for i := range ls {
			l := &ls[i]
			if l.Role != plan.RoleExperts || (forwardRow{l.Primitive, l.KernelImpl.Library, l.KernelImpl.Variant}) != rowTRTExperts || l.Shape.Heads&(shapeflag.Untuned|shapeflag.MegaMoE) != 0 {
				continue
			}
			if a.DisableFlashinferAutotune || a.EnableDeterministicInference || rel.NoRoutedTuning && l.Shape.Heads&shapeflag.SeparateSelection != 0 || !target && rel.NoDraftTuning && !tuned[l.Shape.Format] {
				l.Shape.Heads |= shapeflag.Untuned
				continue
			}
			if target {
				tuned[l.Shape.Format] = true
			}
			rule := shapeflag.TunedAbove
			if rel.TunesPowersOfTwo {
				rule = shapeflag.TunedBelow
			}
			l.Shape.Heads |= rule | shapeflag.DefaultPast
			l.Shape.Window = tunedTokens(a)
		}
	}
	state(p.Forward, true)
	state(p.DraftLayers, false)
}

// defaultRunningRequests is the least that max_running_requests resolves to where it is unstated and the pool is not smaller
// (scheduler.py max_running_requests, model_runner.py init_memory_pool).
const defaultRunningRequests = 2048

// tunedTokens is the largest token count the start-up run timed: the next power of two of the running requests' tokens, each
// request carrying a verify's where a drafter runs.
func tunedTokens(a *config.ServerArgs) int {
	n := defaultRunningRequests
	if a.MaxRunningRequests != nil && *a.MaxRunningRequests > 0 {
		n = *a.MaxRunningRequests
	}
	if a.SpeculativeAlgorithm != nil && a.SpeculativeNumDraftTokens != nil {
		n *= max(*a.SpeculativeNumDraftTokens, 1)
	}
	return 1 << bits.Len(uint(n-1))
}
