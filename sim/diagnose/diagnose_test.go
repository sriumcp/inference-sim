package diagnose_test

import (
	"math"
	"math/rand/v2"
	"reflect"
	"strconv"
	"testing"

	"github.com/inference-sim/inference-sim/sim/diagnose"
)

var opts = diagnose.Options{Costs: []string{"host", "memory", "link"}, Noise: []float64{0.015, 0.04}}

// server is a small analytic server: a prompt step waits for the slower of processor and GPU, a
// decode step adds memory and link time. Its costs respond as the simulator's do.
func server(load, prompt, gpus, host, memory, link float64) []float64 {
	first := math.Max(60*host, 0.004*prompt*memory/gpus) + 20*host
	step := 4*host + 0.3*load*memory/gpus + 3*link*math.Log2(gpus)
	return []float64{math.Log(step), math.Log(first)}
}

// runs simulates a grid of setups on the true server and on one whose costs are off.
func runs(group string, grid int, noise float64, host, memory, link float64, seed uint64) []diagnose.Run {
	r := rand.New(rand.NewPCG(seed, 1))
	var out []diagnose.Run
	for i := 0; i < grid; i++ {
		load, prompt, gpus := math.Pow(2, float64(i%7)), []float64{1024, 8192, 65536}[i%3], []float64{1, 2, 8}[i%4%3]
		sim, truth := server(load, prompt, gpus, host, memory, link), server(load, prompt, gpus, 1, 1, 1)
		e := make([]float64, len(sim))
		for m := range sim {
			e[m] = sim[m] - truth[m] + noise*opts.Noise[m]*(2*r.Float64()-1)
		}
		resp := map[string][]float64{}
		for _, c := range []struct {
			name    string
			h, m, l float64
		}{{"host", 1.1, 1, 1}, {"memory", 1, 1.1, 1}, {"link", 1, 1, 1.1}} {
			up := server(load, prompt, gpus, host*c.h, memory*c.m, link*c.l)
			for m := range up {
				resp[c.name] = append(resp[c.name], (up[m]-sim[m])/math.Log(1.1))
			}
		}
		out = append(out, diagnose.Run{ID: strconv.Itoa(i), Group: group, Error: e, Response: resp})
	}
	return out
}

