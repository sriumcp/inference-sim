package moe_test

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/moe"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
)

// The sm_90a rows of engines/vllm/kernel_impls_layered.json the Triton experts sequence names.
var (
	rowTriton = plan.KernelImpl{Library: "vllm-csrc", Version: "3b3ffc977c2acdaebfd3b02ac61ad88584266408", Variant: "triton.moe[jit]",
		Arch: "sm_90a", CodeHash: "1d03c783072f17d528ed417e14afa4038336ca04e217346acae1f82f85802d4f", Toolkit: "triton (torch==2.14.0)"}
	rowQuant = plan.KernelImpl{Library: "vllm-csrc", Version: "3b3ffc977c2acdaebfd3b02ac61ad88584266408", Variant: "_C.per_token_group_fp8_quant",
		Arch: "sm_90a", CodeHash: "0d2236afb60d2141f3cdb89f73ddbf41e266550a2008cdac4f0958764a26db6a", Toolkit: "cuda V13.2.78"}
)

// tritonRows are the rows the Triton experts sequence names besides its own.
var tritonRows = []plan.KernelImpl{rowRouting, rowAct, rowQuant, rowAten}

// withoutFill drops naive block assignment's torch.full (the aten launch, fused_moe.py:1798-1808@3b3ffc97),
// which round 3 did not price, and says how many it dropped.
func withoutFill(o *forward.Lowerer, probs []op.Problem) ([]op.Problem, int) {
	var out []op.Problem
	n := 0
	for _, p := range probs {
		if r := o.Rows()[p.Row]; r.Library == rowAten.Library && r.Variant == rowAten.Variant {
			n++
			continue
		}
		out = append(out, p)
	}
	return out, n
}

// MiniMax-M2.5 (catalog graph): hidden, experts, top_k, intermediate.
const mmHidden, mmExperts, mmTopK, mmInter = 3072, 256, 8, 1536

func minimaxEntry(tp int) plan.LoweredLayer {
	l := plan.LoweredLayer{Primitive: plan.PrimMoEGroupedGEMM, KernelImpl: rowTriton, Role: plan.RoleExperts}
	l.Shape.M, l.Shape.N, l.Shape.K, l.Shape.Experts = mmTopK, mmInter/tp, mmHidden, mmExperts
	l.Shape.Format = experts.FP8Block128
	l.Shape.Heads = shapeflag.ScoringSigmoidBias
	return l
}

