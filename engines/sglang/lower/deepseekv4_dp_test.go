// Original to blis-sglang.

package lower

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
)

// v4Parallel is DeepSeek-V4-Pro on dp data-parallel ranks of one GPU each, its experts split over them.
func v4Parallel(t *testing.T, chip string, dp int, extra string) (*plan.PoolPlan, error) {
	t.Helper()
	d := pool(t, 1, "mem_fraction_static: 0.88\nattention_backend: dsv4\nmax_running_requests: 64\nchunked_prefill_size: 32768\n"+extra)
	d.Pools[0].Parallel = deployment.Parallelism{TP: 1, PP: 1, DP: dp, EnableExpertParallel: true}
	d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
	l, err := Pool(PoolInput{Deployment: d, Model: catalogGraph(t, "deepseek-v4-pro"), Chip: chipFile(t, chip)})
	if err != nil {
		return nil, err
	}
	return &l.Plan, nil
}

// GIVEN DeepSeek-V4-Pro on eight data-parallel ranks at v0.5.17, drafting, with and without MegaMoE
// WHEN it is lowered THEN without an all-to-all each layer's experts, the drafter's too, stand between one gather of the
// ranks' rows and one reduce-scatter, each rank holding every row already and a share of the shared expert; with MegaMoE no
// layer gathers, and every rank runs its rows' shared expert whole; neither adds a rank's attention output to another's.
func TestDeepSeekV4UnderDataParallelismGathersOrRunsMegaMoE(t *testing.T) {
	const build = "sglang_build: v0.5.17\n" + eagleChain
	gathered, err := v4Parallel(t, "b300", 8, build)
	if err != nil {
		t.Fatal(err)
	}
	mega, err := v4Parallel(t, "b300", 8, build+"moe_a2a_backend: megamoe\n")
	if err != nil {
		t.Fatal(err)
	}
	whole := ofRole(mega.Forward, plan.RoleGatedMLP)[0].Shape.N
	for _, part := range []struct{ gathered, mega []plan.LoweredLayer }{{gathered.Forward, mega.Forward}, {gathered.DraftLayers, mega.DraftLayers}} {
		experts := ofRole(part.gathered, plan.RoleExperts)
		open := 0
		for _, l := range part.gathered {
			switch l.Role {
			case plan.RoleDPGather:
				open++
			case plan.RoleDPScatter:
				open--
				if l.Shape.M == 0 {
					t.Errorf("layer %d scatters by its gather's mode, not in one reduce-scatter", l.Layer)
				}
			case plan.RoleExperts:
				if open != 1 || l.Shape.Heads&shapeflag.OwnTokens == 0 || l.Shape.KVHeads != 8 {
					t.Errorf("layer %d's experts over %d ranks, %d gathers open, bits %b", l.Layer, l.Shape.KVHeads, open, l.Shape.Heads)
				}
			case plan.RoleGatedMLP:
				if 8*l.Shape.N != whole {
					t.Errorf("layer %d's shared expert is %d wide on a rank, whole it is %d", l.Layer, l.Shape.N, whole)
				}
			}
		}
		if own := ofRole(part.mega, plan.RoleExperts); len(own) != len(experts) || len(experts) == 0 || own[0].Shape.Heads&shapeflag.MegaMoE == 0 {
			t.Errorf("%d layers of experts gathered, %d on MegaMoE", len(experts), len(own))
		}
		for _, l := range part.mega {
			if (l.Role == plan.RoleDPGather || l.Role == plan.RoleDPScatter) && l.Shape.M != 1 {
				t.Errorf("layer %d gathers beside MegaMoE", l.Layer)
			}
		}
		if n := len(ofRole(part.gathered, plan.RoleAllReduce)) + len(ofRole(part.mega, plan.RoleAllReduce)); n != 0 {
			t.Errorf("%d all-reduces among ranks that share no tensor", n)
		}
	}
}

// GIVEN the settings of MegaMoE's records
// WHEN 4-bit activations are asked for THEN the experts' entry states them and nothing else changes; asked for without
// MegaMoE, or MegaMoE asked for without split experts, THEN the pool is refused.
func TestDeepSeekV4MegaMoESettings(t *testing.T) {
	const build = "sglang_build: v0.5.19\nmoe_a2a_backend: megamoe\n"
	wide, err := v4Parallel(t, "b200", 8, build)
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := v4Parallel(t, "b200", 8, build+"enable_w4a4_mxfp4_megamoe: true\n")
	if err != nil {
		t.Fatal(err)
	}
	for i, l := range narrow.Forward {
		x := wide.Forward[i]
		if l.Role == plan.RoleExperts {
			if l.Shape.HeadDim == x.Shape.HeadDim {
				t.Fatalf("layer %d's experts take the same activations", l.Layer)
			}
			l.Shape.HeadDim = x.Shape.HeadDim
		}
		if l.Shape != x.Shape || l.Role != x.Role || l.KernelImpl != x.KernelImpl {
			t.Errorf("launch %d: %+v, with 4-bit activations %+v", i, x, l)
		}
	}
	if _, err := v4Parallel(t, "b200", 8, "sglang_build: v0.5.19\nenable_w4a4_mxfp4_megamoe: true\n"); err == nil {
		t.Error("4-bit activations without MegaMoE are taken")
	}
	if _, err := v4Layered(t, "b200", build); err == nil {
		t.Error("MegaMoE is taken on a tensor-parallel pool")
	}
}
