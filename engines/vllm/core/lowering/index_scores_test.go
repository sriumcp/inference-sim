package lowering

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

// GIVEN DeepSeek-V4-Pro under vLLM's pin and under the last release before DeepGEMM's later index kernel
// WHEN it is lowered on Blackwell and on Hopper
// THEN only the pin on Blackwell scores the cached keys in the later kernel's splits.
func TestIndexScoresFollowDeepGEMMsPin(t *testing.T) {
	for _, c := range []struct {
		chip, build string
		splits      bool
	}{{"b200", "", true}, {"b200", engineconfig.BuildDeepSeekV4v026, false}, {"b200", engineconfig.BuildDeepSeekV4v020, false}, {"h200", "", false}} {
		eng := "{}"
		if c.build != "" {
			eng = "{vllm_build: " + c.build + "}"
		}
		p, err := lowerLayeredWith(t, "deepseek-v4-pro", c.chip, "tp: 8, pp: 1, dp: 1", eng, "")
		if err != nil {
			t.Fatalf("%s %q: %v", c.chip, c.build, err)
		}
		scores := 0
		for _, e := range p.Plan.Forward {
			if e.Role != plan.RoleSparseIndexer {
				continue
			}
			scores++
			if got := e.Shape.Window&shapeflag.SplitKeys != 0; got != c.splits {
				t.Errorf("%s %q, layer %d: scores keys in splits: %v, want %v", c.chip, c.build, e.Layer, got, c.splits)
			}
		}
		if scores == 0 {
			t.Errorf("%s %q: no layer scores an index", c.chip, c.build)
		}
	}
}
