// Original to blis-vllm.

package lowering

import (
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// graphsOf is the plan's launch mode for decode and other steps.
func graphsOf(t *testing.T, at where, s vllmsettings.Settings) [2]string {
	t.Helper()
	low := lowered(t, at, s)
	return [2]string{string(low.Plan.Graphs.Decode), string(low.Plan.Graphs.Other)}
}

// compilation_config.mode resolves as VllmConfig does at 3b3ffc97 (inference-sim/inference-sim#2617):
// a mode other than VLLM_COMPILE drops the piecewise half of cudagraph_mode (vllm/config/vllm.py:1250-1268,
// compilation.py:190-195) unless breakable CUDA graphs run, which an architecture takes by default
// (vllm.py:99-143, 936-960) or VLLM_USE_BREAKABLE_CUDAGRAPH states. Unstated, the plan is today's.
func TestCompilationModeResolvesAsVllmConfig(t *testing.T) {
	gptoss := where{"gpt-oss-120b", "h200", "tp: 4, pp: 1, dp: 1"}
	dsv4 := where{"deepseek-v4-pro", "h200", "tp: 8, pp: 1, dp: 1"}
	fp := vllmsettings.Settings{CUDAGraphMode: "FULL_AND_PIECEWISE"}
	with := func(s vllmsettings.Settings, mode, env string) vllmsettings.Settings {
		s.CompilationMode, s.BreakableCUDAGraph = mode, env
		return s
	}
	base := graphsOf(t, gptoss, fp)
	for _, tc := range []struct {
		name string
		at   where
		s    vllmsettings.Settings
		same bool // the launch modes equal the unstated plan's
	}{
		{"VLLM_COMPILE stated", gptoss, with(fp, "VLLM_COMPILE", ""), true},
		{"3 stated", gptoss, with(fp, "3", ""), true},
		{"NONE on a torch.compile model", gptoss, with(fp, "NONE", ""), false},
		{"0 on a torch.compile model", gptoss, with(fp, "0", ""), false},
		{"NONE with breakable graphs stated", gptoss, with(fp, "NONE", "1"), true},
		{"NONE on a breakable-by-default model", dsv4, with(fp, "NONE", ""), true},
		{"NONE on a breakable model that opts out", dsv4, with(fp, "NONE", "0"), false},
	} {
		ref := base
		if tc.at != gptoss {
			ref = graphsOf(t, tc.at, fp)
		}
		got := graphsOf(t, tc.at, tc.s)
		if (got == ref) != tc.same {
			t.Errorf("%s: graphs %v, unstated %v; want same=%v", tc.name, got, ref, tc.same)
		}
		if !tc.same && got != [2]string{ref[0], string(plan.LaunchEager)} {
			t.Errorf("%s: graphs %v, want FULL_DECODE_ONLY's (decode graph %s, other eager)", tc.name, got, ref[0])
		}
	}
	// Unstated, nothing is noted or overridden: the plan is byte for byte today's.
	if a, b := lowered(t, gptoss, fp), lowered(t, gptoss, fp); !reflect.DeepEqual(a.Notes, b.Notes) {
		t.Fatal("lowering is not deterministic")
	}
	for _, n := range lowered(t, gptoss, fp).Notes {
		if n.Name == "compilation_config.mode" {
			t.Errorf("an unstated mode is noted: %+v", n)
		}
	}
}

// PIECEWISE without torch.compile and without breakable graphs runs no graph at all (without_piecewise).
func TestCompilationModeNoneTurnsPiecewiseOff(t *testing.T) {
	at := where{"gpt-oss-120b", "h200", "tp: 4, pp: 1, dp: 1"}
	got := graphsOf(t, at, vllmsettings.Settings{CUDAGraphMode: "PIECEWISE", CompilationMode: "none"})
	if got != [2]string{string(plan.LaunchEager), string(plan.LaunchEager)} {
		t.Errorf("PIECEWISE + NONE: %v, want eager both", got)
	}
}
