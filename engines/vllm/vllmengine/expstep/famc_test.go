// Original to blis-vllm. EXPERIMENTAL: parity of the msa (MiniMax-M3 sparse attention), fa4 (Gemma 4 FA4 sm90)
// and gdn (Qwen3.5 gated-delta-net core) families on their synthetic fixture (testdata/fam_*, written by
// substrate/registry/experiments/invariance/step/stepir_fixture_fam.py: theta = the breadth pass's prior medians,
// made-up tables and head geometry; no third-party data), and their benchmark.

package expstep

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

func loadFam(t testing.TB) *Model {
	t.Helper()
	m, err := Load("testdata/fam_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Every fixture step prices as the Python lowerings and the IR composition do, to 1e-12 relative, in every
// mode, with decode-only, prefill-only and mixed batches: MSA decode/prefill (bf16 and fp8 KV, split-K reduce
// launches), FA4 (native fp8, fp8-KV dequant at d 512 and d 128, windows, splits) and the GDN core (decode,
// spec decode rows, Triton conv mixed batches, prefill conv, the FlashInfer fused and CP pipelines, prefix
// checkpoints).
func TestParityFamilies(t *testing.T) {
	m := loadFam(t)
	refs := readRefs(t, "testdata/fam_ref.jsonl.gz")
	if len(refs) < 600 {
		t.Fatalf("%d fixture steps", len(refs))
	}
	fams := map[string]bool{}
	for _, o := range m.ops {
		switch o.(type) {
		case *msaOp:
			fams["msa"] = true
		case *fa4Op:
			fams["fa4"] = true
		case *gdnOp:
			fams["gdn"] = true
		}
	}
	if len(fams) != 3 {
		t.Fatalf("fixture families %v", fams)
	}
	modes := map[int]int{}
	worst := 0.0
	for _, r := range refs {
		reqs := reqsOf(r.B)
		modes[m.geometry(reqs).mode]++
		got := m.price(reqs)
		d := math.Abs(got/r.T - 1)
		worst = math.Max(worst, d)
		if d > 1e-12 {
			t.Errorf("batch %v (%d rows): go %.17g python %.17g (rel %.2e)", r.B[:min(4, len(r.B))], len(r.B), got, r.T, d)
		}
	}
	for mode := modeFull; mode <= modeEager; mode++ {
		if modes[mode] == 0 {
			t.Errorf("no fixture step in mode %d", mode)
		}
	}
	t.Logf("%d steps, max rel diff %.2e, modes %v", len(refs), worst, modes)
}

// The GDN core's branches: the FlashInfer CP pipeline at >= 8192 prefill tokens on few sequences (four
// launches), the fused chunk kernel below, the prefix checkpoint copy, and decode-only rows.
func TestGDNBranches(t *testing.T) {
	if got := cpChunkLen(8200, 8, 8200, 1); got < 64 || math.Mod(got, 64) != 0 {
		t.Fatalf("cp chunk %v", got)
	}
	m := loadFam(t)
	var g *gdnOp
	for _, o := range m.ops {
		if x, ok := o.(*gdnOp); ok && x.hv == 8 {
			g = x
		}
	}
	if g == nil {
		t.Fatal("no Hv 8 gdn op in the fixture")
	}
	if n := len(g.launches(0, 0, 1, 8200, 8200, 0)); n != 1+2+4+1+1 {
		t.Fatalf("CP prefill: %d launches", n)
	}
	if n := len(g.launches(0, 0, 1, 4000, 4000, 0)); n != 1+2+1+1+1 {
		t.Fatalf("fused prefill: %d launches", n)
	}
	if n := len(g.launches(5, 1, 0, 0, 0, 1)); n != 2 {
		t.Fatalf("decode: %d launches", n)
	}
}

// BenchmarkFamilies prices steps of the fixture deployment (every msa, fa4 and gdn template, plus the tables):
// a 128-request decode step whose contexts move every step, and the same with one prefill chunk.
func BenchmarkFamilies(b *testing.B) {
	for _, tc := range []struct {
		name string
		reqs []engine.Scheduled
	}{
		{"decode128", benchBatch(128, 3000)},
		{"mixed128", append(benchBatch(127, 3000), engine.Scheduled{Tokens: 1500, Computed: 2048})},
	} {
		b.Run(tc.name, func(b *testing.B) {
			m := loadFam(b)
			reqs := tc.reqs
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				reqs[0].Computed++
				_ = m.Seconds(reqs)
			}
		})
	}
}

// The tabulated GDN and MSA prices equal, bit for bit, the launch-by-launch prices they replace.
func TestTablesExact(t *testing.T) {
	m := loadFam(t)
	n := 0
	for _, o := range m.ops {
		switch x := o.(type) {
		case *gdnOp:
			for bd := 0; bd <= 40; bd += 7 {
				for bp := 1; bp <= 9; bp += 4 {
					for sqp := 1; sqp*bp <= 8900; sqp = sqp*3 + 5 {
						Pp := sqp * bp
						g := geo{Bd: bd, qd: 1, Bp: bp, sqp: sqp, Pp: Pp}
						G, H := x.price(&m.e, &g, nil)
						rg, rh := m.e.seq(x.launches(bd, 1, bp, sqp, Pp, 0))
						if G != x.rep*rg || H != x.rep*rh {
							t.Fatalf("gdn (%d, %d, %d): table %v %v, launches %v %v", bd, bp, sqp, G, H, x.rep*rg, x.rep*rh)
						}
						n++
					}
				}
			}
		case *msaOp:
			for b := 1; b <= 300; b += 13 {
				for _, ctx := range []int{1, 129, 4000, 8999} {
					for _, gr := range []bool{false, true} {
						var g geo
						if x.prefill {
							g = geo{Bp: b, sqp: max(1, 8900/b), pfx: ctx}
						} else {
							g = geo{Bd: b, ctxd: ctx, agraph: gr}
						}
						G, H := x.price(&m.e, &g, nil)
						rg, rh := m.e.seq(x.ref(&g))
						if G != x.rep*rg || H != x.rep*rh {
							t.Fatalf("msa %v (%d, %d): table %v %v, launches %v %v", x.prefill, b, ctx, G, H, x.rep*rg, x.rep*rh)
						}
						n++
					}
				}
			}
		}
	}
	t.Logf("%d keys", n)
}
