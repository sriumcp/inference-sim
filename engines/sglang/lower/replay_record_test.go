package lower

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/sglang/core/cache"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// The bytes a request records follow SGLang's replayssm_ring_bytes_per_req: Gated DeltaNet's equal the pool arithmetic
// already checked against SGLang, and Kimi delta attention's hold its raw rows and a gate a channel beside them.
func TestAReplayedRequestRecordsWhatSGLangAllocates(t *testing.T) {
	const layers, rows = 3, 16
	graph := func(n model.Node) *model.Graph {
		g := &model.Graph{LayerKinds: []model.LayerKind{{ID: "delta", Nodes: []model.Node{n}}}}
		g.Stack = model.Stack{Pattern: []string{"delta"}, Repeat: layers}
		return g
	}
	gdn := model.Node{Op: model.OpRecurrentUpdate, RecurrentKind: model.RecurrentGDN, NumHeads: 64, StateSize: 128, ConvKernel: 4, IntermediateSize: (2*16 + 64) * 128}
	for _, tp := range []int{1, 2, 4, 8} {
		got, perSlot, err := ReplayRecordBytes(graph(gdn), tp, rows)
		if err != nil {
			t.Fatal(err)
		}
		want := cache.LinearStateParams{Layers: make([]int, layers), Temporal: [3]int{64 / tp, 128, 128}, NumKHeadsPerTP: 16 / tp, ConvDType: cache.BFloat16}
		if w := want.ReplayRingBytesPerReq(rows); got != w || perSlot {
			t.Errorf("tp %d: %d bytes (per slot %t), SGLang allocates %d a request", tp, got, perSlot, w)
		}
	}
	kda := model.Node{Op: model.OpRecurrentUpdate, RecurrentKind: model.RecurrentKDA, NumHeads: 32, StateSize: 128, ConvKernel: 4}
	got, perSlot, err := ReplayRecordBytes(graph(kda), 4, rows)
	// rawv, rawk, d and k of 8 heads x 128 in bf16, an fp32 beta a head and an fp32 gate a channel
	if want := int64(layers * rows * (4*8*128*2 + 8*4 + 8*128*4)); err != nil || got != want || !perSlot {
		t.Errorf("Kimi delta attention: %d bytes (per slot %t, %v), want %d on every slot", got, perSlot, err, want)
	}
	if _, _, err := ReplayRecordBytes(graph(gdn), 3, rows); err == nil {
		t.Error("16 key heads split over 3 ranks")
	}
}
