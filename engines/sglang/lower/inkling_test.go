// Original to blis-sglang.

package lower

import (
	"reflect"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

const inklingBlock = "trust_remote_code: true\nquantization: modelopt_fp4\nattention_backend: fa4\npage_size: 128\nfp4_gemm_runner_backend: flashinfer_trtllm\n" +
	"moe_runner_backend: flashinfer_trtllm_routed\nenable_torch_symm_mem: true\n"

// inklingSteps are steps on either side of each band: whether they hold a prompt, and their tokens.
var inklingSteps = []struct {
	prompt bool
	tokens int64
}{{false, 1}, {false, 4}, {false, 16}, {false, 96}, {false, 128}, {true, 64}, {true, 3071}, {true, 3072}, {true, 8192}}

// GIVEN Inkling on eight B200 as SGLang's nightly benchmark serves it
// WHEN a step of any band runs its forward
// THEN every layer attends once with a bias over 512 positions where it is windowed and over 1024 where it is not; the routed
// experts of 63 layers run TRT-LLM's kernel and those of the one left in bf16 the model's own Triton functions; the ranks'
// outputs are summed once for the embedding and twice a layer; and every sum of a layer is convolved and normed exactly once,
// inside the all-reduce where the step's band fuses them.
func TestInklingForwardSumsConvolvesAndNormsOnceInEveryBand(t *testing.T) {
	p, err := layeredForward(t, "inkling-nvfp4", "b200", 8, inklingBlock)
	if err != nil {
		t.Fatal(err)
	}
	const layers = 66
	for _, s := range inklingSteps {
		n := map[string]int{}
		norms, convolved := 0, 0
		for _, l := range p.Forward {
			if !l.When.Holds(s.prompt, s.tokens) {
				continue
			}
			switch l.Role {
			case plan.RoleAttention:
				if want := map[bool]int{true: 512, false: 1024}[l.Shape.Window > 0]; l.Shape.Spread != want || l.KernelImpl.Variant != rowFA4.variant {
					t.Errorf("layer %d: a bias over %d positions on %s, want %d", l.Layer, l.Shape.Spread, l.KernelImpl.Variant, want)
				}
				n["attention"]++
			case plan.RoleExperts:
				if l.KernelImpl.Variant == rowTritonMoE.variant && l.KernelImpl.Version != dispatch.InklingMoE {
					t.Errorf("layer %d: the bf16 experts run SGLang's shared Triton kernel (%s)", l.Layer, l.KernelImpl.Version)
				}
				n[l.KernelImpl.Variant]++
			case plan.RoleGateFP32, plan.RoleRouter:
				n["gate"]++
			case plan.RoleAllReduce:
				n["sum"]++
			case plan.RoleAllReduceNorm:
				norms++
				if l.Shape.K > 0 {
					n["sum"]++
					convolved++
				}
			case plan.RoleTokenStream:
				if l.Shape.N == 6144 && l.Shape.Heads == convTapOps*inklingConvWidth {
					convolved++
				}
			}
		}
		want := map[string]int{"attention": layers, rowTRTExperts.variant: 63, rowTritonMoE.variant: 1, "gate": 64, "sum": 1 + 2*layers}
		if !reflect.DeepEqual(n, want) || norms != 1+2*layers || convolved != 2*layers {
			t.Errorf("prompt %t, %d tokens: %v, %d norms and %d convolutions of an output; want %v, %d and %d", s.prompt, s.tokens, n, norms, convolved, want, 1+2*layers, 2*layers)
		}
	}
}

// GIVEN the same forward
// WHEN an entry runs beside the main stream
// THEN the first entry after it on the main stream waits for it, in every band.
func TestInklingStreamsMeetAgain(t *testing.T) {
	p, err := layeredForward(t, "inkling-nvfp4", "b200", 8, inklingBlock)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range inklingSteps {
		apart := 0
		for _, l := range p.Forward {
			side := l.Stream > 0 || l.Role == plan.RoleGatedMLP && l.Shape.M > 0
			switch {
			case !l.When.Holds(s.prompt, s.tokens):
			case side:
				apart++
			case apart > 0 && !l.Join:
				t.Fatalf("prompt %t, %d tokens, layer %d: %s follows %d entries of the other stream without waiting for them", s.prompt, s.tokens, l.Layer, l.Role, apart)
			default:
				apart = 0
			}
		}
	}
}

// GIVEN settings and widths whose code was not read for this model WHEN its forward is lowered THEN each is refused by name.
func TestInklingForwardRefusesWhatWasNotRead(t *testing.T) {
	for _, c := range []struct {
		chip, drop, add, want string
		tp                    int
	}{
		{"b200", "", "", "eight tensor-parallel ranks", 4},
		{"b200", "enable_torch_symm_mem: true\n", "", "--enable-torch-symm-mem", 8},
		{"b200", "", "kv_cache_dtype: fp8_e4m3\n", "bf16 cache", 8},
		{"b200", "", "enable_deterministic_inference: true\n", "enable_deterministic_inference", 8},
		{"b200", "", "cuda_graph_backend_prefill: breakable\n", "prefill graphs", 8},
		{"b200", "", "enable_scattered_sconv: true\n", "enable_scattered_sconv", 8},
		{"b200", "moe_runner_backend: flashinfer_trtllm_routed\n", "", "moe_runner_backend=auto", 8},
		{"h200", "", "", "chip=sm90", 8},
	} {
		block := strings.Replace(inklingBlock, c.drop, "", 1) + c.add
		if _, err := layeredForward(t, "inkling-nvfp4", c.chip, c.tp, block); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s tp %d without %q with %q: err %v, want a refusal naming %q", c.chip, c.tp, c.drop, c.add, err, c.want)
		}
	}
}

