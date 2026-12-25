package linear_test

import (
	"math"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// The sm_90a row of the vLLM engine's kernel_impls_layered.json for an unquantized linear
// (F.linear -> cuBLASLt precompiled kernel).
var cublasRow = plan.KernelImpl{Library: cublas.Library, Version: "13.4.0.1", Variant: cublas.Precompiled, Arch: "sm_90a",
	CodeHash: "a701fa3f194a11a5560c42cc9eff2b66a3628664954972169ce8a7c6712e90f8", Toolkit: "cuda V13.0.47"}

// gpt-oss-120b (catalog graph): hidden, query and KV heads, head dim, experts, vocabulary.
const hidden, heads, kvHeads, headDim, experts, vocab = 2880, 64, 8, 64, 128, 201088

// vLLM's capture sizes for max_capture 1024: 1, 2, 4, 8..248 by 8, 256..1024 by 16.
func buckets() []int {
	b := []int{1, 2, 4}
	for s := 8; s < 256; s += 8 {
		b = append(b, s)
	}
	for s := 256; s <= 1024; s += 16 {
		b = append(b, s)
	}
	return b
}

// entry is the Forward entry L6 emits for a fixture op at tp.
func entry(name string, tp int) plan.LoweredLayer {
	hq, hk := heads/tp, max(kvHeads/tp, 1)
	l := plan.LoweredLayer{Primitive: plan.PrimGEMM, KernelImpl: cublasRow, Role: plan.RoleLinear}
	switch name[strings.LastIndex(name, "/")+1:] {
	case "qkv_proj":
		l.Shape.N, l.Shape.K = (hq+2*hk)*headDim, hidden
	case "o_proj":
		l.Shape.N, l.Shape.K = hidden, hq*headDim
	case "router":
		l.Role, l.Shape.N, l.Shape.K = plan.RoleRouter, experts, hidden
	case "lm_head":
		l.Role, l.Shape.N, l.Shape.K = plan.RoleLMHead, vocab/tp, hidden
	default:
		return plan.LoweredLayer{}
	}
	l.Shape.Format.PayloadBits = 16
	return l
}

var launchOf = map[string]plan.Launch{"FULL": plan.LaunchGraph, "PIECEWISE": plan.LaunchPiecewise, "EAGER": plan.LaunchEager}

func rel(a, b float64) float64 {
	if a == b {
		return 0
	}
	return math.Abs(a-b) / math.Max(math.Abs(a), math.Abs(b))
}

// env prices a candidate as the harness does: its launches through the waves form at θ.
type env struct {
	th  theta.View
	me  motif.Env
	pr  *op.Problem
	all map[facts.ConfigID]float64
}

func (e *env) Facts(facts.Instance) (facts.KernelFacts, error) { return facts.KernelFacts{}, nil }

func (e *env) Price(inst facts.Instance) (motif.Priced, error) {
	ws, err := motifs.Coster{}.CostAll(inst, e.pr.Desc.Shape, e.pr.Load, facts.KernelFacts{}, &e.me, nil)
	if err != nil {
		return motif.Priced{}, err
	}
	var p motif.Priced
	for _, w := range ws {
		q := waves.Pricer{}.Price(w, &e.me, &e.th)
		p.Device += q.Device
		p.Host += q.Host
	}
	if e.all != nil {
		e.all[inst.Config] = p.Device + p.Host
	}
	return p, nil
}

func newEnv(t *testing.T, h *r3.Harness) *env {
	c := layeredtest.Chip(t)
	return &env{th: h.View(), me: motif.Env{Chip: c, SMs: c.SMCount}}
}

// reuse is e emptied for problem pr.
func (e *env) reuse(pr *op.Problem, all bool) *env {
	e.pr, e.all = pr, nil
	if all {
		e.all = map[facts.ConfigID]float64{}
	}
	return e
}

// GIVEN every step of round 3's gpt-oss-120b fixture at TP 1-8 and its bf16 linear ops (qkv_proj,
// o_proj, router per layer kind, lm_head)
// WHEN a one-entry Forward with the cuBLAS row is lowered by the role (Layer 5), the cuBLAS rule
// chooses (Layer 4) and the motif prices the choice at the fixture's θ (Layer 3)
// THEN (G, H) equal the Python reference's op price to 1e-9, and the chosen candidate is the
// alternative round 3 resolves to (the least G+H of the fixture's own launches, first on a tie).
func TestLinearRolesMatchRound3(t *testing.T) {
	fx := r3.Load(t)
	n, worst := 0, 0.0
	var h *r3.Harness
	var e *env
	for ci := range fx.Configs {
		c := &fx.Configs[ci]
		for _, s := range c.Steps {
			for name, ref := range s.Ops {
				l := entry(name, c.TP)
				if l.Role == "" {
					continue
				}
				p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}}
				p.Graphs.Buckets = buckets()
				o, err := forward.New(p)
				if err != nil {
					t.Fatal(err)
				}
				geo := func(k string) int { return int(s.Geo[k].(float64)) }
				cnt := &op.Counts{Tokens: geo("T"), Padded: geo("T"), Requests: geo("B"), Launch: launchOf[s.Mode]}
				if got, want := o.Padded(cnt), int64(geo("Tg")); got != want {
					t.Fatalf("tp%d step %v: padded %d, fixture Tg %d", c.TP, s.Batch, got, want)
				}
				probs, err := o.Counts(&p.Forward[0], cnt, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(probs) != 1 || probs[0].Desc.Shape.M != int64(ref.Key[0]) || motifs.Graph(&probs[0].Desc.Shape) != ref.Key[1] {
					t.Fatalf("tp%d %s: problems %+v, fixture key %v", c.TP, name, probs, ref.Key)
				}
				if h == nil { // every entry names the one cuBLAS row
					h = r3.NewHarness(t, o.Rows(), rules.Chooser{cublas.Round3Set()})
					e = newEnv(t, h)
				}
				G, H := h.Price(t, probs)
				if e := max(rel(G, ref.G), rel(H, ref.H)); e > 1e-9 {
					t.Errorf("tp%d %s %v: G %.17g H %.17g, reference %.17g %.17g", c.TP, name, ref.Key, G, H, ref.G, ref.H)
				} else {
					worst = max(worst, e)
				}

				// the chosen alternative against round 3's, priced from the fixture's own launches
				lw := c.Find(name, ref.Key)
				if lw == nil {
					t.Fatalf("tp%d %s %v: no lowering in the fixture", c.TP, name, ref.Key)
				}
				alt := map[int]float64{}
				for _, la := range lw.Launches {
					v := h.View()
					q := waves.Pricer{}.Price(la.Work(), &e.me, &v)
					alt[int(la.Alt)] += q.Device + q.Host
				}
				best := -1
				for a := 0; a < 78; a++ {
					if v, ok := alt[a]; ok && (best < 0 || v < alt[best]) {
						best = a
					}
				}
				ch, err := cublas.Round3(&dispatch.Query{Row: o.Rows()[0], Desc: probs[0].Desc, Ctx: h.Ctx}, e.reuse(&probs[0], false))
				if err != nil {
					t.Fatal(err)
				}
				if got := int(ch.Instance().Config); got != best {
					t.Errorf("tp%d %s %v: chose alternative %d, round 3 %d", c.TP, name, ref.Key, got, best)
				}
				n++
			}
		}
	}
	if n < 400 {
		t.Fatalf("only %d op prices checked", n)
	}
	t.Logf("%d op prices, max rel err %.3g", n, worst)
}

