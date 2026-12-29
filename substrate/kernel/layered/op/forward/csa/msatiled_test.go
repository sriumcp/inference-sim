package csa_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

func tiled(s *plan.PrimitiveShape) { s.M |= shapeflag.TritonTiled }

// GIVEN MiniMax-M3's prompt launchers on compute capability 9.0 at vLLM 3b3ffc97 (common/ops/index_topk.py
// minimax_m3_index_score, nvidia/ops/sparse_prefill.py), looped here CTA by CTA as their source does
// WHEN prompts are lowered
// THEN the scores' programs and steps are the split launch's, and the attention has a program for 16 rows, which walks every
// block its rows see where they choose them all (at most 16), and beyond that no fewer than one row's 16 and no more than its
// rows can see or choose.
func TestTiledBlockSparsePromptLaunchesDoWhatTheProgramsLoop(t *testing.T) {
	for _, h := range []struct{ hq, hk int }{{8, 1}, {16, 1}, {16, 4}} {
		for _, prompts := range [][]kernel.ReqShape{
			{{Scheduled: 8192}}, {{Scheduled: 2048}}, {{Scheduled: 1024}, {Scheduled: 900}, {Scheduled: 77}}, {{Scheduled: 8192, Computed: 8192}},
			{{Scheduled: 200, Computed: 100000}, {Scheduled: 4000}}, {{Scheduled: 4, Computed: 900}, {Scheduled: 700}},
		} {
			o, l := m3Entry(t, h.hq, h.hk, 0, tiled)
			ws := launches(t, o, l, &op.Shape{Prefill: prompts})
			if len(ws) != 3 {
				t.Fatalf("%+v: %d launches, the program has 3", prompts, len(ws))
			}
			longest, width := 0, 0
			for _, r := range prompts {
				longest, width = max(longest, r.Computed+r.Scheduled), max(width, r.Scheduled)
			}
			split := max(1, min(ceil(longest, 128), 1056/(ceil(width, 64)*len(prompts)*h.hk)))
			var score, least, most tally
			whole := true
			for _, r := range prompts {
				end := r.Computed + r.Scheduled
				for range h.hk {
					for q := 0; q < r.Scheduled; q += 64 {
						blocks := ceil(min(end, r.Computed+q+64), 128)
						for k, part := 0, ceil(blocks, split); k*part < blocks; k++ {
							score.cta(min(part, blocks-k*part))
						}
					}
					for q := 0; q < r.Scheduled; q += 16 {
						rows, sees := min(16, r.Scheduled-q), ceil(min(end, r.Computed+q+16), 128)
						least.cta(min(sees, 16))
						most.cta(min(sees, 16*rows))
						whole = whole && sees <= 16
					}
				}
			}
			score.check(t, "scores", ws[0], 0.02)
			attend := ws[2]
			if attend.programs != int64(least.grid) {
				t.Errorf("%+v over %d key heads: %d programs attend, %d tiles", prompts, h.hk, attend.programs, least.grid)
			}
			if lo, hi := float64(least.steps)*0.98-1, float64(most.steps)*1.02+1; float64(attend.steps) < lo || float64(attend.steps) > hi || whole && float64(attend.steps) > 1.02*float64(least.steps)+1 {
				t.Errorf("%+v over %d key heads: %d blocks walked, the tiles walk %d to %d (all their rows see: %t)", prompts, h.hk, attend.steps, least.steps, most.steps, whole)
			}
		}
	}
}

// GIVEN a long prompt attended a row at a time and in tiles
// WHEN both are lowered
// THEN the tiles multiply as much or more, since a row is multiplied by its neighbours' blocks too, and read far less from L2.
func TestTiledAttentionReadsABlockOnceForItsRows(t *testing.T) {
	step := &op.Shape{Prefill: []kernel.ReqShape{{Scheduled: 8192, Computed: 16384}}}
	rows, l := m3Entry(t, 8, 1, 0, nil)
	one := launches(t, rows, l, step)[2]
	tiles, l := m3Entry(t, 8, 1, 0, tiled)
	many := launches(t, tiles, l, step)[2]
	if one.L2 < 2*many.L2 {
		t.Errorf("a row at a time reads %g bytes, in tiles %g", one.L2, many.L2)
	}
	if perRow, inTiles := float64(one.steps)*8*128*128*4, many.TCBF16*many.Units; inTiles < perRow {
		t.Errorf("in tiles %g tensor operations, a row at a time %g", inTiles, perRow)
	}
}

