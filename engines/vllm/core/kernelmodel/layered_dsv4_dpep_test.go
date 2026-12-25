package kernelmodel

import (
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/routing"
)

// dsv4DPEP is DeepSeek-V4-Pro at TP 1, DP 8 with expert parallelism (the InferenceX DP8-EP recipe's
// shape), with extra engine settings.
func dsv4DPEP(dp int, extra string) string {
	doc := strings.Replace(dsv4ScenarioDoc, "parallel: {tp: 8, pp: 1, dp: 1}", "parallel: {tp: 8/DP, pp: 1, dp: DP, enable_expert_parallel: true}", 1)
	doc = strings.Replace(doc, "tp: 8/DP", map[int]string{1: "tp: 8", 8: "tp: 1"}[dp], 1)
	doc = strings.Replace(doc, "dp: DP", map[int]string{1: "dp: 1", 8: "dp: 8"}[dp], 1)
	return strings.Replace(doc, "kv_cache_dtype: fp8,", "kv_cache_dtype: fp8,"+extra, 1)
}

// GIVEN DeepSeek-V4-Pro at TP 1, DP 8 with expert parallelism on H200 (Marlin MXFP4 experts, the naive
// all-gather/reduce-scatter dispatch: the DP8-EP server logs)
// WHEN the engine lowers its layered forward
// THEN every MoE layer is dispatch (group 8, top-k), the shared expert's side-stream entries, experts
// (384 experts over 8 ranks, the intermediate unsharded, opening their own overlap region), combine
// (group 8), in that order and nowhere else; no tensor-parallel collective has a
// group; the step prices (the group's tokens: substrate op/forward/coll and experts tests). The same model with expert parallelism but no data parallelism, and with
// another all2all backend, is refused naming Layer 6.
func TestDSV4DataParallelExpertsLowerTheNaiveDispatch(t *testing.T) {
	m := openEP(t, dsv4DPEP(8, ""))
	low := m.Lowered()
	moe, disp, comb := 0, 0, 0
	f := low.Plan.Forward
	for i, l := range f {
		switch l.Role {
		case plan.RoleExperts:
			moe++
			// The shared expert's aux-stream entries sit between the dispatch and the experts (they
			// overlap the router and the dispatch, not the Marlin launch: forward_dsv4.go).
			p := i - 1
			for p > 0 && f[p].Stream > 0 {
				p--
			}
			if l.Shape.KVHeads != 8 || l.Shape.Experts != 384 || i == 0 || i+1 >= len(f) || !l.Join ||
				f[p].Role != plan.RoleMoEDispatch || f[i+1].Role != plan.RoleMoECombine {
				t.Fatalf("experts entry %d: %+v (neighbours %s, %s; join %v)", i, l.Shape, f[p].Role, f[i+1].Role, l.Join)
			}
		case plan.RoleMoEDispatch, plan.RoleMoECombine:
			if l.Collective == nil || l.Collective.Group != 8 {
				t.Fatalf("%s entry %d: collective %+v", l.Role, i, l.Collective)
			}
			if l.Role == plan.RoleMoEDispatch {
				disp++
			} else {
				comb++
			}
		case plan.RoleAllReduce, plan.RoleAllReduceNorm, plan.RoleLogitsGather:
			if l.Collective != nil {
				t.Fatalf("%s entry %d at TP 1 has a group %+v", l.Role, i, l.Collective)
			}
		}
	}
	if moe == 0 || disp != moe || comb != moe {
		t.Fatalf("%d experts, %d dispatches, %d combines", moe, disp, comb)
	}
	alike := m.StepTimeOfShapes(uniformDecodes(4, 1000))
	if alike <= 1 {
		t.Fatalf("step %d", alike)
	}
	for _, c := range []struct{ doc, want string }{
		{dsv4DPEP(1, ""), "inside one tensor-parallel group"},
		{dsv4DPEP(8, " all2all_backend: deepep_low_latency,"), "all2all_backend"},
	} {
		if _, err := tryOpen(t, c.doc); err == nil || !strings.Contains(err.Error(), "layer 6") || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: %v", c.want, err)
		}
	}
}