// GIVEN every fixture lowering of those ops (every candidate round 3 kept)
// WHEN the motif costs the same candidate for the same shape
// THEN its launches equal round 3's, field by field, to 1e-12: the same number of launches (the
// split-K reduction exactly when split > 1), and no candidate round 3 dropped is offered.
func TestMotifMatchesRound3Launches(t *testing.T) {
	fx := r3.Load(t)
	me := &motif.Env{Chip: layeredtest.Chip(t), SMs: layeredtest.Chip(t).SMCount}
	n := 0
	for ci := range fx.Configs {
		c := &fx.Configs[ci]
		for _, lw := range c.Lowered {
			l := entry(lw.Op, c.TP)
			if l.Role == "" {
				continue
			}
			s := motif.Shape{M: int64(lw.Key[0]), N: int64(l.Shape.N), K: int64(l.Shape.K), In: plan.DtypeBF16, Out: plan.DtypeBF16}
			if lw.Key[1] != 0 {
				s.Flags = motifs.FlagGraph
			}
			byAlt := map[int][]motif.Work{}
			for _, la := range lw.Launches {
				byAlt[int(la.Alt)] = append(byAlt[int(la.Alt)], la.Work())
			}
			cands := cublas.Candidates(s.K, nil)
			if len(cands) != len(byAlt) {
				t.Fatalf("tp%d %s %v: %d candidates, round 3 kept %d", c.TP, lw.Op, lw.Key, len(cands), len(byAlt))
			}
			for _, inst := range cands {
				want, ok := byAlt[int(inst.Config)]
				if !ok {
					t.Fatalf("tp%d %s %v: candidate %d is not one of round 3's", c.TP, lw.Op, lw.Key, inst.Config)
				}
				got, err := gemm.Cublas(inst, s, motif.Load{}, facts.KernelFacts{}, me, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(got) != len(want) || (len(got) == 2) != (inst.Split > 1) {
					t.Fatalf("tp%d %s %v alt %d: %d launches, round 3 %d", c.TP, lw.Op, lw.Key, inst.Config, len(got), len(want))
				}
				for i := range got {
					if !sameWork(got[i], want[i]) {
						t.Errorf("tp%d %s %v alt %d launch %d:\n got %+v\nwant %+v", c.TP, lw.Op, lw.Key, inst.Config, i, got[i], want[i])
					}
				}
				n++
			}
		}
	}
	if n < 1000 {
		t.Fatalf("only %d candidate launches checked", n)
	}
}

func sameWork(a, b motif.Work) bool {
	fa := []float64{a.Grid, a.Occ, a.Units, a.TCBF16, a.TCFP8, a.CC, a.SFU, a.Skew, a.HBM, a.L2, a.Dep, a.Graph, a.ILP, a.HostOps, a.UChain, a.UGdep, a.UMchain}
	fb := []float64{b.Grid, b.Occ, b.Units, b.TCBF16, b.TCFP8, b.CC, b.SFU, b.Skew, b.HBM, b.L2, b.Dep, b.Graph, b.ILP, b.HostOps, b.UChain, b.UGdep, b.UMchain}
	for i := range fa {
		if rel(fa[i], fb[i]) > 1e-12 {
			return false
		}
	}
	return true
}

// GIVEN the gpt-oss linear shapes at TP 1 and 8
// WHEN the rule chooses for M from 1 to 8192 tokens (every M to 64, then steps of 1 + M/64)
// THEN the chosen candidate can run K and its price is no more than any candidate's (the rule is
// the argmin over the whole valid space). (The chosen price is NOT monotone in M: round 3's waves
// form prices the router at TP 1 lower at M 66 than at M 65, the reference's own behaviour.)
func TestChoiceIsTheArgmin(t *testing.T) {
	e := newEnv(t, r3.NewHarness(t, nil, nil))
	for _, tp := range []int{1, 8} {
		for _, name := range []string{"qkv_proj", "o_proj", "router", "lm_head"} {
			l := entry(name, tp)
			for m := int64(1); m <= 8192; m += 1 + m/64 {
				pr := &op.Problem{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: motif.Shape{M: m, N: int64(l.Shape.N), K: int64(l.Shape.K),
					In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: motifs.FlagGraph}}}
				ch, err := cublas.Round3(&dispatch.Query{Row: facts.Row{Library: cublas.Library, Variant: cublas.NVJet}, Desc: pr.Desc}, e.reuse(pr, true))
				if err != nil {
					t.Fatal(err)
				}
				got := e.all[ch.Instance().Config]
				for cfg, v := range e.all {
					if v < got {
						t.Fatalf("tp%d %s M %d: chose %d at %g, candidate %d is %g", tp, name, m, ch.Instance().Config, got, cfg, v)
					}
				}
				if !gemm.Valid(ch.Instance(), pr.Desc.Shape.K) || len(e.all) != len(cublas.Candidates(pr.Desc.Shape.K, nil)) {
					t.Fatalf("tp%d %s M %d: chose %+v over %d priced candidates", tp, name, m, ch.Instance(), len(e.all))
				}
			}
		}
	}
}

