package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// bf16Shape is Nemotron-3 Super's routed experts at tp 8: top 22 of 512, latent 1024, 336 per rank.
func bf16Shape(t, n, k int64, flags uint32) motif.Shape {
	return motif.Shape{M: t, N: n, K: k, Batch: 22, Groups: 512, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: flags}
}

// tensorOps is a launch's tensor-core operations (per unit times units).
func tensorOps(w motif.Work) float64 { return w.TCBF16 * w.Units }

// GIVEN the bf16 TMA warp-specialized grouped GEMM over every expert's rows, at every candidate token tile, swapped
// or not
// WHEN it runs the w13 (up) and w2 (down) problems at growing token counts
// THEN w13 alone launches the strides kernel first; the tensor work is the padded tiles' (every expected token
// tile of every active expert times every feature tile, K deep), never below the routed rows' exact MACs
// (2·rows·N·K); and more tokens never cost less tensor work or HBM.
func TestFIGroupedBF16DoesTheRoutedMathAtEveryTile(t *testing.T) {
	for _, tile := range [][2]uint16{{128, 16}, {128, 64}, {128, 128}, {128, 256}, {256, 128}} {
		for _, algo := range []uint8{0, moe.AlgoSwapAB} {
			inst := facts.Instance{Kernel: moe.KernelFIGroupedBF16, Tile: [3]uint16{tile[0], tile[1], 64}, Algo: algo}
			tok, out := int64(tile[0]), int64(tile[1])
			if algo == moe.AlgoSwapAB {
				tok, out = out, tok
			}
			for _, p := range []struct {
				n, k  int64
				flags uint32
				want  int
			}{{336, 1024, 0, 2}, {1024, 336, moe.FlagDown, 1}} {
				var prevTC, prevHBM float64
				for _, T := range []int64{1, 8, 64, 512, 8192} {
					ws, err := moe.FIGroupedBF16(inst, bf16Shape(T, p.n, p.k, p.flags), motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
					if err != nil {
						t.Fatal(err)
					}
					if len(ws) != p.want {
						t.Fatalf("tile %v algo %d N %d: %d launches, want %d", tile, algo, p.n, len(ws), p.want)
					}
					g := ws[len(ws)-1]
					r := moe.Routing{T: T, E: 512, K: 22, L: 512}
					exact := 2 * r.LocalPairs() * float64(p.n*p.k)
					padded := 2 * r.Tiles(tok) * float64(tok) * float64((p.n+out-1)/out*out*p.k)
					if tc := tensorOps(g); tc < exact*(1-1e-9) || math.Abs(tc-padded) > 1e-9*padded {
						t.Fatalf("tile %v algo %d N %d T %d: tensor ops %g, exact %g, padded tiles %g", tile, algo, p.n, T, tc, exact, padded)
					}
					if tensorOps(g) < prevTC || g.HBM < prevHBM {
						t.Fatalf("tile %v algo %d N %d T %d: cheaper than fewer tokens", tile, algo, p.n, T)
					}
					prevTC, prevHBM = tensorOps(g), g.HBM
				}
			}
		}
	}
}

// GIVEN the bf16 grouped GEMM and the non-gated activation
// WHEN they are asked for an fp8 input, a zero tile, or an activation not marked non-gated
// THEN they refuse rather than price another kernel's work.
func TestFIBF16KernelsRefuseWhatTheyDoNotRun(t *testing.T) {
	inst := facts.Instance{Tile: [3]uint16{128, 128, 64}}
	s := bf16Shape(64, 336, 1024, 0)
	s.In = plan.DtypeFP8
	if _, err := moe.FIGroupedBF16(inst, s, motif.Load{}, facts.KernelFacts{}, fiEnv, nil); err == nil {
		t.Error("fp8 input priced as bf16")
	}
	if _, err := moe.FIGroupedBF16(facts.Instance{}, bf16Shape(64, 336, 1024, 0), motif.Load{}, facts.KernelFacts{}, fiEnv, nil); err == nil {
		t.Error("zero tile priced")
	}
	if _, err := moe.FIActNonGated(facts.Instance{}, bf16Shape(64, 336, 0, 0), motif.Load{}, facts.KernelFacts{}, fiEnv, nil); err == nil {
		t.Error("an unmarked activation priced as non-gated")
	}
}

// GIVEN the non-gated activation over the rows of T tokens
// WHEN the intermediate doubles
// THEN its bytes and CUDA-core work double exactly (it reads and writes N bf16 per routed row, in place).
func TestFIActNonGatedIsLinearInTheIntermediate(t *testing.T) {
	for _, T := range []int64{1, 64, 8192} {
		a, err := moe.FIActNonGated(facts.Instance{}, bf16Shape(T, 336, 0, moe.FlagNonGated), motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := moe.FIActNonGated(facts.Instance{}, bf16Shape(T, 672, 0, moe.FlagNonGated), motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		r := moe.Routing{T: T, E: 512, K: 22, L: 512}
		if want := r.LocalPairs() * 336 * 2 * 2; math.Abs(a[0].HBM-want) > 1e-9*want {
			t.Errorf("T %d: HBM %g, want %g (read and write 336 bf16 per row)", T, a[0].HBM, want)
		}
		if el := r.LocalPairs() * 336; math.Abs(a[0].CC*a[0].Grid-3*el) > 1e-9*el {
			t.Errorf("T %d: %g CUDA-core ops over %g elements, want 3 each (compare, multiply, store)", T, a[0].CC*a[0].Grid, el)
		}
		if math.Abs(b[0].HBM-2*a[0].HBM) > 1e-9*b[0].HBM || math.Abs(b[0].CC*b[0].Grid-2*a[0].CC*a[0].Grid) > 1e-6*b[0].CC*b[0].Grid {
			t.Errorf("T %d: doubling N: HBM %g -> %g, CC %g -> %g", T, a[0].HBM, b[0].HBM, a[0].CC*a[0].Grid, b[0].CC*b[0].Grid)
		}
	}
}
