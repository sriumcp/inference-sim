package kernelmodel

// The PREREG3 amendment M harness (vLLM side): one MoE experts entry of a vLLM pool, reshaped to each
// AISimulate row of attrib/marlin_rows.py and priced alone by the layered core, its launches' device time
// summed, at each eps_mma2 of a list. Off unless BLIS_MARLIN_ROWS names the rows file; it writes
// BLIS_MARLIN_OUT. A harness the refit (attrib/marlin_refit.py) calls; it gates nothing.
// The lockstep form is the default; the old form prices in a build with -ldflags
// "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe.marlinLockstepBuild=0".

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mmoe "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// MarlinRow is one exported AISimulate row.
type marlinRow struct {
	ID, Harness          string
	H, I, E, Topk, TP, T int
	Dist                 string  // "" or "balanced": AISimulate's balanced_logits; else the row's own routing
	MS                   float64 `json:"ms"`
}

// deviceSum is a Pricer that adds every priced launch's device seconds.
type deviceSum struct{ s *float64 }

func (d deviceSum) Price(w motif.Work, env *motif.Env, v *theta.View) motif.Priced {
	p := waves.Pricer{}.Price(w, env, v)
	*d.s += p.Device
	return p
}

// withTerm is sets with term name's value replaced (a copy; the sets are not changed).
func withTerm(sets []*coefficient.Set, name string, v float64) []*coefficient.Set {
	out := make([]*coefficient.Set, len(sets))
	for i, s := range sets {
		c := *s
		c.Coefficients = append([]coefficient.Entry(nil), s.Coefficients...)
		for j := range c.Coefficients {
			if c.Coefficients[j].Name == name {
				c.Coefficients[j].Value = v
			}
		}
		out[i] = &c
	}
	return out
}

const marlinRowsKimi = `kind: Scenario
name: f
model: kimi-k2.5
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 8, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 512, enable_prefix_caching: false, block_size: 64, max_model_len: 131072}
`

const marlinRowsGptOss = `kind: Scenario
name: f
model: gpt-oss-120b
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: f
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 2, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 1024, enable_prefix_caching: false, max_model_len: 131072, moe_backend: marlin}
`

// marlinRowModel opens doc and returns its model.
func marlinRowModel(t *testing.T, doc string) *Model {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	r := repos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// marlinRowPrice is the device seconds of m's first experts entry reshaped to row r, at θ sets.
func marlinRowPrice(m *Model, r marlinRow, sets []*coefficient.Set) (float64, error) {
	p := m.lowered.Plan
	var ex *plan.LoweredLayer
	for i := range p.Forward {
		if p.Forward[i].Role == plan.RoleExperts {
			l := p.Forward[i]
			ex = &l
			break
		}
	}
	mmoe.BalancedRouting = r.Dist == "" || r.Dist == "balanced" // exact balanced counts; other rows keep uniform routing
	defer func() { mmoe.BalancedRouting = false }()
	l := *ex
	l.Layer = 0
	l.Shape.M, l.Shape.N, l.Shape.K, l.Shape.Experts = r.Topk, r.I/r.TP, r.H, r.E
	if l.KernelImpl.Library == "flashinfer" { // a timing outside a server runs FlashInfer's default configuration
		l.Shape.Heads = l.Shape.Heads&^(shapeflag.TunedAbove|shapeflag.TunedBelow|shapeflag.DefaultPast) | shapeflag.Untuned
	}
	p.Forward = []plan.LoweredLayer{l}
	ls, err := layers(&p)
	if err != nil {
		return 0, err
	}
	var sum float64
	ls.Prices = deviceSum{&sum}
	core, err := layered.New(layered.Inputs{Plan: &p, Chip: m.layered.chip, Fabric: m.layered.fabric, Theta: sets, Options: options(&p), Layers: ls})
	if err != nil {
		return 0, err
	}
	sum = 0
	core.StepTime(kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: r.T, PromptLen: r.T}}})
	return sum, nil
}

