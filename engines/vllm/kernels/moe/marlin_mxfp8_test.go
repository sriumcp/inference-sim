package moe_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/mla"
)

const h200SMs = 132

func hopperRow(lib, variant string) plan.KernelImpl {
	return plan.KernelImpl{Library: lib, Variant: variant, Version: "1", Arch: "sm_90a", CodeHash: "h", Toolkit: "t"}
}

// launch is one launch of an entry: its problem, the kernel chosen for it and its work on an H200.
type launch struct {
	desc dispatch.ProblemDesc
	inst facts.Instance
	work motif.Work
}

// hopper lowers entry l at counts c, chooses each launch by the engine's rules and counts its work.
func hopper(t *testing.T, l plan.LoweredLayer, c op.Counts) ([]launch, error) {
	t.Helper()
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}}
	for _, r := range [][2]string{{"vllm-csrc", "_moe_C.routing"}, {"vllm-csrc", "_C.act_and_mul"}, {"pytorch", "aten"}, {"pytorch", "inductor[triton-jit]"}} {
		p.ForwardRows = append(p.ForwardRows, hopperRow(r[0], r[1]))
	}
	if ep := l.Shape.KVHeads; ep > 1 {
		p.Forward = append(p.Forward, plan.LoweredLayer{Role: plan.RoleMoEDispatch, KernelImpl: hopperRow("pytorch", "aten"),
			Shape: plan.PrimitiveShape{N: l.Shape.K, M: l.Shape.M}, Collective: &plan.Collective{Group: ep}})
	}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	ps, err := o.Counts(&p.Forward[0], &c, nil)
	if err != nil {
		return nil, err
	}
	choose, compiled := rules.Chooser{moe.Rules(), rules.Streaming}, moe.Facts{Next: motifs.FactFree{}}
	var out []launch
	for _, x := range ps {
		row := facts.Row{Library: l.KernelImpl.Library, Variant: l.KernelImpl.Variant, Arch: "sm_90a"}
		switch x.Desc.Kind {
		case dispatch.ProblemReduction, dispatch.ProblemScan:
			row.Library, row.Variant = "vllm-csrc", "_moe_C.routing"
		case dispatch.ProblemElementwise:
			row.Library, row.Variant = "vllm-csrc", "_C.act_and_mul"
		}
		q := &dispatch.Query{Row: row, Desc: x.Desc}
		q.Ctx.SMs = h200SMs
		k, err := choose.Choose(q, hopperEnv{src: compiled, row: row})
		if err != nil {
			return nil, err
		}
		ws, err := motifs.Coster{}.CostAll(k.Instance(), x.Desc.Shape, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: h200SMs}, nil)
		if err != nil {
			return nil, err
		}
		out = append(out, launch{x.Desc, k.Instance(), ws[0]})
	}
	return out, nil
}

type hopperEnv struct {
	dispatch.Env
	src facts.Source
	row facts.Row
}

func (e hopperEnv) Facts(i facts.Instance) (facts.KernelFacts, error) {
	return e.src.Facts(facts.KeyOf(e.row, i))
}

func dense(role string, n, k int) plan.LoweredLayer {
	return plan.LoweredLayer{Role: role, KernelImpl: hopperRow(linear.MarlinRow.Library, linear.MarlinRow.Variant),
		Shape: plan.PrimitiveShape{N: n, K: k, Format: linear.MXFP8}}
}

func tokens(n int) op.Counts {
	return op.Counts{Tokens: n, Padded: n, Requests: n, Launch: plan.LaunchEager}
}

// GIVEN an MXFP8 linear on the dense Marlin kernel and marlin_gemm's launch loop (marlin.cu:421-540@93d8f834), run here
// WHEN it is lowered at row counts around the tile, the launch limit and the block sizes
// THEN it launches the loop's splits; each launch multiplies its rows, padded to its blocks, by the whole weight, shared
// over persistent CTAs of which the busiest has at most one k-tile more than the mean; and each reads the weight (33 bytes per 32
// elements), its rows' inputs and outputs.
func TestDenseMarlinRunsTheLauncherLoop(t *testing.T) {
	for _, w := range [][2]int{{2304, 6144}, {6144, 1536}, {4096, 6144}, {4224, 6144}, {128, 256}} {
		for _, m := range []int{1, 8, 9, 16, 33, 63, 64, 100, 1024, 1100, 8192, 8193, 16384} {
			got, err := hopper(t, dense(plan.RoleLinear, w[0], w[1]), tokens(m))
			if err != nil {
				t.Fatal(err)
			}
			most := 16
			if w[0] <= 4096 {
				most = 128
			}
			var want []int
			for rest := m; rest > 0; {
				rows := rest
				if par := min(rest/64, most); par > 0 {
					rows = par * 64
				}
				want = append(want, rows)
				rest -= rows
			}
			if len(got) != len(want) {
				t.Errorf("%d rows of %v: %d launches, the loop makes %d", m, w, len(got), len(want))
				continue
			}
			for i, rows := range want {
				block := min((rows+15)/16, 4) * 16
				if rows <= 8 {
					block = 8
				}
				padded := (rows + block - 1) / block * block
				g, all := got[i].work, float64(2*padded*w[0]*w[1])
				if done := g.TCBF16 * g.Units; done < all || done > all+g.Units*2*64*256*128 {
					t.Errorf("%d rows of %v, launch %d: %g tensor operations of %g", m, w, i, done, all)
				}
				if g.Units > h200SMs || g.Occ != 1 {
					t.Errorf("%d rows of %v, launch %d: %g CTAs, %g to an SM", m, w, i, g.Units, g.Occ)
				}
				if want := float64(w[0]*w[1])*33/32 + float64(2*rows*(w[0]+w[1])); math.Abs(g.HBM-want) > 1 {
					t.Errorf("%d rows of %v, launch %d: reads and writes %g bytes, want %g", m, w, i, g.HBM, want)
				}
			}
		}
	}
}

