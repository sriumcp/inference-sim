package latencykernel

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/enginefacts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// The pricing block (DESIGN_R4 D4): absent or standard, the deployment builds today's core;
// layered, construction refuses naming the first layer W4 has not supplied (Layer 2), with no
// fallback.
func TestThePricingBlockSelectsTheCore(t *testing.T) {
	open := func(pricing string) Inputs { return openPricing(t, pricing) }
	var prices []int64
	for _, block := range []string{"", "pricing: {core: standard}\n"} {
		k, err := NewGrouped(open(block), strideRules{}.KVCacheGroups)
		if err != nil {
			t.Fatalf("%q: %v", block, err)
		}
		prices = append(prices, int64(k.StepTime(decodeBatch(8)).Overlap))
	}
	if prices[0] != prices[1] {
		t.Errorf("an explicit standard core prices %d, the default %d", prices[1], prices[0])
	}
	k, err := NewGrouped(open("pricing: {core: layered}\n"), strideRules{}.KVCacheGroups)
	var m *layered.MissingLayerError
	if k != nil || !errors.As(err, &m) || m.Layer != 2 {
		t.Fatalf("layered: kernel %v, error %v; want a refusal naming layer 2", k != nil, err)
	}
}

// openPricing opens a b200 deepseek-v4.1-flash scenario whose deployment carries the pricing
// block given.
func openPricing(t *testing.T, pricing string) Inputs {
	t.Helper()
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}

	body := fmt.Sprintf("kind: Scenario\nname: p\nmodel: deepseek-v4.1-flash\ncoefficients: %s\nengine: {kind: vllm}\n"+
		"cluster:\n  hardware: b200\n  fabric: ib-400g\n  nodes: 1\n  gpus_per_node: 8\n---\nkind: Deployment\nname: d\n%s"+
		"pools:\n  - role: colocated\n    nodes: 1\n    parallel: {tp: 8, pp: 1, dp: 1}\n",
		"[cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory, cost-model-fabric, cost-model-offload-tiers]",
		pricing)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	low := fixtureLowered()
	r := Repos{Scenarios: dir, Data: d, Release: testRelease,
		Rules: func(string) enginefacts.EngineRules { return strideRules{} }, DraftModel: noDrafter,
		Lower: func(in Inputs) (*plan.Lowered, error) {
			in.Lowered = &low
			return completeRuns(in).Lowered, nil
		}}
	in, err := OpenInputs("s.yaml", r, 0)
	if err != nil {
		t.Fatal(err)
	}
	return in
}
