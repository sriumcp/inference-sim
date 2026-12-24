package csa

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

// GIVEN a step of prefill rows and speculative verifies stated by width totals
// WHEN the attention's geometry and the indexer's spans are read from it, and from the same step with each verify listed
// THEN each pair is equal (op.Shape's contract: verifies price as the listed rows).
func TestVerifiesFoldIntoTheGeometryAsListedRows(t *testing.T) {
	for _, pre := range [][]kernel.ReqShape{nil, {{Scheduled: 300, Computed: 100, PromptLen: 400}, {Scheduled: 41, Computed: 0, PromptLen: 41}}} {
		for _, v := range []struct{ count, width int }{{1, 2}, {3, 4}, {7, 3}} {
			ctx := int64(0)
			listed := append([]kernel.ReqShape(nil), pre...)
			for i := 0; i < v.count; i++ {
				c := 1000 + 37*i
				ctx += int64(c + v.width)
				listed = append(listed, kernel.ReqShape{Scheduled: v.width, Computed: c, PromptLen: c})
			}
			totals := &op.Shape{Prefill: pre, Verifies: kernel.DecodeTotals{Count: v.count, Width: v.width, Context: ctx, Longest: 1000 + 37*(v.count-1) + v.width}}
			rows := &op.Shape{Prefill: listed}
			if a, b := GeometryOf(totals), GeometryOf(rows); a != b {
				t.Errorf("%d verifies of width %d: geometry by totals %+v, listed %+v", v.count, v.width, a, b)
			}
			for _, k := range []int64{512, 1 << 20} {
				if a, b := SpansOf(totals, k), SpansOf(rows, k); a != b {
					t.Errorf("%d verifies of width %d, top %d: spans by totals %+v, listed %+v", v.count, v.width, k, a, b)
				}
			}
		}
	}
}
