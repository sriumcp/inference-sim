package csa_test

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const hopperSMs = 132

// m3Entry is MiniMax-M3's block-sparse attention on the Triton kernels with hq query and hk key-value heads, drafting up to
// chain tokens.
func m3Entry(t *testing.T, hq, hk, chain int, change func(*plan.PrimitiveShape)) (*forward.Lowerer, *plan.LoweredLayer) {
	t.Helper()
	s := plan.PrimitiveShape{M: shapeflag.TritonBlocks, K: 256, Heads: hq, KVHeads: hk, HeadDim: 128, Window: 16, Dtype: plan.DtypeBF16}
	if change != nil {
		change(&s)
	}
	p := &plan.PoolPlan{ForwardRows: rows, Forward: []plan.LoweredLayer{{Role: plan.RoleBlockSparseAttention, KernelImpl: rows[3], Shape: s}}}
	if chain > 0 {
		p.Drafts = plan.DraftPolicy{Chain: chain, FirstPassRows: plan.FirstPassScheduled, PassRequests: plan.PassRequestsAll}
	}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o, &p.Forward[0]
}

// launch is one kernel launch of a step: its programs, the loop steps they take together, and its work.
type launch struct {
	programs, steps int64
	motif.Work
}

// launches is the step's kernels, without the host's.
func launches(t *testing.T, o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) []launch {
	t.Helper()
	hopper := motif.Env{SMs: hopperSMs, Chip: &hardware.Chip{ComputeCapability: "9.0"}}
	var ws []launch
	for _, p := range problems(t, o, l, s) {
		k, ok := mcsa.KernelOf(p.Desc.Shape.Flags)
		if !ok {
			continue
		}
		w, err := motifs.Coster{}.Cost(facts.Instance{Kernel: k}, p.Desc.Shape, motif.Load{}, facts.KernelFacts{}, &hopper)
		if err != nil {
			t.Fatal(err)
		}
		ws = append(ws, launch{p.Desc.Shape.M, p.Desc.Shape.K, w})
	}
	return ws
}

func ceil(a, b int) int { return (a + b - 1) / b }

func pow2(most int) int {
	p := 1
	for 2*p <= most {
		p *= 2
	}
	return p
}

// tally is a launch as its kernel's program loops: the CTAs, those with a loop step, and the steps.
type tally struct{ grid, busy, steps int }

func (c *tally) cta(steps int) {
	c.grid++
	c.steps += steps
	if steps > 0 {
		c.busy++
	}
}

func (c *tally) check(t *testing.T, name string, w launch, slack float64) {
	t.Helper()
	if n := int(w.programs); n != c.grid && n != c.busy {
		t.Errorf("%s: %d CTAs, the program has %d, %d of them with work", name, n, c.grid, c.busy)
	}
	if want := float64(c.steps); c.steps > 0 && math.Abs(float64(w.steps)-want) > slack*want+1 {
		t.Errorf("%s: %d steps, the program's CTAs take %d", name, w.steps, c.steps)
	}
}

