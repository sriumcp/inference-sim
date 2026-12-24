package kernelmodel

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// tokPriorOverlay holds the HostCPU tokenizer terms t_tok and t_pyelem (not fitted: band midpoints).
const tokPriorOverlay = "../../../../substrate/registry/experiments/invariance/theta/tok-prior"

// The overlay's values, in microseconds (theta/tok-prior/coefficients/layered/h200-tok-prior.yaml).
const tokPriorTTok, tokPriorTPyElem = 2.0, 0.022

func usDur(us float64) time.Duration { return time.Duration(us*1e3 + 0.5) }

// GIVEN MiniMax-M2.5 opened on today's core and on the layered core, each with and without the
// tokenizer-term overlay
// WHEN each kernel is asked a request's admission demand
// THEN (R10) today's core answers the same with or without the overlay, and the layered core
// without the terms answers exactly today's; with the terms the layered core's Service is the
// plan's encode count x t_tok per prompt token and its Serial the plan's interpreter-held passes x
// t_pyelem per token, its Delay stays today's, both scale linearly in the prompt, and
// AdmissionOverhead is the demand's total.
func TestLayeredAdmissionIsCountsTimesTheTokenizerTerms(t *testing.T) {
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t)) // a θ without t_tok, t_pyelem, t_admit and t_frame
	std := strings.Replace(minimaxScenarioDoc, "pricing: {core: layered}\n", "", 1)
	if std == minimaxScenarioDoc {
		t.Fatal("the standard-core variant did not apply")
	}
	ovl := []string{tokPriorOverlay}
	todayK := openMiniMaxLayered(t, std, nil).Kernel()
	todayOvl := openMiniMaxLayered(t, std, ovl).Kernel()
	layNo := openMiniMaxLayered(t, minimaxScenarioDoc, nil)
	layTok := openMiniMaxLayered(t, minimaxScenarioDoc, ovl)
	counts := layTok.Lowered().Plan.HostActions.Admission
	if counts.Encode != 1 || counts.Serial != 4 {
		t.Fatalf("the plan's admission counts are %+v; the pin's render path is 1 encode and 4 passes per token", counts)
	}
	for _, n := range []int{1, 1000, 8192, 100000} {
		want := todayK.AdmissionDemand(n)
		if got := todayOvl.AdmissionDemand(n); got != want {
			t.Errorf("n %d: today's core moved with the overlay: %+v vs %+v", n, got, want)
		}
		if got := layNo.Kernel().AdmissionDemand(n); got != want || layNo.Kernel().AdmissionOverhead(n) != todayK.AdmissionOverhead(n) {
			t.Errorf("n %d: layered without the terms %+v, today's %+v", n, got, want)
		}
		if want.Serial != 0 {
			t.Errorf("n %d: today's core states serial work %v", n, want.Serial)
		}
		got := layTok.Kernel().AdmissionDemand(n)
		wantSvc := usDur(counts.Encode * float64(n) * tokPriorTTok)
		wantSer := usDur(counts.Serial * float64(n) * tokPriorTPyElem)
		if d := got.Service - wantSvc; d < -time.Nanosecond || d > time.Nanosecond {
			t.Errorf("n %d: Service %v, want %v", n, got.Service, wantSvc)
		}
		if d := got.Serial - wantSer; d < -time.Nanosecond || d > time.Nanosecond {
			t.Errorf("n %d: Serial %v, want %v", n, got.Serial, wantSer)
		}
		if got.Delay != want.Delay {
			t.Errorf("n %d: Delay %v, today's %v", n, got.Delay, want.Delay)
		}
		if layTok.Kernel().AdmissionOverhead(n) != got.Total() {
			t.Errorf("n %d: AdmissionOverhead %v is not the demand's total %v", n, layTok.Kernel().AdmissionOverhead(n), got.Total())
		}
	}
	if got := layTok.Kernel().AdmissionDemand(0); got != (kernel.HostDemand{}) {
		t.Errorf("an empty prompt asks %+v", got)
	}
}

