// Original to blis-vllm.

package kernelmodel

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// m3Build prices steps of a build at 8 tensor-parallel ranks, its experts spread over them where ep.
func m3Build(t *testing.T, chip, build, engine string, ep bool) func(kernel.Batch) time.Duration {
	t.Helper()
	m := openEP(t, m3BuildDoc(chip, build, engine, ep))
	return func(b kernel.Batch) time.Duration { return m.Kernel().StepTime(b).NoOverlap }
}

func m3BuildDoc(chip, build, engine string, ep bool) string {
	if build != "" {
		build = ", vllm_build: " + build
	}
	doc := fmt.Sprintf(m3BreakDoc, chip, 8, "FULL_AND_PIECEWISE", build+engine)
	if ep {
		doc = strings.Replace(doc, "dp: 1}", "dp: 1, enable_expert_parallel: true}", 1)
	}
	return doc
}

// GIVEN MiniMax-M3's June builds, which multiply their experts' output by a factor in each of 57 sparse layers, and the pin,
// whose routing scales its weights
// WHEN decode steps are priced as lowered and with every launch that copies a hidden state onto itself left out
// THEN June's lose two to six microseconds a sparse layer, whatever the step's size, and the pin's lose nothing.
func TestMiniMaxM3JuneScalesItsExpertsApart(t *testing.T) {
	const layers = 57
	for build, want := range map[string]bool{"minimax-m3-v0.24": true, "minimax-m3-0611": true, "minimax-m3-0618": true, "": false} {
		m := openEP(t, m3BuildDoc("b200", build, "", false))
		p := m.Lowered().Plan
		q := p
		q.Forward = nil
		for _, l := range p.Forward {
			if s := l.Shape; l.Role != plan.RoleTokenStream || s.K != s.M || s.M != 2*s.N || s.N != 6144 {
				q.Forward = append(q.Forward, l)
			}
		}
		core, err := m.layered.core(&q)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range []int{1, 8, 64} {
			d := m.Kernel().StepTime(m3Step(n)).NoOverlap - core.StepTime(m3Step(n)).NoOverlap
			if want && (d < layers*2*time.Microsecond || d > layers*6*time.Microsecond) || !want && d != 0 {
				t.Errorf("build %q, %d decodes: the scaling costs %v", build, n, d)
			}
		}
	}
}

// GIVEN MiniMax-M3's image of June 11 with its experts spread over the ranks
// WHEN the MoE backend is unstated, auto, deep_gemm or marlin
// THEN on B200 and B300 the first three agree and marlin does not, since the image tries DeepGEMM's kernels before
// Marlin's; and on H200, which has no kernel of the first, the unstated one is Marlin's.
func TestMiniMaxM3June11RunsDeepGEMMOnBlackwell(t *testing.T) {
	const build = "minimax-m3-0611"
	for _, chip := range []string{"b200", "b300", "h200"} {
		at := func(backend string) time.Duration {
			return m3Build(t, chip, build, backend, true)(m3Step(16))
		}
		unstated, auto, marlin := at(""), at(", moe_backend: auto"), at(", moe_backend: marlin")
		if unstated != auto {
			t.Errorf("%s: %v unstated, %v on auto", chip, unstated, auto)
		}
		if chip == "h200" {
			if unstated != marlin {
				t.Errorf("%s: %v unstated, %v on marlin", chip, unstated, marlin)
			}
			continue
		}
		if deep := at(", moe_backend: deep_gemm"); deep != unstated || marlin == unstated {
			t.Errorf("%s: %v unstated, %v on deep_gemm, %v on marlin", chip, unstated, deep, marlin)
		}
	}
}

// GIVEN the same image on DeepGEMM's kernels, which multiply a buffer of up to 127 empty rows an expert beside the step's own
// WHEN the decodes of a step grow
// THEN the step never gets cheaper, and one decode costs most of what sixteen do.
func TestMiniMaxM3June11MultipliesItsWholeBuffer(t *testing.T) {
	price := m3Build(t, "b200", "minimax-m3-0611", "", true)
	last := time.Duration(0)
	for _, n := range []int{1, 2, 4, 8, 16, 32, 64} {
		s := price(m3Step(n))
		if s < last {
			t.Errorf("%d decodes cost %v, fewer %v", n, s, last)
		}
		last = s
	}
	if one, many := price(m3Step(1)), price(m3Step(16)); 4*one < 3*many {
		t.Errorf("one decode costs %v, sixteen %v", one, many)
	}
}
