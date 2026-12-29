// Original to blis-sglang.

package lower

import (
	"reflect"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

const eagleChain = "speculative_algorithm: EAGLE\nspeculative_num_steps: 3\nspeculative_eagle_topk: 1\nspeculative_num_draft_tokens: 4\n"

// v4Layered is DeepSeek-V4-Pro's pool of 8 GPUs on the layered core with extra engine arguments.
func v4Layered(t *testing.T, chip, extra string) (*plan.Lowered, error) {
	t.Helper()
	d := pool(t, 8, "mem_fraction_static: 0.88\nattention_backend: dsv4\nchunked_prefill_size: 8192\nmax_running_requests: 8\n"+extra)
	d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
	return Pool(PoolInput{Deployment: d, Model: catalogGraph(t, "deepseek-v4-pro"), Chip: chipFile(t, chip)})
}

func mustV4(t *testing.T, chip, extra string) *plan.PoolPlan {
	t.Helper()
	l, err := v4Layered(t, chip, extra)
	if err != nil {
		t.Fatalf("%q on %s: %v", extra, chip, err)
	}
	return &l.Plan
}

func ofRole(ls []plan.LoweredLayer, r string) (out []plan.LoweredLayer) {
	for _, l := range ls {
		if l.Role == r {
			out = append(out, l)
		}
	}
	return out
}

// GIVEN DeepSeek-V4-Pro at each release its records name
// WHEN they state settings DeepSeek-V4 does not read there: that its shared expert is not fused (it never is unasked),
// a DeepEP configuration without DeepEP, a load snapshot every step
// THEN the pool's plan is the one without them; WHEN DeepEP does read its configuration THEN the setting is refused.
func TestSettingsDeepSeekV4DoesNotReadChangeNothing(t *testing.T) {
	for _, build := range []string{"v0.5.17", "v0.5.18", "v0.5.19", "v0.5.20"} {
		base := "sglang_build: " + build + "\n" + eagleChain
		want := mustV4(t, "b300", base)
		for _, extra := range []string{"disable_shared_experts_fusion: true\n", "deepep_config: '{\"normal_dispatch\": {\"num_sms\": 96}}'\n", "load_snapshot_publish_interval: 1\n"} {
			got := mustV4(t, "b300", base+extra)
			if !reflect.DeepEqual(got.Forward, want.Forward) || !reflect.DeepEqual(got.DraftLayers, want.DraftLayers) || !reflect.DeepEqual(got.HostActions, want.HostActions) || !reflect.DeepEqual(got.Cache, want.Cache) {
				t.Errorf("%s: %q changes the plan", build, extra)
			}
		}
	}
	_, err := v4Layered(t, "b300", "moe_a2a_backend: deepep\ndeepep_config: '{\"normal_dispatch\": {\"num_sms\": 96}}'\n")
	if err == nil || !strings.Contains(err.Error(), "deepep_config") {
		t.Errorf("a configuration DeepEP reads: %v", err)
	}
}

// GIVEN the indexer's keys cached in 4 bits
// WHEN DeepSeek-V4 is lowered THEN its index layers state 4-bit keys and every other launch stays; the index's cache holds 64
// bytes a key and 4 of scales where it held 128 and 4 (mem_cache/deepseek_v4_memory_pool.py:279-289@v0.5.17), and no other cache changes.
func TestFourBitIndexerKeys(t *testing.T) {
	const build = "sglang_build: v0.5.18\n"
	a, b := mustV4(t, "b200", build+eagleChain), mustV4(t, "b200", build+eagleChain+"enable_deepseek_v4_fp4_indexer: true\n")
	if len(a.Forward) != len(b.Forward) || !reflect.DeepEqual(a.DraftLayers, b.DraftLayers) {
		t.Fatalf("%d launches, %d with 4-bit keys; or the drafter, which has no index, changed", len(a.Forward), len(b.Forward))
	}
	for i := range a.Forward {
		x, y := a.Forward[i], b.Forward[i]
		if x.Role == plan.RoleSparseIndexer {
			if y.Shape.Format.PayloadBits != 4 {
				t.Errorf("layer %d's index: %+v", y.Layer, y.Shape)
			}
			y.Shape.Format = x.Shape.Format
		}
		if !reflect.DeepEqual(x, y) {
			t.Errorf("launch %d: %+v, with 4-bit keys %+v", i, x, y)
		}
	}
	if len(a.Cache.Entries) != 0 || len(b.Cache.Entries) == 0 {
		t.Fatalf("cache entries %+v, with 4-bit keys %+v", a.Cache.Entries, b.Cache.Entries)
	}
	stated := map[string]int{}
	catalogGraph(t, "deepseek-v4-pro").EachNode(func(_ string, n model.Node) {
		for _, c := range n.Caches {
			if c.Kind == model.CacheIndex {
				stated[c.Name] = c.BytesPerEntry
			}
		}
	})
	for _, e := range b.Cache.Entries {
		if saved := stated[e.Cache] - e.Bytes; saved != 64 || e.Draft {
			t.Errorf("a key of %s takes %d bytes, in fp8 %d; its 128 values save %d, want 64", e.Cache, e.Bytes, stated[e.Cache], saved)
		}
	}
}

// GIVEN the releases on either side of v0.5.15 and v0.5.18
// WHEN DeepSeek-V4 is lowered THEN prompts leave the decode kernel, and output scales their own launch, at the first; the
// mix's two halves run in one launch for few tokens from the second; nothing else of the target's launches moves.
func TestPromptAndMixLaunchesFollowTheRelease(t *testing.T) {
	type form struct{ rows, scales, mix int }
	at := func(build string) form {
		p := mustV4(t, "b200", "sglang_build: "+build+"\n"+eagleChain)
		mix := ofRole(p.Forward, plan.RoleHyperConn)
		return form{ofRole(p.Forward, plan.RoleSparseMLA)[0].Shape.KVHeads, ofRole(p.Forward, plan.RoleGroupedOProj)[0].Shape.KVHeads, mix[len(mix)-1].Shape.Heads}
	}
	for build, want := range map[string]form{
		"v0.5.14": {shapeflag.TokenRows, flashMLAHeads, shapeflag.SeparateMix},
		"v0.5.15": {shapeflag.PromptRows, 0, shapeflag.SeparateMix},
		"v0.5.17": {shapeflag.PromptRows, 0, shapeflag.SeparateMix},
		"v0.5.18": {shapeflag.PromptRows, 0, shapeflag.FusedMix},
		"v0.5.20": {shapeflag.PromptRows, 0, shapeflag.FusedMix},
	} {
		if got := at(build); got != want {
			t.Errorf("%s: %+v, want %+v", build, got, want)
		}
	}
}