// GIVEN DeepSeek-V4-Pro at TP 1, DP 8 with expert parallelism, one request decoding per rank
// WHEN nothing states how tokens spread over the ranks' experts
// THEN the layered core prices the step above that of an evenly loaded group and below that of a group whose tokens
// all go to one rank: every layer's combine waits for the rank with the most routed work.
func TestDSV4DataParallelExpertsWaitForTheBusiestRank(t *testing.T) {
	step := func(o RoutingOverrides) int64 {
		SetRoutingOverrides(o)
		t.Cleanup(func() { SetRoutingOverrides(RoutingOverrides{}) })
		return openEP(t, dsv4DPEP(8, "")).StepTimeOfShapes(uniformDecodes(1, 1000))
	}
	load := func(imbalance float64) RoutingOverrides {
		return RoutingOverrides{CLI: &routing.Value{TokenImbalance: imbalance, Source: "test"}}
	}
	even, unstated, one := step(load(1)), step(RoutingOverrides{}), step(load(8))
	if unstated <= even || unstated >= one {
		t.Errorf("step: evenly loaded %d, unstated %d, all on one rank %d: want them in rising order", even, unstated, one)
	}
}

// GIVEN DeepSeek-V4-Pro at TP 1, DP 8 with expert parallelism, its experts on Humming (H200's default) and on Marlin
// WHEN decodes and prompts of growing size are priced
// THEN on both a larger step costs more; the two backends, which run the same products over the same weights, stay within a
// factor of two; other ranks' tokens cost this rank too, whose experts serve them; and on Humming too a step waits for the busiest rank: unstated loads price between an even group's and one
// whose rows all go to one rank.
func TestDSV4DataParallelExpertsOnHumming(t *testing.T) {
	doc := strings.Replace(dsv4DPEP(8, ""), "moe_backend: marlin", "moe_backend: humming", 1)
	if doc == dsv4DPEP(8, "") {
		t.Fatal("the scenario states no Marlin backend to replace")
	}
	humming, marlin := openEP(t, doc), openEP(t, dsv4DPEP(8, ""))
	var last time.Duration
	for _, b := range []kernel.Batch{m3Step(1), m3Step(4), m3Step(16), m3Step(0, 256), m3Step(0, 512)} {
		h, m := humming.Kernel().StepTime(b).NoOverlap, marlin.Kernel().StepTime(b).NoOverlap
		if h <= last {
			t.Errorf("%d requests: %v, a smaller step %v", len(b.Reqs), h, last)
		}
		if h > 2*m || m > 2*h {
			t.Errorf("%d requests: Humming %v, Marlin %v", len(b.Reqs), h, m)
		}
		last = h
	}
	quiet, busy := m3Step(4), m3Step(4)
	quiet.GroupTokens, busy.GroupTokens = 32, 512
	if q, b := humming.Kernel().StepTime(quiet).NoOverlap, humming.Kernel().StepTime(busy).NoOverlap; b <= q {
		t.Errorf("4 requests of a group's 32 tokens %v, of its 512 %v", q, b)
	}
	step := func(o RoutingOverrides) int64 {
		SetRoutingOverrides(o)
		t.Cleanup(func() { SetRoutingOverrides(RoutingOverrides{}) })
		return openEP(t, doc).StepTimeOfShapes(uniformDecodes(1, 1000))
	}
	load := func(imbalance float64) RoutingOverrides {
		return RoutingOverrides{CLI: &routing.Value{TokenImbalance: imbalance, Source: "test"}}
	}
	if even, unstated, one := step(load(1)), step(RoutingOverrides{}), step(load(8)); unstated <= even || unstated >= one {
		t.Errorf("step: evenly loaded %d, unstated %d, all on one rank %d: want them in rising order", even, unstated, one)
	}
}