// GIVEN a problem the cuBLAS rows do not run, an entry with a non-bf16 weight, or a split too deep for K
// WHEN the rule or the role meets it
// THEN it is refused (naming the layer) or never offered, not priced.
func TestRefusals(t *testing.T) {
	e := newEnv(t, r3.NewHarness(t, nil, nil))
	if _, err := cublas.Choose(&dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemAttention}}, e); err == nil || !strings.Contains(err.Error(), "layer 4") {
		t.Errorf("attention problem: %v", err)
	}
	l := entry("o_proj", 1)
	l.Shape.Format.PayloadBits = 8
	o, err := forward.New(&plan.PoolPlan{Forward: []plan.LoweredLayer{l}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := o.Counts(&o.Plan.Forward[0], &op.Counts{Tokens: 4, Padded: 4, Requests: 4}, nil); err == nil || !strings.Contains(err.Error(), "layer 5") {
		t.Errorf("fp8 weight: %v", err)
	}
	inst := cublas.Candidates(4096, nil)[2] // a split-2 candidate
	if inst.Split != 2 {
		t.Fatalf("candidate 2 has split %d", inst.Split)
	}
	// a split must leave each part two k-blocks (gemm_hw.py phi): K 192 splits into 96 < 128
	if _, err := gemm.Cublas(inst, motif.Shape{M: 1, N: 64, K: 192, In: plan.DtypeBF16, Out: plan.DtypeBF16}, motif.Load{}, facts.KernelFacts{}, &e.me, nil); err == nil {
		t.Error("split 2 over K 192 priced")
	}
	if n := len(cublas.Candidates(192, nil)); n != 26 {
		t.Errorf("K 192: %d candidates, want the 26 unsplit ones", n)
	}
	if n := len(cublas.Candidates(256, nil)); n != 52 {
		t.Errorf("K 256: %d candidates, want 52 (split 2 valid, split 4 not)", n)
	}
}

// GIVEN a linear whose input has several rows a token (a projection of every hyper-connection stream)
// WHEN Layer 5 lowers it at t tokens
// THEN it is the launch of a one-row linear at as many times the tokens.
func TestALinearOfSeveralRowsATokenIsTheLaunchAtThatManyTokens(t *testing.T) {
	one, four := entry("o_proj", 1), entry("o_proj", 1)
	four.Shape.M = 4
	o, err := forward.New(&plan.PoolPlan{Forward: []plan.LoweredLayer{one, four}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tokens := range []int{1, 7, 300} {
		at := func(i, n int) []op.Problem {
			ps, err := o.Counts(&o.Plan.Forward[i], &op.Counts{Tokens: n, Padded: n, Requests: 1}, nil)
			if err != nil {
				t.Fatal(err)
			}
			return ps
		}
		if a, b := at(1, tokens), at(0, 4*tokens); len(a) != 1 || a[0].Desc != b[0].Desc {
			t.Errorf("%d tokens of four rows: %+v, %d of one: %+v", tokens, a, 4*tokens, b)
		}
	}
}
