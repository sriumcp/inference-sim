package kernelmodel

import (
	"fmt"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// EXPERIMENT diagnostic (not committed): per attention class, the layered price of one layer's call.
func TestZZAttnRowsDiag(t *testing.T) {
	scen := os.Getenv("BLIS_ATTN_SCENARIO")
	if scen == "" {
		t.Skip()
	}
	body, _ := os.ReadFile(scen)
	m := openDoc(t, string(body), true)
	low := m.Lowered()
	p := &low.Plan
	ls, err := layers(p)
	if err != nil {
		t.Fatal(err)
	}
	o := ls.Ops.(*forward.Lowerer)
	h := r3.NewHarness(t, o.Rows(), ls.Dispatch)
	h.Source = moe.Facts{Next: motifs.FactFree{}}
	h.Ctx.Options = options(p)
	type cs struct {
		name string
		dec  [][2]int // b, ctx
		pre  [][2]int // q, k (computed = k-q)
	}
	cases := []cs{}
	for _, b := range []int{1, 16, 64, 128} {
		for _, k := range []int{4096, 8704, 16384, 32768} {
			cases = append(cases, cs{name: fmt.Sprintf("dec %dx%d", b, k), dec: [][2]int{{b, k}}})
		}
	}
	for _, q := range []int{1024, 4096, 8192, 16384} {
		cases = append(cases, cs{name: fmt.Sprintf("pre %d", q), pre: [][2]int{{q, q}}})
	}
	cases = append(cases, cs{name: "chunk 2K/8K", pre: [][2]int{{2048, 8192}}}, cs{name: "chunk 8K/8K", pre: [][2]int{{8192, 8192}}},
		cs{name: "chunk 2K/32K", pre: [][2]int{{2048, 32768}}},
		cs{name: "mixed 2K/32K+64x8K", pre: [][2]int{{2048, 32768}}, dec: [][2]int{{64, 8192}}},
		cs{name: "mixed 8065/8065+127x8704", pre: [][2]int{{8065, 8065}}, dec: [][2]int{{127, 8704}}})
	for _, c := range cases {
		var s op.Shape
		tok := 0
		for _, d := range c.dec {
			for i := 0; i < d[0]; i++ {
				s.Decodes.Add(d[1], nil)
			}
			tok += d[0]
		}
		for _, pr := range c.pre {
			s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: pr[0], Computed: pr[1] - pr[0], PromptLen: pr[1]})
			tok += pr[0]
		}
		launch := p.Graphs.Decode
		if len(c.pre) > 0 || (p.Graphs.Ceiling > 0 && tok > int(p.Graphs.Ceiling)) {
			launch = plan.LaunchEager
		}
		h.Ctx.Launch = launch
		s.Tokens, s.Requests, s.Padded, s.Launch = tok, len(c.pre)+func() int { n := 0; for _, d := range c.dec { n += d[0] }; return n }(), tok, launch
		seen := map[string]bool{}
		for i := range p.Forward {
			l := &p.Forward[i]
			if l.Role != plan.RoleAttention {
				continue
			}
			key := fmt.Sprintf("w%d d%d h%d/%d %s", l.Shape.Window, l.Shape.HeadDim, l.Shape.Heads, l.Shape.KVHeads, l.KernelImpl)
			if seen[key] {
				continue
			}
			seen[key] = true
			probs, err := o.Context(l, &s, nil)
			if err != nil {
				t.Fatal(err)
			}
			g, hh := h.Price(t, probs)
			fmt.Printf("ATTN\t%s\t%s\t%s\tdev_us %.1f\thost_us %.1f\n", c.name, key, launch, g*1e6, hh*1e6)
		}
	}
}

