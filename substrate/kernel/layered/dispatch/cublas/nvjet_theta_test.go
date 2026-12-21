package cublas_test

import (
	"math"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// argminScores scores the rule and round 3's argmin against the recorded launches at θ (PREREG3
// amendment 9 rule 4): per M band, grid agreement, split-K agreement and median |log price/measured|.
func argminScores(t *testing.T, th theta.View) (rule, argmin [2]score) {
	t.Helper()
	rows := loadLaunches(t)
	c := layeredtest.Chip(t)
	e := &env{th: th, me: motif.Env{Chip: c, SMs: c.SMCount}}
	var n, ex, sp [2][2]float64
	var le [2][2][]float64
	for _, r := range rows {
		b := 0
		if r.M > 16 {
			b = 1
		}
		e.s = motif.Shape{M: r.M, N: r.N, K: r.K, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: motifs.FlagGraph}
		q := &dispatch.Query{Row: facts.Row{Library: cublas.Library, Variant: cublas.NVJet}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: e.s},
			Ctx: dispatch.Ctx{SMs: int32(c.SMCount)}}
		for i, rule := range []func(*dispatch.Query, dispatch.Env) (dispatch.KernelChoice, error){cublas.Choose, cublas.Round3} {
			ch, err := rule(q, e)
			if err != nil {
				t.Fatal(err)
			}
			ws, err := e.launches(ch.Instance())
			if err != nil {
				t.Fatal(err)
			}
			n[i][b]++
			if int64(ws[0].Grid) == r.CTAs {
				ex[i][b]++
			}
			if (len(ws) > 1) == r.SplitReduce {
				sp[i][b]++
			}
			p, _ := e.Price(ch.Instance())
			le[i][b] = append(le[i][b], math.Abs(math.Log(p.Device*1e6/r.GPUMicrosecs)))
		}
	}
	for b := 0; b < 2; b++ {
		rule[b] = score{ex[0][b] / n[0][b], sp[0][b] / n[0][b], median(le[0][b])}
		argmin[b] = score{ex[1][b] / n[1][b], sp[1][b] / n[1][b], median(le[1][b])}
	}
	return rule, argmin
}

// TestArgminAtOverlayTheta reports amendment 9 rule 4 at the θ of a registry overlay
// (BLIS_THETA_OVERLAY=<dir>, e.g. substrate/registry/experiments/invariance/theta/a9-physical) and
// at the embedded θ, and states whether the argmin may retire the rule (within 2 points on grid and
// split agreement, median error no worse, on both M bands). A report, not a gate: skipped without
// the variable.
func TestArgminAtOverlayTheta(t *testing.T) {
	dir := os.Getenv("BLIS_THETA_OVERLAY")
	if dir == "" {
		t.Skip("BLIS_THETA_OVERLAY not set")
	}
	d, err := load.Open(load.Options{RegistryOverlays: []string{dir}})
	if err != nil {
		t.Fatal(err)
	}
	c := layeredtest.Chip(t)
	ov, err := theta.Resolve(d.LayeredSets(), theta.Target{Chip: c})
	if err != nil {
		t.Fatal(err)
	}
	base, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: c})
	if err != nil {
		t.Fatal(err)
	}
	names := [2]string{"M <= 16", "M 17-64"}
	for _, x := range []struct {
		name string
		th   *theta.Theta
	}{{"embedded", base}, {"overlay", ov}} {
		rule, argmin := argminScores(t, x.th.Read())
		retire := true
		for b := 0; b < 2; b++ {
			t.Logf("%s θ, %s: rule %+v, argmin %+v", x.name, names[b], rule[b], argmin[b])
			if argmin[b].exact < rule[b].exact-0.02 || argmin[b].split < rule[b].split-0.02 || argmin[b].logErr > rule[b].logErr {
				retire = false
			}
		}
		t.Logf("%s θ: argmin may retire the rule: %v", x.name, retire)
	}
}
