package attention

import (
	"math"
	"math/rand"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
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

// GIVEN a step of decodes or of verifies of random counts and contexts, on an attention that runs its requests in groups by length
// WHEN it is lowered
// THEN there is a launch a group, or one a request where they are fewer; the groups hold every request once, as evenly as they
// can; their keys add up to the step's; no group's mean is above its longest, no group is shorter than the one before, and the
// last holds the step's longest; a step with prompt tokens, and one group, lower as an attention without groups does.
func TestGroupsByLengthHoldEveryRequestOnce(t *testing.T) {
	plain := &plan.PoolPlan{Forward: []plan.LoweredLayer{{Role: plan.RoleAttention, Primitive: plan.PrimAttentionDecode,
		KernelImpl: plan.KernelImpl{Library: "flashinfer", Version: "x", Variant: "trtllm", Arch: "sm_100a", CodeHash: "h", Toolkit: "t"},
		Shape:      plan.PrimitiveShape{Heads: 16, KVHeads: 2, HeadDim: 64, Dtype: plan.DtypeFP8}}},
		ForwardRows: []plan.KernelImpl{{Library: "pytorch", Version: "x", Variant: "at", Arch: "sm_100a", CodeHash: "h", Toolkit: "t"}}}
	lowered := func(groups, each int, s *op.Shape) (at []op.Problem, copies int) {
		p := *plain
		p.Forward = append([]plan.LoweredLayer(nil), plain.Forward...)
		p.Forward[0].Shape.N, p.Forward[0].Shape.K = groups, each
		o, err := forward.New(&p)
		if err != nil {
			t.Fatal(err)
		}
		all, err := context(o, &p.Forward[0], s, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range all {
			if x.Desc.Kind == dispatch.ProblemAttention {
				at = append(at, x)
			} else {
				copies++
			}
		}
		return at, copies
	}
	rng := rand.New(rand.NewSource(5))
	for range 300 {
		n, rows, s := 1+rng.Intn(80), 1+rng.Intn(8), &op.Shape{}
		v := &s.Decodes
		if rows > 1 {
			v = &s.Verifies
		}
		for range n {
			v.AddRows(1000+rng.Intn(1<<(10+rng.Intn(9))), rows, nil)
		}
		for each := range 2 {
			got, copies := lowered(4, each, s)
			if len(got) != min(4, n) || copies == 0 != (len(got) == 1) {
				t.Fatalf("%d requests: %d launches, %d copies", n, len(got), copies)
			}
			var requests, keys, before int64
			for i, x := range got {
				q := x.Desc.Shape
				requests, keys = requests+q.Batch, keys+q.Batch*q.K
				if q.M != int64(rows) || q.K > q.Wide[1] || q.K < before || q.Batch < int64(n/4) || q.Batch > int64(n/4+1) && n >= 4 {
					t.Fatalf("%d requests of %d keys, longest %d: group %d is %+v", n, v.Context, v.Longest, i, q)
				}
				before = q.K
			}
			last := got[len(got)-1].Desc.Shape
			if total := float64(v.Context); requests != int64(n) || math.Abs(float64(keys)-total) > float64(n*(rows+1)) || last.Wide[1] != int64(v.Longest) {
				t.Fatalf("%d requests of %d keys, longest %d: groups of %d requests, %d keys, longest %d", n, v.Context, v.Longest, requests, keys, last.Wide[1])
			}
		}
		one, _ := lowered(0, 0, s)
		if g, _ := lowered(1, 0, s); !reflect.DeepEqual(one, g) {
			t.Fatalf("one group: %+v, none %+v", g, one)
		}
		s.Prefill = []kernel.ReqShape{{Scheduled: 300, Computed: 200, PromptLen: 900}}
		if one, _ = lowered(0, 0, s); true {
			if g, _ := lowered(4, 1, s); !reflect.DeepEqual(one, g) {
				t.Fatalf("a step with a prompt: %+v, without groups %+v", g, one)
			}
		}
	}
}
