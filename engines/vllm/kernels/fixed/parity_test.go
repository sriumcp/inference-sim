package fixed_test

import (
	"compress/gzip"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fixed"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/norm"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/sampling"
)

// The MiniMax-M2.5 round-3 fixture (w4/fixtures.py --model minimax-m2.5 --tp 4,8 --ep 8).
type config struct {
	TP      int          `json:"tp"`
	Lowered []r3.Lowered `json:"lowered"`
}

func load(t *testing.T) []config {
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
	var doc struct{ Configs []config }
	if err := json.NewDecoder(z).Decode(&doc); err != nil {
		t.Fatal(err)
	}
	return doc.Configs
}

// MiniMax-M2.5 (catalog graph): hidden, q and kv heads, head dim, experts, vocabulary.
const hidden, qHeads, kvHeads, headDim, experts, vocab = 3072, 48, 8, 128, 256, 200064

const sms = 132 // H200

// run chooses the kernel of a problem on row through the rules and runs its motif.
func run(t *testing.T, lib, variant string, kind dispatch.ProblemKind, s motif.Shape) []motif.Work {
	t.Helper()
	q := &dispatch.Query{Row: facts.Row{Library: lib, Variant: variant}, Desc: dispatch.ProblemDesc{Kind: kind, Shape: s}}
	q.Ctx.SMs = sms
	c, err := rules.Chooser{fixed.Set(), rules.Streaming}.Choose(q, nil)
	if err != nil {
		t.Fatal(err)
	}
	w, err := motifs.Coster{}.CostAll(c.Instance(), s, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: sms}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func same(t *testing.T, what string, got motif.Work, want r3.Launch) {
	t.Helper()
	w := want.Work()
	g := []float64{got.Grid, got.Occ, got.Units, got.TCBF16, got.TCFP8, got.CC, got.SFU, got.HBM, got.L2, got.Dep, got.Graph, got.LinkBytes, got.LinkSteps, got.CommSMs}
	e := []float64{w.Grid, w.Occ, w.Units, w.TCBF16, w.TCFP8, w.CC, w.SFU, w.HBM, w.L2, w.Dep, w.Graph, w.LinkBytes, w.LinkSteps, w.CommSMs}
	names := []string{"grid", "occ", "units", "tc_bf16", "tc_fp8", "cc", "sfu", "hbm", "l2", "dep", "graph", "link_bytes", "link_steps", "comm_sms"}
	for i := range g {
		if math.Abs(g[i]-e[i]) > 1e-9*math.Max(1, math.Abs(e[i])) {
			t.Errorf("%s %s (%s): got %v, round 3 %v", what, want.Name, names[i], g[i], e[i])
		}
	}
}

func graphFlag(k []float64) uint32 {
	if k[1] != 0 {
		return motifs.FlagGraph
	}
	return 0
}

// The q/k norm at every token count the fixture reaches equals round 3's launches: the Lamport
// kernel up to 2048 tokens, the variance and apply row kernels above (the all-reduce between them is
// the all-reduce rules', tested there).
func TestQKNormMatchesRound3(t *testing.T) {
	n := 0
	for _, c := range load(t) {
		w := int64((qHeads/c.TP + kvHeads/c.TP) * headDim)
		for _, l := range c.Lowered {
			if l.Op != "L:attn_moe/qk_norm" {
				continue
			}
			tok, g := int64(l.Key[0]), graphFlag(l.Key)
			if tok <= 2048 {
				s := motif.Shape{M: tok, N: w, In: plan.DtypeFP32, Flags: g, Coll: motif.Collective{Group: int32(c.TP), Bytes: tok * 8}}
				got := run(t, "vllm-csrc", "_C_stable_libtorch[other]", dispatch.ProblemCollective, s)
				if len(got) != 1 || len(l.Launches) != 1 {
					t.Fatalf("tokens %d: %d launches, round 3 %d", tok, len(got), len(l.Launches))
				}
				same(t, "qk_norm", got[0], l.Launches[0])
				n++
				continue
			}
			rw := tok * w * 4
			for _, want := range l.Launches {
				var s motif.Shape
				switch want.Name {
				case "qk_variance_triton":
					s = motif.Shape{M: tok, N: w, Batch: 2, K: rw/2 + tok*8, Flags: g}
				case "qk_apply_triton":
					s = motif.Shape{M: tok, N: w, Batch: 3, K: rw, Flags: g}
				default:
					continue
				}
				same(t, "qk_norm", run(t, "vllm-csrc", "triton.elementwise[jit]", dispatch.ProblemReduction, s)[0], want)
				n++
			}
		}
	}
	if n == 0 {
		t.Fatal("no qk_norm key in the fixture")
	}
}

// The fp32 gate: fp32_router_gemm up to 24 tokens, the bf16x3 kernel above; every launch equals
// round 3's except the split-K reduction's HBM bytes, where round 3 also charged the fp32 weight's
// hi/lo read (_router_fp32w adds E·H·2 to every launch of the frame): the reduction reads only the
// fp32 partials (bf16x3_router_gemm_sm90.py: the weight is read by the GEMM's TMA loads).
func TestGateMatchesRound3(t *testing.T) {
	n := 0
	for _, c := range load(t) {
		for _, l := range c.Lowered {
			if l.Op != "L:attn_moe/router" {
				continue
			}
			tok := int64(l.Key[0])
			s := motif.Shape{M: tok, N: experts, K: hidden, In: plan.DtypeFP32, Flags: graphFlag(l.Key)}
			lib, v := "vllm-csrc", "cute_dsl.linear[jit]"
			if tok <= 24 {
				v = "_C.fp32_router_gemm+dsv3_fused_a_gemm"
			}
			got := run(t, lib, v, dispatch.ProblemGEMM, s)
			if len(got) != len(l.Launches) {
				t.Fatalf("tokens %d: %d launches, round 3 %d", tok, len(got), len(l.Launches))
			}
			for i, want := range l.Launches {
				if i == 1 {
					want.HBM -= experts * hidden * 2
				}
				same(t, "gate", got[i], want)
				n++
			}
		}
	}
	if n == 0 {
		t.Fatal("no router key in the fixture")
	}
}

// FlashInfer's fused sampler launch equals round 3's at every request count.
func TestSamplerMatchesRound3(t *testing.T) {
	n := 0
	for _, c := range load(t) {
		for _, l := range c.Lowered {
			if l.Op != "head/sampler" {
				continue
			}
			for _, want := range l.Launches {
				if want.Name != "fi_top_k_top_p_sampling_from_logits" {
					continue
				}
				got := run(t, "flashinfer", "top_k_top_p_sampling_from_logits", dispatch.ProblemReduction, motif.Shape{M: int64(l.Key[0]), N: vocab})
				same(t, "sampler", got[0], want)
				n++
			}
		}
	}
	if n == 0 {
		t.Fatal("no sampler key in the fixture")
	}
}

// Laws of the bf16x3 split: the split never exceeds K/512 nor leaves fewer than one unit per SM's
// share, and the tensor work summed over the units is 3 MMAs per product of the padded tile grid.
func TestBF16x3SplitLaws(t *testing.T) {
	for _, m := range []int64{25, 64, 65, 300, 2048, 9000} {
		tiles, split, bm := gate.Split(m, experts, hidden, sms)
		if split < 1 || split > max(hidden/512, 1) || (split > 1 && tiles*split > sms) {
			t.Errorf("M %d: tiles %d split %d", m, tiles, split)
		}
		w := run(t, "vllm-csrc", "cute_dsl.linear[jit]", dispatch.ProblemGEMM, motif.Shape{M: m, N: experts, K: hidden, In: plan.DtypeFP32})
		total := w[0].TCBF16 * w[0].Units
		want := float64(2 * 3 * hidden * ((m + bm - 1) / bm * bm) * ((experts + 127) / 128 * 128))
		if math.Abs(total-want) > 1e-6*want {
			t.Errorf("M %d: tensor work %v, want %v", m, total, want)
		}
		if (len(w) == 2) != (split > 1) {
			t.Errorf("M %d: split %d but %d launches", m, split, len(w))
		}
	}
}

// A row refuses a problem kind it does not run.
func TestRowsRefuseOtherKinds(t *testing.T) {
	q := &dispatch.Query{Row: facts.Row{Library: "vllm-csrc", Variant: "_C_stable_libtorch[other]"}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM}}
	if _, err := fixed.Set().ByRow[rules.RowKey{Library: "vllm-csrc", Variant: "_C_stable_libtorch[other]"}](q, nil); err == nil {
		t.Fatal("the Lamport row accepted a GEMM")
	}
	q = &dispatch.Query{Row: facts.Row{Library: "vllm-csrc", Variant: "cute_dsl.linear[jit]"}, Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemGEMM, Shape: motif.Shape{In: plan.DtypeBF16}}}
	if _, err := fixed.Set().ByRow[rules.RowKey{Library: "vllm-csrc", Variant: "cute_dsl.linear[jit]"}](q, nil); err == nil {
		t.Fatal("the CuTe DSL row accepted a bf16-weight linear")
	}
}
