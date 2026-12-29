package trt_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/trt"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// The untuned tile is one below the smallest tile covering the mean rows per expert (FlashInfer v0.7.6.post1
// selectDefaultTileN); the public rows double their time where a second tile starts, at the counts below.
func TestTRTTileIsOneBelowTheCoveringTile(t *testing.T) {
	for _, c := range []struct{ tokens, want int64 }{
		{1, 8}, {256, 8}, {257, 8}, {512, 8}, {513, 16}, {1024, 16}, {1025, 32}, {2048, 32}, {2049, 64}, {16384, 64},
	} {
		if got := trt.TRTTile(c.tokens, 4, 128, 128); got != c.want {
			t.Errorf("TRTTile(%d tokens) = %d, want %d", c.tokens, got, c.want)
		}
	}
}

// GIVEN a server that tuned the MXFP4 experts at start-up
// WHEN Layer 4 picks a step's configuration and every tile the tuner could time is priced
// THEN no other tile makes the step more than 2% faster, and one token takes the smallest tile.
func TestTheTunedTileIsTheFastest(t *testing.T) {
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	chip, err := d.Chip("b200")
	if err != nil {
		t.Fatal(err)
	}
	th, err := theta.Resolve(d.LayeredSets(), theta.Target{Chip: chip})
	if err != nil {
		t.Fatal(err)
	}
	env, v := &motif.Env{Chip: chip, SMs: chip.SMCount}, th.Read()
	for _, tokens := range []int64{1, 16, 256, 4096, 16384} {
		q := &dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGroupedGEMM, Shape: motif.Shape{M: tokens, N: 3072,
			K: 3072, Batch: 4, Groups: 128, Spread: 200, In: plan.DtypeMXFP4, Out: plan.DtypeBF16}}, Ctx: dispatch.Ctx{SMs: 148}}
		c, err := trt.Experts(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		seconds := func(rows uint16) (sum float64) {
			ws, err := motifs.Coster{}.CostAll(facts.Instance{Kernel: mm.KernelTRTLLM, Tile: [3]uint16{128, rows, 256}, Split: 1}, q.Desc.Shape,
				motif.Load{}, facts.KernelFacts{}, env, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range ws {
				sum += waves.Pricer{}.Price(w, env, &v).Device
			}
			return sum
		}
		got, cover := c.Instance().Tile[1], 2*trt.TRTTile(tokens, 4, 128, 128)
		for _, rows := range []uint16{8, 16, 32, 64} { // FlashInfer has no larger one for this format
			if in := int64(rows) >= cover/4 && int64(rows) <= 4*cover; in && seconds(rows) < 0.98*seconds(got) {
				t.Errorf("%d tokens: tile %d takes %g s, tile %d %g", tokens, got, seconds(got), rows, seconds(rows))
			}
		}
		if tokens == 1 && got != 8 {
			t.Errorf("one token: tile %d, want 8", got)
		}
	}
}

// GIVEN FlashInfer's MXFP4 experts of a server that tuned at start-up, one that tuned at other tokens than the step's, and one
// that did not tune
// WHEN Layer 4 picks their configurations
// THEN a step whose configuration was tuned at m tokens runs the one a step of m evenly routed tokens runs, whatever its own, and
// the untuned server runs FlashInfer's default.
func TestTheExpertsRunTheConfigurationTheirServerTuned(t *testing.T) {
	pick := func(tokens, tunedAt, spread int64, flags uint32) uint16 {
		q := &dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGroupedGEMM, Shape: motif.Shape{M: tokens, N: 3072,
			K: 7168, Batch: 6, Groups: 384, Spread: spread, In: plan.DtypeMXFP4, Out: plan.DtypeFP8, Flags: flags, Wide: [3]int64{tunedAt}}},
			Ctx: dispatch.Ctx{SMs: 148}}
		c, err := trt.Experts(q, nil)
		if err != nil {
			t.Fatal(err)
		}
		return c.Instance().Tile[1]
	}
	differ := false
	for _, tokens := range []int64{1, 100, 511, 1023, 2047, 8192} {
		for m := int64(1); m <= 2048; m *= 2 {
			if got, want := pick(tokens, m, 200, 0), pick(m, 0, 0, 0); got != want {
				t.Errorf("%d tokens tuned at %d: tile %d, want %d", tokens, m, got, want)
			}
			differ = differ || pick(tokens, m, 200, 0) != pick(tokens, 0, 200, 0)
		}
		if got, want := int64(pick(tokens, 0, 200, mm.FlagUntuned)), trt.TRTTile(tokens, 6, 384, 256); got != want {
			t.Errorf("%d tokens untuned: tile %d, want the default %d", tokens, got, want)
		}
	}
	if !differ {
		t.Error("no step runs another configuration than its own tokens'")
	}
}

// GIVEN a server that did not tune, and steps with ever more tokens
// WHEN Layer 4 picks the tile of FlashInfer's experts
// THEN it stops at one below the largest tile FlashInfer has for the format.
func TestTheLargestTileFollowsTheFormat(t *testing.T) {
	for _, c := range []struct {
		weight, activation plan.Dtype
		want               uint16
	}{{plan.DtypeMXFP4, plan.DtypeBF16, 32}, {plan.DtypeMXFP4, plan.DtypeFP8, 128}, {plan.DtypeNVFP4, plan.DtypeNVFP4, 128},
		{plan.DtypeBF16, plan.DtypeBF16, 64}, {plan.DtypeFP8, plan.DtypeFP8, 64}, {plan.DtypeINT4, plan.DtypeBF16, 64}} {
		got, err := trt.Experts(&dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGroupedGEMM, Shape: motif.Shape{
			M: 1 << 20, N: 3072, K: 3072, Batch: 4, Groups: 32, Spread: 200, In: c.weight, Out: c.activation, Flags: mm.FlagUntuned}},
			Ctx: dispatch.Ctx{SMs: 148}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if tile := got.Instance().Tile[1]; tile != c.want {
			t.Errorf("%s weights, %s activations: tile %d, want %d", c.weight, c.activation, tile, c.want)
		}
	}
}
