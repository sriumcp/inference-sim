package layered

import (
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// GIVEN a plan's forward entries over two layers, some marked Join (plan.LoweredLayer.Join)
// WHEN the core groups them into composer segments
// THEN each Join opens a new segment of its layer, entries after it fall in that segment until the
// next Join, a layer without Join is one segment, and no segment spans two layers.
func TestJoinOpensAnOverlapRegion(t *testing.T) {
	e := []plan.LoweredLayer{
		{Layer: 0}, {Layer: 0, Join: true}, {Layer: 0, Stream: 1}, {Layer: 0, Join: true},
		{Layer: 1}, {Layer: 1, Stream: 1},
	}
	ps := make([]*plan.LoweredLayer, len(e))
	for i := range e {
		ps[i] = &e[i]
	}
	var got [][]int32
	for _, s := range segmentsOf(ps, 0, -1) {
		got = append(got, s.entries)
	}
	want := [][]int32{{0}, {1, 2}, {3}, {4, 5}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("segments %v, want %v", got, want)
	}
}
