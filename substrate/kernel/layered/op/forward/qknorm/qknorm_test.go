package qknorm_test

import (
	"slices"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/qknorm"
)

func impl(lv [2]string) plan.KernelImpl {
	return plan.KernelImpl{Library: lv[0], Version: "v", Variant: lv[1], Arch: "sm_90a", CodeHash: "915ec7f6", Toolkit: "cuda"}
}

// GIVEN a tensor-parallel q/k norm whose entry runs the fused Lamport kernel, or Inductor kernels
// WHEN a few tokens and more than the fused kernel takes are lowered
// THEN the fused kernel runs alone up to its limit, and otherwise the variance, the all-reduce and the scaling run.
func TestQKNormFallsBackWithoutAFusedKernel(t *testing.T) {
	fused, triton := impl([2]string{"vllm-csrc", "_C_stable_libtorch[other]"}), impl(qknorm.Triton)
	three := []dispatch.ProblemKind{dispatch.ProblemReduction, dispatch.ProblemCollective, dispatch.ProblemReduction}
	for _, tc := range []struct {
		impl   plan.KernelImpl
		tokens int
		want   []dispatch.ProblemKind
	}{
		{fused, 4, []dispatch.ProblemKind{dispatch.ProblemCollective}},
		{triton, 4, three},
		{fused, qknorm.MaxFusedTokens + 1, three},
	} {
		l := plan.LoweredLayer{Role: plan.RoleQKNorm, KernelImpl: tc.impl, Shape: plan.PrimitiveShape{N: 1792}, Collective: &plan.Collective{Group: 4}}
		o, err := forward.New(&plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{triton, impl(qknorm.AllReduce)}})
		if err != nil {
			t.Fatal(err)
		}
		ps, err := o.Counts(&l, &op.Counts{Tokens: tc.tokens, Padded: tc.tokens}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got []dispatch.ProblemKind
		for _, p := range ps {
			got = append(got, p.Desc.Kind)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s at %d tokens: launches of kinds %v, want %v", tc.impl.Variant, tc.tokens, got, tc.want)
		}
	}
}
