package lowering

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// vLLM runs some architectures on breakable CUDA graphs by default (its own list). The lowering
// states that to the cost model, which prices each attention layer's eager region; a model
// that compiles piecewise is not on the list.
func TestTheLoweringStatesWhichArchitecturesRunBreakableGraphs(t *testing.T) {
	for _, c := range []struct {
		name string
		at   where
		want bool
	}{
		{"MiniMax-M3", where{"minimax-m3-nvfp4", "b200", "tp: 4, pp: 1, dp: 1"}, true},
		{"MiniMax-M2.7", where{"minimax-m2.7", "b200", "tp: 4, pp: 1, dp: 1"}, false},
		{"gpt-oss-120b", where{"gpt-oss-120b", "b200", "tp: 4, pp: 1, dp: 1"}, false},
	} {
		l := lowered(t, c.at, vllmsettings.Settings{})
		if l.Plan.Graphs.Breakable != c.want {
			t.Errorf("%s: Graphs.Breakable is %v, want %v", c.name, l.Plan.Graphs.Breakable, c.want)
		}
	}
}