// GIVEN the layered core with the tokenizer terms over MiniMax-M2.5's plan
// WHEN one admission count of the plan (plan.HostActions.Admission) is changed and the same prompt priced
// THEN that count alone moves its part in proportion (Encode the worker-held encode, Serial the
// interpreter-held passes), and a plan stating no encode leaves the price to today's core.
func TestEachAdmissionCountMovesTheLayeredAdmissionPrice(t *testing.T) {
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t)) // a θ without t_tok, t_pyelem, t_admit and t_frame
	m := openMiniMaxLayered(t, minimaxScenarioDoc, []string{tokPriorOverlay})
	low := m.Lowered()
	priceOf := func(a func(*plan.AdmissionCounts)) (time.Duration, time.Duration, bool) {
		p := low.Plan
		a(&p.HostActions.Admission)
		c, err := m.layered.core(&p)
		if err != nil {
			t.Fatal(err)
		}
		return c.Admission(8192)
	}
	e0, s0, ok := priceOf(func(*plan.AdmissionCounts) {})
	if !ok || e0 <= 0 || s0 <= 0 {
		t.Fatalf("the plan's own counts price %v, %v (ok %v)", e0, s0, ok)
	}
	if e, s, _ := priceOf(func(a *plan.AdmissionCounts) { a.Encode *= 3 }); e != 3*e0 || s != s0 {
		t.Errorf("Encode x3: %v, %v; want %v, %v", e, s, 3*e0, s0)
	}
	if e, s, _ := priceOf(func(a *plan.AdmissionCounts) { a.Serial *= 2 }); e != e0 || s != 2*s0 {
		t.Errorf("Serial x2: %v, %v; want %v, %v", e, s, e0, 2*s0)
	}
	if _, _, ok := priceOf(func(a *plan.AdmissionCounts) { *a = plan.AdmissionCounts{} }); ok {
		t.Error("a plan stating no admission counts was priced by the layered core")
	}
}

// GIVEN MiniMax-M2.5 on the layered core with a θ that states t_admit
// WHEN a request's admission is priced
// THEN its Delay is t_admit at every prompt length, its Service stays today's, the total agrees, and today's core does not
// move.
func TestLayeredAdmissionDelayIsThetasWhereItStatesOne(t *testing.T) {
	t.Setenv("BLIS_REGISTRY", layeredtest.Round3Registry(t)) // a θ without t_tok, t_pyelem, t_admit and t_frame
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "coefficients", "layered"), 0o755); err != nil {
		t.Fatal(err)
	}
	const doc = `kind: CoefficientSet
name: h200-admit
coefficients:
  - t_admit:
      value: 5000.0
      units: us_per_request
      method: assumed
      fitted: false
      plausible: [1000.0, 20000.0]
      scope: {hardware: [h200], host_cpu: [x86]}
      sources:
        - {kind: discussion, cite: "a test value", role: primary}
      rationale: a test value.
`
	if err := os.WriteFile(filepath.Join(dir, "coefficients", "layered", "h200-admit.yaml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	std := strings.Replace(minimaxScenarioDoc, "pricing: {core: layered}\n", "", 1)
	today, todayOvl := openMiniMaxLayered(t, std, nil).Kernel(), openMiniMaxLayered(t, std, []string{dir}).Kernel()
	lay := openMiniMaxLayered(t, minimaxScenarioDoc, []string{dir}).Kernel()
	for _, n := range []int{1, 8192} {
		want := today.AdmissionDemand(n)
		if got := todayOvl.AdmissionDemand(n); got != want {
			t.Errorf("n %d: today's core moved: %+v vs %+v", n, got, want)
		}
		if want.Delay == 5*time.Millisecond {
			t.Fatal("today's delay equals the test's value")
		}
		want.Delay = 5 * time.Millisecond
		got := lay.AdmissionDemand(n)
		if d := got.Delay - want.Delay; d < -time.Nanosecond || d > time.Nanosecond || got.Service != want.Service || got.Serial != want.Serial {
			t.Errorf("n %d: %+v, want %+v", n, got, want)
		}
		if lay.AdmissionOverhead(n) != got.Total() {
			t.Errorf("n %d: overhead %v, demand %v", n, lay.AdmissionOverhead(n), got.Total())
		}
	}
}
