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

// GIVEN the CUTLASS sequence over per-tensor FP8 weights and over bf16 ones, at Nemotron-3 Super's experts on one of eight ranks
// WHEN each launch runs T tokens at the same tiles
// THEN the two do the same multiplications, the fp8 ones on the fp8 rate; every stored number the products read is half as
// long (their bf16 output is not); the expanded rows and what the activation writes are fp8; and only the block-scaled path
// pads an empty rank.
func TestPerTensorFP8HalvesWhatTheProductsRead(t *testing.T) {
	fp := func(T, n, k int64, flags uint32, out plan.Dtype) motif.Shape {
		s := bf16Shape(T, n, k, flags|moe.EPFlags(8))
		s.In, s.Out = plan.DtypeFP8, out
		return s
	}
	bf := func(T, n, k int64, flags uint32) motif.Shape { return bf16Shape(T, n, k, flags|moe.EPFlags(8)) }
	run := func(ws []motif.Work, err error) []motif.Work {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return ws
	}
	none, facts0 := motif.Load{}, facts.KernelFacts{}
	for _, T := range []int64{1, 128, 8192} {
		rows := moe.Routing{T: T, E: 512, K: 22, L: 64}.LocalPairs()
		for _, p := range []struct {
			n, k  int64
			flags uint32
		}{{2688, 1024, 0}, {1024, 2688, moe.FlagDown}} {
			inst := facts.Instance{Tile: [3]uint16{128, 64, 128}, Algo: moe.AlgoSwapAB}
			q := run(moe.FIGroupedBF16(inst, fp(T, p.n, p.k, p.flags, plan.DtypeBF16), none, facts0, fiEnv, nil))
			inst.Tile[2] = 64
			b := run(moe.FIGroupedBF16(inst, bf(T, p.n, p.k, p.flags), none, facts0, fiEnv, nil))
			x, y := q[len(q)-1], b[len(b)-1]
			if x.TCBF16 != 0 || rel(x.TCFP8*x.Units, tensorOps(y)) > 1e-12 {
				t.Errorf("T %d N %d: fp8 %g on the fp8 rate and %g on bf16's, want %g", T, p.n, x.TCFP8*x.Units, x.TCBF16, tensorOps(y))
			}
			written := rows * float64(2*p.n)
			if rel(2*(x.HBM-written), y.HBM-written) > 1e-12 {
				t.Errorf("T %d N %d: reads %g bytes, bf16 %g", T, p.n, x.HBM-written, y.HBM-written)
			}
		}
		e := run(moe.FIExpand(facts.Instance{}, fp(T, 0, 1024, 0, plan.DtypeFP8), none, facts0, fiEnv, nil))
		if want := (float64(T) + rows) * 1024; rel(e[0].HBM, want) > 1e-12 {
			t.Errorf("T %d: the expansion moves %g bytes, want %g", T, e[0].HBM, want)
		}
		a := run(moe.FIActNonGated(facts.Instance{}, fp(T, 2688, 0, moe.FlagNonGated, plan.DtypeFP8), none, facts0, fiEnv, nil))
		if want := rows * 2688 * 3; rel(a[0].HBM, want) > 1e-12 {
			t.Errorf("T %d: the activation moves %g bytes, want %g", T, a[0].HBM, want)
		}
		plain := run(moe.FIPrologue(facts.Instance{}, fp(T, 0, 0, 0, plan.DtypeFP8), none, facts0, fiEnv, nil))
		padded := run(moe.FIPrologue(facts.Instance{}, fp(T, 0, 0, 0, plan.DtypeBF16), none, facts0, fiEnv, nil))
		if len(padded) != len(plain)+1 {
			t.Errorf("T %d: %d launches sort the rows, %d with the block-scaled path's pad", T, len(plain), len(padded))
		}
	}
}

// GIVEN the CuTe DSL products over bf16 weights beside the CUTLASS ones at an unswapped tile of the same size
// WHEN they run T tokens
// THEN they multiply the same padded tiles; the first reads each token's row once out of the T rows it gathers from, however
// many experts chose it, where CUTLASS reads the expanded copies, and activates in the same launch; and the sort moves no row:
// its bytes do not depend on the hidden size.
func TestCuteDSLGathersInsteadOfExpanding(t *testing.T) {
	none, facts0 := motif.Load{}, facts.KernelFacts{}
	for _, T := range []int64{1, 200, 3000, 8192} {
		inst := facts.Instance{Tile: [3]uint16{128, 128, 64}}
		up, down := bf16Shape(T, 2688, 1024, moe.EPFlags(8)), bf16Shape(T, 1024, 2688, moe.EPFlags(8)|moe.FlagDown)
		cut, err := moe.FIGroupedBF16(inst, up, none, facts0, fiEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		up.Flags |= moe.FlagNonGated
		a, err := moe.CDGroupedBF16(inst, up, none, facts0, fiEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		b, err := moe.CDGroupedBF16(inst, down, none, facts0, fiEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(a) != 1 || len(b) != 1 || rel(tensorOps(a[0]), tensorOps(cut[1])) > 1e-12 || a[0].CC <= 0 || b[0].CC != 0 {
			t.Errorf("T %d: up %+v, down %+v, want CUTLASS's product %+v with the activation in the first alone", T, a, b, cut[1])
		}
		rows := moe.Routing{T: T, E: 512, K: 22, L: 64}.LocalPairs()
		if saved := (rows - min(rows, float64(T))) * 1024 * 2; math.Abs(cut[1].HBM-a[0].HBM-saved) > 1e-9*cut[1].HBM {
			t.Errorf("T %d: reads %g bytes fewer than the expanded rows, want %g", T, cut[1].HBM-a[0].HBM, saved)
		}
		s, err := moe.CDSort(facts.Instance{}, up, none, facts0, fiEnv, nil)
		if err != nil {
			t.Fatal(err)
		}
		up.K, up.N = 4*up.K, 4*up.N
		wide, _ := moe.CDSort(facts.Instance{}, up, none, facts0, fiEnv, nil)
		if want := 1 + btoi(T > 4096); len(s) != want || s[len(s)-1].HBM != wide[len(wide)-1].HBM {
			t.Errorf("T %d: %d sort launches, want %d, of the same bytes at any width", T, len(s), want)
		}
	}
	bad := bf16Shape(8, 2688, 1024, 0)
	if _, err := moe.CDGroupedBF16(facts.Instance{Tile: [3]uint16{128, 128, 64}}, bad, none, facts0, fiEnv, nil); err == nil {
		t.Error("a gated first product priced")
	}
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}
