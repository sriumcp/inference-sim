package moe

import (
	"fmt"
	"os"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// chordRow is one H200 row of novitalabs/chord docs/performance.md (raw file sha256
// 67c05acaa5733a70cb339f1bf162d78c33b37c8aff2c8db42458e43b03894b40,
// https://github.com/novitalabs/chord/blob/main/docs/performance.md): Humming's indexed GEMM at
// Kimi-K2.5's shapes (384 experts, top-8, hidden 7168, moe_intermediate 2048), timed with
// triton.testing.do_bench (launch included). Down is launched with the routed rows and top_k 1.
type chordRow struct {
	table          string
	down           bool
	m, batch, e    int64 // tokens launched, top_k, experts on the GPU
	n, k           int64
	measuredMicros float64
}

// chordRows are the 28 H200 rows: TP8 (512x7168, 7168x256 over 384 experts, tokens·8 routed rows),
// EP8 prefill (4096x7168, 7168x2048 over 48 experts, routed rows = tokens) and EP8 decode
// (tokens·8 routed rows over 48 experts).
func chordRows() []chordRow {
	var rs []chordRow
	tp := map[int64][2]float64{1024: {307.0, 208.1}, 2048: {373.1, 311.1}, 4096: {603.3, 519.5}, 8192: {1070.8, 956.0}, 16384: {2064.1, 1841.8}}
	ep := map[int64][2]float64{1024: {299.9, 154.5}, 2048: {364.7, 193.9}, 4096: {563.1, 296.6}, 8192: {1032.3, 525.3}, 16384: {1939.1, 1003.0}}
	dec := map[int64][2]float64{20: {215.6, 116.2}, 30: {246.8, 132.1}, 40: {253.8, 134.4}, 50: {256.0, 135.1}}
	for _, t := range []int64{1024, 2048, 4096, 8192, 16384} {
		rs = append(rs, chordRow{"TP8", false, t, 8, 384, 512, 7168, tp[t][0]}, chordRow{"TP8", true, t * 8, 1, 384, 7168, 256, tp[t][1]})
	}
	for _, t := range []int64{1024, 2048, 4096, 8192, 16384} {
		rs = append(rs, chordRow{"EP8", false, t, 1, 48, 4096, 7168, ep[t][0]}, chordRow{"EP8", true, t, 1, 48, 7168, 2048, ep[t][1]})
	}
	for _, t := range []int64{20, 30, 40, 50} {
		rs = append(rs, chordRow{"EP8dec", false, t, 8, 48, 4096, 7168, dec[t][0]}, chordRow{"EP8dec", true, t * 8, 1, 48, 7168, 2048, dec[t][1]})
	}
	return rs
}

// chordPrice is the layered price of one Chord row: Humming's selection, its motif, θ (eager launch).
func chordPrice(t testing.TB, r chordRow) (facts.Instance, motif.Work, float64) {
	t.Helper()
	c := layeredtest.Chip(t)
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: c})
	if err != nil {
		t.Fatal(err)
	}
	in, err := HummingSelect(r.m*r.batch, r.n, r.k, r.e, int64(c.SMCount))
	if err != nil {
		t.Fatal(err)
	}
	s := motif.Shape{M: r.m, N: r.n, K: r.k, Batch: r.batch, Groups: r.e, In: plan.DtypeINT4, Out: plan.DtypeBF16, Flags: mm.FlagScaleG32}
	if r.down {
		s.Flags |= mm.FlagDown
	}
	env := motif.Env{Chip: c, SMs: c.SMCount}
	ws, err := mm.Humming(in, s, motif.Load{}, facts.KernelFacts{}, &env, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := th.Read()
	return in, ws[0], waves.Pricer{}.Price(ws[0], &env, &v).Device * 1e6
}

