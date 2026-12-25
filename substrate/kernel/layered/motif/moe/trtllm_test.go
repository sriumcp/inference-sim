package moe

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// GIVEN one batch through TRT-LLM's fused experts at 4-bit and 8-bit weights and activations
// WHEN each is counted
// THEN the 4-bit weights are 9/16 of a byte each (a 4-bit value and an 8-bit scale per 16), so its two GEMMs read 9/16 of
// the 8-bit ones' weight bytes, and its intermediate rows, written and read quantized, move fewer bytes than bf16 ones.
func TestTRTNVFP4ReadsFourBitWeightsAndIntermediates(t *testing.T) {
	cost := func(in, out plan.Dtype) []motif.Work {
		s := motif.Shape{M: 1024, N: 1536, K: 3072, Batch: 8, Groups: 256, In: in, Out: out}
		w, err := TRTLLM(facts.Instance{Tile: [3]uint16{0, 32}}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
		if err != nil || len(w) != 4 {
			t.Fatalf("%s/%s: %d launches, %v", in, out, len(w), err)
		}
		return w
	}
	four, eight := cost(plan.DtypeNVFP4, plan.DtypeNVFP4), cost(plan.DtypeFP8, plan.DtypeFP8)
	for i := 1; i <= 2; i++ {
		if r := four[i].HBM / eight[i].HBM; math.Abs(r-9.0/16) > 1e-12 {
			t.Errorf("GEMM %d reads %g of the 8-bit weight bytes, want 9/16", i, r)
		}
	}
	pairs := 1024.0 * 8
	io := func(d plan.Dtype) float64 { return trtform.Experts[d][d].IO }                                                        // the forms' own factors on these bytes
	if saved := (eight[3].HBM/io(plan.DtypeFP8) - four[3].HBM/io(plan.DtypeNVFP4)) / pairs / 1536; saved < 2.8 || saved > 2.9 { // 4 bytes less 2 x 9/16
		t.Errorf("an intermediate element moves %g fewer bytes, want 2.875", saved)
	}
}

// GIVEN a tuned launch of the MXFP4 experts and the same launch flagged as an older FlashInfer's WHEN both are costed
// THEN the first pays no clocks per step, only the tensor pipe's work and the cost per work tile, the second the untuned
// rows' rate, and nothing else differs.
func TestTRTTunedRunsAtTheTensorPipe(t *testing.T) {
	cost := func(flags uint32) []motif.Work {
		s := motif.Shape{M: 16, N: 2880, K: 2880, Batch: 4, Groups: 128, In: plan.DtypeMXFP4, Out: plan.DtypeBF16, Flags: flags}
		w, err := TRTLLM(facts.Instance{Tile: [3]uint16{128, 8, 256}, Algo: TRTTuned}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
		if err != nil || len(w) != 4 {
			t.Fatalf("%d launches, %v", len(w), err)
		}
		return w
	}
	form := trtform.Experts[plan.DtypeMXFP4][plan.DtypeBF16]
	limit, rate := cost(0), cost(FlagStepRate)
	for i := 1; i <= 2; i++ {
		if limit[i].Clocks != form.CTA || limit[i].TCBF16 <= 0 {
			t.Errorf("GEMM %d: %g clocks and %g tensor operations, want %g and some", i, limit[i].Clocks, limit[i].TCBF16, form.CTA)
		}
		if want := form.CTA + 2880/16*form.Step; math.Abs(rate[i].Clocks-want) > 1e-9 {
			t.Errorf("GEMM %d of the older release: %g clocks, want %g", i, rate[i].Clocks, want)
		}
		rate[i].Clocks = limit[i].Clocks
		if rate[i] != limit[i] {
			t.Errorf("GEMM %d differs in more than its clocks", i)
		}
	}
}

// GIVEN enough tokens to fill every 64-row tile of the 8-bit block-scaled experts
// WHEN the same tokens are cut into 32-row tiles and into 64-row tiles
// THEN the GEMMs' total clocks are the same: a step's time follows the rows of its tile, so the tile only sets how many
// tokens an expert's last, partly filled tile wastes, and tokens doubled cost the clocks doubled.
func TestTRTBlockScaledFP8CostsItsTokenRows(t *testing.T) {
	clocks := func(tokens int64, tile uint16) (sum float64) {
		s := motif.Shape{M: tokens, N: 1536, K: 3072, Batch: 8, Groups: 8, In: plan.DtypeFP8, Out: plan.DtypeFP8}
		w, err := TRTLLM(facts.Instance{Tile: [3]uint16{128, tile, 256}}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
		if err != nil || len(w) != 4 {
			t.Fatalf("%d launches, %v", len(w), err)
		}
		for _, g := range w[1:3] {
			sum += g.Clocks * g.Units
		}
		return sum
	}
	for _, c := range [][2]float64{{clocks(4096, 32), clocks(4096, 64)}, {clocks(8192, 64), 2 * clocks(4096, 64)}} {
		if math.Abs(c[0]/c[1]-1) > 1e-9 {
			t.Errorf("%g and %g clocks, want equal", c[0], c[1])
		}
	}
	if one, full := clocks(1, 64), clocks(4096, 64); one >= full {
		t.Errorf("one token costs %g clocks, 4096 cost %g", one, full)
	}
}

// GIVEN MXFP8 experts, NVFP4 experts and block-scaled fp8 experts on the same batch WHEN each is costed
// THEN MXFP8 costs more SM clocks than NVFP4, whose elements are half as large, and fewer than fp8 with a scale per block,
// which the kernel itself applies; and the MXFP8 weights are 33/32 of the block-scaled ones' payload bytes.
func TestMXFP8ExpertsLieBetweenNVFP4AndBlockScaledFP8(t *testing.T) {
	cost := func(tokens int64, d plan.Dtype, flags uint32) (clocks, weights float64) {
		s := motif.Shape{M: tokens, N: 768, K: 6144, Batch: 4, Groups: 128, In: d, Out: d, Flags: flags}
		w, err := TRTLLM(facts.Instance{Tile: [3]uint16{128, 64, 256}}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
		if err != nil || len(w) != 4 {
			t.Fatalf("%d launches, %v", len(w), err)
		}
		for _, g := range w[1:3] {
			clocks += g.Clocks * g.Units
			weights += g.HBM
		}
		return clocks, weights
	}
	for _, tokens := range []int64{16, 256, 8192} {
		nv, _ := cost(tokens, plan.DtypeNVFP4, 0)
		mx, mxBytes := cost(tokens, plan.DtypeFP8, FlagMicroscaled)
		block, blockBytes := cost(tokens, plan.DtypeFP8, 0)
		if !(nv < mx && mx < block) {
			t.Errorf("%d tokens: NVFP4 %g, MXFP8 %g, block-scaled fp8 %g clocks", tokens, nv, mx, block)
		}
		if math.Abs(mxBytes/blockBytes-33.0/32) > 1e-12 {
			t.Errorf("%d tokens: MXFP8 reads %g of the block-scaled weights' bytes, want 33/32", tokens, mxBytes/blockBytes)
		}
	}
}

// GIVEN the MXFP4 experts on a server that never tuned WHEN they run any tile THEN no GEMM does its tensor work faster than
// the tensor pipe's peak: that work is counted, as it is for the tuned configuration of the same tile.
func TestTheUntunedExpertsStayUnderTheTensorPipe(t *testing.T) {
	for _, tile := range []uint16{8, 16, 32, 64, 128} {
		cost := func(algo uint8, flags uint32) []motif.Work {
			s := motif.Shape{M: 2048, N: 3072, K: 7168, Batch: 6, Groups: 384, In: plan.DtypeMXFP4, Out: plan.DtypeFP8, Flags: flags}
			w, err := TRTLLM(facts.Instance{Tile: [3]uint16{128, tile, 256}, Algo: algo}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil)
			if err != nil || len(w) != 4 {
				t.Fatalf("%d launches, %v", len(w), err)
			}
			return w
		}
		tuned, untuned := cost(TRTTuned, 0), cost(0, FlagUntuned)
		for i := 1; i <= 2; i++ {
			if untuned[i].TCFP8 <= 0 || untuned[i].TCFP8 != tuned[i].TCFP8 || untuned[i].Clocks <= tuned[i].Clocks {
				t.Errorf("tile %d, GEMM %d: %g operations and %g clocks untuned, %g and %g tuned", tile, i, untuned[i].TCFP8,
					untuned[i].Clocks, tuned[i].TCFP8, tuned[i].Clocks)
			}
		}
	}
}
