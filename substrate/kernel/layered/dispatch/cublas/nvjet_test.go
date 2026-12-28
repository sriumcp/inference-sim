package cublas_test

import (
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// env prices a candidate's launches (the motif's, then the waves form at the θ of record).
type env struct {
	th theta.View
	me motif.Env
	s  motif.Shape
}

func (e *env) Facts(facts.Instance) (facts.KernelFacts, error) { return facts.KernelFacts{}, nil }

func (e *env) Price(inst facts.Instance) (motif.Priced, error) {
	ws, err := e.launches(inst)
	var p motif.Priced
	for _, w := range ws {
		q := waves.Pricer{}.Price(w, &e.me, &e.th)
		p.Device += q.Device
		p.Host += q.Host
	}
	return p, err
}

func (e *env) launches(inst facts.Instance) ([]motif.Work, error) {
	return motifs.Coster{}.CostAll(inst, e.s, motif.Load{}, facts.KernelFacts{}, &e.me, nil)
}

type launchRow struct {
	M, N, K      int64
	CTAs         int64   `json:"ctas"`
	SplitReduce  bool    `json:"split_reduce"`
	GPUMicrosecs float64 `json:"gpu_us"`
}

func loadLaunches(t *testing.T) []launchRow {
	t.Helper()
	f, err := os.Open("testdata/nvjet_small_m.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Version string
		GPU     string
		Rows    []launchRow
	}
	if err := json.NewDecoder(z).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	if doc.Version != "13.4.0.1" || doc.GPU != "h200" || len(doc.Rows) < 1000 {
		t.Fatalf("launch table: version %q gpu %q, %d rows", doc.Version, doc.GPU, len(doc.Rows))
	}
	return doc.Rows
}

type score struct{ exact, split, logErr float64 }

func median(v []float64) float64 {
	sort.Float64s(v)
	return v[len(v)/2]
}

// GIVEN the nvjet launches public H200 timelines recorded under the pinned cuBLAS at M <= 64
// (1264 shapes; testdata/nvjet_small_m.json.gz, derived by
// substrate/registry/scripts/derive_nvjet_small_m.py with each artifact's sha256)
// WHEN the rule chooses for each shape on the H200's SMs, and so does round 3's argmin at θ
// THEN the rule's grid is the recorded CTA count on at least 75% of the M <= 16 shapes and 40% of
// the M 17-64 ones, it runs a split-K reduction exactly when cuBLAS did on at least 90% of each,
// each beats the argmin, and its price (θ of record) is no further from the recorded kernel time.
func TestNvjetRuleReproducesTheRecordedLaunches(t *testing.T) {
	rows := loadLaunches(t)
	h := r3.NewHarness(t, nil, nil)
	c := layeredtest.Chip(t)
	e := &env{th: h.View(), me: motif.Env{Chip: c, SMs: c.SMCount}}
	type acc struct {
		n                int
		exact, split     [2]float64
		logErr           [2][]float64
		name             string
		minExact, minSpl float64
	}
	bands := []*acc{{name: "M <= 16", minExact: 0.75, minSpl: 0.9}, {name: "M 17-64", minExact: 0.4, minSpl: 0.9}}
	for _, r := range rows {
		b := bands[0]
		if r.M > 16 {
			b = bands[1]
		}
		e.s = motif.Shape{M: r.M, N: r.N, K: r.K, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: motifs.FlagGraph}
		q := &dispatch.Query{Row: facts.Row{Library: cublas.Library, Variant: cublas.NVJet}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: e.s},
			Ctx: dispatch.Ctx{SMs: int32(c.SMCount)}}
		b.n++
		for i, rule := range []func(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error){cublas.Choose, cublas.Round3} {
			ch, err := rule(q, e)
			if err != nil {
				t.Fatal(err)
			}
			ws, err := e.launches(ch.Instance())
			if err != nil {
				t.Fatal(err)
			}
			if int64(ws[0].Grid) == r.CTAs {
				b.exact[i]++
			}
			if (len(ws) > 1) == r.SplitReduce {
				b.split[i]++
			}
			p, _ := e.Price(ch.Instance())
			b.logErr[i] = append(b.logErr[i], math.Abs(math.Log(p.Device*1e6/r.GPUMicrosecs)))
		}
	}
	for _, b := range bands {
		n := float64(b.n)
		got, r3 := score{b.exact[0] / n, b.split[0] / n, median(b.logErr[0])}, score{b.exact[1] / n, b.split[1] / n, median(b.logErr[1])}
		t.Logf("%s (%d shapes): rule %+v, round 3 %+v", b.name, b.n, got, r3)
		if got.exact < b.minExact || got.split < b.minSpl || got.exact <= r3.exact || got.split <= r3.split || got.logErr > r3.logErr {
			t.Errorf("%s: rule %+v against round 3's argmin %+v (floors: grid %.2f, split %.2f)", b.name, got, r3, b.minExact, b.minSpl)
		}
	}
}

