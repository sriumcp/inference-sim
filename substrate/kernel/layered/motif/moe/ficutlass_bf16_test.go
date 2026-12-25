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

// GIVEN the grouped GEMM of bf16 activations at one tile, with bf16 weights and with MXFP4 ones
// WHEN either problem runs at any token count
// THEN both do the same tensor work; the packed weights save what 4 bits and an 8-bit scale per 32 leave of 16 bits, for every
// active expert, and nothing of the activations; and the CUDA cores unpack them, at least an operation a weight and rows alike.
func TestFIGroupedMXFP4TradesBytesForUnpacking(t *testing.T) {
	inst := facts.Instance{Kernel: moe.KernelFIGroupedBF16, Tile: [3]uint16{128, 32, 128}, Algo: moe.AlgoSwapAB}
	for _, p := range []struct {
		n, k  int64
		flags uint32
	}{{768, 2944, 0}, {2944, 384, moe.FlagDown}} {
		last := 0.0
		for _, T := range []int64{1, 64, 512, 8192} {
			at := func(in plan.Dtype) motif.Work {
				s := bf16Shape(T, p.n, p.k, p.flags)
				s.In = in
				ws, err := moe.FIGroupedBF16(inst, s, motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
				if err != nil {
					t.Fatal(err)
				}
				return ws[len(ws)-1]
			}
			whole, packed := at(plan.DtypeBF16), at(plan.DtypeMXFP4)
			r := moe.Routing{T: T, E: 512, K: 22, L: 512}
			weights := r.Active() * float64(p.n*p.k)
			if saved := weights * (16 - 4 - 8.0/32) / 8; math.Abs(whole.HBM-packed.HBM-saved) > 1e-9*whole.HBM {
				t.Errorf("N %d T %d: MXFP4 weights save %g bytes, want %g", p.n, T, whole.HBM-packed.HBM, saved)
			}
			if a, b := tensorOps(whole), tensorOps(packed); math.Abs(a-b) > 1e-9*a {
				t.Errorf("N %d T %d: tensor work %g over bf16 weights, %g over MXFP4", p.n, T, a, b)
			}
			cc := packed.CC * packed.Units
			if whole.CC != 0 || cc < weights || cc < last {
				t.Errorf("N %d T %d: %g CUDA-core operations unpack %g weights, %g at fewer tokens; bf16 ones take %g", p.n, T, cc, weights, last, whole.CC)
			}
			last = cc
		}
		// A tile unpacks its weights once whatever tokens it takes, and scales a sum a token: half the tokens in a tile
		// halve the scaling alone, which leaves the unpacking, more than one operation a weight.
		one := func(tokens uint16) float64 {
			s, i := bf16Shape(1, p.n, p.k, p.flags), inst
			s.In, i.Tile[1] = plan.DtypeMXFP4, tokens
			ws, err := moe.FIGroupedBF16(i, s, motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
			if err != nil {
				t.Fatal(err)
			}
			return ws[len(ws)-1].CC * ws[len(ws)-1].Units
		}
		weights := (moe.Routing{T: 1, E: 512, K: 22, L: 512}).Active() * float64(p.n*p.k)
		if unpack := 2*one(16) - one(32); unpack < weights {
			t.Errorf("N %d: %g operations unpack %g weights", p.n, unpack, weights)
		}
	}
}

// GIVEN the gated activation WHEN it is gpt-oss's clamped one THEN it moves the same bytes and computes more.
func TestFIActivationClampsInMoreOperations(t *testing.T) {
	at := func(flags uint32) motif.Work {
		ws, err := moe.FIActivation(facts.Instance{}, bf16Shape(64, 384, 0, flags), motif.Load{}, facts.KernelFacts{}, fiEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ws[0]
	}
	if silu, glu := at(0), at(moe.FlagClampedGLU); glu.HBM != silu.HBM || glu.CC <= silu.CC {
		t.Errorf("clamped: %g bytes and %g operations; SiLU: %g and %g", glu.HBM, glu.CC, silu.HBM, silu.CC)
	}
}
