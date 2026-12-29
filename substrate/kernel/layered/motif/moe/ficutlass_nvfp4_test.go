package moe_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// nvfp4Shape is Laguna-S-2.1's routed experts: top 10 of 256, hidden 3072, intermediate 1024.
func nvfp4Shape(t, n, k int64, flags uint32) motif.Shape {
	return motif.Shape{M: t, N: n, K: k, Batch: 10, Groups: 256, In: plan.DtypeNVFP4, Out: plan.DtypeBF16, Flags: flags}
}

var nvfp4Products = []struct {
	n, k  int64
	flags uint32
	want  int
}{{2048, 3072, 0, 2}, {3072, 1024, moe.FlagDown, 1}}

// GIVEN the two NVFP4 products at every tile CUTLASS's candidates hold, swapped or not
// WHEN they run at growing token counts
// THEN w13 alone launches the strides kernel; the tensor work holds at least the routed rows' exact products, each 4-bit one a
// quarter of a 16-bit one of the peak; one token reads its ten experts' 4-bit weights and their scales, once; and more tokens
// never read or compute less.
func TestFIGroupedNVFP4DoesTheRoutedMathAtEveryTile(t *testing.T) {
	env := &motif.Env{SMs: 148}
	for _, tile := range [][2]uint16{{128, 64}, {128, 128}, {128, 256}, {256, 64}, {256, 128}, {256, 256}} {
		for _, algo := range []uint8{0, moe.AlgoSwapAB} {
			inst := facts.Instance{Kernel: moe.KernelFIGroupedNVFP4, Tile: [3]uint16{tile[0], tile[1], 256}, Algo: algo}
			for _, p := range nvfp4Products {
				var ops, hbm float64
				for _, T := range []int64{1, 8, 64, 512, 8192} {
					ws, err := moe.FIGroupedNVFP4(inst, nvfp4Shape(T, p.n, p.k, p.flags), motif.Load{}, facts.KernelFacts{}, env, nil)
					if err != nil || len(ws) != p.want {
						t.Fatalf("tile %v algo %d N %d: %d launches, %v; want %d", tile, algo, p.n, len(ws), err, p.want)
					}
					w := ws[len(ws)-1]
					rows := float64(T * 10)
					if exact := 2 * rows * float64(p.n*p.k) / 4; w.Products < exact*(1-1e-9) {
						t.Errorf("tile %v algo %d N %d T %d: %g products, fewer than the exact %g", tile, algo, p.n, T, w.Products, exact)
					}
					if T == 1 {
						weights := 10 * float64(p.n*p.k) * 9 / 16
						if act := rows * (float64(p.k)*9/16 + float64(2*p.n)); math.Abs(w.HBM-weights-act) > 1e-6*w.HBM {
							t.Errorf("N %d: one token moves %g bytes, want %g of weights and %g of rows", p.n, w.HBM, weights, act)
						}
					}
					if w.Products < ops || w.HBM < hbm {
						t.Errorf("tile %v algo %d N %d T %d: cheaper than fewer tokens", tile, algo, p.n, T)
					}
					ops, hbm = w.Products, w.HBM
				}
			}
		}
	}
}

// GIVEN a few rows an expert, and hundreds WHEN the tile is picked THEN the few run as the narrow columns of a swapped product,
// which pads them least, and the pick grows with the rows.
func TestFIFP4TileHoldsFewRowsInNarrowColumns(t *testing.T) {
	s := nvfp4Shape(1, 2048, 3072, 0)
	if _, cols, swap, err := moe.FIFP4Tile(&s, 148); err != nil || !swap || cols != 64 {
		t.Errorf("one token: %d columns, swapped %t, %v; want 64 swapped", cols, swap, err)
	}
	s.M = 16384
	if rows, cols, _, err := moe.FIFP4Tile(&s, 148); err != nil || rows*cols <= 128*64 {
		t.Errorf("16384 tokens: %d by %d, %v; want a larger tile", rows, cols, err)
	}
}

// GIVEN the launches around the products WHEN their rows are NVFP4 THEN expandInputRows and doActivation write 4-bit numbers with
// a scale a sixteenth and do more work an element than the kernels that copy or activate alone.
func TestFINVFP4RowsAreQuantizedWhereTheyAreWritten(t *testing.T) {
	env := &motif.Env{SMs: 148}
	const T, k, n = 512, 3072, 1024
	for name, c := range map[string]struct {
		f    func(facts.Instance, motif.Shape, motif.Load, facts.KernelFacts, *motif.Env, []motif.Work) ([]motif.Work, error)
		s    motif.Shape
		read float64
		per  float64
	}{
		"expand":     {moe.FIExpand, nvfp4Shape(T, 0, k, 0), T * k * 2, k},
		"activation": {moe.FIActivation, nvfp4Shape(T, n, 0, 0), T * 10 * 2 * n * 2, n},
	} {
		plain, err := c.f(facts.Instance{}, c.s, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil {
			t.Fatal(err)
		}
		c.s.Out = plan.DtypeNVFP4
		packed, err := c.f(facts.Instance{}, c.s, motif.Load{}, facts.KernelFacts{}, env, nil)
		if err != nil {
			t.Fatal(err)
		}
		if want := c.read + T*10*c.per*9/16; math.Abs(packed[0].HBM-want) > 1e-6*want {
			t.Errorf("%s: %g bytes, want %g", name, packed[0].HBM, want)
		}
		if packed[0].CC <= plain[0].CC {
			t.Errorf("%s: quantizing costs no operations", name)
		}
	}
}

func TestFIGroupedNVFP4RefusesAnotherFormat(t *testing.T) {
	s := nvfp4Shape(64, 2048, 3072, 0)
	s.In = plan.DtypeMXFP4
	if _, err := moe.FIGroupedNVFP4(facts.Instance{Tile: [3]uint16{128, 64, 256}}, s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 148}, nil); err == nil {
		t.Error("mxfp4 weights priced as nvfp4")
	}
}
