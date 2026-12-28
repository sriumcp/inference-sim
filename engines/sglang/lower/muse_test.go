// Original to blis-sglang.

package lower

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

func musePool(t *testing.T, chip, tpBlock string) (*plan.Lowered, error) {
	t.Helper()
	d := pool(t, 8, tpBlock)
	d.Pools[0].Parallel.EnableExpertParallel = true
	return Pool(PoolInput{Deployment: d, Model: catalogGraph(t, "muse-spark-open-816b-a42b-nvfp4"), Chip: chipFile(t, chip)})
}

// SGLang serves Muse Spark (MuseSparkForConditionalGeneration); it lowered as "architecture not
// lowered" before. On a Blackwell part its NVFP4 checkpoint resolves as the oracle records
// (config TestResolveAgainstSGLang, cases cov-muse-*): ModelOpt FP4 read from the checkpoint, an fp8 KV
// cache, the TRT-LLM MHA attention backend on 64-token pages and the TRT-LLM MoE runner. Its experts
// are routed by the model's own fused router, so selection is a launch of its own.
func TestMuseSparkLowersAndResolvesAsSGLangDoes(t *testing.T) {
	block := "context_length: 4096\nspeculative_algorithm: EAGLE\nspeculative_num_steps: 3\nspeculative_eagle_topk: 1\nspeculative_num_draft_tokens: 4\n"
	d := pool(t, 8, block)
	d.Pools[0].Parallel.EnableExpertParallel = true
	res, err := Resolve(PoolInput{Deployment: d, Model: catalogGraph(t, "muse-spark-open-816b-a42b-nvfp4"), Chip: chipFile(t, "b200")})
	if err != nil {
		t.Fatal(err)
	}
	a := res.Args
	if *a.Quantization != "modelopt_fp4" || a.KvCacheDtype != "fp8_e4m3" || *a.AttentionBackend != "trtllm_mha" || *a.PageSize != 64 || a.MoeRunnerBackend != "flashinfer_trtllm" {
		t.Errorf("quantization %q kv %q attention %q page %d runner %q", *a.Quantization, a.KvCacheDtype, *a.AttentionBackend, *a.PageSize, a.MoeRunnerBackend)
	}
	if *a.MemFractionStatic != 0.8 {
		t.Errorf("memory fraction %v, want the 0.8 Muse's launch defaults give on Blackwell", *a.MemFractionStatic)
	}
	low, err := musePool(t, "b200", block)
	if err != nil {
		t.Fatal(err)
	}
	if low.Plan.MoE.Routing != plan.RoutingSeparate {
		t.Errorf("routing %q, want the model's own router as a launch of its own", low.Plan.MoE.Routing)
	}
	if low.Plan.Cache.ElementBytes != 1 || low.Plan.PageTokens != 64 {
		t.Errorf("KV element %v bytes page %v, want 1 and 64", low.Plan.Cache.ElementBytes, low.Plan.PageTokens)
	}
	if len(low.Plan.Cache.WindowHolds) == 0 {
		t.Error("the sliding-window layers state no window ring")
	}
}

// On a Hopper part the same checkpoint resolves to Marlin experts and FlashAttention 3 (muse_spark_hook.py:
// the TRT-LLM runner is SM100's), which the lowering does not price: it is refused by name, not priced
// as the Blackwell kernel.
func TestMuseSparkOnHopperIsRefusedByName(t *testing.T) {
	_, err := musePool(t, "h200", "context_length: 4096\n")
	if !isNotLowered(err) {
		t.Fatalf("Muse Spark on an H200: %v, want a refusal by name", err)
	}
}

// GIVEN Muse Spark over 4 ranks of a B300 on the pin and on the release before its fused steps
// WHEN a generation step and a prompt step pick their launches
// THEN both releases run the same work, layer by layer; the pin alone runs some of it inside the launch before, in a generation
// step alone: every layer's sum over the ranks behind the experts, and, in all layers but the last, the norm behind a gather; and
// nothing is a phase of an entry that the step does not run just before it.
func TestMuseSparkRunsTwoStepsOfALayerInsideOthers(t *testing.T) {
	forward := map[string][]plan.LoweredLayer{}
	for _, build := range []string{"", "v0.5.22"} {
		block := "context_length: 4096\n"
		if build != "" {
			block += "sglang_build: " + build + "\n"
		}
		d := pool(t, 4, block)
		d.Pools[0].Parallel.EnableExpertParallel = true
		d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
		low, err := Pool(PoolInput{Deployment: d, Model: catalogGraph(t, "muse-spark-open-816b-a42b-nvfp4"), Chip: chipFile(t, "b300")})
		if err != nil {
			t.Fatal(err)
		}
		forward[build] = low.Plan.Forward
	}
	for _, step := range []struct {
		prompt bool
		tokens int64
	}{{false, 1}, {false, 16}, {false, 4000}, {true, 2000}} {
		runs := func(build string) (work []plan.PrimitiveShape, sums, norms int) {
			before, last := "", 0
			for _, l := range forward[build] {
				if l.Layer > last {
					last = l.Layer
				}
			}
			for _, l := range forward[build] {
				if !l.When.Holds(step.prompt, step.tokens) {
					continue
				}
				switch {
				case l.Role == plan.RoleAllReduce && l.Shape.M == shapeflag.SameLaunch:
					sums++
					l.Shape.M = 0
					if before != plan.RoleExperts {
						t.Fatalf("layer %d sums over the ranks in the launch of a %s", l.Layer, before)
					}
				case l.Role == plan.RoleTokenStream && l.Shape.Window == shapeflag.SameLaunch:
					norms++
					l.Shape.Window = 0
					if before != plan.RoleAllReduce || l.Layer == last {
						t.Fatalf("layer %d norms in the launch of a %s", l.Layer, before)
					}
				}
				before = l.Role
				if l.Role != plan.RoleRouter && l.Role != plan.RoleGateFP32 {
					work = append(work, l.Shape)
				}
			}
			return work, sums, norms
		}
		now, sums, norms := runs("")
		old, oldSums, oldNorms := runs("v0.5.22")
		layers := 0
		for _, l := range forward[""] {
			if l.Role == plan.RoleExperts && l.When.Holds(step.prompt, step.tokens) {
				layers++
			}
		}
		if len(now) != len(old) || oldSums != sums || oldNorms != 0 {
			t.Fatalf("%+v: %d entries, %d before; %d and %d inside others before", step, len(now), len(old), oldSums, oldNorms)
		}
		wantSums, wantNorms := layers, layers-1
		if step.prompt {
			wantSums, wantNorms = 0, 0
		} else if step.tokens > 1000 {
			wantNorms = 0
		}
		if sums != wantSums || norms != wantNorms {
			t.Errorf("%+v: %d sums and %d norms inside others over %d layers", step, sums, norms, layers)
		}
	}
}
