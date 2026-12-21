package gemm_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// GIVEN a cuBLAS candidate with a cluster of 1, 2 or 4 CTAs along N, with and without the
// persistent-grid bit and the round-3 persistent bit
// WHEN the motif costs it for shapes whose N tiles do and do not fill whole clusters
// THEN the grid is the N tiles rounded up to whole clusters, times the M tiles and the split, capped
// at the SMs only under the persistent-grid bit; the work units are the unpadded tiles times the
// split, so padding moves no work; and the round-3 bits alone leave grid equal to units.
func TestCublasGridRoundsToClustersAndCapsPersistentGrids(t *testing.T) {
	me := &motif.Env{SMs: 132}
	cd := func(a, b int64) int64 { return (a + b - 1) / b }
	for _, c := range []int64{1, 2, 4} {
		for _, n := range []int64{64, 320, 2880, 7168, 50016, 201088} {
			for _, split := range []uint16{1, 3} {
				for _, extra := range []uint8{0, 1, gemm.AlgoPersistentGrid} {
					inst := facts.Instance{Kernel: gemm.KernelCublas, Tile: [3]uint16{8, 64, gemm.BK}, Split: split, Algo: gemm.ClusterAlgo(c) | extra}
					s := motif.Shape{M: 12, N: n, K: 7168, In: plan.DtypeBF16, Out: plan.DtypeBF16}
					ws, err := gemm.Cublas(inst, s, motif.Load{}, facts.KernelFacts{}, me, nil)
					if err != nil {
						t.Fatal(err)
					}
					nt, mt := cd(n, 64), cd(12, 8)
					grid := cd(nt, c) * c * mt * int64(split)
					if extra == gemm.AlgoPersistentGrid {
						grid = min(grid, 132)
					}
					if ws[0].Grid != float64(grid) || ws[0].Units != float64(nt*mt*int64(split)) {
						t.Errorf("cluster %d N %d split %d algo %#x: grid %v units %v, want %d %d", c, n, split, inst.Algo, ws[0].Grid, ws[0].Units, grid, nt*mt*int64(split))
					}
					if c == 1 && extra != gemm.AlgoPersistentGrid && ws[0].Grid != ws[0].Units {
						t.Errorf("round-3 bits: grid %v != units %v", ws[0].Grid, ws[0].Units)
					}
				}
			}
		}
	}
}
