// Original to blis. EXPERIMENTAL: the composer's laws, on random programs from seeded streams.
// The reference for every law is a direct, naive evaluation of the stated rule (ref below); a
// differential test against round 3 lives in the vLLM engine's expstep package.

package compose

import (
	"hash/fnv"
	"math"
	"math/rand/v2"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/kerneltest"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

func stream(name string) *rand.Rand {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return rand.New(rand.NewPCG(h.Sum64(), 0))
}

// step is a program as nested lists: stages of segments of terms.
type step [][][]Term

func (s step) program() *Program {
	var p Program
	for _, st := range s {
		for _, seg := range st {
			for _, t := range seg {
				p.Add(t)
			}
			p.EndSegment()
		}
		p.EndStage()
	}
	return &p
}

// ref evaluates the rule as the package documents it, naively: per stage, max(Σ over segments of
// max over used lanes (at least the segment's Σ SM holds when it uses more than one lane), Σ host,
// Σ update) + Σ serial; NoOverlap the sum of every term.
func ref(s step) (overlap, noOverlap float64) {
	for _, st := range s {
		var dev, host, upd, ser float64
		for _, seg := range st {
			lanes := map[uint8]float64{}
			sm := 0.0
			for _, t := range seg {
				noOverlap += t.Price
				switch t.Chan {
				case Device:
					lanes[t.Lane] += t.Price
					sm += t.SM
				case Host:
					host += t.Price
				case Update:
					upd += t.Price
				case Serial:
					ser += t.Price
				}
			}
			m := 0.0
			for _, v := range lanes {
				m = math.Max(m, v)
			}
			if len(lanes) > 1 {
				m = math.Max(m, sm)
			}
			dev += m
		}
		overlap += math.Max(math.Max(dev, host), upd) + ser
	}
	return overlap, noOverlap
}

func randomStep(r *rand.Rand) step {
	s := make(step, 1+r.IntN(3))
	for i := range s {
		s[i] = make([][]Term, 1+r.IntN(5))
		for j := range s[i] {
			n := 1 + r.IntN(6)
			for k := 0; k < n; k++ {
				ch := Device
				if r.IntN(3) == 0 {
					ch = Channel(1 + r.IntN(3))
				}
				price := r.Float64() * 1e-4
				var sm float64
				if ch == Device && r.IntN(2) == 0 { // a launch's hold on the SMs is at most its price
					sm = price * math.Min(1, 1.5*r.Float64())
				}
				s[i][j] = append(s[i][j], Term{Chan: ch, Lane: uint8(r.IntN(4)), Resource: uint8(r.IntN(len(Resources))),
					Class: uint8(r.IntN(len(Classes))), Price: price, SM: sm})
			}
		}
	}
	return s
}

// GIVEN any program WHEN composed THEN Overlap and NoOverlap are the documented rule's (stages of
// max(device chain, host, update) + serial, the chain Σ over segments of max over lanes), within
// the rounding of a sum's order; and the laws hold: Overlap <= NoOverlap, Overlap >= every
// stage's longest channel, and appending a term never makes a step cheaper.
func TestComposerIsTheDocumentedRule(t *testing.T) {
	r := stream("compose-rule")
	var c Composer
	for trial := 0; trial < 2000; trial++ {
		s := randomStep(r)
		got, gotNo := c.Seconds(s.program())
		want, wantNo := ref(s)
		if math.Abs(got-want) > 1e-12*want || math.Abs(gotNo-wantNo) > 1e-12*wantNo {
			t.Fatalf("trial %d: composer %v/%v, rule %v/%v", trial, got, gotNo, want, wantNo)
		}
		if got > gotNo*(1+1e-12) {
			t.Fatalf("trial %d: overlap %v above no-overlap %v", trial, got, gotNo)
		}
		st, seg := r.IntN(len(s)), 0
		seg = r.IntN(len(s[st]))
		more := append(step(nil), s...)
		more[st] = append([][]Term(nil), s[st]...)
		more[st][seg] = append(append([]Term(nil), s[st][seg]...), Term{Chan: Channel(r.IntN(4)), Lane: uint8(r.IntN(4)), Price: r.Float64() * 1e-4})
		if bigger, _ := c.Seconds(more.program()); bigger < got*(1-1e-12) {
			t.Fatalf("trial %d: a term more made the step cheaper: %v < %v", trial, bigger, got)
		}
	}
}

// GIVEN two layers whose dominant lane differs WHEN composed THEN they cost the sum of their
// maxima, more than the max over lanes of the sums (the corrected form, DESIGN_R4 §2); and GIVEN
// host work spread across layers WHEN the launches run ahead THEN it overlaps the whole chain
// (max(G, H)), and WHEN they block THEN it adds (G + H).
func TestSegmentsSumAndHostOverlapsTheStep(t *testing.T) {
	two := step{{{{Lane: 0, Price: 3}, {Lane: 1, Price: 1}}, {{Lane: 0, Price: 1}, {Lane: 1, Price: 3}}}}
	var c Composer
	if o, _ := c.Seconds(two.program()); o != 6 {
		t.Errorf("Σ max: %v, want 6 (max Σ would be 4)", o)
	}
	async := step{{{{Price: 2}, {Chan: Host, Price: 1}}, {{Price: 2}, {Chan: Host, Price: 1.5}}}}
	if o, _ := c.Seconds(async.program()); o != 4 {
		t.Errorf("host running ahead: %v, want max(4, 2.5) = 4", o)
	}
	blocking := step{{{{Price: 2}, {Chan: Serial, Price: 1}}, {{Price: 2}, {Chan: Serial, Price: 1.5}}}}
	if o, _ := c.Seconds(blocking.program()); o != 6.5 {
		t.Errorf("blocking host: %v, want 4 + 2.5", o)
	}
}

// GIVEN any program WHEN estimated THEN the stage figures sum to the step's exactly
// (kerneltest.CheckStages), PerClass sums to NoOverlap within a nanosecond per class, Bottleneck
// is a resource with the most time, and EstimateInto, reusing a previous estimate's maps, gives
// the estimate Estimate does.
func TestEstimateLaws(t *testing.T) {
	r := stream("compose-estimate")
	var c Composer
	var reused kernel.StepEstimate
	for trial := 0; trial < 500; trial++ {
		s := randomStep(r)
		e := c.Estimate(s.program(), kernel.Trust{Rank: 2})
		if err := kerneltest.CheckStages(e); err != nil {
			t.Fatalf("trial %d: %v", trial, err)
		}
		if len(s) > 1 != (e.Stages != nil) {
			t.Fatalf("trial %d: %d stages, %d stage figures", trial, len(s), len(e.Stages))
		}
		var sum int64
		for _, d := range e.PerClass {
			sum += int64(d)
		}
		if diff := sum - int64(e.NoOverlap); diff > int64(len(e.PerClass)) || -diff > int64(len(e.PerClass)) {
			t.Fatalf("trial %d: classes sum %d, no-overlap %d", trial, sum, e.NoOverlap)
		}
		for res, d := range e.PerResource {
			if d > e.PerResource[e.Bottleneck] {
				t.Fatalf("trial %d: %s has %v, more than the bottleneck %s", trial, res, d, e.Bottleneck)
			}
		}
		c.EstimateInto(s.program(), kernel.Trust{Rank: 2}, &reused)
		if !equal(reused, e) {
			t.Fatalf("trial %d: EstimateInto %+v, Estimate %+v", trial, reused, e)
		}
	}
}

func equal(a, b kernel.StepEstimate) bool {
	if a.Overlap != b.Overlap || a.NoOverlap != b.NoOverlap || a.Bottleneck != b.Bottleneck || a.Trust != b.Trust ||
		len(a.Stages) != len(b.Stages) || len(a.PerResource) != len(b.PerResource) || len(a.PerClass) != len(b.PerClass) {
		return false
	}
	for i := range a.Stages {
		if a.Stages[i] != b.Stages[i] {
			return false
		}
	}
	for k, v := range a.PerResource {
		if b.PerResource[k] != v {
			return false
		}
	}
	for k, v := range a.PerClass {
		if b.PerClass[k] != v {
			return false
		}
	}
	return true
}

// GIVEN a warm composer WHEN it estimates into a reused estimate THEN it allocates nothing.
func TestEstimateIntoAllocatesNothing(t *testing.T) {
	p := randomStep(stream("compose-alloc")).program()
	var c Composer
	var e kernel.StepEstimate
	c.EstimateInto(p, kernel.Trust{}, &e)
	if n := testing.AllocsPerRun(100, func() { c.EstimateInto(p, kernel.Trust{}, &e) }); n != 0 {
		t.Errorf("%v allocations per estimate", n)
	}
}

// GIVEN a term that names no channel, lane, resource or class, or a price or SM hold that is
// negative, NaN or infinite WHEN added THEN the composer refuses it.
func TestRefusesBadTerms(t *testing.T) {
	for name, term := range map[string]Term{
		"lane": {Lane: MaxLanes}, "channel": {Chan: numChannels}, "resource": {Resource: uint8(len(Resources))},
		"class": {Class: uint8(len(Classes))}, "negative": {Price: -1}, "nan": {Price: math.NaN()}, "inf": {Price: math.Inf(1)},
		"negative sm": {SM: -1}, "nan sm": {SM: math.NaN()}, "inf sm": {SM: math.Inf(1)},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("accepted")
				}
			}()
			var p Program
			p.Add(term)
		})
	}
	if _, err := ResourceIndex("warp"); err == nil {
		t.Error("an unknown resource was indexed")
	}
	if _, err := ClassIndex("misc"); err == nil {
		t.Error("an unknown class was indexed")
	}
}

