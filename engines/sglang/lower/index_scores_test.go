// Original to blis-sglang.

package lower

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
)

// GIVEN GLM-5.2 speculating with its own drafter
// WHEN its index is lowered on Blackwell for the releases around each change of DeepGEMM's score kernel, and on Hopper
// THEN the target scores a verify's rows together from v0.5.13 and with the kernel that splits the keys from v0.5.16, the
// drafter scores its rows apart in every release, and Hopper does neither.
func TestIndexScoresFollowTheReleasesKernel(t *testing.T) {
	const base = "mem_fraction_static: 0.85\n" + eagleChain
	scores := func(ls []plan.LoweredLayer) (together, split, n int) {
		for _, l := range ls {
			if p := l.Shape.Window & shapeflag.IndexPart >> shapeflag.IndexPartShift; l.Role != plan.RoleDSAIndexer || p != 0 && p != shapeflag.IndexScores {
				continue
			}
			n++
			together += l.Shape.Window & shapeflag.IndexPairedRows / shapeflag.IndexPairedRows
			split += l.Shape.Window & shapeflag.IndexSplitKeys / shapeflag.IndexSplitKeys
		}
		return
	}
	for _, c := range []struct {
		chip, build     string
		together, split bool
	}{
		{"b200", "v0.5.12", false, false}, {"b200", "v0.5.13", true, false}, {"b200", "v0.5.15", true, false},
		{"b200", "v0.5.16", true, true}, {"b200", "v1.0.0", true, true}, {"h200", "v1.0.0", false, false},
	} {
		cache := "kv_cache_dtype: fp8_e4m3\n"
		if c.chip == "h200" {
			cache = "kv_cache_dtype: bfloat16\n"
		}
		d := pool(t, 8, base+cache+"sglang_build: "+c.build+"\n")
		d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
		l, err := Pool(PoolInput{Deployment: d, Model: catalogGraph(t, "glm-5.2-fp8"), Chip: chipFile(t, c.chip)})
		if err != nil {
			t.Fatalf("%s %s: %v", c.chip, c.build, err)
		}
		together, split, n := scores(l.Plan.Forward)
		if n == 0 || together != n && c.together || together != 0 && !c.together || split != n && c.split || split != 0 && !c.split {
			t.Errorf("%s %s: %d of %d score launches take a verify's rows together and %d split the keys; want all or none: %v, %v", c.chip, c.build, together, n, split, c.together, c.split)
		}
		if together, split, n := scores(l.Plan.DraftLayers); together != 0 || split != n && c.split {
			t.Errorf("%s %s: the drafter's %d score launches: %d take its rows together, %d split the keys", c.chip, c.build, n, together, split)
		}
	}
}
