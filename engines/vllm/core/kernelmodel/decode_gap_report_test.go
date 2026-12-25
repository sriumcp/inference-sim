package kernelmodel

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	motifmoe "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// openDoc opens a scenario document body (EXPERIMENT: DECODE_GAP diagnostics).
func openDoc(t *testing.T, body string, layered bool) *Model {
	t.Helper()
	if !layered {
		body = strings.ReplaceAll(body, "pricing: {core: layered}\n", "")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// roleSumsAt is roleSums at the launch the plan gives a uniform decode step of b requests.
func roleSumsAt(t *testing.T, m *Model, b, ctx int) (map[string][2]float64, plan.Launch) {
	t.Helper()
	low := m.Lowered()
	p := &low.Plan
	ls, err := layers(p)
	if err != nil {
		t.Fatal(err)
	}
	launch := p.Graphs.Decode
	if p.Graphs.Ceiling > 0 && b > int(p.Graphs.Ceiling) {
		launch = plan.LaunchEager
	}
	o := ls.Ops.(*forward.Lowerer)
	h := r3.NewHarness(t, o.Rows(), ls.Dispatch)
	h.Source = moe.Facts{Next: motifs.FactFree{}}
	h.Ctx.Options = options(p)
	h.Ctx.Launch = launch
	var s op.Shape
	for i := 0; i < b; i++ {
		s.Decodes.Add(ctx+1, nil)
	}
	s.Tokens, s.Requests, s.Padded, s.Launch = b, b, b, launch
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
	return got, launch
}

type dgRow struct {
	Model    string                `json:"model"`
	TP       int                   `json:"tp"`
	Core     string                `json:"core"`
	B        int                   `json:"b"`
	Ctx      int                   `json:"ctx"`
	Launch   string                `json:"launch,omitempty"`
	StepUS   float64               `json:"step_us"`
	Overlap  float64               `json:"overlap_us"`
	NoOver   float64               `json:"nooverlap_us"`
	PerClass map[string]float64    `json:"per_class_us"`
	PerRes   map[string]float64    `json:"per_resource_us"`
	Roles    map[string][2]float64 `json:"roles_us,omitempty"`
}

// TestDecodeGapReport writes, for identical uniform decode batches, both cores' step estimates
// (and the layered core's per-role device/host prices) as JSON lines to $BLIS_DG_REPORT.
// Experiment diagnostics (invariance/attrib/DECODE_GAP.md); prices nothing new.
func TestDecodeGapReport(t *testing.T) {
	out := os.Getenv("BLIS_DG_REPORT")
	if out == "" {
		t.Skip("report: BLIS_DG_REPORT=<file>")
	}
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	enc := json.NewEncoder(f)
	type cfg struct {
		name string
		tp   int
		doc  string
	}
	var cfgs []cfg
	for _, tp := range []int{1, 2, 4, 8} {
		body := strings.ReplaceAll(layeredScenarioDoc, "TP", fmt.Sprint(tp))
		body = strings.ReplaceAll(body, "enable_prefix_caching: false", "enable_prefix_caching: false, moe_backend: marlin, block_size: 16, attention_backend: FLASH_ATTN")
		cfgs = append(cfgs, cfg{"gpt-oss-120b", tp, body})
		// The vLLM CI cell's engine: no VLLM_MXFP4_USE_MARLIN, so the pin's gpt-oss priority list
		// selects OAI Triton on SM90 (oracle/mxfp4.py:460-498@3b3ffc97); block 64 (cache.py:185).
		ci := strings.ReplaceAll(layeredScenarioDoc, "TP", fmt.Sprint(tp))
		ci = strings.ReplaceAll(ci, "enable_prefix_caching: false", "enable_prefix_caching: false, block_size: 64, attention_backend: FLASH_ATTN")
		cfgs = append(cfgs, cfg{"gpt-oss-120b-oai", tp, ci})
	}
	cfgs = append(cfgs, cfg{"minimax-m2.5-fullgraph", 4, minimaxScenarioDoc})
	// The InferenceX MiniMax-M2.5 TP4 cells' engine: FlashInfer attention, PIECEWISE graphs, fp8 KV,
	// block 16, greedy sampling (score like_for_like entries).
	cell := strings.ReplaceAll(minimaxScenarioDoc, "enable_prefix_caching: false, max_model_len: 131072, moe_backend: triton, block_size: 64,\n      override_generation_config: {temperature: 0.7, top_k: 40, top_p: 0.95}}",
		"enable_prefix_caching: false, max_model_len: 131072, moe_backend: triton, block_size: 16, attention_backend: FLASHINFER, compilation_config: {cudagraph_mode: PIECEWISE}, kv_cache_dtype: fp8}")
	if cell == minimaxScenarioDoc {
		t.Fatal("minimax cell doc unchanged")
	}
	cfgs = append(cfgs, cfg{"minimax-m2.5", 4, cell})
	for _, c := range cfgs {
		for _, layered := range []bool{true, false} {
			m := openDoc(t, c.doc, layered)
			core := map[bool]string{true: "layered", false: "standard"}[layered]
			for _, b := range []int{1, 2, 4, 8, 16, 32, 64, 128, 256} {
				for _, ctx := range []int{1383, 1536, 7834, 8704} {
					e := m.Kernel().StepTime(kernel.Batch{Reqs: uniformDecodes(b, ctx)})
					r := dgRow{Model: c.name, TP: c.tp, Core: core, B: b, Ctx: ctx,
						StepUS:  float64(m.StepTimeOfShapes(uniformDecodes(b, ctx))),
						Overlap: e.Overlap.Seconds() * 1e6, NoOver: e.NoOverlap.Seconds() * 1e6,
						PerClass: map[string]float64{}, PerRes: map[string]float64{}}
					for k, v := range e.PerClass {
						r.PerClass[string(k)] = v.Seconds() * 1e6
					}
					for k, v := range e.PerResource {
						r.PerRes[string(k)] = v.Seconds() * 1e6
					}
					if layered {
						roles, l := roleSumsAt(t, m, b, ctx)
						r.Launch = fmt.Sprint(l)
						r.Roles = map[string][2]float64{}
						for k, v := range roles {
							r.Roles[k] = [2]float64{v[0] * 1e6, v[1] * 1e6}
						}
					}
					if err := enc.Encode(r); err != nil {
						t.Fatal(err)
					}
				}
			}
		}
	}
}

// TestRoleReportOfScenario writes, for the scenario file $BLIS_ROLE_SCENARIO (a cell's document from
// `blis score --work-dir`), the layered core's per-role device prices of uniform decode steps at the
// batches and context of $BLIS_ROLE_BATCHES ("b1,b2,...:ctx"), with moe.MarlinStripes off and on, as
// JSON lines to $BLIS_ROLE_REPORT. Experiment diagnostics (DECODE_GAP §11); prices nothing new.
func TestRoleReportOfScenario(t *testing.T) {
	out, scen := os.Getenv("BLIS_ROLE_REPORT"), os.Getenv("BLIS_ROLE_SCENARIO")
	if out == "" || scen == "" {
		t.Skip("report: BLIS_ROLE_REPORT=<file> BLIS_ROLE_SCENARIO=<scenario.yaml> BLIS_ROLE_BATCHES=1,4:1500")
	}
	body, err := os.ReadFile(scen)
	if err != nil {
		t.Fatal(err)
	}
	spec := strings.Split(os.Getenv("BLIS_ROLE_BATCHES"), ":")
	var ctx int
	if len(spec) != 2 {
		t.Fatal("BLIS_ROLE_BATCHES: b1,b2,...:ctx")
	}
	if _, err := fmt.Sscan(spec[1], &ctx); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(out)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	enc := json.NewEncoder(f)
	defer func() { motifmoe.MarlinStripes = true }()
	for _, on := range []bool{false, true} {
		motifmoe.MarlinStripes = on
		m := openDoc(t, string(body), true)
		for _, bs := range strings.Split(spec[0], ",") {
			var b int
			if _, err := fmt.Sscan(bs, &b); err != nil {
				t.Fatal(err)
			}
			roles, l := roleSumsAt(t, m, b, ctx)
			r := map[string]any{"stripes": on, "b": b, "ctx": ctx, "launch": fmt.Sprint(l),
				"step_us": float64(m.StepTimeOfShapes(uniformDecodes(b, ctx)))}
			ro := map[string]float64{}
			for k, v := range roles {
				ro[k] = v[0] * 1e6
			}
			r["roles_us"] = ro
			if err := enc.Encode(r); err != nil {
				t.Fatal(err)
			}
		}
	}
}