// GIVEN steps that differ in one of what the tiled launches read, and verifies stated by totals or listed
// WHEN the core asks under which key to remember them
// THEN steps that share a key launch the same, and the two statements of the verifies do.
func TestTiledBlockSparseKeysTellStepsApart(t *testing.T) {
	o, l := m3Entry(t, 16, 1, 3, tiled)
	pre := func(rs ...int) *op.Shape { // scheduled, computed pairs
		s := &op.Shape{}
		for i := 0; i < len(rs); i += 2 {
			s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: rs[i], Computed: rs[i+1], PromptLen: rs[i] + rs[i+1]})
		}
		return s
	}
	listed, sum := pre(3000, 0), 0
	for i := range 5 {
		c := 9000 + 137*i
		listed.Prefill, sum = append(listed.Prefill, kernel.ReqShape{Scheduled: 4, Computed: c, PromptLen: c}), sum+c+4
	}
	totals := pre(3000, 0)
	totals.Verifies = kernel.DecodeTotals{Count: 5, Width: 4, Context: int64(sum), Longest: 9000 + 137*4 + 4}
	steps := []*op.Shape{pre(64, 0), pre(65, 0), pre(32, 0, 32, 0), pre(64, 64), pre(80, 48), pre(100, 5000), pre(100, 9000), pre(100, 5000, 100, 9000),
		pre(100, 7000, 100, 7000), pre(101, 7000, 99, 7000), pre(4, 900), pre(4, 900, 4, 900), pre(8000, 0), pre(4000, 0, 4000, 0), listed, totals}
	seen := map[op.ContextKey]int{}
	for i, s := range steps {
		k, ok := o.ContextKey(l, s)
		if !ok {
			t.Fatal("no key")
		}
		j, dup := seen[k]
		seen[k] = i
		if !dup {
			continue
		}
		a, b := launches(t, o, l, s), launches(t, o, l, steps[j])
		for x := range a {
			if len(a) != len(b) || a[x] != b[x] {
				t.Fatalf("steps %d and %d share a key and launch differently", i, j)
			}
		}
	}
	if len(seen) != len(steps)-1 {
		t.Errorf("%d keys for %d steps, two of them one step stated twice", len(seen), len(steps))
	}
}

// GIVEN the tiled attention over a bf16 and an fp8 cache
// WHEN a prompt is lowered
// THEN fp8 halves the bytes read, multiplies the same, and converts what it reads; and a program's tiles leave no room for
// a second one on an SM (128 KB of 228).
func TestTiledAttentionUnpacksAnFP8Cache(t *testing.T) {
	step := &op.Shape{Prefill: []kernel.ReqShape{{Scheduled: 4096}}}
	attend := func(d plan.Dtype) motif.Work {
		o, l := m3Entry(t, 8, 1, 0, func(s *plan.PrimitiveShape) { tiled(s); s.Dtype = d })
		return launches(t, o, l, step)[2].Work
	}
	plain, packed := attend(plan.DtypeBF16), attend(plan.DtypeFP8)
	if plain.L2 != 2*packed.L2 || plain.TCBF16 != packed.TCBF16 || packed.TCFP8 != 0 || packed.CC <= plain.CC || plain.Occ != 1 || packed.Occ != 1 {
		t.Errorf("bf16 %+v\nfp8 %+v", plain, packed)
	}
	// What a loop holds beside its reads crowds others out, and its loads wait one after another.
	loop := mcsa.TileLoop{Units: 1000, Steps: 8000, Longest: 8, Rows: 16, Cols: 64, Depth: 64, Products: 1, Threads: 128, StepBytes: 8 << 10, Dtype: plan.DtypeBF16}
	cost := func(l mcsa.TileLoop) motif.Work {
		ws, err := motifs.Coster{}.CostAll(facts.Instance{Kernel: mcsa.KernelTileLoop}, l.Shape(), motif.Load{}, facts.KernelFacts{},
			&motif.Env{SMs: hopperSMs, Chip: &hardware.Chip{ComputeCapability: "9.0"}}, nil)
		if err != nil || len(ws) != 1 {
			t.Fatal(ws, err)
		}
		return ws[0]
	}
	free, held := cost(loop), loop
	held.Held, held.Loads = 48, 3
	if w := cost(held); w.Occ >= free.Occ || w.UGdep != 3*free.UGdep {
		t.Errorf("free %+v\nheld %+v", free, w)
	}
}
