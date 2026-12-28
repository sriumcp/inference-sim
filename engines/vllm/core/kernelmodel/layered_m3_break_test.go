// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// m3BreakDoc is MiniMax-M3 on the layered core, its decodes in piecewise graphs too, so every step runs the attention's
// Python (compilation/breakable_cudagraph.py eager_break_during_capture).
const m3BreakDoc = `kind: Scenario
name: m3
model: minimax-m3-mxfp8
engine: {kind: vllm}
cluster: {hardware: %s, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: m3
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: %d, pp: 1, dp: 1}
    engine: {max_num_seqs: 64, max_num_batched_tokens: 16384, max_model_len: 32768, enable_prefix_caching: false, language_model_only: true, compilation_config: {cudagraph_mode: %s}%s}
`

// GIVEN MiniMax-M3 on two GPUs and two tensor-parallel sizes, at the pin's layer and v0.24.0's, whose kernels differ on H100 and H200
// WHEN steps of prefills, of decodes and of both are priced, by the plan and by the plan without its prefill path's host
// term (bare), and by one where every step runs the decode path and none the prefill path (decodes)
// THEN a decode step costs the same under all three; a step with a prefill costs more than bare, by the same host work a
// layer whatever its tokens, prompts, decodes, tensor-parallel size or graphs; and a prefill alone pays less beyond
// "decodes" than a prefill beside decodes, since it does not run the decode path, and less than "decodes" itself where the
// decode path is the longer.
func TestMiniMaxM3PrefillPaysItsOwnAttentionPython(t *testing.T) {
	type where struct {
		chip string
		tp   int
	}
	blackwell := []where{{"b200", 2}, {"b200", 8}, {"b300", 4}}
	const v024 = ", vllm_build: minimax-m3-v0.24"
	for _, g := range []struct {
		build string
		on    []where
		// triton says the decode path launches five kernels, more Python than the prefill path's three.
		triton bool
	}{{"", blackwell, false}, {v024, blackwell, false}, {", vllm_build: minimax-m3-0611", blackwell, false}, {", vllm_build: minimax-m3-0618", blackwell, false}, {v024, []where{{"h200", 4}, {"h100", 8}}, true}} {
		build := g.build
		var first time.Duration
		for _, c := range g.on {
			t.Run(fmt.Sprintf("%s tp%d%s", c.chip, c.tp, build), func(t *testing.T) {
				p := openEP(t, fmt.Sprintf(m3BreakDoc, c.chip, c.tp, "PIECEWISE", build))
				full := p.Lowered().Plan
				price := func(term func(plan.HostTerm) (plan.HostTerm, bool)) func(kernel.Batch) time.Duration {
					q := full
					q.Forward = append([]plan.LoweredLayer(nil), full.Forward...)
					for i := range q.Forward {
						l := &q.Forward[i]
						if l.Role != plan.RoleBlockSparseAttention {
							continue
						}
						var terms []plan.HostTerm
						for _, h := range l.EagerHostTerms() {
							if h, ok := term(h); ok {
								terms = append(terms, h)
							}
						}
						l.EagerHost = &terms
					}
					core, err := p.layered.core(&q)
					if err != nil {
						t.Fatal(err)
					}
					return func(b kernel.Batch) time.Duration { return core.StepTime(b).NoOverlap }
				}
				all := price(func(h plan.HostTerm) (plan.HostTerm, bool) { return h, true })
				bare := price(func(h plan.HostTerm) (plan.HostTerm, bool) { return h, !h.Prefill })
				decodes := price(func(h plan.HostTerm) (plan.HostTerm, bool) {
					h.Decode = false // every step runs the decode path
					return h, !h.Prefill
				})

				for _, n := range []int{1, 16, 64} {
					b := m3Step(n)
					if a := all(b); a != bare(b) || a != decodes(b) {
						t.Errorf("%d decodes: %v, %v without the prefill path, %v with the decode path alone", n, a, bare(b), decodes(b))
					}
				}
				for _, b := range []kernel.Batch{m3Step(0, 8192), m3Step(0, 1024), m3Step(0, 2048, 2048, 2048, 2048), m3Step(16, 8192), m3Step(16, 512)} {
					d := all(b) - bare(b)
					if first == 0 {
						first = d
					}
					if d <= 0 || (d-first).Abs() > time.Microsecond { // a step's shares round to the nanosecond
						t.Errorf("%d requests: the prefill path adds %v, elsewhere %v", len(b.Reqs), d, first)
					}
				}
				alone, beside := m3Step(0, 8192), m3Step(16, 8192)
				if a, b := all(alone)-decodes(alone), all(beside)-decodes(beside); (a <= 0) != g.triton || a >= b {
					t.Errorf("beyond the decode path a prefill alone adds %v, beside decodes %v", a, b)
				}
			})
		}
	}
}

// GIVEN MiniMax-M3 with full graphs for its decodes
// WHEN a uniform decode step is priced with the attention's host terms and without them
// THEN it costs the same: inside the graph no Python runs.
func TestMiniMaxM3GraphDecodeRunsNoAttentionPython(t *testing.T) {
	m := openEP(t, fmt.Sprintf(m3BreakDoc, "b200", 4, "FULL_AND_PIECEWISE", ""))
	p := m.Lowered().Plan
	q := p
	q.Forward = append([]plan.LoweredLayer(nil), p.Forward...)
	q.HostActions.EagerAttention = plan.HostCount{}
	for i := range q.Forward {
		if q.Forward[i].Role == plan.RoleBlockSparseAttention {
			q.Forward[i].EagerHost = &[]plan.HostTerm{{Count: plan.HostCount{Ops: 1000}}}
		}
	}
	with, err := m.layered.core(&p)
	if err != nil {
		t.Fatal(err)
	}
	without, err := m.layered.core(&q)
	if err != nil {
		t.Fatal(err)
	}
	if a, b := with.StepTime(m3Step(16)).NoOverlap, without.StepTime(m3Step(16)).NoOverlap; a != b {
		t.Errorf("16 decodes in a full graph: %v, and %v at another host count", a, b)
	}
	if a, b := with.StepTime(m3Step(0, 8192)).NoOverlap, without.StepTime(m3Step(0, 8192)).NoOverlap; a >= b {
		t.Errorf("an eager prefill: %v, and %v at a larger host count", a, b)
	}
}

// m3Step is n decodes at 4096 cached tokens and one fresh prompt of each length, scheduled whole.
func m3Step(n int, prompts ...int) kernel.Batch {
	b := kernel.Batch{DecodeThreshold: 1}
	for range n {
		b.Reqs = append(b.Reqs, ReqShape{Scheduled: 1, Computed: 4096, PromptLen: 4096})
	}
	for _, p := range prompts {
		b.Reqs = append(b.Reqs, ReqShape{Scheduled: p, PromptLen: p})
	}
	return b
}