// TestChordRowsReport prints measured / layered for every row (CHORD_REPORT=1).
func TestChordRowsReport(t *testing.T) {
	if os.Getenv("CHORD_REPORT") == "" {
		t.Skip("report: CHORD_REPORT=1")
	}
	for _, r := range chordRows() {
		in, w, us := chordPrice(t, r)
		c := layeredtest.Chip(t)
		S := float64(c.SMCount)
		tc := w.TCBF16 / (theta.FromTera(c.BF16Peak) * 0.906) * S * 1e6
		cc := w.CC / (theta.FromTera(c.FP32Peak) * 0.789) * S * 1e6
		ch := (w.UChain*0.1314 + w.UGdep*0.1965)
		hbm := w.HBM / (theta.FromTera(c.MemoryBandwidthTBs) * 0.897) * 1e6
		fmt.Printf("%-6s %-4v m %6d N %4d K %4d tile %-12v st %d ctas %d cfg %d w %2d sk %d u %4.0f occ %.0f | tc %6.1f cc %6.1f ch %6.1f hbm %6.1f l2 %6.1f | meas %7.1f lay %7.1f r %.2f\n",
			r.table, r.down, r.m*r.batch, r.n, r.k, fmt.Sprint(in.Tile), in.Stages, in.Algo, in.Config, in.Warps, in.Split, w.Units, w.Occ, tc, cc, ch, hbm, w.L2/10.266e12*1e6, r.measuredMicros, us, us/r.measuredMicros)
	}
}

// TestDSV4HummingReport prints Humming's W4A8 selection and price for DeepSeek-V4's TP8 expert GEMMs
// (CHORD_REPORT=1).
func TestDSV4HummingReport(t *testing.T) {
	if os.Getenv("CHORD_REPORT") == "" {
		t.Skip("report: CHORD_REPORT=1")
	}
	c := layeredtest.Chip(t)
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: c})
	if err != nil {
		t.Fatal(err)
	}
	env := motif.Env{Chip: c, SMs: c.SMCount}
	for _, m := range []int64{1, 8, 32, 64, 128, 256, 1024, 8192} {
		for _, g := range [][2]int64{{768, 7168}, {7168, 384}} {
			for _, l := range []hmLayer{hmW4A8, hmMXFP4} {
				in, err := HummingSelectLayer(l, m*6, g[0], g[1], 384, int64(c.SMCount))
				if err != nil {
					t.Fatal(err)
				}
				s := motif.Shape{M: m, N: g[0], K: g[1], Batch: 6, Groups: 384, In: plan.DtypeMXFP4, Out: plan.DtypeBF16}
				if l.a8 {
					s.Flags |= mm.FlagActFP8
				}
				if g[0] == 7168 {
					s.Flags |= mm.FlagDown
				}
				ws, err := mm.Humming(in, s, motif.Load{}, facts.KernelFacts{}, &env, nil)
				if err != nil {
					t.Fatal(err)
				}
				v := th.Read()
				fmt.Printf("m %5d a8 %-5v N %4d K %4d tile %-13v st %d ctas %d cfg %d w %2d sk %d -> %7.1f us\n", m, l.a8, g[0], g[1],
					fmt.Sprint(in.Tile), in.Stages, in.Algo, in.Config, in.Warps, in.Split, waves.Pricer{}.Price(ws[0], &env, &v).Device*1e6)
			}
		}
	}
}

// GIVEN the 28 public H200 rows of Humming's indexed GEMM at Kimi-K2.5's shapes (chordRows)
// WHEN each is priced through Humming's selection, its motif and the θ of record
// THEN every row's layered/measured ratio lies in [0.6, 1.15], and every down row Humming runs
// without warp specialization (TP8's K 256 and EP8 decode's) lies in [0.8, 1.15]: the drained
// pipeline of each tile (Layer 3's serial traffic) is priced. The small-M warp-specialized rows
// (EP8 at 1024-2048 tokens, gate_up at decode and TP8 1024-2048) remain under-priced, the floor.
func TestHummingPricesTheChordRows(t *testing.T) {
	for _, r := range chordRows() {
		in, _, us := chordPrice(t, r)
		ratio := us / r.measuredMicros
		lo := 0.6
		if r.down && in.Config&mm.HummingWarpSpec == 0 {
			lo = 0.8
		}
		if ratio < lo || ratio > 1.15 {
			t.Errorf("%s down=%v rows %d: layered %.1f µs, measured %.1f, ratio %.2f outside [%.2f, 1.15]",
				r.table, r.down, r.m*r.batch, us, r.measuredMicros, ratio, lo)
		}
	}
}
