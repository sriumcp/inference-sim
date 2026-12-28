package fp8linear_test

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fp8linear"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
)

// The sm_90a rows of engines/vllm/kernel_impls_layered.json a block-FP8 linear names.
var (
	rowFI = plan.KernelImpl{Library: "flashinfer", Version: "0.7.6.post1", Variant: "fp8_blockscale_gemm_sm90[jit]",
		Arch: "sm_90a", CodeHash: "ac3a1526f4a2db3144cd64938a02c069401d88436fb2bd415c9e8c42f5514947", Toolkit: "cuda 13.2.1"}
	rowDG = plan.KernelImpl{Library: "deep_gemm", Version: "e9ba7349966c8fb96d89a2d3475d36d7b62feb7c", Variant: "fp8_gemm_nt[jit]",
		Arch: "sm_90a", CodeHash: "b0dec5ec90522a690410edb9fb5fcc26bcda044c4b415c70a6bd78a3e519696c", Toolkit: "cuda 13.2.1"}
	rowQ = plan.KernelImpl{Library: "vllm-csrc", Version: "3b3ffc977c2acdaebfd3b02ac61ad88584266408", Variant: "_C.per_token_group_fp8_quant",
		Arch: "sm_90a", CodeHash: "0d2236afb60d2141f3cdb89f73ddbf41e266550a2008cdac4f0958764a26db6a", Toolkit: "cuda V13.2.78"}
)

// MiniMax-M2.5 (catalog graph minimax-m2.5): hidden 3072, qkv_proj N 8192 = (48 + 2·8)·128, o_proj
// K 6144 = 48·128, both split over the tensor-parallel ranks.
const hidden, qkvN, oK = 3072, 8192, 6144

// fixture reads round 3's MiniMax-M2.5 fixture (w4/fixtures.py; configs[0] TP 4, configs[1] TP 8 with
// EP 8) into r3's types.
func fixture(t *testing.T) *r3.Fixture {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	p := filepath.Join(filepath.Dir(here), "..", "..", "..", "..", "substrate", "kernel", "layered", "testdata", "r3_minimax_m25_fixture.json.gz")
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var fx r3.Fixture
	if err := json.NewDecoder(z).Decode(&fx); err != nil {
		t.Fatal(err)
	}
	return &fx
}

func entry(n, k int) plan.LoweredLayer {
	l := plan.LoweredLayer{Primitive: plan.PrimGEMM, KernelImpl: rowFI, Role: plan.RoleLinear}
	l.Shape.N, l.Shape.K = n, k
	l.Shape.Format = linear.FP8Block128
	return l
}

// lower is the entry's problems at m tokens, graphed or eager, with the rows the plan lists.
func lower(t *testing.T, l plan.LoweredLayer, m int, graph bool) (*forward.Lowerer, []op.Problem) {
	t.Helper()
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{rowDG, rowQ}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	cnt := &op.Counts{Tokens: m, Padded: m, Launch: plan.LaunchEager}
	if graph {
		cnt.Launch = plan.LaunchGraph
		p.Graphs.Buckets = []int{m}
	}
	probs, err := o.Counts(&p.Forward[0], cnt, nil)
	if err != nil {
		t.Fatal(err)
	}
	return o, probs
}

// launch is one costed launch and the kernel that ran it.
type launch struct {
	kernel facts.KernelID
	row    facts.Row
	w      motif.Work
}

