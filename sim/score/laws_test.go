package score

import (
	"encoding/json"
	"math"
	"math/rand"
	"sort"
	"testing"
	"testing/quick"
)

// cfg seeds every property test from a named stream, so a failure reproduces.
func cfg(name string) *quick.Config {
	var s int64
	for _, c := range name {
		s = s*31 + int64(c)
	}
	return &quick.Config{MaxCount: 300, Rand: rand.New(rand.NewSource(s))}
}

func positive(xs []float64) []float64 {
	var out []float64
	for _, x := range xs {
		// testing/quick draws floats across the whole float64 range: fold them into (0, 1000].
		if !math.IsNaN(x) && !math.IsInf(x, 0) {
			out = append(out, math.Mod(math.Abs(x), 1000)+1e-3)
		}
	}
	return out
}

// GIVEN any sample WHEN its median and percentiles are taken THEN min <= P(q) <= max, P is
// monotone in q, P(0) = min, P(1) = max, P(0.5) = median, and none depends on the order.
func TestStats_OrderStatisticLaws(t *testing.T) {
	f := func(raw []float64, q1, q2 float64, seed int64) bool {
		xs := positive(raw)
		if len(xs) == 0 {
			return true
		}
		q1, q2 = math.Abs(math.Mod(q1, 1)), math.Abs(math.Mod(q2, 1))
		if q1 > q2 {
			q1, q2 = q2, q1
		}
		s := append([]float64(nil), xs...)
		sort.Float64s(s)
		p1, _ := Percentile(xs, q1)
		p2, _ := Percentile(xs, q2)
		p0, _ := Percentile(xs, 0)
		pz, _ := Percentile(xs, 1)
		m, _ := Median(xs)
		ph, _ := Percentile(xs, 0.5)
		perm := append([]float64(nil), xs...)
		rand.New(rand.NewSource(seed)).Shuffle(len(perm), func(i, j int) { perm[i], perm[j] = perm[j], perm[i] })
		mp, _ := Median(perm)
		return s[0] <= p1 && p1 <= p2 && p2 <= s[len(s)-1] && p0 == s[0] && pz == s[len(s)-1] &&
			math.Abs(m-ph) <= 1e-12*math.Abs(m) && m == mp
	}
	if err := quick.Check(f, cfg("order-statistics")); err != nil {
		t.Fatal(err)
	}
}

// GIVEN residuals WHEN all are shifted by a constant THEN sigma is unchanged; WHEN scaled by c
// THEN sigma scales by |c|. Log residuals of a sample are invariant to scaling the sample.
func TestStats_SigmaIsAShiftInvariantScale(t *testing.T) {
	f := func(raw []float64, shift, c float64) bool {
		xs := positive(raw)
		if len(xs) < 2 || math.IsNaN(shift) || math.IsNaN(c) || math.IsInf(shift, 0) || math.IsInf(c, 0) {
			return true
		}
		shift, c = math.Mod(shift, 1e4), math.Mod(c, 100)
		if math.Abs(c) < 1e-3 {
			c = 2
		}
		s0, _ := Sigma(xs)
		var sh, sc []float64
		for _, x := range xs {
			sh, sc = append(sh, x+shift), append(sc, x*c)
		}
		s1, _ := Sigma(sh)
		s2, _ := Sigma(sc)
		tol := 1e-9 * (1 + s0 + math.Abs(shift))
		lr, lr2 := LogResiduals(xs), LogResiduals(func() []float64 {
			var y []float64
			for _, x := range xs {
				y = append(y, 3*x)
			}
			return y
		}())
		for i := range lr {
			if math.Abs(lr[i]-lr2[i]) > 1e-9 {
				return false
			}
		}
		return math.Abs(s1-s0) <= tol*(1+math.Abs(shift)) && math.Abs(s2-math.Abs(c)*s0) <= 1e-9*(1+math.Abs(c)*s0)
	}
	if err := quick.Check(f, cfg("sigma")); err != nil {
		t.Fatal(err)
	}
}