// GIVEN marlin_gemm's configurations in its order (marlin.cu:140-153, 280-310, 455-475@93d8f834)
// WHEN rows and widths select one
// THEN it is the first whose tiles divide the weight, the 64-column one where the launch is too small for the GPU, and a
// weight none divides is refused.
func TestDenseMarlinPicksTheFirstFittingConfiguration(t *testing.T) {
	for _, c := range []struct{ m, n, k, block, tn, tk, warps int }{
		{64, 6144, 6144, 64, 64, 128, 4},   // 24 tiles of 256 columns x 4 = 96 <= 132 SMs: the small configuration
		{128, 6144, 6144, 64, 256, 64, 8},  // 48 x 4 > 132
		{32, 12288, 6144, 32, 256, 64, 8},  // 48 x 4 > 132
		{8, 6144, 6144, 8, 128, 128, 8},    // 48 x 4 > 132
		{16, 6144, 6144, 16, 128, 128, 8},  // likewise
		{16, 6144, 6208, 16, 128, 64, 4},   // 6208 is a multiple of 64 alone
		{8, 3072, 6144, 8, 64, 128, 4},     // 24 x 4 <= 132: likewise
		{8, 3072, 6208, 8, 128, 64, 4},     // it does not divide 6208
		{128, 6272, 6144, 64, 128, 64, 4},  // 6272 is a multiple of 128 alone
		{128, 12224, 6144, 64, 64, 128, 4}, // 12224 is a multiple of 64 alone
	} {
		got, err := hopper(t, dense(plan.RoleLinear, c.n, c.k), tokens(c.m))
		if err != nil {
			t.Fatal(err)
		}
		i := got[0].inst
		if int(i.Tile[0]) != c.block || int(i.Tile[1]) != c.tn || int(i.Tile[2]) != c.tk || int(i.Warps) != c.warps {
			t.Errorf("%d x %d x %d: blocks of %d rows, %d columns, depth %d, %d warps; want %+v", c.m, c.n, c.k, i.Tile[0], i.Tile[1], i.Tile[2], i.Warps, c)
		}
	}
	if _, err := hopper(t, dense(plan.RoleLinear, 6000, 6144), tokens(8)); err == nil {
		t.Error("6,000 columns, which no configuration divides, launched")
	}
}

// GIVEN an MXFP8 gated MLP on the dense Marlin kernel
// WHEN it is lowered
// THEN it is the linears of its two weights, with the activation between them.
func TestAGatedMarlinMLPIsItsTwoLinears(t *testing.T) {
	for _, m := range []int{5, 700, 5000} {
		mlp, err := hopper(t, dense(plan.RoleGatedMLP, 1536, 6144), tokens(m))
		if err != nil {
			t.Fatal(err)
		}
		up, _ := hopper(t, dense(plan.RoleLinear, 3072, 6144), tokens(m))
		down, _ := hopper(t, dense(plan.RoleLinear, 6144, 1536), tokens(m))
		want := append(append(append([]launch(nil), up...), launch{}), down...)
		if len(mlp) != len(want) {
			t.Fatalf("%d tokens: %d launches, want %d", m, len(mlp), len(want))
		}
		for i, w := range want {
			if i != len(up) && mlp[i].work != w.work {
				t.Errorf("%d tokens, launch %d: %+v, the linear's %+v", m, i, mlp[i].work, w.work)
			}
		}
	}
}

// m3Moe is MiniMax-M3's experts (top-k 4 of 128, hidden 6144) in format f on row r.
func m3Moe(r experts.Row, n, ep, heads int) plan.LoweredLayer {
	return plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: hopperRow(r.Library, r.Variant),
		Shape: plan.PrimitiveShape{M: 4, N: n, K: 6144, Experts: 128, Format: experts.MXFP8, KVHeads: ep, Heads: heads}}
}

