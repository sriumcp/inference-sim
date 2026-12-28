// Original to blis-sglang.

package lower

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
)

// SGLang c4af57ff serves MiniMax-M3 (MiniMaxM3SparseForConditionalGeneration) in bf16 and MXFP8 on the H200
// and the B200 (the oracle's cases minimaxm3-*); BLIS refused the architecture. Each checkpoint now resolves to
// what SGLang resolves (FA3 on Hopper, FA4 on SM100, page size 128; Triton experts for bf16, DeepGEMM for MXFP8
// on SM100) and lowers with SGLang's own top-k selecting the experts.
func TestMiniMaxM3LowersUnderTheBackendsSGLangResolves(t *testing.T) {
	for _, tc := range []struct {
		model, chip, attention, runner string
		experts                        plan.KernelImpl
	}{
		{"minimax-m3", "h200", "fa3", "triton", plan.ExpertsTriton},
		{"minimax-m3", "b200", "fa4", "triton", plan.ExpertsTriton},
		{"minimax-m3-mxfp8", "b200", "fa4", "deep_gemm", plan.KernelImpl{Library: "deep_gemm"}},
	} {
		in := PoolInput{Deployment: pool(t, 8, "mem_fraction_static: 0.85\ndisable_radix_cache: true\n"),
			Model: catalogGraph(t, tc.model), Chip: chipFile(t, tc.chip)}
		res, err := Resolve(in)
		if err != nil {
			t.Fatalf("%s on %s: %v", tc.model, tc.chip, err)
		}
		a := res.Args
		if a.AttentionBackend == nil || *a.AttentionBackend != tc.attention || a.PageSize == nil || *a.PageSize != 128 || a.MoeRunnerBackend != tc.runner {
			t.Errorf("%s on %s: attention %v page %v runner %q, SGLang resolves %s, 128, %s", tc.model, tc.chip, a.AttentionBackend, a.PageSize, a.MoeRunnerBackend, tc.attention, tc.runner)
		}
		low, err := Pool(in)
		if err != nil {
			t.Fatalf("%s on %s: %v", tc.model, tc.chip, err)
		}
		if low.Plan.MoE.Experts != tc.experts || low.Plan.MoE.Routing != plan.RoutingSeparate {
			t.Errorf("%s on %s: experts %+v routing %q, want %+v with SGLang's own top-k", tc.model, tc.chip, low.Plan.MoE.Experts, low.Plan.MoE.Routing, tc.experts)
		}
	}
}

// On Hopper SGLang resolves an MXFP8 checkpoint to FlashInfer's TRT-LLM runner, whose kernels are built for SM100
// alone: the server is refused by name and not priced as a kernel that part cannot run.
func TestMiniMaxM3MXFP8OnHopperIsRefusedByName(t *testing.T) {
	_, err := Pool(PoolInput{Deployment: pool(t, 8, "mem_fraction_static: 0.85\ndisable_radix_cache: true\n"),
		Model: catalogGraph(t, "minimax-m3-mxfp8"), Chip: chipFile(t, "h200")})
	if !isNotLowered(err) {
		t.Fatalf("MiniMax-M3 MXFP8 on an H200: %v, want a refusal by name", err)
	}
}

// GIVEN MiniMax-M3.1-Flash, whose gate SGLang keeps in bf16 (minimax_m3.py _compute_router_logits, SGLANG_OPT_USE_BF16_ROUTER_GEMM)
// WHEN it is lowered for the layered core
// THEN every layer with routed experts routes once, at few tokens and at many, on weights of 16 bits, half of what a 32-bit gate reads.
func TestMiniMaxM3RoutesOnSixteenBitWeights(t *testing.T) {
	d := pool(t, 4, "moe_runner_backend: flashinfer_trtllm_routed\n")
	d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
	low, err := Pool(PoolInput{Deployment: d, Model: catalogGraph(t, "minimax-m3.1-flash"), Chip: chipFile(t, "b200")})
	if err != nil {
		t.Fatal(err)
	}
	for _, tokens := range []int{1, 16, 17, 4096} {
		gates, experts := 0, 0
		for _, l := range low.Plan.Forward {
			if tokens < l.When.MinTokens || l.When.MaxTokens > 0 && tokens > l.When.MaxTokens {
				continue
			}
			switch {
			case l.Role == plan.RoleExperts:
				experts++
			case l.Shape.N == 128 && l.Shape.K == 6144:
				gates++
				if l.Shape.Format.PayloadBits != 16 {
					t.Errorf("layer %d routes on weights of %v bits, SGLang keeps 16", l.Layer, l.Shape.Format.PayloadBits)
				}
			}
		}
		if gates == 0 || gates != experts {
			t.Errorf("%d tokens: %d gates for %d layers of routed experts", tokens, gates, experts)
		}
	}
}
