package attention

import (
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// GIVEN verifying requests of width w WHEN they are listed in Prefill (Scheduled w on their
// computed contexts) or stated by width totals (op.Shape.Verifies) THEN the attention role emits
// the same problems; and a different total context emits different ones.
func TestVerifiesLowerTheSameListedOrByWidthTotals(t *testing.T) {
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{{Role: plan.RoleAttention, Primitive: plan.PrimAttentionDecode,
		KernelImpl: plan.KernelImpl{Library: "vllm-flash-attn", Version: "x", Variant: "fa3", Arch: "sm_90a", CodeHash: "h", Toolkit: "t"},
		Shape:      plan.PrimitiveShape{Heads: 8, KVHeads: 1, HeadDim: 64, Dtype: plan.DtypeBF16}}}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	l := &p.Forward[0]
	prefill := []kernel.ReqShape{{Scheduled: 300, Computed: 200, PromptLen: 900}, {Scheduled: 1, Computed: 50, PromptLen: 10}}
	for _, w := range []int{2, 4} {
		var listed []kernel.ReqShape
		var v kernel.DecodeTotals
		for _, c := range []int{10, 777, 4096, 31} {
			listed = append(listed, kernel.ReqShape{Scheduled: w, Computed: c, PromptLen: c})
			v.AddRows(c, w, nil)
		}
		a, err := context(o, l, &op.Shape{Prefill: append(append([]kernel.ReqShape(nil), prefill...), listed...)}, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := context(o, l, &op.Shape{Prefill: prefill, Verifies: v}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(a, b) {
			t.Fatalf("width %d: listed %+v, width totals %+v", w, a, b)
		}
		v.Context += 4096 * int64(v.Count)
		if c, _ := context(o, l, &op.Shape{Prefill: prefill, Verifies: v}, nil); reflect.DeepEqual(a, c) {
			t.Fatalf("width %d: the verifies' contexts moved and the problems did not", w)
		}
	}
}
