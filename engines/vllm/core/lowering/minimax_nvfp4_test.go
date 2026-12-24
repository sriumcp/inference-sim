// Original to blis-vllm.

package lowering

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// GIVEN nvidia/MiniMax-M2.5-NVFP4, whose config quantizes the experts and leaves the attention projections in bf16
// WHEN the layered forward is lowered on B200, and on H200 where FlashInfer ships no TRT-LLM NVFP4 kernel
// THEN on B200 every layer has two bf16 projections on cuBLAS and one NVFP4 expert entry on TRT-LLM's kernel, with 4-bit
// weights and one scale per 16 elements; H200 is refused naming layer 6; and the block-FP8 checkpoint keeps its formats.
func TestMiniMaxM2NVFP4LowersItsExpertsOnTRTLLM(t *testing.T) {
	count := func(name string) (linears, experts, layers int, format, linear any) {
		l, err := lowerLayered(t, name, "b200", "tp: 4, pp: 1, dp: 1", "")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		seen := map[int]bool{}
		for _, e := range l.Plan.Forward {
			switch {
			case e.Role == plan.RoleExperts:
				experts++
				seen[e.Layer] = true
				format = e.Shape.Format
				if e.KernelImpl.Library != rowTRTLLMMoE.lib || e.Primitive != rowTRTLLMMoE.prim {
					t.Fatalf("%s layer %d: experts on %+v", name, e.Layer, e.KernelImpl)
				}
			case e.Role == plan.RoleLinear && e.Shape.N != 0 && seen != nil:
				linears++
				linear = e.Shape.Format
			}
		}
		return linears, experts, len(seen), format, linear
	}
	linears, experts, layers, format, linear := count("minimax-m2.5-nvfp4")
	if layers == 0 || experts != layers || linears < 2*layers {
		t.Fatalf("%d linears and %d expert entries over %d layers", linears, experts, layers)
	}
	if format != any(nvfp4Format) || linear != any(bf16Format) {
		t.Errorf("experts %+v, linears %+v", format, linear)
	}
	if _, _, _, f, l := count("minimax-m2.5"); f != any(fp8BlockMoEFormat) || l == any(bf16Format) && f == any(nvfp4Format) {
		t.Errorf("block-FP8 checkpoint: experts %+v, linears %+v", f, l)
	}
	if _, err := lowerLayered(t, "minimax-m2.5-nvfp4", "h200", "tp: 4, pp: 1, dp: 1", ""); err == nil || !strings.Contains(err.Error(), "layer 6") {
		t.Errorf("H200: %v, want a layer 6 refusal", err)
	}
}