func TestZZRolesDiag(t *testing.T) {
	scen := os.Getenv("BLIS_ATTN_SCENARIO")
	if scen == "" {
		t.Skip()
	}
	body, _ := os.ReadFile(scen)
	m := openDoc(t, string(body), true)
	low := m.Lowered()
	p := &low.Plan
	ls, err := layers(p)
	if err != nil {
		t.Fatal(err)
	}
	o := ls.Ops.(*forward.Lowerer)
	h := r3.NewHarness(t, o.Rows(), ls.Dispatch)
	h.Source = moe.Facts{Next: motifs.FactFree{}}
	h.Ctx.Options = options(p)
	for _, c := range []struct {
		name     string
		nd, kd   int
		qp, kp   int
	}{{"dec128", 128, 8704, 0, 0}, {"mixed", 127, 8704, 8065, 8065}, {"mixed119", 118, 8704, 8074, 8074}, {"pre8192", 0, 0, 8192, 8192}} {
		var s op.Shape
		var reqs []kernel.ReqShape
		for i := 0; i < c.nd; i++ {
			s.Decodes.Add(c.kd+1, nil)
			reqs = append(reqs, kernel.ReqShape{Scheduled: 1, Computed: c.kd, PromptLen: c.kd})
		}
		tok := c.nd
		if c.qp > 0 {
			r := kernel.ReqShape{Scheduled: c.qp, Computed: c.kp - c.qp, PromptLen: c.kp}
			s.Prefill = append(s.Prefill, r)
			reqs = append(reqs, r)
			tok += c.qp
		}
		launch := p.Graphs.Decode
		if c.qp > 0 || (p.Graphs.Ceiling > 0 && tok > int(p.Graphs.Ceiling)) {
			launch = plan.LaunchEager
		}
		h.Ctx.Launch = launch
		s.Tokens, s.Requests, s.Padded, s.Launch = tok, len(reqs), tok, launch
		got := map[string][2]float64{}
		for i := range p.Forward {
			l := &p.Forward[i]
			if l.Role == plan.RoleHost {
				continue
			}
			var probs []op.Problem
			if o.ContextClass(l) >= 0 {
				probs, err = o.Context(l, &s, nil)
			} else {
				probs, err = o.Counts(l, &s.Counts, nil)
			}
			if err != nil {
				t.Fatal(err)
			}
			g, hh := h.Price(t, probs)
			v := got[l.Role]
			got[l.Role] = [2]float64{v[0] + g, v[1] + hh}
		}
		e := m.Kernel().StepTime(kernel.Batch{Reqs: reqs})
		fmt.Printf("ROLES\t%s\t%s\tstep_us %.0f\toverlap %.0f nooverlap %.0f\n", c.name, launch, float64(m.StepTimeOfShapes(reqs)), e.Overlap.Seconds()*1e6, e.NoOverlap.Seconds()*1e6)
		for k, v := range got {
			fmt.Printf("ROLE\t%s\t%s\t%.0f\t%.0f\n", c.name, k, v[0]*1e6, v[1]*1e6)
		}
	}
}

func TestZZLinearDiag(t *testing.T) {
	scen := os.Getenv("BLIS_ATTN_SCENARIO")
	if scen == "" {
		t.Skip()
	}
	body, _ := os.ReadFile(scen)
	m := openDoc(t, string(body), true)
	low := m.Lowered()
	p := &low.Plan
	ls, err := layers(p)
	if err != nil {
		t.Fatal(err)
	}
	o := ls.Ops.(*forward.Lowerer)
	h := r3.NewHarness(t, o.Rows(), ls.Dispatch)
	h.Source = moe.Facts{Next: motifs.FactFree{}}
	h.Ctx.Options = options(p)
	for _, tok := range []int{128, 8192} {
		var s op.Shape
		s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: tok, Computed: 0, PromptLen: tok})
		launch := plan.LaunchEager
		h.Ctx.Launch = launch
		s.Tokens, s.Requests, s.Padded, s.Launch = tok, 1, tok, launch
		seen := map[string]bool{}
		for i := range p.Forward {
			l := &p.Forward[i]
			if l.Role != "linear" && l.Role != "experts" && l.Role != "gated_mlp" {
				continue
			}
			key := fmt.Sprintf("%s n%d k%d m%d e%d %v", l.Role, l.Shape.N, l.Shape.K, l.Shape.M, l.Shape.Experts, l.KernelImpl)
			if seen[key] {
				continue
			}
			seen[key] = true
			probs, err := o.Counts(l, &s.Counts, nil)
			if err != nil {
				t.Fatal(err)
			}
			g, _ := h.Price(t, probs)
			fl := 2.0 * float64(tok) * float64(l.Shape.N) * float64(l.Shape.K) * float64(max(1, l.Shape.M))
			fmt.Printf("LIN\t%d\t%s\tdev_us %.1f\tTFLOPs %.0f\tnprob %d\n", tok, key, g*1e6, fl/g/1e12, len(probs))
		}
	}
}
