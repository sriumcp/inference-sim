package kernelmodel

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// GIVEN MiniMax-M2.5 on the layered core at TP 4 (Triton experts) and TP 8 with expert parallelism
// (FlashInfer CUTLASS experts), FULL_AND_PIECEWISE with a 512-token capture ceiling
// WHEN the plan is lowered and prefill steps are priced on either side of the ceiling
// THEN every decoder layer carries one eager-host entry whose terms start one token above the ceiling
// (and the q/k norm's wider path above 2048), with the path's counts; a step at the ceiling (a
// piecewise graph) prices the same as the plan with the terms removed, and a step above it, where the
// prices more by at most the layers' counts at t_pyop and no less than those counts alone.
func TestMiniMaxEagerStepPaysTheCustomOpsPython(t *testing.T) {
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t)) // a θ without t_tok, t_pyelem, t_admit and t_frame
	cases := []struct {
		name string
		doc  string
		base plan.HostCount
	}{
		{"tp4-triton", minimaxScenarioDoc, plan.HostCount{Ops: 19, Views: 155, Frames: 279}},
		{"tp8-ep-flashinfer", strings.ReplaceAll(minimaxEPScenarioDoc, "TP", "8"), plan.HostCount{Ops: 13, Views: 139, Frames: 293}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := openEP(t, tc.doc)
			low := m.Lowered()
			layers, eager := 0, 0
			for i := range low.Plan.Forward {
				l := &low.Plan.Forward[i]
				switch l.Role {
				case plan.RoleQKNorm:
					layers++
				case plan.RoleEagerHost:
					eager++
					if h := pythonTerms(l); len(h) != 2 || h[0].Count != tc.base || h[0].MinTokens != 513 || h[1].MinTokens != 2049 {
						t.Fatalf("layer %d's eager terms %+v", l.Layer, l.EagerHostTerms())
					}
				}
			}
			if layers == 0 || eager != layers {
				t.Fatalf("%d eager-host entries for %d decoder layers", eager, layers)
			}
			stripped := withoutEagerHost(low.Plan)
			bare, err := m.layered.core(&stripped)
			if err != nil {
				t.Fatal(err)
			}
			full, err := m.layered.core(&low.Plan)
			if err != nil {
				t.Fatal(err)
			}
			for _, n := range []int{512, 922} {
				b := prefillBatch(n)
				with, without := full.StepTime(b).Overlap, bare.StepTime(b).Overlap
				if n <= 512 && with != without {
					t.Errorf("%d tokens (piecewise): %v with the eager terms, %v without", n, with, without)
				}
				if n > 512 {
					c := tc.base
					added := float64(layers) * (c.Ops + c.Views + c.Frames) * 2.9565130727421596e3 // ns at t_pyop (V0); 1 us of slack for the per-price nanosecond rounding
					if d := float64(with - without); d <= 0 || d > added+1e3 {
						t.Errorf("%d tokens (eager): the terms add %.0f ns; want more than 0 and at most their %.0f ns", n, d, added)
					}
					if float64(with) < added {
						t.Errorf("%d tokens (eager): the step %d ns is shorter than its layers' Python alone, %.0f ns", n, with, added)
					}
				}
			}
		})
	}
}

// prefillBatch is one fresh prompt of n tokens, scheduled whole.
func prefillBatch(n int) kernel.Batch {
	return kernel.Batch{DecodeThreshold: 1, Reqs: []ReqShape{{Scheduled: n, PromptLen: n}}}
}

// withoutEagerHost is p without its eager-host entries: the plan round 3's recipe priced, which
// predates the eager custom ops' Python (TestMiniMaxEagerStepPaysTheCustomOpsPython prices those).
func withoutEagerHost(p plan.PoolPlan) plan.PoolPlan {
	out := p
	out.Forward = nil
	for _, l := range p.Forward {
		if l.Role != plan.RoleEagerHost {
			out.Forward = append(out.Forward, l)
		}
	}
	return out
}

// pythonTerms is a layer's host terms without the wait of an unrecorded pass, which
// TestPassWithoutARecordedGraphWaitsForTheHost covers.
func pythonTerms(l *plan.LoweredLayer) []plan.HostTerm {
	var out []plan.HostTerm
	for _, h := range l.EagerHostTerms() {
		if h.Count.Unrecorded == 0 {
			out = append(out, h)
		}
	}
	return out
}
