// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/engines/sglang/core/sglang"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

// lengthGroups is the groups by length the pool's server cuts a decode's requests into (sglang.Env.DecodeLengthSplits), from
// the environment its engine block states.
func lengthGroups(in PoolInput) (int, error) {
	args, _, err := argsAndBuild(in)
	if err != nil {
		return 0, err
	}
	env := sglang.DefaultEnv()
	if raw, ok := args["env"]; ok {
		m, isMap := raw.(map[string]any)
		if !isMap {
			return 0, fmt.Errorf("the engine block's env must be a map of variable names to values, got %T", raw)
		}
		if env, err = sglang.EnvFrom(env, m); err != nil {
			return 0, err
		}
	}
	return env.DecodeLengthSplits, nil
}

// stateLengthGroups states the groups on every attention entry of TensorRT-LLM's kernels: its forward_decode sorts the
// requests by the keys they have and launches the kernel once a group, so that one long context holds up its own group alone
// (layers/attention/trtllm_mha_backend.py _run_decode). A decode and a verify run so, a prefill does not. each says that every
// group gathers its own query, page table and lengths and puts its own output back (config.Release.GathersEachGroup).
func stateLengthGroups(ls []plan.LoweredLayer, groups int, each bool) {
	if groups < 2 {
		return
	}
	for i := range ls {
		l := &ls[i]
		if l.Role != plan.RoleAttention || l.KernelImpl.Library != rowTRTAttention.lib || l.KernelImpl.Variant != rowTRTAttention.variant {
			continue
		}
		l.Shape.N = groups
		if each {
			l.Shape.K = shapeflag.GathersEachGroup
		}
	}
}