// GIVEN any program split into a memoized part (added as Sums) and the rest (added term by term)
// WHEN composed THEN it is the program whose terms are all added directly, within the rounding of
// a sum's order (the memoized path is the documented rule, not another one).
func TestSumsComposeAsTheirTerms(t *testing.T) {
	r := stream("compose-sums")
	var c Composer
	for trial := 0; trial < 1000; trial++ {
		s := randomStep(r)
		var sums Sums
		var direct Program
		seg := 0
		rest := map[int][]Term{}
		for st, stage := range s {
			for _, terms := range stage {
				sums.Open(seg, st)
				for _, term := range terms {
					if r.IntN(2) == 0 {
						sums.Add(seg, st, term)
					} else {
						rest[seg] = append(rest[seg], term)
					}
				}
				seg++
			}
		}
		var p Program
		p.AddTotals(&sums)
		seg = 0
		for st, stage := range s {
			for i := range stage {
				p.AddSegment(&sums, seg, i == 0)
				for _, term := range rest[seg] {
					p.Add(term)
				}
				for _, term := range s[st][i] {
					direct.Add(term)
				}
				p.EndSegment()
				direct.EndSegment()
				seg++
			}
			p.EndStage()
			direct.EndStage()
		}
		got, gotNo := c.Seconds(&p)
		want, wantNo := c.Seconds(&direct)
		if math.Abs(got-want) > 1e-12*want || math.Abs(gotNo-wantNo) > 1e-12*wantNo {
			t.Fatalf("trial %d: sums %v/%v, terms %v/%v", trial, got, gotNo, want, wantNo)
		}
	}
}

