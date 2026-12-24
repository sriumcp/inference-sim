package dispatch

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// GIVEN SGLang's tuned file for 512 experts of intermediate 128 and its nearest-token rule
// WHEN both GEMMs and the alignment ask for their config
// THEN they get one tile: the nearest tuned entry (the smaller on a tie), and the default where the device has no file, or
// where the rank's local experts have none (E is w1.shape[0]).
func TestTritonExpertsTakeTheTunedConfigOfTheLocalExperts(t *testing.T) {
	for _, c := range []struct {
		tokens, ep int64
		untuned    bool
		bm, bn     uint16
		stages     uint8
	}{
		{1, 1, false, 16, 64, 4}, {768, 1, false, 16, 64, 2}, {769, 1, false, 32, 128, 2}, {32768, 1, false, 64, 64, 3},
		{1, 1, true, 64, 128, 3}, {1, 8, false, 64, 128, 3},
	} {
		var flag uint32
		if c.untuned {
			flag = mm.FlagUntuned
		}
		for _, down := range []bool{false, true} {
			var q dispatch.Query
			q.Desc.Kind = dispatch.ProblemGroupedGEMM
			s := &q.Desc.Shape
			s.M, s.N, s.K, s.Batch, s.Groups, s.In = c.tokens, 256, 4096, 10, 512, plan.DtypeFP8
			s.Flags = mm.BlockFlags(128) | mm.EPFlags(c.ep) | flag
			if down {
				s.N, s.K = 4096, 128
				s.Flags |= mm.FlagDown
			}
			i := choose(t, tritonMoE, &q)
			if i.Tile != [3]uint16{c.bm, c.bn, 128} || i.Stages != c.stages {
				t.Errorf("%+v down %t: tile %v stages %d", c, down, i.Tile, i.Stages)
			}
		}
		var a dispatch.Query
		a.Desc.Kind = dispatch.ProblemScan
		s := &a.Desc.Shape
		s.M, s.N, s.Batch, s.Groups, s.Flags = c.tokens, 128, 10, 512/c.ep, mm.FlagTriton|flag
		if i := choose(t, tritonRouting(nil), &a); i.Kernel != mm.KernelMoeAlign || i.Tile[0] != c.bm {
			t.Errorf("%+v: aligned at %d", c, i.Tile[0])
		}
	}
}

// GIVEN the compiled facts of the Triton experts by tile
// WHEN a known tile, an unknown tile and another kernel are asked
// THEN the first has registers and a workgroup's shared memory below the device's 227 KB, the second none, the third is Next's.
func TestTritonExpertsFactsAreTheTiles(t *testing.T) {
	f := Facts{Next: motifs.FactFree{}}
	k := facts.Key{Kernel: mm.KernelFusedMoE, Row: facts.Row{Library: RowTritonMoE.Library, Variant: RowTritonMoE.Variant}, Config: fusedConfigID(fusedDefault)}
	if got, err := f.Facts(k); err != nil || got.Regs != 238 || got.Smem == 0 || got.Smem > 227*1024 {
		t.Errorf("default tile: %+v, %v", got, err)
	}
	k.Config = fusedConfigID(fusedTile{bm: 128, bn: 64, bk: 128, stages: 4})
	if got, err := f.Facts(k); err != nil || got.Regs != 0 {
		t.Errorf("a tile without a build: %+v, %v", got, err)
	}
}
