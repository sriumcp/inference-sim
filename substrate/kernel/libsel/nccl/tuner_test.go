package nccl

import (
	"reflect"
	"testing"
)

// GIVEN every fixture topology and operation WHEN one tuner picks for every size of the sweep, in
// falling order THEN each choice is Select's for that call alone: the communicator's tables are set
// once and no size leaves anything for the next.
func TestATunerPicksAsSelectDoesAtEverySize(t *testing.T) {
	n := 0
	for _, topo := range fixtures() {
		for _, op := range []Op{AllGather, AllReduce, ReduceScatter} {
			tuner, err := NewTuner(topo.t)
			if err != nil {
				t.Fatal(err)
			}
			sizes := sweep()
			for i := range sizes {
				in := call(op, sizes[len(sizes)-1-i], topo.t)
				want, wantErr := Select(in)
				got, err := tuner.Pick(in)
				want.Candidates, want.Citations = nil, nil // Select also explains its choice
				if (err != nil) != (wantErr != nil) || !reflect.DeepEqual(got, want) {
					t.Fatalf("%s %v %d bytes: tuner %+v (%v), Select %+v (%v)", topo.name, op, in.Bytes, got, err, want, wantErr)
				}
				n++
			}
		}
	}
	if n == 0 {
		t.Fatal("no case compared")
	}
}
