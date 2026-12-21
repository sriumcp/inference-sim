package cublas_test

import (
	"math"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/cublas"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// TestArgminOverNvjetSpaceAtOverlayTheta reports DECODE_GAP §18's Layer 4 question at the θ of a
// registry overlay (BLIS_THETA_OVERLAY=<dir>): over the recorded launches at M <= 64, the argmin at
// θ over the whole nvjet space (cublas.NvjetSpace: the candidate set's tiles for M's token tile,
// clustered, every split the SMs hold), with the serial path and bytes in flight off and on
// (motif.SerialPath). Each line gives grid = recorded CTAs, split-K agreement and median
// |log price/measured| per M band. A report, not a gate: skipped without the variable.
func TestArgminOverNvjetSpaceAtOverlayTheta(t *testing.T) {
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
	rows := loadLaunches(t)
	sp := motif.SerialPath
	t.Cleanup(func() { motif.SerialPath = sp })
	for _, on := range []bool{false, true} {
		motif.SerialPath = on
		e := &env{th: ov.Read(), me: motif.Env{Chip: c, SMs: c.SMCount}}
		var n, ex, split [2]float64
		var le [2][]float64
		for _, r := range rows {
			b := 0
			if r.M > 16 {
				b = 1
			}
			e.s = motif.Shape{M: r.M, N: r.N, K: r.K, In: plan.DtypeBF16, Out: plan.DtypeBF16, Flags: motifs.FlagGraph}
			var best facts.Instance
			bp := math.Inf(1)
			for _, in := range cublas.NvjetSpace(r.M, r.N, r.K, int64(c.SMCount), nil) {
				p, err := e.Price(in)
				if err != nil {
					t.Fatal(err)
				}
				if p.Device+p.Host < bp {
					bp, best = p.Device+p.Host, in
				}
			}
			ws, err := e.launches(best)
			if err != nil {
				t.Fatal(err)
			}
			p, _ := e.Price(best)
			n[b]++
			if int64(ws[0].Grid) == r.CTAs {
				ex[b]++
			}
			if (len(ws) > 1) == r.SplitReduce {
				split[b]++
			}
			le[b] = append(le[b], math.Abs(math.Log(p.Device*1e6/r.GPUMicrosecs)))
		}
		for b, name := range []string{"M <= 16", "M 17-64"} {
			t.Logf("serial path %v, %s: nvjet-space argmin grid %.3f split %.3f median |log err| %.3f", on, name, ex[b]/n[b], split[b]/n[b], median(le[b]))
		}
	}
}
