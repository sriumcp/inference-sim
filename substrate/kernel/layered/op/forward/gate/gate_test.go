package gate_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/gate"
)

func impl(lv [2]string) plan.KernelImpl {
	return plan.KernelImpl{Library: lv[0], Version: "v", Variant: lv[1], Arch: "sm_90a", CodeHash: "915ec7f6", Toolkit: "cuda"}
}

// GIVEN an fp32-weight gate whose release runs the bf16x3 kernel or F.linear above its bound
// WHEN tokens at and above the bound are lowered
// THEN the router kernel runs up to the bound and the release's kernel above it, at every count when the bound is 0;
// a bound of 0 without F.linear is refused.
func TestGateRunsItsReleasesKernelAboveTheBound(t *testing.T) {
	router := [2]string{"vllm-csrc", "_C.fp32_router_gemm+dsv3_fused_a_gemm"}
	for _, tc := range []struct {
		bound, above, tokens int
		want                 [2]string
	}{
		{24, 0, 24, router}, {24, 0, 25, gate.BF16x3},
		{32, shapeflag.AboveLinear, 32, router}, {32, shapeflag.AboveLinear, 33, gate.Linear},
		{0, shapeflag.AboveLinear, 1, gate.Linear}, {0, 0, 1, [2]string{}},
	} {
		l := plan.LoweredLayer{Role: plan.RoleGateFP32, KernelImpl: impl(router), Shape: plan.PrimitiveShape{M: tc.bound, N: 256, K: 3072, Heads: tc.above}}
		o, err := forward.New(&plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{impl(gate.BF16x3), impl(gate.Linear)}})
		if err != nil {
			t.Fatal(err)
		}
		ps, err := o.Counts(&l, &op.Counts{Tokens: tc.tokens, Padded: tc.tokens}, nil)
		if tc.want[0] == "" {
			if err == nil {
				t.Errorf("bound %d above %d: accepted, want a refusal", tc.bound, tc.above)
			}
			continue
		}
		if err != nil || len(ps) != 1 {
			t.Fatalf("bound %d above %d at %d tokens: %d launches, %v", tc.bound, tc.above, tc.tokens, len(ps), err)
		}
		if r := o.Rows()[ps[0].Row]; r.Library != tc.want[0] || r.Variant != tc.want[1] {
			t.Errorf("bound %d above %d at %d tokens: row %s %s, want %v", tc.bound, tc.above, tc.tokens, r.Library, r.Variant, tc.want)
		}
	}
}
