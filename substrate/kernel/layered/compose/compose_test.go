// Original to blis. EXPERIMENTAL: the composer's laws.

package compose

import (
	"math/rand"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/conformance/kerneltest"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

func dev(lane uint8, s float64) Term {
	return Term{Lane: lane, Resource: kernel.ResourceSM, Class: kernel.ClassDenseGEMM, Price: s}
}

func host(s float64) Term {
	return Term{Lane: 1, Resource: kernel.ResourceHost, Class: kernel.ClassUncoveredHost, Price: s}
}

// Σ over segments of max over lanes: two layers whose dominant lane differs cost the sum of
// their maxima, which is more than the max over lanes of the sums. This is where the corrected
// form and round 3's max(G, H + chain, update) differ (DESIGN_R4 §10 finding 19); with one
// segment, they coincide.
func TestSumOfMaxNotMaxOfSum(t *testing.T) {
	var p Program
	var c Composer
	p.Add(dev(0, 3))
	p.Add(host(1))
	p.EndSegment()
	p.Add(dev(0, 1))
	p.Add(host(4))
	ov, no := c.Seconds(&p)
	if ov != 3+4 || no != 3+1+1+4 {
		t.Fatalf("overlap %g, no overlap %g; want Σmax 7 (max of sums would be 5) and 9", ov, no)
	}
	p.Reset()
	p.Add(dev(0, 3))
	p.Add(dev(0, 1))
	p.Add(host(1))
	p.Add(host(4))
	if ov, _ := c.Seconds(&p); ov != 5 {
		t.Fatalf("one segment: %g, want max of sums 5", ov)
	}
}

// A serial host term overlaps nothing; empty segments and stages are dropped.
func TestSerialAndEmpty(t *testing.T) {
	var p Program
	var c Composer
	p.EndSegment()
	p.EndStage()
	p.Add(dev(0, 2))
	p.AddSerial(host(1))
	p.Add(dev(0, 2))
	if ov, _ := c.Seconds(&p); ov != 5 {
		t.Fatalf("overlap %g, want 5", ov)
	}
	if e := c.Estimate(&p, kernel.Trust{}); e.Stages != nil {
		t.Fatalf("one stage reported a split: %+v", e.Stages)
	}
}

// Pipeline stages: the stage figures sum exactly to the step's (kerneltest.CheckStages), on
// random programs whose stage prices do not round evenly; PerClass sums to NoOverlap within one
// nanosecond per class; Bottleneck is the resource with the most time.
func TestStagesSumExactly(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	var c Composer
	for trial := 0; trial < 500; trial++ {
		var p Program
		stages := 2 + r.Intn(4)
		for s := 0; s < stages; s++ {
			for g := 0; g < 1+r.Intn(5); g++ {
				for k := 0; k < 1+r.Intn(4); k++ {
					if r.Intn(3) == 0 {
						p.Add(host(r.Float64() * 1e-5))
					} else {
						p.Add(Term{Lane: uint8(r.Intn(3)), Resource: kernel.ResourceHBM, Class: kernel.ClassOtherAttention, Price: r.Float64() * 1e-4})
					}
				}
				p.EndSegment()
			}
			p.EndStage()
		}
		e := c.Estimate(&p, kernel.Trust{})
		if len(e.Stages) != stages {
			t.Fatalf("%d stages, want %d", len(e.Stages), stages)
		}
		if err := kerneltest.CheckStages(e); err != nil {
			t.Fatal(err)
		}
		var sum time.Duration
		for _, d := range e.PerClass {
			sum += d
		}
		if diff := sum - e.NoOverlap; diff < -time.Duration(len(e.PerClass)+stages) || diff > time.Duration(len(e.PerClass)+stages) {
			t.Fatalf("PerClass sums to %v, NoOverlap %v", sum, e.NoOverlap)
		}
		want := kernel.ResourceHBM
		if e.PerResource[kernel.ResourceHost] > e.PerResource[kernel.ResourceHBM] {
			want = kernel.ResourceHost
		}
		if e.Bottleneck != want {
			t.Fatalf("bottleneck %s, per resource %v", e.Bottleneck, e.PerResource)
		}
	}
}

func TestRefusesBadTerms(t *testing.T) {
	for name, term := range map[string]Term{"lane": {Lane: MaxLanes}, "negative": {Price: -1}} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("no panic")
				}
			}()
			var p Program
			p.Add(term)
		})
	}
}