func one(t *testing.T, rs []diagnose.Run) diagnose.Group {
	t.Helper()
	g, err := diagnose.Diagnose(rs, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(g) != 1 {
		t.Fatalf("%d groups, want 1", len(g))
	}
	return g[0]
}

// A cost planted wrong is named, with the factor that repairs it, whichever cost it is and
// whether it was too high or too low; and correcting it brings the error to the noise.
func TestPlantedErrorIsTracedToItsCost(t *testing.T) {
	for _, c := range []struct {
		cost    string
		h, m, l float64
	}{{"host", 1.4, 1, 1}, {"host", 0.7, 1, 1}, {"memory", 1, 1.3, 1}, {"memory", 1, 0.75, 1}, {"link", 1, 1, 1.5}} {
		g := one(t, runs("g", 60, 1, c.h, c.m, c.l, 3))
		if g.Verdict != diagnose.Traced || g.Suspects[0].Cost != c.cost {
			t.Errorf("%s off by %v: %s, suspects %+v", c.cost, c.h*c.m*c.l, g.Verdict, g.Suspects)
			continue
		}
		if want := 1 / (c.h * c.m * c.l); math.Abs(math.Log(g.Suspects[0].Factor/want)) > 0.06 {
			t.Errorf("%s: repair factor %.3f, want about %.3f", c.cost, g.Suspects[0].Factor, want)
		}
		if g.After[0] > g.Before[0] || g.After[0] > 2*opts.Noise[0] {
			t.Errorf("%s: corrected error %.4f, was %.4f", c.cost, g.After[0], g.Before[0])
		}
	}
}

// Noise alone is not blamed on any cost.
func TestNoiseIsNotTraced(t *testing.T) {
	for seed := uint64(0); seed < 50; seed++ {
		if g := one(t, runs("g", 40, 1, 1, 1, 1, seed)); g.Verdict != diagnose.AtFloor {
			t.Fatalf("seed %d: noise gives %s", seed, g.Verdict)
		}
	}
}

// Runs in which two costs respond alike cannot tell them apart, and the diagnosis says so instead
// of picking one.
func TestInseparableCostsAreAmbiguous(t *testing.T) {
	rs := runs("g", 40, 1, 1, 1.3, 1, 5)
	for i := range rs {
		rs[i].Response["link"] = rs[i].Response["memory"]
	}
	if g := one(t, rs); g.Verdict != diagnose.Ambiguous {
		t.Fatalf("two identical costs: %s", g.Verdict)
	}
}

// An error that differs between two halves of the runs with the same setups, as an unrecorded
// difference of the servers causes, is not blamed on a cost.
func TestUnrecordedDifferenceIsNotACost(t *testing.T) {
	rs := runs("g", 80, 1, 1, 1, 1, 7)
	for i := range rs {
		for m := range rs[i].Error {
			rs[i].Error[m] += map[bool]float64{true: 0.25, false: -0.25}[i/2%2 == 0]
		}
	}
	if g := one(t, rs); g.Verdict != diagnose.Unexplained {
		t.Fatalf("an unrecorded difference: %s, %+v", g.Verdict, g.Suspects)
	}
}

// More varied runs lower the smallest error that can be traced; repeating similar ones does not
// separate the costs.
func TestTraceableErrorShrinksWithVariedRuns(t *testing.T) {
	varied := one(t, runs("g", 84, 1, 1.4, 1, 1, 9))
	alike := runs("g", 84, 1, 1.4, 1, 1, 9)
	for i := range alike { // every run at the setup of run 0
		alike[i].Response = alike[0].Response
	}
	if a := one(t, alike); !(varied.SmallestTraceable < a.SmallestTraceable) {
		t.Fatalf("smallest traceable error: varied %.3f, alike %.3f", varied.SmallestTraceable, a.SmallestTraceable)
	}
}

// The group with the most error to win comes first, and neither the order of the runs nor another
// group changes a group's diagnosis.
func TestGroupsAreRankedAndIndependent(t *testing.T) {
	bad, good := runs("bad", 40, 1, 1.5, 1, 1, 1), runs("good", 40, 1, 1.05, 1, 1, 2)
	all := append(append([]diagnose.Run(nil), good...), bad...)
	g, err := diagnose.Diagnose(all, opts)
	if err != nil {
		t.Fatal(err)
	}
	if g[0].Name != "bad" || g[1].Name != "good" {
		t.Fatalf("order %s, %s", g[0].Name, g[1].Name)
	}
	rand.New(rand.NewPCG(4, 4)).Shuffle(len(bad), func(i, j int) { bad[i], bad[j] = bad[j], bad[i] })
	if alone := one(t, bad); !reflect.DeepEqual(alone, g[0]) {
		t.Fatalf("diagnosed alone and shuffled: %+v, with another group: %+v", alone, g[0])
	}
}

func TestRefusesWhatItCannotRead(t *testing.T) {
	good := runs("g", 3, 0, 1, 1, 1, 1)
	for name, c := range map[string]func() ([]diagnose.Run, diagnose.Options){
		"no costs": func() ([]diagnose.Run, diagnose.Options) { return good, diagnose.Options{Noise: opts.Noise} },
		"zero noise": func() ([]diagnose.Run, diagnose.Options) {
			return good, diagnose.Options{Costs: opts.Costs, Noise: []float64{0, 1}}
		},
		"a missing response": func() ([]diagnose.Run, diagnose.Options) {
			return []diagnose.Run{{ID: "x", Error: []float64{0, 0}}}, opts
		},
		"a missing metric": func() ([]diagnose.Run, diagnose.Options) { return []diagnose.Run{{ID: "x", Error: []float64{0}}}, opts },
		"not finite": func() ([]diagnose.Run, diagnose.Options) {
			r := good[0]
			r.Error = []float64{math.NaN(), 0}
			return []diagnose.Run{r}, opts
		},
	} {
		if _, err := diagnose.Diagnose(c()); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
