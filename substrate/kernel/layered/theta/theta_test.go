// Original to blis. EXPERIMENTAL: Layer 1's θ loader against the committed registry and catalog.

package theta

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/vocab"
)

const (
	registryRoot = "../../../registry"
	catalogRoot  = "../../../catalog"
	record       = registryRoot + "/experiments/invariance/breadth/results/breadth-h200_sxm-r11a-physical-safe.json"
)

func target(t *testing.T, fabric string) Target {
	t.Helper()
	chip, err := contracts.LoadChip(catalogRoot + "/hardware/h200.yaml")
	if err != nil {
		t.Fatal(err)
	}
	tg := Target{Chip: chip}
	if fabric != "" {
		if tg.Fabric, err = contracts.LoadFabric(catalogRoot + "/networks/" + fabric + ".yaml"); err != nil {
			t.Fatal(err)
		}
	}
	return tg
}

func committed(t *testing.T) []*coefficient.Set {
	t.Helper()
	sets, err := Load(os.DirFS(registryRoot))
	if err != nil {
		t.Fatal(err)
	}
	if len(sets) == 0 {
		t.Fatal("no layered θ set in the registry")
	}
	return sets
}

// The committed θ is the round-3 θ of record, term by term: exp(theta) in SI, to within the
// rounding of the unit conversion (a few ulp), with each term's scope.
func TestCommittedThetaIsTheRound3Record(t *testing.T) {
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	var rec struct {
		Forms struct {
			Waves struct {
				Theta map[string]float64 `json:"theta"`
			} `json:"waves"`
		} `json:"forms"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if len(rec.Forms.Waves.Theta) != len(Terms()) {
		t.Fatalf("the record has %d terms, the layered core %d", len(rec.Forms.Waves.Theta), len(Terms()))
	}
	th, err := Resolve(committed(t), target(t, "ib-400g"))
	if err != nil {
		t.Fatal(err)
	}
	for _, term := range Terms() {
		logv, ok := rec.Forms.Waves.Theta[term.Name()]
		if !ok {
			t.Errorf("%s is not in the record", term.Name())
			continue
		}
		want := math.Exp(logv)
		if got := th.At(term); math.Abs(got-want) > 4*ulp(want) {
			t.Errorf("%s = %.17g, the record's exp(%v) = %.17g", term.Name(), got, logv, want)
		}
	}
	if len(th.Origins()) != len(Terms()) {
		t.Errorf("%d origins for %d terms", len(th.Origins()), len(Terms()))
	}
	if tr := th.Trust(); tr.Method != string(vocab.MethodAssumed) {
		t.Errorf("trust %+v: three terms are assumed (held at their prior), so θ's trust is assumed", tr)
	}
}

func ulp(x float64) float64 { return math.Nextafter(x, math.Inf(1)) - x }

// The scopes resolve as the design states: a single-node deployment has no fabric terms, a
// fabric the set does not name supplies none and is refused, and a chip the set does not
// name gets nothing.
func TestResolveByScope(t *testing.T) {
	sets := committed(t)
	one, err := Resolve(sets, target(t, ""))
	if err != nil {
		t.Fatalf("one node: %v", err)
	}
	if one.Has(NetBW) || one.Has(NetAlpha) || !one.Has(TPyop) || !one.Has(EpsBF16) {
		t.Errorf("one node resolves net %v/%v, t_pyop %v, eps_bf16 %v", one.Has(NetBW), one.Has(NetAlpha), one.Has(TPyop), one.Has(EpsBF16))
	}
	if _, err := Resolve(sets, target(t, "roce-400g")); err == nil || !strings.Contains(err.Error(), "net_bw") {
		t.Errorf("a fabric with no θ resolved: %v", err)
	}
	tg := target(t, "")
	grace := *tg.Chip
	grace.HostCPU = hardware.HostCPUGrace
	if _, err := Resolve(sets, Target{Chip: &grace}); err == nil || !strings.Contains(err.Error(), "t_pyop") {
		t.Errorf("a host CPU with no θ resolved: %v", err)
	}
	other := *tg.Chip
	other.Name = "b200"
	if _, err := Resolve(sets, Target{Chip: &other}); err == nil || !strings.HasPrefix(err.Error(), "layer 1 (θ)") {
		t.Errorf("a chip with no θ resolved: %v", err)
	}
}

// Every malformed entry is refused, naming Layer 1, the term and the reason.
func TestResolveRefuses(t *testing.T) {
	good := func() *coefficient.Set {
		s := *committed(t)[0]
		s.Coefficients = append([]coefficient.Entry(nil), s.Coefficients...)
		return &s
	}
	at := func(s *coefficient.Set, name string) *coefficient.Entry {
		for i := range s.Coefficients {
			if s.Coefficients[i].Name == name {
				return &s.Coefficients[i]
			}
		}
		t.Fatalf("no %s", name)
		return nil
	}
	for name, c := range map[string]struct {
		edit func(*coefficient.Set)
		want string
	}{
		"unknown term":  {func(s *coefficient.Set) { at(s, "p").Name = "q" }, `"q" names no θ term`},
		"wrong unit":    {func(s *coefficient.Set) { at(s, "lat").Units = vocab.UnitMicrosecondsPerStep }, "lat states units"},
		"model scope":   {func(s *coefficient.Set) { at(s, "lat").Scope.Model = []string{"m"} }, "hardware, fabric and host CPU only"},
		"host unscoped": {func(s *coefficient.Set) { at(s, "t_pyop").Scope.HostCPU = nil }, "states no host_cpu"},
		"fabric":        {func(s *coefficient.Set) { at(s, "net_bw").Scope.Fabric = nil }, "states no fabric"},
		"missing":       {func(s *coefficient.Set) { at(s, "c_cta").Scope.Hardware = []string{"b200"} }, "no entry for c_cta"},
		"twice": {func(s *coefficient.Set) {
			s.Coefficients = append(s.Coefficients, *at(s, "eps_fp8"))
		}, "eps_fp8 has 2 entries"},
	} {
		t.Run(name, func(t *testing.T) {
			s := good()
			c.edit(s)
			_, err := Resolve([]*coefficient.Set{s}, target(t, "ib-400g"))
			if err == nil || !strings.HasPrefix(err.Error(), "layer 1 (θ)") || !strings.Contains(err.Error(), c.want) {
				t.Errorf("got %v, want an error naming %q", err, c.want)
			}
		})
	}
}

func TestDuration(t *testing.T) {
	if d := Duration(1.5e-6); d.Nanoseconds() != 1500 {
		t.Errorf("1.5 us is %v", d)
	}
}