func cost(t *testing.T, o *forward.Lowerer, probs []op.Problem, me *motif.Env) []launch {
	t.Helper()
	ch := rules.Chooser{fp8linear.Rules()}
	var out []launch
	for i := range probs {
		p := &probs[i]
		row := o.Rows()[p.Row]
		c, err := ch.Choose(&dispatch.Query{Row: row, Desc: p.Desc, Ctx: dispatch.Ctx{SMs: int32(me.SMs)}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		ws, err := motifs.Coster{}.CostAll(c.Instance(), p.Desc.Shape, p.Load, facts.KernelFacts{}, me, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range ws {
			out = append(out, launch{c.Instance().Kernel, row, w})
		}
	}
	return out
}

func rel(a, b float64) float64 {
	if a == b {
		return 0
	}
	return math.Abs(a-b) / math.Max(math.Abs(a), math.Abs(b))
}

// GIVEN round 3's MiniMax-M2.5 fixture (TP 4; TP 8 with EP 8), ops L:attn_moe/qkv_proj and o_proj at
// every key [Tg, graph] its batches reach (Tg 1 to 8192, both sides of the M = 32 switch, odd and
// even eager counts)
// WHEN a block-FP8 linear entry is lowered (Layer 5), the engine's rules choose (Layer 4: FlashInfer's
// get_best_gemm_config below 32 rows, DeepGEMM's sm90 heuristic from 32) and the motifs cost the
// choice (Layer 3)
// THEN each launch (act_quant, gemm) equals round 3's in every Work field the fixture carries, to
// 1e-12 relative. No field is excepted.
func TestBlockFP8LinearMatchesRound3(t *testing.T) {
	fx := fixture(t)
	c0 := layeredtest.Chip(t)
	me := &motif.Env{Chip: c0, SMs: c0.SMCount}
	worst := map[string]float64{}
	keys := 0
	for ci := range fx.Configs {
		c := &fx.Configs[ci]
		ops := map[string]plan.LoweredLayer{
			"L:attn_moe/qkv_proj": entry(qkvN/c.TP, hidden),
			"L:attn_moe/o_proj":   entry(hidden, oK/c.TP),
		}
		for i := range c.Lowered {
			ref := &c.Lowered[i]
			l, ok := ops[ref.Op]
			if !ok {
				continue
			}
			keys++
			m, graph := int(ref.Key[0]), ref.Key[1] == 1
			o, probs := lower(t, l, m, graph)
			got := cost(t, o, probs, me)
			if len(got) != 2 || len(ref.Launches) != 2 {
				t.Fatalf("tp%d %s %v: %d launches, round 3 %d", c.TP, ref.Op, ref.Key, len(got), len(ref.Launches))
			}
			// Round 3 lists the GEMM first; the launch order is quantization then GEMM.
			byName := map[string]motif.Work{"act_quant": got[0].w, "gemm": got[1].w}
			for _, la := range ref.Launches {
				g, ok := byName[la.Name]
				if !ok {
					t.Fatalf("tp%d %s %v: round 3 launch %q has no counterpart", c.TP, ref.Op, ref.Key, la.Name)
				}
				want := la.Work()
				gv, wv := reflect.ValueOf(g), reflect.ValueOf(want)
				for f := 0; f < gv.NumField(); f++ {
					if gv.Field(f).Kind() != reflect.Float64 {
						continue // Outside, a note on the price
					}
					name := la.Name + "." + gv.Type().Field(f).Name
					e := rel(gv.Field(f).Float(), wv.Field(f).Float())
					worst[name] = max(worst[name], e)
					if e > 1e-12 {
						t.Errorf("tp%d %s %v %s: %.17g, round 3 %.17g", c.TP, ref.Op, ref.Key, name, gv.Field(f).Float(), wv.Field(f).Float())
					}
				}
			}
		}
	}
	if keys < 30 {
		t.Fatalf("only %d keys compared", keys)
	}
	names := make([]string, 0, len(worst))
	for k := range worst {
		names = append(names, k)
	}
	sort.Strings(names)
	var s string
	for _, k := range names {
		if worst[k] > 0 {
			s += fmt.Sprintf(" %s %.3g", k, worst[k])
		}
	}
	t.Logf("%d keys; fields with a nonzero max relative difference:%s", keys, s)
}

// GIVEN a block-FP8 linear (N 2048, K 3072)
// WHEN it runs at M = 31 and M = 32 rows
// THEN below 32 both launches are FlashInfer's (scale_1x128 with its fixed grid of SMs x 8, then the
// swap-AB GEMM, on the entry's row) and from 32 they are vLLM's group quantization (grid
// ceil(M·K/128/32)) then DeepGEMM, each on its own row (scaled_mm/flashinfer.py:309@3b3ffc97).
func TestTheDynamicKernelSwitchesAt32Rows(t *testing.T) {
	c0 := layeredtest.Chip(t)
	me := &motif.Env{Chip: c0, SMs: c0.SMCount}
	for _, tc := range []struct {
		m       int
		kernels [2]facts.KernelID
		rows    [2]string
		grid    float64
	}{
		{31, [2]facts.KernelID{gemm.KernelFP8Quant1x128, gemm.KernelFP8SwapAB}, [2]string{rowFI.Variant, rowFI.Variant}, float64(8 * c0.SMCount)},
		{32, [2]facts.KernelID{gemm.KernelFP8GroupQuant, gemm.KernelFP8DeepGEMM}, [2]string{rowQ.Variant, rowDG.Variant}, 32 * 3072 / 128 / 32},
	} {
		o, probs := lower(t, entry(2048, 3072), tc.m, true)
		got := cost(t, o, probs, me)
		for i := range got {
			if got[i].kernel != tc.kernels[i] || got[i].row.Variant != tc.rows[i] {
				t.Errorf("M %d launch %d: kernel %d on %s, want %d on %s", tc.m, i, got[i].kernel, got[i].row.Variant, tc.kernels[i], tc.rows[i])
			}
		}
		if got[0].w.Grid != tc.grid {
			t.Errorf("M %d: quantization grid %g, want %g", tc.m, got[0].w.Grid, tc.grid)
		}
	}
}

// GIVEN block-FP8 linears of several shapes (MiniMax, DeepSeek-like and Qwen-like N, K)
// WHEN M runs from 1 to 4096
// THEN laws hold at every M: the GEMM's tiles cover the output (units x tensor operations per unit
// >= 2·M·N·K, the padded work never less than the problem's), the quantization moves exactly the
// bf16 read, the fp8 write and one fp32 scale per 128-group (3·M·K + 4·M·K/128 bytes), and both
// launches' HBM bytes strictly increase with M.
func TestBlockFP8LinearLaws(t *testing.T) {
	c0 := layeredtest.Chip(t)
	me := &motif.Env{Chip: c0, SMs: c0.SMCount}
	for _, nk := range [][2]int{{2048, 3072}, {3072, 1536}, {24576, 1536}, {7168, 16384}, {4096, 7168}, {1024, 768}} {
		n, k := int64(nk[0]), int64(nk[1])
		var prevQ, prevG float64
		for m := int64(1); m <= 4096; m++ {
			o, probs := lower(t, entry(nk[0], nk[1]), int(m), m <= 512)
			got := cost(t, o, probs, me)
			q, g := got[0].w, got[1].w
			if g.Units*g.TCFP8 < float64(2*m*n*k) {
				t.Fatalf("N %d K %d M %d: tiles do %g tensor operations, the problem %d", n, k, m, g.Units*g.TCFP8, 2*m*n*k)
			}
			if want := float64(3*m*k + 4*m*k/128); q.HBM != want {
				t.Fatalf("N %d K %d M %d: quantization moves %g bytes, want %g", n, k, m, q.HBM, want)
			}
			if q.HBM <= prevQ || g.HBM <= prevG {
				t.Fatalf("N %d K %d M %d: HBM bytes did not increase (quant %g after %g, GEMM %g after %g)", n, k, m, q.HBM, prevQ, g.HBM, prevG)
			}
			prevQ, prevG = q.HBM, g.HBM
		}
	}
}
