package latencykernel

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
)

// checkPricingCore honours the deployment's pricing block (DESIGN_R4 D4). The standard core, the
// default, is k itself and nothing changes. The layered core (substrate/kernel/layered) is built
// over k, which keeps every method that is not step time; until workstream W4 supplies its
// Layers 2-5 (and plumbs the registry's layered θ, dataset.Registry.Layered), building it
// refuses, naming the first missing layer, and the run stops: there is no fallback.
//
// W4's hook: return the built *layered.Core as the pool's kernel.Kernel from here (both engines
// construct their kernel through NewGrouped).
func checkPricingCore(in Inputs, k *Kernel) error {
	if in.Deployment == nil || in.Deployment.PricingCore() != deployment.PricingLayered {
		return nil
	}
	var p *plan.PoolPlan
	if in.Lowered != nil {
		p = &in.Lowered.Plan
	}
	_, err := layered.New(layered.Inputs{Base: k, Plan: p, Chip: in.Chip, Fabric: in.Fabric})
	return err
}