// GIVEN MiniMax-M3's launchers and kernel programs at vLLM 93d8f834 (common/ops/index_topk.py, sparse_attn.py), looped here
// CTA by CTA as their source does
// WHEN steps of decodes, of verifies and of prompts are lowered
// THEN each launch has the program's CTAs and takes the steps they loop over, a scored or an attended block each.
func TestTritonBlockSparseLaunchesDoWhatTheProgramsLoop(t *testing.T) {
	for _, h := range []struct{ hq, hk int }{{8, 1}, {16, 1}, {16, 4}, {64, 4}} {
		for _, d := range []struct{ reqs, width, ctx int }{{1, 1, 100}, {1, 1, 9000}, {3, 1, 2048}, {64, 1, 9001}, {300, 1, 1500}, {1, 4, 9000}, {16, 4, 5000}, {128, 4, 700}} {
			o, l := m3Entry(t, h.hq, h.hk, d.width-1, nil)
			s := listed(d.reqs, d.width, d.ctx)
			if d.width == 1 {
				s = &op.Shape{Counts: s.Counts, Decodes: kernel.DecodeTotals{Count: d.reqs, Context: int64(d.reqs * d.ctx), Longest: d.ctx}}
			}
			end := d.ctx
			if d.width > 1 {
				end += d.width
			}
			ws := launches(t, o, l, s)
			if len(ws) != 5 {
				t.Fatalf("%+v %+v: %d launches, the program has 5", h, d, len(ws))
			}
			blocks, rows := ceil(end, 128), d.reqs*d.width
			var score, partial, merge, attend, combine tally
			chunks := pow2(max(1, min(256, 512/d.reqs)))
			size := ceil(blocks, chunks)
			for range d.reqs {
				for c := range chunks {
					score.cta(max(min((c+1)*size, blocks)-c*size, 0))
				}
			}
			chunks = pow2(max(1, min(16, 64/(rows*h.hk))))
			for range rows * h.hk * chunks {
				partial.cta(0)
			}
			for range rows * h.hk {
				merge.cta(0)
			}
			chunks = pow2(max(1, min(16, 256/(rows*h.hk))))
			for range rows * h.hk {
				for c := range chunks {
					attend.cta(max(min((c+1)*(16/chunks), blocks)-c*(16/chunks), 0))
				}
			}
			for range rows * h.hq {
				combine.cta(0)
			}
			score.check(t, "decode scores", ws[0], 0)
			partial.check(t, "decode top-k", ws[1], 0)
			merge.check(t, "top-k merge", ws[2], 0)
			attend.check(t, "decode attention", ws[3], 0)
			combine.check(t, "attention merge", ws[4], 0)
		}
		for _, prompts := range [][]kernel.ReqShape{
			{{Scheduled: 8192}}, {{Scheduled: 1024}, {Scheduled: 900}, {Scheduled: 77}}, {{Scheduled: 8192, Computed: 8192}}, {{Scheduled: 16384}},
			{{Scheduled: 200, Computed: 100000}, {Scheduled: 4000}}, {{Scheduled: 4, Computed: 9000}, {Scheduled: 700}},
		} {
			o, l := m3Entry(t, h.hq, h.hk, 0, nil)
			ws := launches(t, o, l, &op.Shape{Prefill: prompts})
			if len(ws) != 3 {
				t.Fatalf("%+v: %d launches, the program has 3", prompts, len(ws))
			}
			var score, topk, attend tally
			for _, r := range prompts {
				end := r.Computed + r.Scheduled
				for range h.hk {
					for q := 0; q < r.Scheduled; q += 64 {
						score.cta(ceil(min(end, r.Computed+q+64), 128))
					}
					for p := r.Computed + 1; p <= end; p++ {
						topk.cta(0)
						attend.cta(min(ceil(p, 128), 16))
					}
				}
			}
			score.check(t, "prefill scores", ws[0], 0.02)
			topk.check(t, "prefill top-k", ws[1], 0)
			attend.check(t, "prefill attention", ws[2], 0.02)
		}
	}
}

// GIVEN one token on a long context, whose CTAs run the most steps, beside many tokens on short ones
// WHEN the step is lowered
// THEN each launch's compute path is no shorter than the long token's alone.
func TestTritonBlockSparseLaunchesWaitForTheLongestCTA(t *testing.T) {
	o, l := m3Entry(t, 16, 1, 0, nil)
	long := kernel.ReqShape{Scheduled: 1, Computed: 200000}
	path := func(w launch) float64 { return math.Ceil(w.Units/(hopperSMs*w.Occ)) * (w.Clocks + w.Tail) }
	for _, short := range []int{1, 20, 100} {
		alone := launches(t, o, l, &op.Shape{Prefill: []kernel.ReqShape{long}})
		both := launches(t, o, l, &op.Shape{Prefill: []kernel.ReqShape{long, {Scheduled: short}}})
		for i := range both {
			if a, b := path(alone[i]), path(both[i]); b < a*0.999 { // the steps of a launch are summed to within one
				t.Errorf("beside %d short tokens, launch %d: a path of %g clocks, the long token's alone %g", short, i, b, a)
			}
		}
	}
}