// GIVEN a GEMM at M <= SmallM, and one above it
// WHEN Choose is asked with and without the step's SMs
// THEN at small M it needs the SMs (refused naming Layer 4 without them), and its grid never
// exceeds them; above SmallM it is round 3's argmin, the same instance.
func TestChooseRoutesSmallMToTheNvjetRule(t *testing.T) {
	h := r3.NewHarness(t, nil, nil)
	c := layeredtest.Chip(t)
	e := &env{th: h.View(), me: motif.Env{Chip: c, SMs: c.SMCount}}
	for _, m := range []int64{1, 7, 64, 65, 300} {
		for _, n := range []int64{64, 2880, 7168, 201088} {
			e.s = motif.Shape{M: m, N: n, K: 7168, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: motifs.FlagGraph}
			q := &dispatch.Query{Row: facts.Row{Library: cublas.Library, Variant: cublas.Precompiled}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: e.s}}
			if _, err := cublas.Choose(q, e); (err != nil) != (m <= cublas.SmallM) || (err != nil && !strings.Contains(err.Error(), "layer 4")) {
				t.Fatalf("M %d without SMs: %v", m, err)
			}
			q.Ctx.SMs = int32(c.SMCount)
			got, err := cublas.Choose(q, e)
			if err != nil {
				t.Fatal(err)
			}
			ref, err := cublas.Round3(q, e)
			if err != nil {
				t.Fatal(err)
			}
			if m > cublas.SmallM && got != ref {
				t.Errorf("M %d N %d: chose %+v, round 3 %+v", m, n, got.Instance(), ref.Instance())
			}
			ws, err := e.launches(got.Instance())
			if err != nil {
				t.Fatal(err)
			}
			if m <= cublas.SmallM && ws[0].Grid > float64(c.SMCount) {
				t.Errorf("M %d N %d: grid %v on %d SMs", m, n, ws[0].Grid, c.SMCount)
			}
		}
	}
}

// GIVEN a GEMM at M <= SmallM on a compute capability 10 row
// WHEN Choose is asked
// THEN it is the argmin at θ, not the rule recorded on Hopper, and it needs no SMs.
func TestTheHopperRuleDoesNotAnswerForBlackwell(t *testing.T) {
	h := r3.NewHarness(t, nil, nil)
	c := layeredtest.Chip(t)
	e := &env{th: h.View(), me: motif.Env{Chip: c, SMs: c.SMCount}}
	differ := false
	for _, n := range []int64{128, 2880, 7168} {
		e.s = motif.Shape{M: 16, N: n, K: 4096, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: motifs.FlagGraph}
		q := &dispatch.Query{Row: facts.Row{Library: cublas.Library, Variant: cublas.Precompiled, Arch: "sm_100a"}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: e.s}}
		got, err := cublas.Choose(q, e)
		if err != nil {
			t.Fatal(err)
		}
		if ref, err := dispatch.Argmin(cublas.Tiled(&e.s, 1<<40, nil), e); err != nil || got != ref {
			t.Errorf("N %d: chose %+v, the least price is %+v (%v)", n, got.Instance(), ref.Instance(), err)
		}
		q.Row.Arch, q.Ctx.SMs = "sm_90a", int32(c.SMCount)
		hopper, err := cublas.Choose(q, e)
		if err != nil {
			t.Fatal(err)
		}
		differ = differ || hopper != got
	}
	if !differ {
		t.Error("the Hopper rule and the argmin agree everywhere: the test sees nothing")
	}
}
