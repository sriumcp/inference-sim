// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).

package deepgemm_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/deepgemm"
)

// scored is DeepGEMM's own score of a layout (heuristics/sm90.hpp:202-238 at v0.2.9), restated from the source: the bytes a
// tile moves through the L1 and the L2, whichever takes longer, over how full the waves of tiles are. A cluster that
// fits one wave is never taken.
func scored(c deepgemm.Config, m, n, k, groups, sms int64) float64 {
	up := func(a, b int64) int64 { return (a + b - 1) / b }
	tiles := up(m, c.BlockM) * up(n, c.BlockN) * groups
	waves := up(tiles, sms)
	if c.ClusterM*c.ClusterN > 1 && waves == 1 {
		return math.Inf(1)
	}
	out := c.BlockM * c.BlockN * 2
	l2 := (k*(c.BlockM/c.ClusterN+c.BlockN/c.ClusterM) + out) * tiles / min(64*sms, 6153)
	l1 := (k*(c.BlockM+c.BlockN) + k*(max(64, c.BlockM)+c.BlockN) + 2*out) * tiles / (128 * sms)
	return float64(max(l1, l2)) * float64(waves*sms) / float64(tiles)
}

// GIVEN the masked grouped GEMMs of MoE layers from one expert row to a long prefill's
// WHEN DeepGEMM lays them out
// THEN a tile takes 64 or 128 rows, a cluster of two halves an expert's tiles along N evenly, the pipeline is as deep as the
// library demands, and no other legal layout has a lower score by the library's own measure (but for its rounding).
func TestMaskedLayoutIsTheLibrarysBest(t *testing.T) {
	const sms = 132
	for _, expected := range []int64{1, 3, 64, 65, 128, 200, 900, 4000} {
		for _, g := range [][3]int64{{4096, 4096, 36}, {4096, 2048, 36}, {4096, 7168, 32}, {7168, 2048, 1}, {3072, 3072, 256}} {
			n, k, groups := g[0], g[1], g[2]
			c, err := deepgemm.SM90Masked(expected, n, k, groups, sms)
			if err != nil {
				t.Fatal(err)
			}
			legal := func(c deepgemm.Config) bool {
				small := c.BlockM*c.BlockN < 128*192
				return (c.BlockM == 64 || c.BlockM == 128) && (c.BlockN <= 128 || c.BlockM <= 128 && (c.BlockN%(c.BlockN-128) == 0 || 128%(c.BlockN-128) == 0)) &&
					((n+c.BlockN-1)/c.BlockN)%(c.ClusterM*c.ClusterN) == 0 && c.Stages >= 3 && (!small || c.Stages >= 4)
			}
			if !legal(c) {
				t.Errorf("%d rows of %v: illegal layout %+v", expected, g, c)
			}
			got := scored(c, expected, n, k, groups, sms)
			for _, cl := range [][2]int64{{1, 1}, {1, 2}, {2, 1}} {
				for _, bm := range []int64{64, 128} {
					for bn := int64(16); bn <= 192; bn += 16 {
						o := deepgemm.Config{BlockM: bm, BlockN: bn, ClusterM: cl[0], ClusterN: cl[1], Stages: deepgemm.Stages(bm, bn, k)}
						if s := scored(o, expected, n, k, groups, sms); legal(o) && s < got*(1-1e-3) {
							t.Errorf("%d rows of %v: %+v scores %.0f, %+v only %.0f", expected, g, c, got, o, s)
						}
					}
				}
			}
		}
	}
}

// GIVEN shapes DeepGEMM's masked kernel does not take
// WHEN a layout is asked
// THEN it is refused.
func TestMaskedLayoutRefusals(t *testing.T) {
	for _, q := range [][5]int64{{0, 4096, 4096, 36, 132}, {8, 4100, 4096, 36, 132}, {8, 4096, 4000, 36, 132}, {8, 4096, 4096, 0, 132}, {8, 4096, 4096, 36, 131}} {
		if c, err := deepgemm.SM90Masked(q[0], q[1], q[2], q[3], q[4]); err == nil {
			t.Errorf("%v: laid out as %+v", q, c)
		}
	}
}
