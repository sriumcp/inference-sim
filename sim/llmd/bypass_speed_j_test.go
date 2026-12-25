package llmd

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/sim"
	"github.com/inference-sim/inference-sim/sim/cluster"
)

// A request skips the router only when every input of the router's decision is at its default: flipping any one of them turns the
// bypass off.
func TestBypassNeedsEveryInputAtItsDefault(t *testing.T) {
	ok := bypassInputs{Enabled: true, DefaultRouter: true, OneEndpoint: true, EndpointReady: true, FixedPool: true}
	if !ok.canBypass() {
		t.Fatal("a plain request to the only ready endpoint of the default router must bypass")
	}
	v := reflect.ValueOf(&ok).Elem()
	for i := 0; i < v.NumField(); i++ {
		in := ok
		f := reflect.ValueOf(&in).Elem().Field(i)
		f.SetBool(!f.Bool())
		if in.canBypass() {
			t.Errorf("bypass stays on when %s is %v", v.Type().Field(i).Name, f.Bool())
		}
	}
}

func runBypass(t *testing.T, instances int, skip bool, mutate func(*sim.Request)) (*Gateway, []*sim.Request, string) {
	t.Helper()
	return runBypassOptions(t, instances, Options{Model: "test-model", SkipRouterForOneEndpoint: skip}, mutate)
}

func runBypassOptions(t *testing.T, instances int, opts Options, mutate func(*sim.Request)) (*Gateway, []*sim.Request, string) {
	t.Helper()
	reqs := testRequests(80, 5, 700, 16)
	for _, r := range reqs {
		if mutate != nil {
			mutate(r)
		}
	}
	cs := newCluster(testDeployment(instances), cluster.NewSliceRequestSource(reqs), nil)
	gw := New(opts)
	cs.SetGateway(gw)
	if err := cs.Run(); err != nil {
		t.Fatalf("Run: %v", err)
	}
	m, _ := json.Marshal(cs.AggregatedMetrics())
	type rec struct {
		ID, Inst        string
		Arr, First, End int64
		Gen             int
	}
	var recs []rec
	for _, r := range reqs {
		recs = append(recs, rec{r.ID, r.AssignedInstance, r.ArrivalTime, r.FirstTokenTime, r.DepartureTime, r.GeneratedTokens})
	}
	b, _ := json.Marshal(recs)
	return gw, reqs, string(m) + string(b)
}

// With one endpoint the bypass is taken, and the run is the one the router gives: same placements, same times, same metrics.
func TestBypassRunEqualsRouterRun(t *testing.T) {
	_, _, want := runBypass(t, 1, false, nil)
	gw, _, got := runBypass(t, 1, true, nil)
	if gw.bypassed == 0 {
		t.Fatal("the bypass was never taken with one endpoint")
	}
	if got != want {
		t.Fatal("the run with the bypass differs from the run through the router")
	}
	if gw.LiveCoroutines() != 0 || gw.flightsDispatched != gw.flightsEnded {
		t.Errorf("coroutines %d, dispatched %d, ended %d", gw.LiveCoroutines(), gw.flightsDispatched, gw.flightsEnded)
	}
}

// A pool of several endpoints takes the router, and so does an objective that has an object: its priority may shed the request.
func TestBypassNotTakenWhenTheRouterDecides(t *testing.T) {
	if gw, _, _ := runBypass(t, 3, true, nil); gw.bypassed != 0 {
		t.Errorf("%d requests bypassed the router in a pool of three endpoints", gw.bypassed)
	}
	critical := func(r *sim.Request) { r.SLOClass = "critical" }
	object := []byte("apiVersion: llm-d.ai/v1alpha2\nkind: InferenceObjective\nmetadata:\n  name: critical\nspec:\n  priority: -1\n  poolRef:\n    name: pool\n")
	if gw := New(Options{Model: "test-model", Manifests: object}); gw.defaultRouter {
		t.Error("a router with an InferenceObjective object counts as one that only chooses between endpoints")
	}
	_, _, want := runBypass(t, 1, false, critical)
	if gw, _, got := runBypass(t, 1, true, critical); gw.bypassed == 0 || got != want {
		t.Errorf("an objective without an object: bypassed %d, equal %v", gw.bypassed, got == want)
	}
}

// Metamorphic: whatever a request states that this router does not read (an objective without an object, a tenant), the run that
// skips the router is the run through it.
func TestBypassRunEqualsRouterRunForLabelledRequests(t *testing.T) {
	n := 0
	label := func(r *sim.Request) {
		r.SLOClass = []string{"", "critical", "batch", "sheddable"}[n%4]
		r.TenantID = []string{"", "t1", "t2"}[n%3]
		n++
	}
	_, _, want := runBypass(t, 1, false, label)
	n = 0
	gw, reqs, got := runBypass(t, 1, true, label)
	if gw.bypassed != len(reqs) || got != want {
		t.Fatalf("bypassed %d of %d; equal %v", gw.bypassed, len(reqs), got == want)
	}
}

