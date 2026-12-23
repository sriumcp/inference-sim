package cmd

// The PREREG3 amendment M harness (SGLang side): Kimi-K2.5's SGLang experts entry reshaped to each
// AISimulate row of attrib/marlin_rows.py and priced alone by the layered core, its launches' device
// time summed, at each eps_mma2 of a list. Off unless BLIS_MARLIN_ROWS names the rows file; it writes
// BLIS_MARLIN_OUT. A harness the refit (attrib/marlin_refit.py) calls; it gates nothing.
// The lockstep form is the default; the old form prices in a build with -ldflags
// "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe.marlinLockstepBuild=0".

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	sgldispatch "github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/ncclsel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

type sglMarlinRow struct {
	ID, Harness          string
	H, I, E, Topk, TP, T int
	Dist                 string // "" or "balanced": AISimulate's balanced_logits; else the row's own routing
}

type sglDeviceSum struct{ s *float64 }

func (d sglDeviceSum) Price(w motif.Work, env *motif.Env, v *theta.View) motif.Priced {
	p := waves.Pricer{}.Price(w, env, v)
	*d.s += p.Device
	return p
}

func sglWithTerm(sets []*coefficient.Set, name string, v float64) []*coefficient.Set {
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

// sglMarlinRowPrice is the device seconds of in's first experts entry reshaped to r, at θ sets.
func sglMarlinRowPrice(in latencykernel.Inputs, r sglMarlinRow, sets []*coefficient.Set) (dev float64, err error) {
	defer func() {
		if x := recover(); x != nil {
			err = fmt.Errorf("%v", x)
		}
	}()
	moe.BalancedRouting = r.Dist == "" || r.Dist == "balanced" // exact balanced counts; other rows keep uniform routing
	defer func() { moe.BalancedRouting = false }()
	p := in.Lowered.Plan
	var l plan.LoweredLayer
	for i := range p.Forward {
		if p.Forward[i].Role == plan.RoleExperts {
			l = p.Forward[i]
			break
		}
	}
	l.Layer, l.Stream = 0, 0
	l.Shape.M, l.Shape.N, l.Shape.K, l.Shape.Experts = r.Topk, r.I/r.TP, r.H, r.E
	if r.Harness == "sglang-mxfp4" {
		l.Shape.Format = experts.MXFP4 // the MXFP4 Marlin entry; op/forward/experts pads it (mxfp4.py:433-437)
	}
	p.Forward = []plan.LoweredLayer{l}
	ops, err := forward.New(&p)
	if err != nil {
		return 0, err
	}
	ops.Aliases, ops.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
	var sum float64
	choose := rules.Chooser{sgldispatch.Set(ncclsel.RuleIn(sglangNCCLEnv)), ncclsel.SetIn(sglangNCCLEnv), cublas.Set(), rules.Streaming}
	ls := layered.Layers{Facts: motifs.FactFree{}, Costs: motifs.Coster{}, Prices: sglDeviceSum{&sum}, Dispatch: choose, Ops: ops}
	core, err := layered.New(layered.Inputs{Plan: &p, Chip: in.Chip, Fabric: in.Fabric, Theta: sets, Layers: ls})
	if err != nil {
		return 0, err
	}
	sum = 0
	core.StepTime(kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: r.T, PromptLen: r.T}}})
	return sum, nil
}

func TestSGLangMarlinRowsHarness(t *testing.T) {
	path := os.Getenv("BLIS_MARLIN_ROWS")
	if path == "" {
		t.Skip("BLIS_MARLIN_ROWS unset")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rows []sglMarlinRow
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	var eps []float64
	for _, s := range strings.Split(os.Getenv("BLIS_MARLIN_EPS"), ",") {
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			eps = append(eps, v)
		}
	}
	in, _ := sglangPoolOf(t, sglLayeredKimi, "layered")
	out := map[string][]float64{}
	errs := map[string]string{}
	for _, r := range rows {
		if r.Harness != "sglang-int4" && r.Harness != "sglang-mxfp4" {
			continue
		}
		for _, e := range eps {
			sets := in.Layered
			if e > 0 {
				sets = sglWithTerm(sets, "eps_mma2", e)
			}
			v, err := sglMarlinRowPrice(in, r, sets)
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