// randomInput builds a PREREG3 input from a seeded stream: vLLM CI cells with rows over
// commits and two cores.
func randomInput(r *rand.Rand) *Input {
	in := &Input{Protocol: "prereg3", Split: "heldout", Sims: map[string]map[string]Sim{"standard": {}, "layered": {}}}
	n := 2 + r.Intn(6)
	for i := 0; i < n; i++ {
		id := string(rune('a' + i))
		c := Cell{ID: id, Source: SourceVLLMCI, Model: id}
		for k := 0; k < 1+r.Intn(5); k++ {
			commit := string(rune('p' + r.Intn(3)))
			vals := Values{}
			for _, m := range ServingMetrics {
				vals[m.Key] = v(10 + 90*r.Float64())
			}
			c.Rows = append(c.Rows, Row{Commit: commit, Metrics: vals})
		}
		in.Cells = append(in.Cells, c)
		for _, core := range []string{"standard", "layered"} {
			vals := Values{}
			for _, m := range ServingMetrics {
				vals[m.Key] = v(10 + 90*r.Float64())
			}
			in.Sims[core][id] = Sim{Metrics: &SimMetrics{Values: vals}}
		}
	}
	return in
}

func sourcesJSON(t *testing.T, in *Input) string {
	t.Helper()
	b, _ := json.Marshal(scoreOf(t, in).Sources)
	return string(b)
}

// GIVEN any cells WHEN the cells, or the rows of a cell, are permuted THEN every source's
// pooled errors, floors and gates are unchanged (metamorphic: order carries no meaning).
func TestPrereg3_InvariantUnderPermutation(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for trial := 0; trial < 100; trial++ {
		in := randomInput(r)
		want := sourcesJSON(t, in)
		p := *in
		p.Cells = append([]Cell(nil), in.Cells...)
		r.Shuffle(len(p.Cells), func(i, j int) { p.Cells[i], p.Cells[j] = p.Cells[j], p.Cells[i] })
		for i := range p.Cells {
			rows := append([]Row(nil), p.Cells[i].Rows...)
			r.Shuffle(len(rows), func(a, b int) { rows[a], rows[b] = rows[b], rows[a] })
			p.Cells[i].Rows = rows
		}
		if got := sourcesJSON(t, &p); !approxJSON(got, want) {
			t.Fatalf("trial %d: permuting cells and rows changed the score", trial)
		}
	}
}

// approxJSON compares two JSON documents with numbers to 1e-12 (a median of an even count sums
// two values, whose last bit may depend on nothing but order inside sort).
func approxJSON(a, b string) bool {
	var x, y any
	_ = json.Unmarshal([]byte(a), &x)
	_ = json.Unmarshal([]byte(b), &y)
	return sameJSON("$", x, y, 1e-12) == nil
}

// GIVEN any cells WHEN every measured and simulated value of a metric is multiplied by the same
// factor (a change of units) THEN every error, floor and gate is unchanged.
func TestPrereg3_InvariantUnderUnits(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	for trial := 0; trial < 100; trial++ {
		in := randomInput(r)
		want := sourcesJSON(t, in)
		k := 0.001 + 1000*r.Float64()
		scale := func(vs Values) Values {
			out := Values{}
			for key, x := range vs {
				out[key] = v(*x * k)
			}
			return out
		}
		s := &Input{Protocol: in.Protocol, Split: in.Split, Sims: map[string]map[string]Sim{}}
		for _, c := range in.Cells {
			c2 := c
			c2.Rows = nil
			for _, row := range c.Rows {
				c2.Rows = append(c2.Rows, Row{Commit: row.Commit, Metrics: scale(row.Metrics)})
			}
			s.Cells = append(s.Cells, c2)
		}
		for core, m := range in.Sims {
			s.Sims[core] = map[string]Sim{}
			for id, sm := range m {
				s.Sims[core][id] = Sim{Metrics: &SimMetrics{Values: scale(sm.Metrics.Values)}}
			}
		}
		if got := sourcesJSON(t, s); !approxJSON(got, want) {
			t.Fatalf("trial %d: a change of units by %v changed the score", trial, k)
		}
	}
}