func ofKind(ls []launch, k dispatch.ProblemKind) (out []launch) {
	for _, l := range ls {
		if l.desc.Kind == k {
			out = append(out, l)
		}
	}
	return out
}

// GIVEN MiniMax-M3's MXFP8 experts on Marlin over 8 ranks, which share their tokens (one tensor-parallel group) or each
// bring their own (data parallel)
// WHEN a rank's t tokens are lowered
// THEN the experts run t, or 8t, tokens' rows, an eighth of them on this rank; both the alignment and the GEMMs use the block
// fused_marlin_moe picks from all of those rows over the rank's 16 experts (marlin_moe.py@93d8f834: M is not scaled to the
// local experts first); and the router scores this rank's t tokens alone.
func TestMarlinMXFP8UnderExpertParallelism(t *testing.T) {
	for _, own := range []bool{true, false} {
		for _, n := range []int{1, 3, 5, 8, 30, 64, 1000} {
			heads, group := shapeflag.MarlinSigmoid, 8*n
			if own {
				heads, group = heads|shapeflag.MarlinOwnTokens, n
			}
			ls, err := hopper(t, m3Moe(experts.Marlin, 3072, 8, heads), tokens(n))
			if err != nil {
				t.Fatal(err)
			}
			block := 64
			for _, b := range []int{8, 16, 32, 48, 64} {
				if float64(group*4)/16/float64(b) < 0.9 {
					block = b
					break
				}
			}
			gemms, align, route := ofKind(ls, dispatch.ProblemGroupedGEMM), ofKind(ls, dispatch.ProblemScan), ofKind(ls, dispatch.ProblemReduction)
			if len(gemms) != 2 || len(align) != 1 || len(route) != 1 {
				t.Fatalf("%d tokens: launches %+v", n, ls)
			}
			for _, g := range append(gemms, align...) {
				if int(g.inst.Tile[0]) != block {
					t.Errorf("%d tokens, shared %v: a block of %d rows, want %d", n, own, g.inst.Tile[0], block)
				}
			}
			share := (group*4 + 7) / 8
			if rows := int(gemms[0].desc.Shape.M * 4); rows < share || rows >= share+4 {
				t.Errorf("%d tokens, shared %v: the rank's experts run %d rows, want %d", n, own, rows, share)
			}
			alone, err := hopper(t, m3Moe(experts.Marlin, 3072, 1, shapeflag.MarlinSigmoid), tokens(n))
			if err != nil {
				t.Fatal(err)
			}
			if a := ofKind(alone, dispatch.ProblemReduction)[0]; a.work != route[0].work {
				t.Errorf("%d tokens, shared %v: the router's work is %+v, on one rank %+v", n, own, route[0].work, a.work)
			}
		}
	}
}

// GIVEN the same experts in MXFP8 and MXFP4 on one rank
// WHEN a step is lowered
// THEN the MXFP8 GEMMs read more bytes, up to the 33/17 of the weights', and issue no fewer instructions for the same tensor work.
func TestMarlinMXFP8AgainstMXFP4(t *testing.T) {
	for _, n := range []int{1, 64, 4096} {
		eight, err := hopper(t, m3Moe(experts.Marlin, 3072, 1, 0), tokens(n))
		if err != nil {
			t.Fatal(err)
		}
		l := m3Moe(experts.Marlin, 3072, 1, 0)
		l.Shape.Format = experts.MXFP4
		four, err := hopper(t, l, tokens(n))
		if err != nil {
			t.Fatal(err)
		}
		a, b := ofKind(eight, dispatch.ProblemGroupedGEMM), ofKind(four, dispatch.ProblemGroupedGEMM)
		for i := range a {
			x, y := a[i].work, b[i].work
			if r := x.HBM / y.HBM; r <= 1 || r > 33.0/17+1e-9 {
				t.Errorf("%d tokens, GEMM %d: MXFP8 reads %.3f of MXFP4's bytes", n, i, r)
			}
			if a[i].inst.Tile == b[i].inst.Tile && (x.CC*x.Units < y.CC*y.Units*0.95 || x.TCBF16*x.Units != y.TCBF16*y.Units && a[i].inst.Algo == b[i].inst.Algo) {
				t.Errorf("%d tokens, GEMM %d: MXFP8 issues %g over %g tensor operations, MXFP4 %g over %g", n, i, x.CC*x.Units, x.TCBF16*x.Units, y.CC*y.Units, y.TCBF16*y.Units)
			}
		}
	}
}

// GIVEN MXFP8 experts on the rows whose MXFP8 code was not read
// WHEN they are lowered
// THEN they are refused.
func TestMXFP8ExpertsAreRefusedElsewhere(t *testing.T) {
	for _, r := range []experts.Row{experts.OAI, experts.Humming} {
		if _, err := hopper(t, m3Moe(r, 3072, 1, 0), tokens(8)); err == nil {
			t.Errorf("%s %s: lowered", r.Library, r.Variant)
		}
	}
}
