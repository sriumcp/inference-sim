// Original to blis. EXPERIMENTAL: Layer 1's θ resolution against the data in use (the embedded
// registry through load.Data, W2 finding 17) and the committed catalog.

package theta

import (
	"encoding/json"
	"hash/fnv"
	"math"
	"math/bits"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/vocab"
	"github.com/inference-sim/inference-sim/substrate/load"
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
	d, err := load.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	sets := d.LayeredSets()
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
	// t_frame is the declared secondary HostCPU fit (h200-tframe), not a term of the kernel-only record.
	if len(rec.Forms.Waves.Theta) != len(Terms())-1 {
		t.Fatalf("the record has %d terms, the layered core %d besides t_frame", len(rec.Forms.Waves.Theta), len(Terms())-1)
	}
	th, err := Resolve(committed(t), target(t, "ib-400g"))
	if err != nil {
		t.Fatal(err)
	}
	for _, term := range Terms() {
		if term == TFrame {
			continue
		}
		logv, ok := rec.Forms.Waves.Theta[term.Name()]
		if !ok {
			t.Errorf("%s is not in the record", term.Name())
			continue
		}
		want := math.Exp(logv)
		v := th.Read()
		if got := v.At(term); math.Abs(got-want) > 4*ulp(want) {
			t.Errorf("%s = %.17g, the record's exp(%v) = %.17g", term.Name(), got, logv, want)
		}
	}
	if len(th.Origins()) != len(Terms()) {
		t.Errorf("%d origins for %d terms", len(th.Origins()), len(Terms()))
	}
}

// GIVEN the resolved θ WHEN a price reads a set of terms THEN its Trust is the least trusted
// entry among exactly those terms (W2 finding 18): a price that reads no assumed term never
// reports the assumed rank, whatever else θ holds, and reading one assumed term makes it so.
func TestTrustIsOverTheTermsAPriceRead(t *testing.T) {
	th, err := Resolve(committed(t), target(t, "ib-400g"))
	if err != nil {
		t.Fatal(err)
	}
	var assumed, all Mask
	for _, term := range Terms() {
		all |= 1 << term
		if th.trust[term].Method == string(vocab.MethodAssumed) {
			assumed |= 1 << term
		}
	}
	if assumed == 0 || assumed == all {
		t.Fatalf("the committed θ has %d assumed terms; the law needs some and not all", bits.OnesCount32(uint32(assumed)))
	}
	r := stream("trust")
	for trial := 0; trial < 500; trial++ {
		m := Mask(r.Uint32()) & all
		want := 0
		for _, term := range Terms() {
			if m.Has(term) {
				want = max(want, th.trust[term].Rank)
			}
		}
		got := th.TrustOf(m)
		if got.Rank != want || want > 0 && !m.Has(func() Term { x, _ := ByName(got.Entry); return x }()) {
			t.Fatalf("mask %b: trust %+v, want rank %d from a term it read", m, got, want)
		}
		if (m&assumed != 0) != (got.Method == string(vocab.MethodAssumed)) {
			t.Fatalf("mask %b reads assumed terms %v, trust %+v", m, m&assumed != 0, got)
		}
	}
	v := th.Read()
	v.At(EpsBF16)
	v.At(LinkBW)
	if v.Used() != 1<<EpsBF16|1<<LinkBW {
		t.Errorf("a view that read two terms records %b", v.Used())
	}
}

// GIVEN the committed θ WHEN every scope value's case is changed THEN θ resolves the same (the
// registry's Scope.Admits matches names case-insensitively, W2 finding 16); and WHEN two entries
// of different method apply THEN the registry's precedence (coefficient.Select) chooses the
// better-ranked, in either load order.
func TestResolveUsesTheRegistrysScopeRules(t *testing.T) {
	base, err := Resolve(committed(t), target(t, "ib-400g"))
	if err != nil {
		t.Fatal(err)
	}
	var ups []*coefficient.Set
	for _, c := range committed(t) {
		ups = append(ups, upper(c))
	}
	got, err := Resolve(ups, target(t, "ib-400g"))
	if err != nil {
		t.Fatalf("upper-cased scopes: %v", err)
	}
	if got.v != base.v || got.has != base.has {
		t.Error("upper-cased scopes resolve another θ")
	}
	s := clone(committed(t)[0])
	var lat coefficient.Entry
	for _, e := range s.Coefficients {
		if e.Name == "lat" {
			lat = e
		}
	}
	worse := lat
	worse.Method, worse.Value = vocab.MethodAssumed, lat.Value*2
	if lat.Method == vocab.MethodAssumed {
		t.Skip("lat is assumed in the committed θ; the precedence law needs a better-ranked entry")
	}
	for _, order := range [][2]coefficient.Entry{{lat, worse}, {worse, lat}} {
		c := clone(s)
		c.Coefficients = removeEntry(c.Coefficients, "lat")
		c.Coefficients = append(c.Coefficients, order[0], order[1])
		th, err := Resolve(append([]*coefficient.Set{c}, committed(t)[1:]...), target(t, "ib-400g"))
		if err != nil {
			t.Fatal(err)
		}
		if th.v[Lat] != base.v[Lat] {
			t.Errorf("order %v/%v: lat %v, want the better-ranked %v", order[0].Method, order[1].Method, th.v[Lat], base.v[Lat])
		}
	}
}

func clone(s *coefficient.Set) *coefficient.Set {
	c := *s
	c.Coefficients = append([]coefficient.Entry(nil), s.Coefficients...)
	return &c
}

func removeEntry(es []coefficient.Entry, name string) []coefficient.Entry {
	var out []coefficient.Entry
	for _, e := range es {
		if e.Name != name {
			out = append(out, e)
		}
	}
	return out
}

func upper(s *coefficient.Set) *coefficient.Set {
	c := clone(s)
	up := func(vs []string) []string {
		out := make([]string, len(vs))
		for i, v := range vs {
			out[i] = strings.ToUpper(v)
		}
		return out
	}
	for i := range c.Coefficients {
		sc := &c.Coefficients[i].Scope
		sc.Hardware, sc.Fabric, sc.HostCPU = up(sc.Hardware), up(sc.Fabric), up(sc.HostCPU)
	}
	return c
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
		}, "does not choose one of them"},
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

// stream is a generator seeded from its name.
func stream(name string) *rand.Rand {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return rand.New(rand.NewPCG(h.Sum64(), 0))
}

func TestDuration(t *testing.T) {
	if d := Duration(1.5e-6); d.Nanoseconds() != 1500 {
		t.Errorf("1.5 us is %v", d)
	}
}