// GIVEN two kernels on two streams of one segment, each 10 us long WHEN each holds every SM for 8
// of them THEN they cannot overlap past the SM time they need: the segment costs 16 us, not 10;
// WHEN each holds half the SMs THEN they overlap fully (10 us); a single lane is its sum whatever
// its holds; and a segment repeated n times (EndSegmentTimes) costs n times the bounded segment.
func TestOverlappingLanesCostAtLeastTheirSMHolds(t *testing.T) {
	var c Composer
	cost := func(terms []Term, n float64) float64 {
		var p Program
		for _, x := range terms {
			if n == 1 {
				p.Add(x)
			} else {
				p.AddTimes(x, n)
			}
		}
		if n == 1 {
			p.EndSegment()
		} else {
			p.EndSegmentTimes(n)
		}
		p.EndStage()
		o, _ := c.Seconds(&p)
		return o
	}
	full := []Term{{Lane: 0, Price: 10e-6, SM: 8e-6}, {Lane: 1, Price: 10e-6, SM: 8e-6}}
	half := []Term{{Lane: 0, Price: 10e-6, SM: 4e-6}, {Lane: 1, Price: 10e-6, SM: 4e-6}}
	one := []Term{{Lane: 0, Price: 10e-6, SM: 8e-6}, {Lane: 0, Price: 10e-6, SM: 8e-6}}
	for _, tc := range []struct {
		name  string
		terms []Term
		n     float64
		want  float64
	}{
		{"every SM held", full, 1, 16e-6},
		{"half the SMs", half, 1, 10e-6},
		{"one lane", one, 1, 20e-6},
		{"every SM held, 3 layers", full, 3, 48e-6},
	} {
		if got := cost(tc.terms, tc.n); math.Abs(got-tc.want) > 1e-9*tc.want {
			t.Errorf("%s: %.3g s, want %.3g", tc.name, got, tc.want)
		}
	}
}
