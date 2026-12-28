package scaledmm

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// GIVEN the sm90 scaled_mm dispatch (scaled_mm_sm90_fp8_dispatch.cuh:318-349@3b3ffc97)
// WHEN a problem crosses each of its thresholds by one row or column
// THEN the configuration changes exactly there, swap AB is used only up to 64 rows, and the
// 256-row tile only from 8192 rows with depth at least 6144.
func TestSelectThresholds(t *testing.T) {
	cases := []struct {
		m, n, k int64
		want    Config
	}{
		{16, 1280, 4096, M16N1280}, {16, 1281, 4096, M16N8192}, {17, 1280, 4096, M64N1280},
		{64, 1281, 4096, M64N8192}, {65, 1280, 4096, M128}, {128, 99999, 4096, M128},
		{129, 4096, 4096, Default}, {8191, 4096, 8192, Default}, {8192, 4096, 6143, Default},
		{8192, 4096, 6144, M8192K6144},
	}
	for _, c := range cases {
		got := Select(c.m, c.n, c.k)
		if got != c.want {
			t.Errorf("Select(%d, %d, %d) = %s, want %s", c.m, c.n, c.k, got.Name, c.want.Name)
		}
		if got.Swap != (c.m <= 64) {
			t.Errorf("m %d: swap %v", c.m, got.Swap)
		}
	}
}

// GIVEN the per-token FP8 product, whose tiles of 128 rows are handed out two at a time (a cluster of 2 x 1)
// WHEN the rows grow from one cluster's to the next one's
// THEN the tensor cores' work steps at each cluster, not at each tile, and the bytes read grow with every row.
func TestATileIsComputedWithItsWholeCluster(t *testing.T) {
	cost := func(m int64) motif.Work {
		s := motif.Shape{M: m, N: 4096, K: 4096, In: plan.DtypeFP8, Out: plan.DtypeBF16, Flags: motifs.FlagGraph}
		c, err := Rule(&dispatch.Query{Row: facts.Row{Library: Row.Library, Variant: Row.Variant}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: s}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		w, err := motifs.Coster{}.Cost(c.Instance(), s, motif.Load{}, facts.KernelFacts{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	products := func(m int64) float64 { w := cost(m); return w.Units * w.TCFP8 }
	for clusters := int64(1); clusters <= 5; clusters++ {
		first, last := 256*(clusters-1)+1, 256*clusters
		if clusters == 1 {
			first = 129 // fewer rows take another configuration
		}
		if a, b := products(first), products(last); a != b {
			t.Errorf("%d rows cost %g operations, %d rows %g", first, a, last, b)
		}
		if a, b := products(last), products(last+1); a*float64(clusters+1) != b*float64(clusters) {
			t.Errorf("%d rows cost %g operations, %d rows %g", last, a, last+1, b)
		}
		if a, b := cost(first).HBM, cost(last).HBM; a >= b {
			t.Errorf("%d rows read %g bytes, %d rows %g", first, a, last, b)
		}
	}
}
