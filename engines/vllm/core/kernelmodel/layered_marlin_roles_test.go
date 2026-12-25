package kernelmodel

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// marlinModel is gpt-oss-120b on H200 at tp with VLLM_MXFP4_USE_MARLIN's backend (moe_backend:
// marlin), under the layered core when layered is true and today's core otherwise.
func marlinModel(t *testing.T, tp int, layered bool) *Model {
	t.Helper()
	dir := t.TempDir()
	body := strings.ReplaceAll(layeredScenarioDoc, "TP", fmt.Sprint(tp))
	body = strings.ReplaceAll(body, "enable_prefix_caching: false", "enable_prefix_caching: false, moe_backend: marlin")
	if !layered {
		body = strings.ReplaceAll(body, "pricing: {core: layered}\n", "")
	}
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// roleSums prices every forward entry of m's plan for a uniform decode step (b requests at
// context ctx, full graph) through the round-3 harness with the engine's Layer 2 source, and
// returns the device and host sums per role (seconds).
func roleSums(t *testing.T, m *Model, b, ctx int) map[string][2]float64 {
	t.Helper()
	low := m.Lowered()
	p := &low.Plan
	ls, err := layers(p)
	if err != nil {
		t.Fatal(err)
	}
	o := ls.Ops.(*forward.Lowerer)
	h := r3.NewHarnessAt(t, o.Rows(), ls.Dispatch, m.layered.theta) // the core's own θ
	h.Source = moe.Facts{Next: motifs.FactFree{}}
	h.Ctx.Options = options(p)
	h.Ctx.Launch = plan.LaunchGraph
	var s op.Shape
	for i := 0; i < b; i++ {
		s.Decodes.Add(ctx+1, nil)
	}
	s.Tokens, s.Requests, s.Padded, s.Launch = b, b, b, plan.LaunchGraph
	got := map[string][2]float64{}
	for i := range p.Forward {
		l := &p.Forward[i]
		if l.Role == plan.RoleHost {
			continue
		}
		var probs []op.Problem
		if o.ContextClass(l) >= 0 {
			probs, err = o.Context(l, &s, nil)
		} else {
			probs, err = o.Counts(l, &s.Counts, nil)
		}
		if err != nil {
			t.Fatal(err)
		}
		g, hh := h.Price(t, probs)
		v := got[l.Role]
		got[l.Role] = [2]float64{v[0] + g, v[1] + hh}
	}
	return got
}

func uniformDecodes(b, ctx int) []ReqShape {
	reqs := make([]ReqShape, b)
	for i := range reqs {
		reqs[i] = kernel.ReqShape{Scheduled: 1, Computed: ctx, PromptLen: ctx}
	}
	return reqs
}

// GIVEN gpt-oss-120b under Marlin at TP 1 and 8, uniform decode steps of 1-64 requests
// WHEN the core prices the step and the harness prices each forward role with the same Layer 2
// source (Marlin's register count)
// THEN the step's Overlap is the sum of the roles' device time (a full-graph decode step's device
// chain is one lane of the model's layers, and its host work, launched ahead, is shorter), and
// the experts role grows with the batch (more experts activated): the per-role breakdown A9's
// attribution reads is the step the core prices, not a parallel model of it.
func TestLayeredMarlinDecodeStepIsTheSumOfItsRoles(t *testing.T) {
	for _, tp := range []int{1, 8} {
		m := marlinModel(t, tp, true)
		prev := 0.0
		for _, b := range []int{1, 4, 16, 64} {
			roles := roleSums(t, m, b, 1500)
			var g, h float64
			for _, v := range roles {
				g, h = g+v[0], h+v[1]
			}
			step := m.Kernel().StepTime(kernel.Batch{Reqs: uniformDecodes(b, 1500)})
			if h >= g {
				t.Fatalf("tp %d b %d: host %.1f us not below device %.1f us", tp, b, h*1e6, g*1e6)
			}
			if e := math.Abs(step.Overlap.Seconds()/g - 1); e > 1e-6 {
				t.Errorf("tp %d b %d: Overlap %v, Σ role device %.3f us (rel %.2g)", tp, b, step.Overlap, g*1e6, e)
			}
			ex := roles[plan.RoleExperts][0]
			if ex <= prev {
				t.Errorf("tp %d b %d: experts %.1f us not above %.1f us at the smaller batch", tp, b, ex*1e6, prev*1e6)
			}
			prev = ex
		}
	}
}

// TestLayeredMarlinRoleReport prints each role's device and host time for decode steps
// (BLIS_A9_REPORT=1; BLIS_A9_TP picks the TP): the per-op attribution of A9.
func TestLayeredMarlinRoleReport(t *testing.T) {
	if os.Getenv("BLIS_A9_REPORT") == "" {
		t.Skip("report: BLIS_A9_REPORT=1")
	}
	tp := 1
	if s := os.Getenv("BLIS_A9_TP"); s != "" {
		if _, err := fmt.Sscan(s, &tp); err != nil {
			t.Fatalf("BLIS_A9_TP %q: %v", s, err)
		}
	}
	lm, sm := marlinModel(t, tp, true), marlinModel(t, tp, false)
	for _, b := range []int{1, 4, 16, 64} {
		for _, ctx := range []int{1500, 8700} {
			roles := roleSums(t, lm, b, ctx)
			keys := make([]string, 0, len(roles))
			for k := range roles {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var sb strings.Builder
			for _, k := range keys {
				fmt.Fprintf(&sb, " %s %.0f/%.0f", k, roles[k][0]*1e6, roles[k][1]*1e6)
			}
			st, cls := sm.StepTimeClassesOfStep(uniformDecodes(b, ctx), false)
			t.Logf("TP%d B%d ctx%d layered %dus | standard %dus %v\n   device/host us:%s", tp, b, ctx,
				lm.StepTimeOfShapes(uniformDecodes(b, ctx)), st, cls, sb.String())
		}
	}
}
