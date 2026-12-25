package fa3_test

import (
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fa3"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// KRow is one measured decode attention row: requests, keys, heads, head dim, window, seconds.
type kRow struct {
	b, sk, hq, hkv, d, w int
	t                    float64
}

// cacheDtype is the measured rows' cache type: bf16, or fp8 with BLIS_FA3_CACHE=fp8.
func cacheDtype() plan.Dtype {
	if os.Getenv("BLIS_FA3_CACHE") == "fp8" {
		return plan.DtypeFP8
	}
	return plan.DtypeBF16
}

// priceFA3Decode is the layered core's device price at θ of one FA3 decode call, as the forward's
// attention role lowers it (Layer 5), the FA3 rule chooses it (Layer 4) and the motif builds it
// (Layer 3): main kernel, combine and bookkeeping launches. The measured rows also time the KV
// write and the collector's launch floor, which this omits, so short-context rows read low.
func priceFA3Decode(t testing.TB, r kRow, th *theta.Theta, env *motif.Env) (float64, facts.Instance) {
	l := plan.LoweredLayer{Role: plan.RoleAttention, KernelImpl: row, Shape: plan.PrimitiveShape{
		Heads: r.hq, KVHeads: r.hkv, HeadDim: r.d, Window: r.w, Dtype: cacheDtype()}}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, Graphs: plan.GraphPolicy{Ceiling: 1024}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	var s op.Shape
	s.Decodes = kernel.DecodeTotals{Count: r.b, Context: int64(r.b * r.sk), Longest: r.sk}
	s.Tokens, s.Requests, s.Padded, s.Launch = r.b, r.b, r.b, plan.LaunchGraph
	probs, err := o.Context(&o.Plan.Forward[0], &s, nil)
	if err != nil {
		t.Fatal(err)
	}
	qr := dispatch.Query{Row: o.Rows()[probs[0].Row], Desc: probs[0].Desc, Ctx: dispatch.Ctx{SMs: int32(env.SMs), Launch: s.Launch, Options: fa3.OptionAOT}}
	ch, err := fa3.Set().ByRow[fa3RowKey()](&qr, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws, err := motifs.Coster{}.CostAll(ch.Instance(), probs[0].Desc.Shape, probs[0].Load, facts.KernelFacts{}, env, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := th.Read()
	var sum float64
	for _, w := range ws {
		if w == (motif.Work{}) {
			continue
		}
		sum += waves.Pricer{}.Price(w, env, &v).Device
	}
	return sum, ch.Instance()
}

// TestFA3DecodeRowsDiagnostic prints the layered core's bias (median log(price/measured)) on
// measured FA3 decode rows (BLIS_FA3_ROWS: CSV ver,b,step,hq,hkv,d,window,ms), by shape class.
// A development diagnostic: skipped without the file.
func TestFA3DecodeRowsDiagnostic(t *testing.T) {
	path := os.Getenv("BLIS_FA3_ROWS")
	if path == "" {
		t.Skip("BLIS_FA3_ROWS not set")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := csv.NewReader(f).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	chip := layeredtest.Chip(t)
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: chip})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: chip, SMs: chip.SMCount}
	groups := map[string][]float64{}
	var all []float64
	add := func(k string, e float64) { groups[k] = append(groups[k], e) }
	for _, rc := range recs {
		n := make([]float64, 8)
		for i := 1; i < 8; i++ {
			n[i], _ = strconv.ParseFloat(rc[i], 64)
		}
		r := kRow{b: int(n[1]), sk: int(n[2]) + 1, hq: int(n[3]), hkv: int(n[4]), d: int(n[5]), w: int(n[6]), t: n[7] * 1e-3}
		if r.w >= r.sk {
			r.w = 0
		}
		p, inst := priceFA3Decode(t, r, th, env)
		e := math.Log(p / r.t)
		all = append(all, e)
		bb := "b<=8"
		switch {
		case r.b >= 128:
			bb = "b>=128"
		case r.b >= 16:
			bb = "b16-64"
		}
		kb := "k<=1k"
		switch {
		case r.sk > 16384:
			kb = "k>16k"
		case r.sk > 1024:
			kb = "k1k-16k"
		}
		add("all "+rc[0], e)
		add(fmt.Sprintf("%s %s", bb, kb), e)
		add(fmt.Sprintf("d%d", r.d), e)
		add(fmt.Sprintf("g%d", r.hq/r.hkv), e)
		add(fmt.Sprintf("splits %d", min(inst.Split, 9)), e)
		add(fmt.Sprintf("win %v", r.w > 0), e)
		if r.b*r.sk >= 128*4096 {
			add(fmt.Sprintf("long d%d win %v", r.d, r.w > 0), e)
			add(fmt.Sprintf("long g%02d", r.hq/r.hkv), e)
			add(fmt.Sprintf("long splits %d", min(inst.Split, 9)), e)
		}
		if r.w > 0 && r.b*r.sk >= 128*4096 && r.hq == 32 && (r.hkv == 8 || r.hkv == 4) && os.Getenv("BLIS_FA3_DUMP") != "" {
			t.Logf("dump b %d sk %d hq %d hkv %d d %d w %d: measured %.1f us priced %.1f us inst %+v", r.b, r.sk, r.hq, r.hkv, r.d, r.w, r.t*1e6, p*1e6, inst)
		}
		if r.w == 0 && r.b*r.sk >= 128*4096 {
			add(fmt.Sprintf("nowin s%d b%04d", min(inst.Split, 9), r.b), e)
			add(fmt.Sprintf("nowin s%d delta us", min(inst.Split, 9)), (r.t-p)*1e6)
		}
		if r.b*r.sk <= 64*64 {
			add("tiny (b*k<=4096): measured us", r.t*1e6)
			add("tiny (b*k<=4096): priced us", p*1e6)
		}
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("all: n %d median %+.3f", len(all), median(all))
	for _, k := range keys {
		t.Logf("%-20s n %6d median %+.3f", k, len(groups[k]), median(groups[k]))
	}
}

func median(x []float64) float64 {
	y := append([]float64(nil), x...)
	sort.Float64s(y)
	if len(y) == 0 {
		return math.NaN()
	}
	return y[len(y)/2]
}