// GIVEN verifies on the Triton kernels, alone and beside prompts
// WHEN the step states them by totals and lists each
// THEN the launches are the same.
func TestTritonBlockSparseVerifiesByTotalsLaunchAsListed(t *testing.T) {
	for _, pre := range [][]kernel.ReqShape{nil, {{Scheduled: 3000}, {Scheduled: 41, Computed: 9000}}} {
		for _, n := range []int{1, 3, 50} {
			o, l := m3Entry(t, 16, 1, 3, nil)
			rows, sum, longest := &op.Shape{Prefill: append([]kernel.ReqShape(nil), pre...)}, 0, 0
			for i := range n {
				c := 3000 + 137*i // past the 16 blocks a row reads: the sums are linear in the contexts there
				rows.Prefill = append(rows.Prefill, kernel.ReqShape{Scheduled: 4, Computed: c, PromptLen: c})
				sum, longest = sum+c+4, c+4
			}
			totals := &op.Shape{Prefill: pre, Verifies: kernel.DecodeTotals{Count: n, Width: 4, Context: int64(sum), Longest: longest}}
			a, b := launches(t, o, l, rows), launches(t, o, l, totals)
			if len(a) != len(b) {
				t.Fatalf("%d verifies: %d launches listed, %d by totals", n, len(a), len(b))
			}
			for i := range a {
				if a[i] != b[i] {
					t.Errorf("%d verifies beside %d prompts, launch %d: listed %+v, by totals %+v", n, len(pre), i, a[i], b[i])
				}
			}
			if ka, oka := o.ContextKey(l, rows); oka {
				if kb, _ := o.ContextKey(l, totals); ka != kb {
					t.Errorf("%d verifies: remembered under two keys", n)
				}
			}
		}
	}
}

// GIVEN steps that differ in one of what the Triton launches read
// WHEN the core asks under which key to remember them
// THEN steps with different launches have different keys.
func TestTritonBlockSparseKeysTellStepsApart(t *testing.T) {
	o, l := m3Entry(t, 16, 1, 3, nil)
	pre := func(rs ...int) *op.Shape { // scheduled, computed pairs
		s := &op.Shape{}
		for i := 0; i < len(rs); i += 2 {
			s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: rs[i], Computed: rs[i+1], PromptLen: rs[i] + rs[i+1]})
		}
		return s
	}
	dec := func(n, ctx int) *op.Shape {
		return &op.Shape{Decodes: kernel.DecodeTotals{Count: n, Context: int64(ctx), Longest: ctx / n}}
	}
	steps := []*op.Shape{pre(64, 0), pre(65, 0), pre(32, 0, 32, 0), pre(64, 64), pre(100, 5000), pre(100, 9000), pre(100, 5000, 100, 9000),
		pre(100, 7000, 100, 7000), pre(101, 7000, 99, 7000), pre(4, 900), pre(4, 900, 4, 900), dec(1, 900), dec(1, 9000), dec(2, 9000), dec(4, 9000)}
	seen := map[op.ContextKey]int{}
	for i, s := range steps {
		k, ok := o.ContextKey(l, s)
		if !ok {
			continue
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
}

// GIVEN caches and head sizes whose Triton code was not read
// WHEN a step is lowered
// THEN it is refused, not priced as another's.
func TestTritonBlockSparseRefusesWhatWasNotRead(t *testing.T) {
	for name, change := range map[string]func(*plan.PrimitiveShape){
		"an fp8 cache": func(s *plan.PrimitiveShape) { s.Dtype = plan.DtypeFP8 },
		"head dim 64":  func(s *plan.PrimitiveShape) { s.HeadDim, s.K = 64, 128 }, "8 blocks": func(s *plan.PrimitiveShape) { s.Window = 8 },
	} {
		o, l := m3Entry(t, 16, 1, 0, change)
		if _, err := o.Context(l, &op.Shape{Prefill: []kernel.ReqShape{{Scheduled: 512}}}, nil); err == nil {
			t.Errorf("%s: lowered", name)
		}
	}
}

// GIVEN a rank of a data-parallel group with nothing to run, on any head sizes
// WHEN the group's step is lowered
// THEN the rank launches no kernel, and the lowering does not fail.
func TestTritonBlockSparseIdleRankLaunchesNothing(t *testing.T) {
	for _, h := range [][2]int{{8, 1}, {16, 4}, {64, 4}} {
		o, l := m3Entry(t, h[0], h[1], 0, nil)
		if ws := launches(t, o, l, &op.Shape{}); len(ws) != 0 {
			t.Errorf("%d query and %d key heads: %d launches", h[0], h[1], len(ws))
		}
	}
}