// GIVEN the bf16 checkpoint, whose routed experts run another kernel, and the NVFP4 one outside the layered core, which alone
// prices the convolutions and the bias the graph does not state WHEN a pool is lowered THEN each is refused by name.
func TestInklingIsRefusedWhereItsForwardIsNotStated(t *testing.T) {
	if _, err := layeredForward(t, "inkling", "b200", 8, strings.Replace(inklingBlock, "quantization: modelopt_fp4\n", "", 1)); err == nil || !strings.Contains(err.Error(), "NVFP4 experts") {
		t.Errorf("bf16 checkpoint: %v", err)
	}
	if _, err := Pool(PoolInput{Deployment: pool(t, 8, inklingBlock), Model: catalogGraph(t, "inkling-nvfp4"), Chip: chipFile(t, "b200")}); err == nil || !strings.Contains(err.Error(), "outside the layered core") {
		t.Errorf("standard core: %v", err)
	}
}

// A request's convolution states are three rows of every layer's six streams (mamba2_cache_params, configs/inkling.py): twice
// a full layer's 128 key columns on a rank, twice a windowed one's 256 and twice the 6144 of the hidden state, in bf16,
// whatever --mamba-ssm-dtype says of a temporal state the model has not. The window SGLang sizes its pools from is the
// configuration's less one.
func TestInklingStateAndWindow(t *testing.T) {
	g := catalogGraph(t, "inkling-nvfp4")
	bf := "bfloat16"
	for _, d := range []*string{nil, &bf} {
		if got, err := StatePerRequestBytes(g, 8, d); err != nil || got != 66*3*2*(2*128+2*256+2*6144) {
			t.Errorf("state %d bytes, %v", got, err)
		}
	}
	if w := SlidingWindowSize(g); w != 511 {
		t.Errorf("sliding window %d, want 511", w)
	}
}

// GIVEN the routed experts WHEN the plan states them THEN only the packed identifiers reach TRT-LLM's kernel: the entry asks for no selection of its own.
func TestInklingExpertsTakeTheGatesChoice(t *testing.T) {
	p, err := layeredForward(t, "inkling-nvfp4", "b200", 8, inklingBlock)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range p.Forward {
		if l.Role == plan.RoleExperts && l.Shape.Heads&shapeflag.SeparateSelection != 0 {
			t.Fatalf("layer %d selects its experts again", l.Layer)
		}
	}
}