// A request the router must see in the middle of a run finds it awake: metrics collection rests while requests skip the router,
// resumes for that request, and the run is the one in which it never rested.
func TestBypassRunEqualsRouterRunWhenTheRouterWakesMidRun(t *testing.T) {
	for _, first := range []int{0, 1, 17, 79} {
		n := 0
		mixed := func(r *sim.Request) {
			if n == first || n > first && n%5 == 0 {
				r.SLOTargetUs = 200_000
			}
			n++
		}
		_, _, want := runBypass(t, 1, false, mixed)
		n = 0
		gw, reqs, got := runBypass(t, 1, true, mixed)
		if gw.bypassed == 0 || gw.bypassed == len(reqs) {
			t.Fatalf("first routed %d: %d of %d requests bypassed the router, want some of each", first, gw.bypassed, len(reqs))
		}
		if got != want {
			t.Errorf("first routed %d: the run whose router woke differs from the run through the router", first)
		}
		if gw.LiveCoroutines() != 0 || gw.flightsDispatched != gw.flightsEnded {
			t.Errorf("coroutines %d, dispatched %d, ended %d", gw.LiveCoroutines(), gw.flightsDispatched, gw.flightsEnded)
		}
	}
}

// scrapesOf is how many metrics pages the run's model servers served.
func scrapesOf(gw *Gateway) int { return gw.rt.server.pages }

// While every request skips the router nothing collects metrics after startup; the first routed request resumes it for the rest
// of the run.
func TestCollectorsRestUntilARequestNeedsTheRouter(t *testing.T) {
	spread := func(r *sim.Request) { r.ArrivalTime *= 40 } // a run of about 2 s
	routed, _, _ := runBypass(t, 1, false, spread)
	rested, _, _ := runBypass(t, 1, true, spread)
	if got := scrapesOf(rested); got > 1 || scrapesOf(routed) < 20 {
		t.Errorf("%d scrapes with the router skipped and %d with it used, want at most the startup's 1 and many", got, scrapesOf(routed))
	}
	n := 0
	woken, _, _ := runBypass(t, 1, true, func(r *sim.Request) {
		spread(r)
		if n == 40 {
			r.SLOTargetUs = 200_000
		}
		n++
	})
	if got := scrapesOf(woken); got < 5 || got >= scrapesOf(routed) {
		t.Errorf("%d scrapes when request 40 of 80 wakes the router, want some and fewer than %d", got, scrapesOf(routed))
	}
}

// A configuration that only scores and picks leaves one endpoint one answer, so it skips the router too and gives the same run;
// a configuration with anything that could filter, hold or refuse does not count as one.
func TestBypassWithAConfigurationThatOnlyChooses(t *testing.T) {
	config := func(plugins, rest string) []string {
		return append(DefaultEPPFlags(), "--config-text=apiVersion: llm-d.ai/v1\nkind: EndpointPickerConfig\nplugins:\n"+
			"- type: inflight-load-producer\n- type: active-request-scorer\n- type: max-score-picker\n- type: single-profile-handler\n"+plugins+
			"schedulingProfiles:\n- name: default\n  plugins:\n  - pluginRef: active-request-scorer\n    weight: 1\n  - pluginRef: max-score-picker\n"+rest)
	}
	plain := config("", "")
	_, _, want := runBypassOptions(t, 1, Options{Model: "test-model", EPPFlags: plain}, nil)
	gw, reqs, got := runBypassOptions(t, 1, Options{Model: "test-model", EPPFlags: plain, SkipRouterForOneEndpoint: true}, nil)
	if gw.bypassed != len(reqs) || got != want {
		t.Errorf("bypassed %d of %d; equal %v", gw.bypassed, len(reqs), got == want)
	}
	for name, flags := range map[string][]string{
		"another plugin":        config("- type: label-selector-filter\n", ""),
		"a plugin's parameters": config("- type: max-score-picker\n  name: two\n  parameters:\n    maxNumOfEndpoints: 2\n", ""),
		"a feature gate":        config("", "featureGates:\n- flowControl\n"),
		"another flag":          append(config("", ""), "--v=2"),
		"another pool":          {"--endpoint-selector=app=x", "--endpoint-target-ports=8000"},
		"text that is no YAML":  append(DefaultEPPFlags(), "--config-text={"),
	} {
		if onlyChoosesBetweenEndpoints(flags) {
			t.Errorf("%s: counts as a configuration that only chooses between endpoints", name)
		}
	}
}

// With a deadline on each request (every real run has one) the bypassed run is still the routed run.
func TestBypassRunEqualsRouterRunWithDeadlines(t *testing.T) {
	dl := func(r *sim.Request) { r.Deadline = r.ArrivalTime + 40_000 }
	_, _, want := runBypass(t, 1, false, dl)
	gw, _, got := runBypass(t, 1, true, dl)
	if gw.bypassed == 0 || got != want {
		t.Fatalf("bypassed %d; equal %v", gw.bypassed, got == want)
	}
}
