package score

import (
	"reflect"
	"testing"
)

// The vectors are numpy 2.0.2's: np.random.seed(s); randint(lo, hi, size=6) twice.
func TestNumpyLegacy_MatchesNumpy(t *testing.T) {
	for _, tc := range []struct {
		seed       uint32
		in, out    [2]int64
		wantIn, wo []int64
	}{
		{0, [2]int64{819, 1025}, [2]int64{819, 1025}, []int64{991, 866, 936, 1011, 886, 1014}, []int64{922, 828, 840, 855, 906, 889}},
		{7, [2]int64{6553, 8193}, [2]int64{102, 1025}, []int64{6728, 7773, 7090, 7055, 8156, 6764}, []int64{1021, 717, 450, 287, 500, 637}},
		{123, [2]int64{0, 100000}, [2]int64{1, 2}, []int64{15725, 28030, 17730, 61404, 63206, 15377}, []int64{1, 1, 1, 1, 1, 1}},
	} {
		r := NewNumpyLegacy(tc.seed)
		var in, out []int64
		for i := 0; i < 6; i++ {
			in = append(in, r.Randint(tc.in[0], tc.in[1]))
		}
		for i := 0; i < 6; i++ {
			out = append(out, r.Randint(tc.out[0], tc.out[1]))
		}
		if !reflect.DeepEqual(in, tc.wantIn) || !reflect.DeepEqual(out, tc.wo) {
			t.Errorf("seed %d: got %v %v, want %v %v", tc.seed, in, out, tc.wantIn, tc.wo)
		}
	}
}
