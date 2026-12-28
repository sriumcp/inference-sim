package moe_test

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
)

// The sm_90a rows of engines/vllm/kernel_impls_layered.json the experts role names.
var (
	rowOAI = plan.KernelImpl{Library: "triton_kernels", Version: "3ef5021860f07f76820cce2e4c8e92d5e834bf39", Variant: "matmul_ogs[jit]",
		Arch: "sm_90a", CodeHash: "d48adb4206bf77534d3a167f8167151fbff27ce656f42997d6e422176aa00136", Toolkit: "triton (torch==2.14.0)"}
	rowMarlin = plan.KernelImpl{Library: "vllm-csrc", Version: "3b3ffc977c2acdaebfd3b02ac61ad88584266408", Variant: "_moe_C.moe_wna16_marlin_gemm[ptx-jit]",
		Arch: "sm_90a", CodeHash: "0e5d27d12bf4f80104bf906e27c8d9d272273024fb6ef7861a0d385b549173df", Toolkit: "cuda V13.2.78"}
	rowRouting = plan.KernelImpl{Library: "vllm-csrc", Version: "3b3ffc977c2acdaebfd3b02ac61ad88584266408", Variant: "_moe_C.routing",
		Arch: "sm_90a", CodeHash: "9a83c0258774eeab94af04e1d947674163c31b901992b7247deeddae7257c8fd", Toolkit: "cuda V13.2.78"}
	rowAct = plan.KernelImpl{Library: "vllm-csrc", Version: "3b3ffc977c2acdaebfd3b02ac61ad88584266408", Variant: "_C.act_and_mul",
		Arch: "sm_90a", CodeHash: "fcb9d8be2a0af1280b0b30ef920607f874dca41d1a93e5ba068b36c3321ec96e", Toolkit: "cuda V13.2.78"}
	rowAten = plan.KernelImpl{Library: "pytorch", Version: "2.14.0+cu132", Variant: "aten",
		Arch: "sm_90a", CodeHash: "027ffa73e724575b18e81ebc2c991ee04a5b06175cd11311b313863bdda21dd1", Toolkit: "cuda 13.2"}
)

// gpt-oss-120b (catalog graph): hidden, experts, top_k, intermediate.
const hidden, numExperts, topK, inter = 2880, 128, 4, 2880

// marlinRegs is the register count round 3 assumed for every Marlin thread config (lower_moe.py
// MARLIN_REGS, guessed: no sm_90 SASS ships); the fixture was priced with it, so the parity test
// states it as the Layer 2 fact.
const marlinRegs = 201

// The streaming elementwise rule the shared rules give the aten and act_and_mul rows (the
// elementwise convention, motifs.KernelStream); stated here so the test composes without them.
var streamSet = rules.Set{ByKind: map[dispatch.ProblemKind]rules.Rule{
	dispatch.ProblemElementwise: func(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error) {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelStream}), nil
	}}}

type regsEnv struct {
	dispatch.Env
	regs uint32
}

func (e regsEnv) Facts(facts.Instance) (facts.KernelFacts, error) {
	return facts.KernelFacts{Regs: e.regs}, nil
}

// chooser is the engine's MoE rules with the Marlin row reading regs as its compiled fact.
func chooser(regs uint32) rules.Chooser {
	s := moe.Rules()
	m := s.ByRow[moe.RowMarlin]
	s.ByRow[moe.RowMarlin] = func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
		return m(q, regsEnv{env, regs})
	}
	return rules.Chooser{s, streamSet}
}

// entry is the experts entry Layer 6 emits for gpt-oss at tp: top_k, the model's per-rank
// intermediate, the hidden size, the experts, MXFP4.
func entry(row plan.KernelImpl, tp int) plan.LoweredLayer {
	l := plan.LoweredLayer{Primitive: plan.PrimMoEGroupedGEMM, KernelImpl: row, Role: plan.RoleExperts}
	l.Shape.M, l.Shape.N, l.Shape.K, l.Shape.Experts = topK, inter/tp, hidden, numExperts
	l.Shape.Format = experts.MXFP4
	return l
}

func rel(a, b float64) float64 {
	if a == b {
		return 0
	}
	return math.Abs(a-b) / math.Max(math.Abs(a), math.Abs(b))
}

