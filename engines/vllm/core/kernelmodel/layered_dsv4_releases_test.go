// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 6): what DeepSeek-V4 pays on vLLM v0.20 and v0.21 and not later.

package kernelmodel

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

const (
	dsv4V21 = ", vllm_build: deepseek-v4-v0.21"
	dsv4V20 = ", vllm_build: deepseek-v4-v0.20"
)

// startUpTuned makes every experts entry's configuration the one the latest FlashInfer's tuner picks for the step's tokens.
func startUpTuned(p *plan.PoolPlan) {
	eachEntry(p, plan.RoleExperts, func(l *plan.LoweredLayer) {
		if l.Shape.Heads&(shapeflag.Untuned|shapeflag.TunedBelow) != 0 {
			l.Shape.Heads = l.Shape.Heads&^(shapeflag.Untuned|shapeflag.TunedBelow) | shapeflag.TunedAbove
			l.Shape.Window = 8192
		}
	})
}

func samePrice(a, b float64) bool { return a-b < 1e-9*b && b-a < 1e-9*b }

// GIVEN DeepSeek-V4-Pro on each release's layer, on two Blackwell parts
// WHEN steps up to the 2,048 tokens FlashInfer tunes for are priced, and priced again as if its tuner had picked each one's
// configuration at the step's own tokens
// THEN v0.21, which leaves the tuner off, pays more at some size, and v0.20, which tunes at powers of two and rounds down, the same
// at a power of two and another price at some size between two, neither gaining more than the 1.5% that two configurations can be
// apart; a later release pays the same everywhere.
func TestDSV4PaysForTheExpertConfigurationItsReleaseServes(t *testing.T) {
	sizes := []int{1, 16, 33, 40, 64, 65, 100, 129, 256, 300, 400, 511, 512, 700, 900, 1023, 1024, 1500, 2047, 2048}
	var steps [][]ReqShape
	for _, n := range sizes {
		steps = append(steps, prefills(1, n))
	}
	for _, hw := range []string{"b200", "b300"} {
		for _, build := range []string{"", dsv4V21, dsv4V20} {
			m := openDSV4(t, draftDoc("deepseek-v4-pro", hw, tp8, build))
			now, tuned := mustPrice(t, m, nil, steps...), mustPrice(t, m, startUpTuned, steps...)
			more, other := 0, 0
			for i, n := range sizes {
				same := samePrice(now[i], tuned[i])
				if !same {
					other++
				}
				if !same && now[i] > tuned[i] {
					more++
				}
				if now[i] < 0.985*tuned[i] {
					t.Errorf("%s %q, %d tokens: %g s, faster than the tuned %g", hw, build, n, now[i], tuned[i])
				}
				if power := n&(n-1) == 0; !same && (build == "" || build == dsv4V20 && power) {
					t.Errorf("%s %q, %d tokens: %g s, want the tuned %g", hw, build, n, now[i], tuned[i])
				}
			}
			if (other > 0) != (build != "") || build == dsv4V21 && more == 0 {
				t.Errorf("%s %q: %d steps cost other than tuned, %d of them more", hw, build, other, more)
			}
		}
	}
}

// GIVEN DeepSeek-V4-Pro whose rank holds fewer heads than FlashMLA takes (TP 8: 16 of 64), and one that holds as many (TP 2)
// WHEN a step is priced as lowered and without the copy of its query into the padded one
// THEN up to v0.21, which pads in a call of its own, the first pays for that copy unless other streams hide it; a later release, whose
// insert writes the padded query, and a rank with enough heads have no such copy.
func TestDSV4PadsItsQueryApartUpToV021(t *testing.T) {
	const headDim = 512
	for _, build := range []string{"", dsv4V21, dsv4V20} {
		for _, c := range []struct {
			parallel string
			heads    int
		}{{tp8, 16}, {"tp: 2, pp: 1, dp: 1", 64}} {
			m := openDSV4(t, draftDoc("deepseek-v4-pro", "b200", c.parallel, build))
			found := 0
			unpadded := func(p *plan.PoolPlan) {
				found = 0
				out := p.Forward[:0]
				for _, l := range p.Forward {
					if l.Role == plan.RoleTokenStream && l.Shape.N == c.heads*headDim && l.Shape.K == l.Shape.M && l.Shape.K == c.heads*headDim*2 {
						found++
						continue
					}
					out = append(out, l)
				}
				p.Forward = out
			}
			few, many := prefills(1, 64), prefills(1, 2048)
			with, without := mustPrice(t, m, nil, few, many), mustPrice(t, m, unpadded, few, many)
			pays := build != "" && c.heads < 64
			if (found > 0) != pays {
				t.Errorf("%q, %s: %d copies of the query, want some: %v", build, c.parallel, found, pays)
			}
			if a, b := with[0]-without[0], with[1]-without[1]; pays && (a < 0 || b < 0 || a+b <= 0) {
				t.Errorf("%q, %s: the copy adds %g s at 64 tokens and %g at 2048", build, c.parallel, a, b)
			}
		}
	}
}

