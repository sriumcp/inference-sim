// Original to blis-vllm. EXPERIMENTAL: parity of the kimi_mla family on its synthetic fixture (testdata/kimi_mla_*,
// written by substrate/registry/experiments/invariance/step/stepir_fam_kimi_mla.py: prior-median theta, made-up
// tables and head geometry, the Python prices from the recipe's own lowering; no third-party data).

package expstep

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
)

// Every fixture step prices as the Python lowering does, to 1e-12 relative, over decode-only steps (FULL and
// PIECEWISE), short prefills on the absorbed path, long prefills on the MHA path with and without a prefix (the
// chunked-context path), split-KV decode and mixed steps, for two layer kinds.
func TestKimiMLAParityFixture(t *testing.T) {
	m, err := Load("testdata/kimi_mla_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	refs := readRefs(t, "testdata/kimi_mla_ref.jsonl.gz")
	if len(refs) < 200 {
		t.Fatalf("%d fixture steps", len(refs))
	}
	var paths [4]int // decode path, MHA path without prefix, with prefix, a split-KV decode
	modes := map[int]int{}
	worst := 0.0
	for _, r := range refs {
		reqs := reqsOf(r.B)
		g := m.geometry(reqs)
		modes[g.mode]++
		for _, o := range m.ops {
			k := o.(*kimiMLAOp)
			Bd, Td, ctxd, Bp, _, pfx := k.split(&g, reqs)
			if !k.prefill && Bd > 0 {
				paths[0]++
				q := max(1, roundEven(Td, Bd))
				mt, _, _ := tileNBlocks(q, ctxd, k.hl, 64, 64, true, true)
				capS := 1
				if Td <= k.capT {
					capS = 32
				}
				if k.splitsDynamic(Bd, 1, mt, ceilDiv(ctxd, 64), capS) > 1 {
					paths[3]++
				}
			}
			if k.prefill && Bp > 0 {
				paths[1+b2i(pfx > 0)]++
			}
		}
		got := m.Seconds(reqs)
		d := math.Abs(got/r.T - 1)
		worst = math.Max(worst, d)
		if d > 1e-12 {
			t.Errorf("batch %v: go %.17g python %.17g (rel %.2e)", r.B[:min(4, len(r.B))], got, r.T, d)
		}
	}
	for i, n := range paths {
		if n == 0 {
			t.Errorf("no fixture step covers path %d", i)
		}
	}
	for mode := modeFull; mode <= modeEager; mode++ {
		if modes[mode] == 0 {
			t.Errorf("no fixture step in mode %d", mode)
		}
	}
	t.Logf("%d steps, max rel diff %.2e, modes %v, paths %v", len(refs), worst, modes, paths)
}

// A clone prices as its model does (its context cache and split memo are its own).
func TestKimiMLAClone(t *testing.T) {
	m, err := Load("testdata/kimi_mla_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	refs := readRefs(t, "testdata/kimi_mla_ref.jsonl.gz")
	c := m.Clone()
	for i := range refs {
		a := m.price(reqsOf(refs[i].B))
		b := c.price(reqsOf(refs[len(refs)-1-i].B))
		if a2 := m.price(reqsOf(refs[i].B)); a != a2 {
			t.Fatalf("step %d: %v then %v", i, a, a2)
		}
		if b2 := c.price(reqsOf(refs[len(refs)-1-i].B)); b != b2 {
			t.Fatalf("clone step %d: %v then %v", i, b, b2)
		}
	}
}

func benchKimi(b *testing.B, reqs []engine.Scheduled, bump int) {
	m, err := Load("testdata/kimi_mla_ir.json")
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		reqs[bump].Computed++
		_ = m.Seconds(reqs)
	}
}

// BenchmarkKimiMLADecode prices a 64-request decode step whose contexts move every step (no memo hit),
// BenchmarkKimiMLAMixed 40 decodes, a short fresh prefill and a long chunk on a moving prefix (the chunked-context
// path, a new context-token count every step).
func BenchmarkKimiMLADecode(b *testing.B) {
	benchKimi(b, benchBatch(64, 4000), 0)
}

func BenchmarkKimiMLAMixed(b *testing.B) {
	reqs := append(benchBatch(40, 4000), engine.Scheduled{Tokens: 300, Computed: 0}, engine.Scheduled{Tokens: 1500, Computed: 9000})
	benchKimi(b, reqs, len(reqs)-1)
}

// The pruned GEMM scan (candidates whose lower bound exceeds the best exact price are skipped) picks the price the
// full scan does at token counts from 1 to 3e5 (steps of 1 + M/64), and the bound held at load.
func TestKimiMLAGemmPrune(t *testing.T) {
	m, err := Load("testdata/kimi_mla_ir.json")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, op := range m.ops {
		o := op.(*kimiMLAOp)
		if !o.prefill {
			continue
		}
		if !o.gm.prune {
			t.Fatalf("%v: lower bound failed at load", o.hl)
		}
		full := o.gm
		full.prune = false
		for M := 1; M <= 300000; M += 1 + M/64 {
			g1, h1 := o.gm.price(&m.e, M)
			g2, h2 := full.price(&m.e, M)
			if g1 != g2 || h1 != h2 {
				t.Fatalf("M %d: pruned (%v, %v) full (%v, %v)", M, g1, h1, g2, h2)
			}
			n++
		}
	}
	if n == 0 {
		t.Fatal("no prefill op")
	}
}