func loadMinimax(t *testing.T) *r3.Fixture {
	t.Helper()
	_, here, _, _ := runtime.Caller(0)
	f, err := os.Open(filepath.Join(filepath.Dir(here), "..", "..", "..", "..", "substrate", "kernel", "layered", "testdata", "r3_minimax_m25_fixture.json.gz"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var fx r3.Fixture
	if err := json.NewDecoder(z).Decode(&fx); err != nil {
		t.Fatal(err)
	}
	return &fx
}

// tritonWorks is the launches of probs as the core costs them: the engine's rules choose, its Layer 2 source
// (moe.Facts) answers the instance's compiled facts, the motif costs.
func tritonWorks(t *testing.T, h *r3.Harness, probs []op.Problem, me *motif.Env) []motif.Work {
	t.Helper()
	src := moe.Facts{Next: motifs.FactFree{}}
	var out []motif.Work
	for i := range probs {
		p := &probs[i]
		ch, err := h.Chooser.Choose(&dispatch.Query{Row: h.Rows[p.Row], Desc: p.Desc, Ctx: h.Ctx}, nil)
		if err != nil {
			t.Fatal(err)
		}
		f, err := src.Facts(facts.KeyOf(h.Rows[p.Row], ch.Instance()))
		if err != nil {
			t.Fatal(err)
		}
		out, err = motifs.Coster{}.CostAll(ch.Instance(), p.Desc.Shape, p.Load, f, me, out)
		if err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// allFields is every float field of two work vectors by name, for a field-by-field comparison.
func allFields(a, b motif.Work) map[string][2]float64 {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	out := map[string][2]float64{}
	for i := 0; i < va.NumField(); i++ {
		if va.Field(i).Kind() != reflect.Float64 {
			continue // Outside, a note on the price
		}
		out[va.Type().Field(i).Name] = [2]float64{va.Field(i).Float(), vb.Field(i).Float()}
	}
	return out
}

// recounted are the fields of a fused_moe launch that the motif reads from the compiled kernel (trtform.FusedBlocks), where
// round 3 estimated them: how long a block's own work takes, and the lines it reads from the L2.
var recounted = map[string]bool{"Dep": true, "UGdep": true, "UChain": true, "UClocks": true, "MemSerial": true, "L2": true}

// drawnFields are the fields of a fused_moe launch that depend on the routing draw (round 3 averaged five
// seeded uniform draws, the motif takes the closed-form expectation): with naive block assignment only the
// active experts (HBM, and L2 where HBM bounds it); otherwise also the row tiles (tensor and CUDA-core work per
// unit, the k-loop's serial terms, L2).
func drawnFields(name string, naive bool) map[string]bool {
	if !strings.HasPrefix(name, "fused_moe_") {
		return nil
	}
	if naive {
		return map[string]bool{"HBM": true, "L2": true}
	}
	return map[string]bool{"HBM": true, "L2": true, "TCFP8": true, "CC": true, "UChain": true, "UGdep": true}
}

// GIVEN round 3's MiniMax-M2.5 fixture at TP 4, expert parallelism 1 (the pin recipe's TritonExperts path,
// vllm-0.35.0.py layers_minimax_m2 "moe", kernel_source vllm_fp8moe_triton_tritonexperts) at every key its
// batches reach (graph-captured decode to 8192-token eager prefill)
// WHEN the experts entry on the triton.moe[jit] row (block-FP8 128, sigmoid-with-bias routing), with the
// routing, activation and quantization rows in ForwardRows, is lowered (Layer 5), chosen (Layer 4: the H200
// tuned file, else get_default_config) and costed with the engine's Layer 2 facts (Layer 3)
// THEN the launches are round 3's, in order (fused_topk_bias, the input quant, moe_align and count_and_sort
// unless naive, w13, silu_and_mul, the intermediate quant, w2, moe_sum), and every work field matches to 1e-9;
// one launch is the layered core's own: naive block assignment's torch.full, priced exactly when naive and
// left out of the comparison
// except: the dependent round trips of the streaming kernels (the shared elementwise convention, motifs.Stream,
// states none; lower_moe.py ew states one), and the fused_moe fields that depend on the routing draw away from
// one token, which are reported and bounded; at one token the op's (G, H) at the fixture's θ equal round 3's
// with the streaming trips adjusted; and the fused_moe fields the motif now reads from the compiled kernel (recounted),
// whose laws motif/moe's own tests state.
func TestTritonExpertsMatchRound3(t *testing.T) {
	fx := loadMinimax(t)
	c := &fx.Configs[0]
	if c.TP != 4 || c.Cfg["ep"].(float64) != 1 {
		t.Fatalf("configs[0]: tp %d ep %v", c.TP, c.Cfg["ep"])
	}
	c0 := layeredtest.Chip(t)
	me := &motif.Env{Chip: c0, SMs: c0.SMCount}
	streaming := map[string]bool{"per_token_group_quant_fp8": true, "silu_and_mul": true, "moe_sum": true}
	worstDrawn := map[string]float64{}
	keys := opPrices(c, "L:attn_moe/moe")
	sort.Slice(keys, func(i, j int) bool { return keys[i].key[0] < keys[j].key[0] })
	nkeys := 0
	for _, k := range keys {
		o, all := lower(t, minimaxEntry(c.TP), tritonRows, k.key)
		probs, fills := withoutFill(o, all)
		if want := k.key[0]*mmTopK*4 <= mmExperts; (fills == 1) != want || fills > 1 {
			t.Errorf("tp%d %v: %d torch.full launches, naive %v", c.TP, k.key, fills, want)
		}
		h := r3.NewHarness(t, o.Rows(), rules.Chooser{moe.Rules(), streamSet})
		ref := c.Find("L:attn_moe/moe", k.key[:])
		if ref == nil {
			t.Fatalf("%v: no lowering", k.key)
		}
		got := tritonWorks(t, h, probs, me)
		tag := fmt.Sprintf("tp%d %v", c.TP, k.key)
		if len(got) != len(ref.Launches) {
			t.Fatalf("%s: %d launches, round 3 %d", tag, len(got), len(ref.Launches))
		}
		nkeys++
		naive := k.key[0]*mmTopK*4 <= mmExperts
		adj := make([]motif.Work, len(got))
		for i, la := range ref.Launches {
			adj[i] = la.Work()
			drawn := drawnFields(la.Name, naive)
			fused := strings.HasPrefix(la.Name, "fused_moe_")
			if fused {
				adj[i] = got[i]
			}
			for f, v := range allFields(got[i], la.Work()) {
				if fused && recounted[f] {
					continue
				}
				if f == "Dep" && streaming[la.Name] {
					if v[0] != 0 || v[1] != 1 {
						t.Errorf("%s %s: dependent trips %v, want 0 against round 3's 1", tag, la.Name, v)
					}
					adj[i].Dep = 0
					continue
				}
				e := rel(v[0], v[1])
				if drawn[f] && k.key[0] > 1 {
					worstDrawn[la.Name+"."+f] = max(worstDrawn[la.Name+"."+f], e)
					continue
				}
				if e > 1e-9 {
					t.Errorf("%s launch %d %s: %s %.17g, round 3 %.17g", tag, i, la.Name, f, v[0], v[1])
				}
			}
		}
		if k.key[0] == 1 {
			G, H := price(h, me, got)
			aG, aH := price(h, me, adj)
			if e := max(rel(G, aG), rel(H, aH)); e > 1e-9 {
				t.Errorf("%s: (G, H) %.17g %.17g, round 3 %.17g %.17g", tag, G, H, aG, aH)
			}
		}
	}
	if nkeys < 19 {
		t.Fatalf("only %d keys", nkeys)
	}
	names := make([]string, 0, len(worstDrawn))
	for n := range worstDrawn {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		t.Logf("drawn %s: max rel diff %.3g", n, worstDrawn[n])
		if worstDrawn[n] > 0.05 {
			t.Errorf("drawn %s: the expectation is %.3g from round 3's five-draw mean (bound 5%%)", n, worstDrawn[n])
		}
	}
}