// GIVEN DeepSeek-V4-Pro at v0.21, whose attention inputs run on the default stream and one auxiliary stream
// WHEN steps are priced as lowered, without their side streams, and with every launch in series
// THEN each lies between the other two, below the series; and with eight requests, whose kernels leave SMs free, scoring the
// index in line costs more, since the whole indexer is beside the MLA compressor.
func TestDSV4V021RunsTheIndexerBesideTheCompressor(t *testing.T) {
	m := openDSV4(t, draftDoc("deepseek-v4-pro", "b200", tp8, dsv4V21))
	var steps [][]ReqShape
	sizes := []int{1, 8, 32, 128}
	for _, b := range sizes {
		steps = append(steps, listedVerifies(b, 1, 1535)) // the compressor works: a window ends at 1,536
	}
	inline := func(roles ...string) func(*plan.PoolPlan) {
		return func(p *plan.PoolPlan) {
			for _, r := range roles {
				eachEntry(p, r, func(l *plan.LoweredLayer) { l.Stream = 0 })
			}
		}
	}
	now, alone := mustPrice(t, m, nil, steps...), mustPrice(t, m, dropSideStreams, steps...)
	serial, scored := mustPrice(t, m, inline(""), steps...), mustPrice(t, m, inline(plan.RoleSparseIndexer), steps...)
	for i, b := range sizes {
		if now[i] < alone[i]*(1-1e-12) || now[i] >= serial[i] {
			t.Errorf("%d requests: %g s outside [%g, %g)", b, now[i], alone[i], serial[i])
		}
		if b == 8 && scored[i] <= now[i] {
			t.Errorf("%d requests: scoring in line takes %g s, not above %g beside the compressor", b, scored[i], now[i])
		}
	}
}

// GIVEN DeepSeek-V4-Pro at v0.21, whose compressor kernel works only for a token that ends a 128-token window, and at v0.25, whose does not wait for one
// WHEN one of a decode step's 16 requests reaches a multiple of 128 tokens instead of the token before it
// THEN the v0.21 step is clearly longer and the v0.25 step is not, a second request that gets there with it adds next to nothing, and the same requests
// stated by totals cost the same.
func TestDSV4V021StepsAreLongWhereARequestFillsAWindow(t *testing.T) {
	step := func(m *Model, filling int) int64 {
		var listed []ReqShape
		var totals kernel.DecodeTotals
		bounds, ok := m.DecodeBounds()
		if !ok {
			t.Fatal("the model prices no decoders from totals")
		}
		for i := range 16 {
			computed := 1290
			if i < filling {
				computed = 1407 // its token is the 1,408th
			}
			listed = append(listed, ReqShape{Scheduled: 1, Computed: computed, PromptLen: 1000})
			totals.Add(computed+1, bounds)
		}
		each := m.StepTimeOfShapes(listed)
		if sum := m.StageTimesOfTotals(nil, &totals, false); sum[0] != each {
			t.Errorf("%d requests fill a window: %d us listed and %d by totals", filling, each, sum[0])
		}
		return each
	}
	old := openDSV4(t, draftDoc("deepseek-v4-pro", "b200", tp8, dsv4V21))
	later := openDSV4(t, draftDoc("deepseek-v4-pro", "b200", tp8, ", vllm_build: deepseek-v4-v0.25"))
	none, one, two := step(old, 0), step(old, 1), step(old, 2)
	if r := float64(one) / float64(none); r < 1.2 {
		t.Errorf("v0.21: %d us where no request fills a window and %d where one does", none, one)
	}
	if r := float64(two) / float64(one); r > 1.02 {
		t.Errorf("v0.21: %d us where one request fills a window and %d where two do", one, two)
	}
	if none, one := step(later, 0), step(later, 1); float64(one) > 1.02*float64(none) {
		t.Errorf("v0.25: %d us where no request fills a window and %d where one does", none, one)
	}
}
