// Original to blis-sglang.

package lower

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// GIVEN Mistral-Large-3's two compressed-tensors checkpoints on a B200 node
// WHEN the pool is resolved and lowered with the flags of SGLang's own benchmark
// THEN the checkpoint's method names the quantization, SGLang chooses the experts, the cache is bf16 and no fused all-reduce or
// prefill graph is enabled, as Pixtral's class has neither; and the settings whose code was not read are refused.
func TestMistralLarge3LowersAsPixtralsClass(t *testing.T) {
	const flags = "attention_backend: trtllm_mla\nmoe_runner_backend: flashinfer_trtllm\n"
	for _, name := range []string{"mistral-large-3-675b-instruct-2512", "mistral-large-3-675b-instruct-2512-nvfp4"} {
		in := PoolInput{Deployment: pool(t, 8, flags), Model: catalogGraph(t, name), Chip: chipFile(t, "b200")}
		res, err := Resolve(in)
		if err != nil {
			t.Fatal(err)
		}
		if q := res.Args.Quantization; q == nil || *q != "compressed-tensors" || res.Args.FlashinferAllreduceFusionBackend != nil {
			t.Errorf("%s: quantization %v, all-reduce fusion %v", name, q, res.Args.FlashinferAllreduceFusionBackend)
		}
		low, err := Pool(in)
		if err != nil {
			t.Fatal(err)
		}
		if p := low.Plan; p.MoE.Routing != plan.RoutingSeparate || p.Cache.ElementBytes != 2 || p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other == plan.LaunchPiecewise {
			t.Errorf("%s: routing %s, cache of %v bytes, graphs %+v", name, p.MoE.Routing, p.Cache.ElementBytes, p.Graphs)
		}
		for setting, want := range map[string]string{"kv_cache_dtype: fp8_e4m3\n": "bf16 cache", "fp8_gemm_runner_backend: cutlass\n": "fp8_gemm_runner_backend",
			"cuda_graph_backend_prefill: breakable\n": "captured prefills"} {
			in.Deployment = pool(t, 8, flags+setting)
			if _, err := Pool(in); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s with %s: %v, want a refusal naming %q", name, setting, err, want)
			}
		}
	}
}
