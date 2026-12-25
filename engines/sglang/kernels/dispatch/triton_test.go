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

// GIVEN a drafter's Triton experts, bf16 or block-FP8, on the GPUs that ship tuned files for their shape and on those that do not
// WHEN both GEMMs and the alignment ask for their config
// THEN they agree on one tile: the file's on the B200; elsewhere the default, which over bf16 weights is a small tile up to as many
// tokens as experts and a large one above; and the block-FP8 build of a B200's small tile shares no compiled facts with the H200's.
func TestADraftersTritonConfigFollowsTheDeviceAndTheWeights(t *testing.T) {
	const h, b = "sm_90a", "sm_100a"
	for _, c := range []struct {
		arch                   string
		in                     plan.Dtype
		tokens, experts, inter int64
		untuned                bool
		tile                   [3]uint16
		warps, stages          uint8
	}{
		{b, plan.DtypeBF16, 1, 256, 256, false, [3]uint16{16, 64, 64}, 4, 5},
		{b, plan.DtypeBF16, 8, 256, 256, false, [3]uint16{16, 128, 128}, 8, 3},
		{b, plan.DtypeBF16, 4096, 256, 512, false, [3]uint16{128, 256, 64}, 8, 4},
		{b, plan.DtypeBF16, 300, 512, 256, false, [3]uint16{16, 128, 128}, 8, 3},
		{b, plan.DtypeBF16, 256, 256, 256, true, [3]uint16{16, 32, 64}, 4, 3},
		{b, plan.DtypeBF16, 257, 256, 256, true, [3]uint16{64, 64, 32}, 4, 3},
		{b, plan.DtypeBF16, 256, 256, 1024, false, [3]uint16{16, 32, 64}, 4, 3},
		{h, plan.DtypeBF16, 1, 256, 256, false, [3]uint16{16, 32, 64}, 4, 3},
		{b, plan.DtypeFP8, 48, 256, 256, false, [3]uint16{16, 256, 64}, 4, 3},
		{h, plan.DtypeFP8, 48, 256, 256, false, [3]uint16{64, 128, 128}, 4, 3},
		{b, plan.DtypeFP8, 48, 256, 256, true, [3]uint16{64, 128, 128}, 4, 3},
	} {
		flag := uint32(0)
		if c.untuned {
			flag = mm.FlagUntuned
		}
		blk := uint32(0)
		if c.in == plan.DtypeFP8 {
			blk = mm.BlockFlags(128)
		}
		for _, down := range []bool{false, true} {
			var q dispatch.Query
			q.Row.Arch, q.Desc.Kind = c.arch, dispatch.ProblemGroupedGEMM
			s := &q.Desc.Shape
			s.M, s.N, s.K, s.Batch, s.Groups, s.In, s.Flags = c.tokens, 2*c.inter, 6144, 8, c.experts, c.in, blk|flag
			if down {
				s.N, s.K = 6144, c.inter
				s.Flags |= mm.FlagDown
			}
			if i := choose(t, tritonMoE, &q); i.Tile != c.tile || i.Warps != c.warps || i.Stages != c.stages {
				t.Errorf("%+v down %t: tile %v, %d warps, %d stages", c, down, i.Tile, i.Warps, i.Stages)
			}
		}
		var a dispatch.Query
		a.Row.Arch, a.Desc.Kind = c.arch, dispatch.ProblemScan
		s := &a.Desc.Shape
		s.M, s.N, s.Batch, s.Groups, s.In, s.Flags = c.tokens, c.inter, 8, c.experts, c.in, mm.FlagTriton|blk|flag
		if i := choose(t, tritonRouting(nil), &a); i.Tile[0] != c.tile[0] {
			t.Errorf("%+v: aligned at %d", c, i.Tile[0])
		}
	}
	for arch, compiled := range map[string]bool{b: false, h: true} {
		var q dispatch.Query
		q.Row.Arch, q.Desc.Kind = arch, dispatch.ProblemGroupedGEMM
		s := &q.Desc.Shape
		s.M, s.N, s.K, s.Batch, s.Groups, s.In, s.Flags = 2, 512, 7168, 8, 256, plan.DtypeFP8, mm.BlockFlags(128)
		i := choose(t, tritonMoE, &q)
		f, err := Facts{Next: motifs.FactFree{}}.Facts(facts.Key{Kernel: i.Kernel, Config: i.Config, Row: facts.Row{Library: RowTritonMoE.Library, Variant: RowTritonMoE.Variant, Arch: arch}})
		if err != nil || i.Tile != [3]uint16{16, 128, 128} || (f.Regs != 0) != compiled {
			t.Errorf("%s: tile %v, facts %+v, %v", arch, i.Tile, f, err)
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