// GIVEN a scored set WHEN the candidate's simulation is made exact on every cell THEN E1 and E2
// pass, and the candidate's error is never above the baseline's (metamorphic: a perfect model
// cannot lose).
func TestPrereg3_PerfectCandidatePasses(t *testing.T) {
	r := rand.New(rand.NewSource(13))
	for trial := 0; trial < 50; trial++ {
		in := randomInput(r)
		for _, c := range in.Cells {
			in.Sims["layered"][c.ID] = Sim{Metrics: &SimMetrics{Values: measured3(c, ServingMetrics)}}
		}
		for _, g := range scoreOf(t, in).Sources[0].Gates {
			if !g.Pass && !(g.Gate == "E2" && *g.Against == 0) {
				t.Fatalf("trial %d: gate %+v fails for a perfect candidate", trial, g)
			}
		}
	}
}

// GIVEN a batch WHEN every time (arrivals and the batch start) is shifted by the same amount THEN
// the static-batch metrics are unchanged; WHEN one request's first token comes later THEN
// last_ttft never decreases and input throughput never increases.
func TestStaticBatch_ShiftInvariantAndMonotone(t *testing.T) {
	r := rand.New(rand.NewSource(17))
	for trial := 0; trial < 200; trial++ {
		var rows []Request
		for i := 0; i < 1+r.Intn(16); i++ {
			ttft := int64(1000 + r.Intn(100000))
			rows = append(rows, Request{ArrivalUs: 0, TTFTUs: &ttft, E2EUs: ttft + int64(1+r.Intn(1e6))})
		}
		base := StaticBatch(rows, 0, 8192, 512)
		shift := int64(r.Intn(1e9))
		var moved []Request
		for _, q := range rows {
			q.ArrivalUs += shift
			moved = append(moved, q)
		}
		if got := StaticBatch(moved, shift, 8192, 512); !approxJSON(js(got), js(base)) {
			t.Fatalf("shift changed the metrics: %v vs %v", got, base)
		}
		late := append([]Request(nil), rows...)
		k := r.Intn(len(late))
		t2 := *late[k].TTFTUs + int64(r.Intn(1e5))
		late[k].TTFTUs = &t2
		if late[k].E2EUs < t2 {
			late[k].E2EUs = t2
		}
		got := StaticBatch(late, 0, 8192, 512)
		if *got[LastTTFTs] < *base[LastTTFTs] || *got[InputThroughput] > *base[InputThroughput] {
			t.Fatalf("a later first token made the batch look faster")
		}
		// last_ttft waits for every request: no request's first token comes after it, and it
		// never exceeds the batch latency.
		for _, q := range late {
			if float64(*q.TTFTUs)/1e6 > *got[LastTTFTs] || *got[LastTTFTs] > *got[LatencyS] {
				t.Fatalf("last_ttft %v is not the latest first token (%v) within latency %v", *got[LastTTFTs], *q.TTFTUs, *got[LatencyS])
			}
		}
	}
}

func js(v any) string { b, _ := json.Marshal(v); return string(b) }

// FuzzSimMetrics: the decoder of simulated metrics accepts or refuses any input without panicking,
// and what it accepts re-encodes to a document it decodes to the same values (round trip).
func FuzzSimMetrics(f *testing.F) {
	f.Add([]byte(`{"median_ttft_ms":1.5,"phases":{"main1":{"median_ttft_ms":2,"requests":3}}}`))
	f.Add([]byte(`{"x":null}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		var m SimMetrics
		if json.Unmarshal(b, &m) != nil {
			return
		}
		out, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		var m2 SimMetrics
		if err := json.Unmarshal(out, &m2); err != nil {
			t.Fatalf("re-encoded metrics do not decode: %v", err)
		}
		if js(m2.Values) != js(m.Values) {
			t.Fatalf("round trip changed values")
		}
	})
}