// works is the launches of probs as the core costs them: the chooser's instance, the registry's motif.
func works(t *testing.T, h *r3.Harness, probs []op.Problem, me *motif.Env) []motif.Work {
	t.Helper()
	var out []motif.Work
	for i := range probs {
		p := &probs[i]
		ch, err := h.Chooser.Choose(&dispatch.Query{Row: h.Rows[p.Row], Desc: p.Desc, Ctx: h.Ctx}, nil)
		if err != nil {
			t.Fatal(err)
		}
		out, err = motifs.Coster{}.CostAll(ch.Instance(), p.Desc.Shape, p.Load, facts.KernelFacts{}, me, out)
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// fieldErr is the largest relative difference of two work vectors over the fields round 3's launch
// schema carries, skipping skip.
func fieldErr(a, b motif.Work, skip map[string]bool) (float64, string) {
	pairs := map[string][2]float64{"grid": {a.Grid, b.Grid}, "occ": {a.Occ, b.Occ}, "units": {a.Units, b.Units},
		"tc": {a.TCBF16, b.TCBF16}, "cc": {a.CC, b.CC}, "sfu": {a.SFU, b.SFU}, "hbm": {a.HBM, b.HBM}, "l2": {a.L2, b.L2},
		"dep": {a.Dep, b.Dep}, "graph": {a.Graph, b.Graph}, "mma_v2": {a.MMAV2, b.MMAV2}, "skew": {a.Skew, b.Skew}, "ilp": {a.ILP, b.ILP}}
	worst, at := 0.0, ""
	for k, v := range pairs {
		if skip[k] {
			continue
		}
		if e := rel(v[0], v[1]); e > worst {
			worst, at = e, k
		}
	}
	return worst, at
}

// price is the (G, H) of ws through the waves form at h's θ.
func price(h *r3.Harness, me *motif.Env, ws []motif.Work) (G, H float64) {
	for _, w := range ws {
		v := h.View()
		p := waves.Pricer{}.Price(w, me, &v)
		G += p.Device
		H += p.Host
	}
	return G, H
}

type keyed struct {
	key  [2]float64
	G, H float64
}

// opPrices is each distinct key of the fixture's moe op (by name suffix) and its price.
func opPrices(c *r3.Config, suffix string) []keyed {
	seen := map[[2]float64]bool{}
	var out []keyed
	for _, s := range c.Steps {
		for name, o := range s.Ops {
			if !strings.HasSuffix(name, suffix) {
				continue
			}
			k := [2]float64{o.Key[0], o.Key[1]}
			if !seen[k] {
				seen[k] = true
				out = append(out, keyed{k, o.G, o.H})
			}
		}
	}
	return out
}

func lower(t *testing.T, l plan.LoweredLayer, rows []plan.KernelImpl, key [2]float64) (*forward.Lowerer, []op.Problem) {
	t.Helper()
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: rows}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	cnt := &op.Counts{Tokens: int(key[0]), Padded: int(key[0]), Launch: plan.LaunchEager}
	if key[1] == 1 {
		cnt.Launch = plan.LaunchGraph
		p.Graphs.Buckets = []int{int(key[0])}
	}
	probs, err := o.Counts(&p.Forward[0], cnt, nil)
	if err != nil {
		t.Fatal(err)
	}
	return o, probs
}

// The launches whose counts depend on the routing draw: round 3 averaged five seeded draws, the
// motifs take the closed-form expectation, so they agree exactly only where the draw is
// deterministic (one token: k experts, one row each).
var drawn = map[string]bool{"matmul_ogs_w13": true, "matmul_ogs_w2_scatter": true, "marlin_moe_w13": true, "marlin_moe_w2": true}

type parity struct {
	n, exact        int
	worst, worstAll float64
	at              string
}

func (p parity) String() string {
	return fmt.Sprintf("%d keys (%d deterministic): deterministic max rel err %.3g; drawn keys max rel err %.3g (%s)", p.n, p.exact, p.worst, p.worstAll, p.at)
}

// check compares one key's launches and price with the fixture's.
func (p *parity) check(t *testing.T, tag string, h *r3.Harness, me *motif.Env, got []motif.Work, ref *r3.Lowered, refG, refH float64, skip map[string]map[string]bool) {
	t.Helper()
	if len(got) != len(ref.Launches) {
		t.Fatalf("%s: %d launches, round 3 %d", tag, len(got), len(ref.Launches))
	}
	det := ref.Key[0] == 1
	measured := false
	adj := make([]motif.Work, len(got))
	for i, la := range ref.Launches {
		adj[i] = la.Work()
		if skip[la.Name]["dep"] {
			adj[i].Dep = got[i].Dep // the elementwise convention's dependent trips (see the test's doc)
		}
		if skip[la.Name]["tc"] {
			adj[i].TCBF16 = got[i].TCBF16
		}
		if skip[la.Name]["measured"] { // priced by its measured form since, not by round 3's guess
			measured, adj[i] = true, got[i]
			continue
		}
		if drawn[la.Name] && !det {
			continue
		}
		if e, f := fieldErr(got[i], la.Work(), skip[la.Name]); e > 1e-9 {
			t.Errorf("%s launch %d %s: %s differs by %.3g\n got %+v\n ref %+v", tag, i, la.Name, f, e, got[i], la.Work())
		}
	}
	G, H := price(h, me, got)
	aG, aH := price(h, me, adj)
	e := max(rel(G, aG), rel(H, aH))
	raw := max(rel(G, refG), rel(H, refH))
	p.n++
	if det {
		p.exact++
		if e > 1e-9 {
			t.Errorf("%s: G %.17g H %.17g, round 3 %.17g %.17g (raw %.17g %.17g)", tag, G, H, aG, aH, refG, refH)
		}
		p.worst = max(p.worst, e)
	} else if !measured && raw > p.worstAll {
		p.worstAll, p.at = raw, tag
	}
}

// GIVEN round 3's gpt-oss-120b fixture at TP 1, 2, 4 and 8 (the OAI triton_kernels path the pin
// recipe lowers, vllm-0.35.0.py layers_gpt_oss "moe") at every key (padded tokens, graph) its batches reach
// WHEN the experts entry on the matmul_ogs row is lowered (Layer 5), the engine's rules choose
// (Layer 4: opt_flags) and the motifs cost the choice (Layer 3)
// THEN the eight launches match round 3's field by field to 1e-9, the routing and reduction at
// every key, and with them the op's (G, H) at the fixture's θ at one token, on round 3's launches and guessed
// dequantisation (TritonMeasured off); oai_test.go checks the counts that replaced both.
func TestOAIExpertsMatchRound3(t *testing.T) {
	was := mm.TritonMeasured
	mm.TritonMeasured = false
	t.Cleanup(func() { mm.TritonMeasured = was })
	fx := r3.Load(t)
	c0 := layeredtest.Chip(t)
	me := &motif.Env{Chip: c0, SMs: c0.SMCount}
	var p parity
	for ci := range fx.Configs {
		c := &fx.Configs[ci]
		for _, k := range opPrices(c, "/moe") {
			o, probs := lower(t, entry(rowOAI, c.TP), nil, k.key)
			h := r3.NewHarness(t, o.Rows(), chooser(0))
			for _, name := range []string{"L:swa_moe/moe", "L:full_moe/moe"} {
				ref := c.Find(name, k.key[:])
				if ref == nil {
					t.Fatalf("tp%d %v: no %s lowering", c.TP, k.key, name)
				}
				p.check(t, fmt.Sprintf("tp%d %s %v", c.TP, name, k.key), h, me, works(t, h, probs, me), ref, k.G, k.H,
					map[string]map[string]bool{"matmul_ogs_w13": {"measured": true}, "matmul_ogs_w2_scatter": {"measured": true}})
			}
		}
	}
	if p.exact < 8 || p.n < 100 {
		t.Fatalf("only %d keys (%d deterministic)", p.n, p.exact)
	}
	t.Log(p)
}

func loadMarlin(t *testing.T) *r3.Fixture {
	_, here, _, _ := runtime.Caller(0)
	f, err := os.Open(filepath.Join(filepath.Dir(here), "..", "..", "..", "..", "substrate", "kernel", "layered", "testdata", "r3_gptoss_marlin.json.gz"))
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

// GIVEN the Marlin fixture (substrate/registry/experiments/invariance/w4/fixtures_marlin.py: round 3's
// _vdiff.py MARLIN branch for gpt-oss at the pin, lower_marlin at version 0.35.0) at TP 1-8
// WHEN the experts entry on the Marlin row, with the routing, activation and aten rows in
// ForwardRows, is lowered, chosen (block_size_m, determine_exec_config at round 3's 201 registers)
// and costed
// THEN the nine launches (pad, topk_softmax, moe_align, count_and_sort, w13, activation, w2, sum,
// slice) match round 3's to 1e-9, the GEMMs where the routing is deterministic; and there the op's
// (G, H) equal round 3's to 1e-9 with one stated exception: the activation and the top-k sum are
// streaming kernels on rows the shared elementwise rule prices (motifs.Stream), whose dependent
// round trips are that convention's, where lower_moe.py ew gave them one each; the raw difference
// is reported.
func TestMarlinExpertsMatchRound3(t *testing.T) {
	defer func(s, i, h bool) { mm.MarlinStripes, mm.MarlinIssue, mm.MarlinHopperRate = s, i, h }(mm.MarlinStripes, mm.MarlinIssue, mm.MarlinHopperRate)
	mm.MarlinStripes, mm.MarlinIssue, mm.MarlinHopperRate = false, false, false // round 3's schedule, its estimate of the instructions and its rate
	fx := loadMarlin(t)
	c0 := layeredtest.Chip(t)
	me := &motif.Env{Chip: c0, SMs: c0.SMCount}
	// One token runs the compiled kernels' 8-row block (amendment T), half the tensor work of round 3's 16-row one.
	rows := map[string]bool{"tc": true}
	skip := map[string]map[string]bool{"silu_and_mul": {"dep": true}, "moe_sum": {"dep": true}, "marlin_moe_w13": rows, "marlin_moe_w2": rows}
	var p parity
	rawDet := 0.0
	for ci := range fx.Configs {
		c := &fx.Configs[ci]
		for _, k := range opPrices(c, "moe") {
			o, probs := lower(t, entry(rowMarlin, c.TP), []plan.KernelImpl{rowRouting, rowAct, rowAten}, k.key)
			h := r3.NewHarness(t, o.Rows(), chooser(marlinRegs))
			ref := c.Find("moe", k.key[:])
			if ref == nil {
				t.Fatalf("tp%d %v: no lowering", c.TP, k.key)
			}
			got := works(t, h, probs, me)
			p.check(t, fmt.Sprintf("tp%d %v", c.TP, k.key), h, me, got, ref, k.G, k.H, skip)
			if k.key[0] == 1 {
				G, H := price(h, me, got)
				rawDet = max(rawDet, max(rel(G, k.G), rel(H, k.H)))
			}
		}
	}
	if p.exact < 8 || p.n < 100 {
		t.Fatalf("only %d keys (%d deterministic)", p.n, p.exact)
	}
	t.Logf("%v; deterministic keys against the raw fixture (the elementwise dependent trips): %.3g", p, rawDet)
}

// GIVEN the Marlin row and a Layer 2 that states no register count for its kernels
// WHEN the rule chooses a thread configuration
// THEN it refuses, naming Layer 4 and the register count determine_exec_config reads: no default.
func TestMarlinRuleRefusesWithoutRegisters(t *testing.T) {
	o, probs := lower(t, entry(rowMarlin, 4), []plan.KernelImpl{rowRouting, rowAct, rowAten}, [2]float64{1, 1})
	h := r3.NewHarness(t, o.Rows(), chooser(0))
	for i := range probs {
		pr := &probs[i]
		if pr.Desc.Kind != dispatch.ProblemGroupedGEMM {
			continue
		}
		_, err := h.Chooser.Choose(&dispatch.Query{Row: h.Rows[pr.Row], Desc: pr.Desc, Ctx: h.Ctx}, regsEnv{})
		if err == nil || !strings.Contains(err.Error(), "layer 4") || !strings.Contains(err.Error(), "register") {
			t.Fatalf("no registers: %v", err)
		}
		return
	}
	t.Fatal("no grouped GEMM")
}

// GIVEN a plan whose experts entry names the Marlin row but whose ForwardRows omit the routing row
// WHEN Layer 5 lowers it
// THEN it refuses, naming the missing row, rather than pricing routing on another row.
func TestMarlinNeedsItsRoutingRow(t *testing.T) {
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{entry(rowMarlin, 4)}, ForwardRows: []plan.KernelImpl{rowAct, rowAten}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	_, err = o.Counts(&p.Forward[0], &op.Counts{Tokens: 1, Padded: 1, Launch: plan.LaunchEager}, nil)
	if err == nil || !strings.Contains(err.Error(), "_moe_C.routing") {
		t.Fatalf("missing routing row: %v", err)
	}
}