func TestMarlinRowsHarness(t *testing.T) {
	in := os.Getenv("BLIS_MARLIN_ROWS")
	if in == "" {
		t.Skip("BLIS_MARLIN_ROWS unset")
	}
	b, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	var rows []marlinRow
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	var eps []float64
	for _, s := range strings.Split(os.Getenv("BLIS_MARLIN_EPS"), ",") {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			eps = append(eps, v)
		}
	}
	moe.HummingAsMarlin = true // the vLLM int4 rows ran MarlinExperts; Kimi's row runs Humming at the pin
	defer func() { moe.HummingAsMarlin = false }()
	models := map[string]*Model{"vllm-int4": marlinRowModel(t, marlinRowsKimi), "vllm-mxfp4": marlinRowModel(t, marlinRowsGptOss)}
	out := map[string][]float64{}
	errs := map[string]string{}
	for _, r := range rows {
		m, ok := models[r.Harness]
		if !ok {
			continue
		}
		for _, e := range eps {
			sets := m.layered.theta
			if e > 0 {
				sets = withTerm(sets, "eps_mma2", e)
			}
			v, err := marlinRowPrice(m, r, sets)
			if err != nil {
				errs[r.ID] = err.Error()
				break
			}
			out[r.ID] = append(out[r.ID], v)
		}
	}
	enc, _ := json.Marshal(map[string]any{"pred": out, "err": errs})
	if err := os.WriteFile(os.Getenv("BLIS_MARLIN_OUT"), enc, 0o644); err != nil {
		t.Fatal(err)
	}
}

// GIVEN the vLLM Marlin int4 rows of Kimi-K2's shape (7168/2048/384/8) at T >= 1024, TP 1 and TP 8
// (BLIS_MARLIN_ROWS; local AISimulate data, so off without it)
// WHEN they are priced at the θ of record with the lockstep form off and on (amendment M)
// THEN the signed median log error at TP1 minus at TP8 shrinks: the per-slice restart that the form
// prices is the cost that does not shrink with the expert shard (differential against measured rows).
func TestMarlinLockstepFlattensTheTPTrend(t *testing.T) {
	in := os.Getenv("BLIS_MARLIN_ROWS")
	if in == "" {
		t.Skip("BLIS_MARLIN_ROWS unset")
	}
	b, err := os.ReadFile(in)
	if err != nil {
		t.Fatal(err)
	}
	var rows []marlinRow
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	defer func(h, l bool) { moe.HummingAsMarlin, mmoe.MarlinLockstep = h, l }(moe.HummingAsMarlin, mmoe.MarlinLockstep)
	moe.HummingAsMarlin = true
	m := marlinRowModel(t, marlinRowsKimi)
	gap := func(on bool) float64 {
		mmoe.MarlinLockstep = on
		errs := map[int][]float64{}
		for _, r := range rows {
			if r.Harness != "vllm-int4" || r.H != 7168 || r.I != 2048 || r.E != 384 || r.T < 1024 || (r.TP != 1 && r.TP != 8) {
				continue
			}
			v, err := marlinRowPrice(m, r, m.layered.theta)
			if err != nil {
				t.Fatal(err)
			}
			errs[r.TP] = append(errs[r.TP], math.Log(v*1e3/r.MS))
		}
		med := func(a []float64) float64 { sort.Float64s(a); return a[len(a)/2] }
		if len(errs[1]) == 0 || len(errs[8]) == 0 {
			t.Fatal("no TP1 or TP8 rows")
		}
		return med(errs[1]) - med(errs[8])
	}
	off, on := gap(false), gap(true)
	if math.Abs(on) >= math.Abs(off) {
		t.Errorf("TP1 - TP8 signed median log error: off %.3f, on %.3f: the trend did not flatten", off, on)
	}
	t.Logf("TP1 - TP8 signed median log error: off %.3f, on %.3f", off, on)
}

// GIVEN the Marlin experts of one 8,192-token prefill on H200, on one GPU and split over eight
// WHEN they are priced
// THEN eight GPUs do not take an eighth of the time: every GPU writes the whole model width of each token's result, and no
// tensor work hides that write. (The public timings of the same kernel shrink by 5.9 to 6.2.)
func TestMarlinExpertsShrinkLessThanTheirWeights(t *testing.T) {
	m := marlinRowModel(t, marlinRowsGptOss)
	price := func(tp int) float64 {
		s, err := marlinRowPrice(m, marlinRow{H: 3584, I: 3072, E: 896, Topk: 16, TP: tp, T: 8192}, m.layered.theta)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if got := price(1) / price(8); got < 5.5 || got > 7 {
		t.Errorf("one GPU takes %.2f times the time of eight, want well under 8", got)
	}
}
