package kernelmodel

import (
	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"

	"fmt"
	"os"
	"sort"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// TestKimiRoleDiffReport prints, for a cell's two documents from `blis score --work-dir` ($KIMI_STD
// today's core, $KIMI_DOC the layered core), both cores' step and per-class prices on identical decode,
// prefill and mixed batches, and the layered core's per-role (and per-problem, with instance and work)
// prices. Experiment diagnostics (invariance/attrib/DECODE_GAP.md §14); prices nothing new.
func TestKimiRoleDiffReport(t *testing.T) {
	p := os.Getenv("KIMI_DOC")
	if p == "" || os.Getenv("KIMI_STD") == "" {
		t.Skip("report: KIMI_STD=<standard cell doc> KIMI_DOC=<layered cell doc>")
	}
	b, _ := os.ReadFile(p)
	bs, _ := os.ReadFile(os.Getenv("KIMI_STD"))
	type sh struct {
		name string
		reqs []ReqShape
	}
	var shapes []sh
	for _, bb := range []int{1, 32, 64, 128} {
		shapes = append(shapes, sh{fmt.Sprintf("dec b%d ctx8700", bb), uniformDecodes(bb, 8700)})
	}
	shapes = append(shapes, sh{"prefill 1x8192", []ReqShape{{Scheduled: 8192, Computed: 0, PromptLen: 8192}}})
	mixed := uniformDecodes(127, 8700)
	mixed = append(mixed, kernel.ReqShape{Scheduled: 8192 - 127, Computed: 0, PromptLen: 8192})
	shapes = append(shapes, sh{"mixed 127dec+8065pf", mixed})
	for _, layered := range []bool{false, true} {
		doc := string(bs)
		if layered {
			doc = string(b)
		}
		m := openDoc(t, doc, true)
		for _, s := range shapes {
			e := m.Kernel().StepTime(kernel.Batch{Reqs: s.reqs, DecodeThreshold: m.decodeThreshold, SMBudget: m.smBudget})
			fmt.Printf("layered=%v %-22s step=%9.0f overlap=%9.0f noover=%9.0f\n", layered, s.name, float64(m.StepTimeOfShapes(s.reqs)), e.Overlap.Seconds()*1e6, e.NoOverlap.Seconds()*1e6)
			var ks []string
			for k := range e.PerClass {
				ks = append(ks, string(k))
			}
			sort.Strings(ks)
			for _, k := range ks {
				fmt.Printf("    class %-28s %9.0f\n", k, e.PerClass[kernel.Class(k)].Seconds()*1e6)
			}
		}
		if layered {
			for _, bb := range []int{1, 128, -1} {
				var roles map[string][2]float64
				var l any
				if bb < 0 {
					roles, l = prefillRoles(t, m, 8192)
				} else {
					roles, l = roleSumsAt(t, m, bb, 8700)
				}
				var ks []string
				for k := range roles {
					ks = append(ks, k)
				}
				sort.Strings(ks)
				fmt.Printf("roles b%d launch=%v\n", bb, l)
				for _, k := range ks {
					fmt.Printf("    role %-24s dev=%9.0f host=%9.0f\n", k, roles[k][0]*1e6, roles[k][1]*1e6)
				}
			}
		}
	}
}

// prefillRoles is roleSumsAt for one eager prefill of n new tokens.
func prefillRoles(t *testing.T, m *Model, n int) (map[string][2]float64, plan.Launch) {
	low := m.Lowered()
	p := &low.Plan
	ls, err := layers(p)
	if err != nil {
		t.Fatal(err)
	}
	launch := plan.LaunchEager
	o := ls.Ops.(*forward.Lowerer)
	h := r3.NewHarness(t, o.Rows(), ls.Dispatch)
	h.Source = moe.Facts{Next: motifs.FactFree{}}
	h.Ctx.Options = options(p)
	h.Ctx.Launch = launch
	var s op.Shape
	s.Prefill = []kernel.ReqShape{{Scheduled: n, Computed: 0, PromptLen: n}}
	s.Tokens, s.Requests, s.Padded, s.Launch = n, 1, n, launch
	got := map[string][2]float64{}
	seen := map[string]int{}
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
		if seen[l.Role] < 2 && (l.Role == "experts" || l.Role == "allreduce_norm" || l.Role == "linear" || l.Role == "mla_attention") {
			seen[l.Role]++
			fmt.Printf("    layer entry %d role %s layer=%d\n", i, l.Role, l.Layer)
			for _, pr := range probs {
				g1, _ := h.Price(t, []op.Problem{pr})
				if l.Role == "experts" {
					for _, d := range h.Detail(t, []op.Problem{pr}) {
						fmt.Printf("        inst=%+v\n        work=%+v\n        price=%+v\n", d.Instance, d.Work, d.Price)
					}
				}
				fmt.Printf("      L%d %-14s row=%-40s M=%d N=%d K=%d B=%d G=%d -> %.1f us\n", i, l.Role, o.Rows()[pr.Row].Variant, pr.Desc.Shape.M, pr.Desc.Shape.N, pr.Desc.Shape.K, pr.Desc.Shape.Batch, pr.Desc.Shape.Groups, g1*1e6)
			}
		}
	}
	return got, launch
}

// TestKimiHummingRows prints the layered core's Humming w13 and w2 prices for one Kimi-K2.5 TP8 MoE
// layer at the token counts of a public kernel table ($KIMI_DOC: the layered cell document).
// Experiment diagnostics (DECODE_GAP §14); prices nothing new.
func TestKimiHummingRows(t *testing.T) {
	p := os.Getenv("KIMI_DOC")
	if p == "" {
		t.Skip("report: KIMI_DOC=<layered cell doc>")
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	m := openDoc(t, string(b), true)
	low := m.Lowered()
	pl := &low.Plan
	ls, err := layers(pl)
	if err != nil {
		t.Fatal(err)
	}
	o := ls.Ops.(*forward.Lowerer)
	h := r3.NewHarness(t, o.Rows(), ls.Dispatch)
	h.Source = moe.Facts{Next: motifs.FactFree{}}
	h.Ctx.Options = options(pl)
	h.Ctx.Launch = plan.LaunchEager
	for _, n := range []int{128, 1024, 2048, 4096, 8192, 16384} {
		var s op.Shape
		s.Prefill = []kernel.ReqShape{{Scheduled: n, PromptLen: n}}
		s.Tokens, s.Requests, s.Padded, s.Launch = n, 1, n, plan.LaunchEager
		for i := range pl.Forward {
			l := &pl.Forward[i]
			if l.Role != "experts" {
				continue
			}
			probs, err := o.Counts(l, &s.Counts, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, pr := range probs {
				if o.Rows()[pr.Row].Variant != "humming[jit]" {
					continue
				}
				for _, d := range h.Detail(t, []op.Problem{pr}) {
					fmt.Printf("tokens %5d N %4d K %4d tile %v stages %d ctas %d cfg %d warps %d units %.0f chain %.0f gdep %.0f -> %7.1f us (HBM %.0f MB, L2 %.0f MB, TC/unit %.2f GF)\n",
						n, pr.Desc.Shape.N, pr.Desc.Shape.K, d.Instance.Tile, d.Instance.Stages, d.Instance.Algo, d.Instance.Config, d.Instance.Warps, d.Work.Units, d.Work.UChain, d.Work.UGdep, d.Price.Device*1e6, d.Work.HBM/1e6, d.Work.L2/1e6, d.Work.TCBF16/1e9)
				}
			}
			break
		}
	}
}
