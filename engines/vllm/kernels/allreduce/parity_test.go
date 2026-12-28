package allreduce_test

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/allreduce"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/ncclsel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/waves"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	fcoll "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
)

// impl is the sm_90a row of kernel_impls_layered.json for primitive, library and variant.
func impl(t *testing.T, primitive, library, variant string) plan.KernelImpl {
	t.Helper()
	b, err := os.ReadFile("../../kernel_impls_layered.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Implementations []struct {
			Primitive, Library, Variant, Toolkit string
			Version                              string `json:"library_version"`
			Arch                                 string `json:"target_arch"`
			CodeHash                             string `json:"code_hash"`
		}
	}
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.Implementations {
		if r.Primitive == primitive && r.Library == library && r.Variant == variant && r.Arch == "sm_90a" {
			return plan.KernelImpl{Library: r.Library, Variant: r.Variant, CodeHash: r.CodeHash, Toolkit: r.Toolkit,
				Version: r.Version, Arch: r.Arch}
		}
	}
	t.Fatalf("no sm_90a row %s %s %s", primitive, library, variant)
	return plan.KernelImpl{}
}

func rel(a, b float64) float64 {
	if a == b {
		return 0
	}
	return math.Abs(a-b) / math.Max(math.Abs(a), math.Abs(b))
}

// fixture is the gpt-oss-120b collective setting at tp: the plan's two collective entries and the
// rows the forward names.
type fixture struct {
	lo             *forward.Lowerer
	arNorm, logits *plan.LoweredLayer
	arRow          facts.RowID
	h              *r3.Harness
}

func setup(t *testing.T, tp int, hidden, vocab int) fixture {
	t.Helper()
	var col *plan.Collective
	if tp > 1 {
		col = &plan.Collective{Group: tp}
	}
	fused := impl(t, "all_reduce", "flashinfer", "trtllm_allreduce_fusion")
	p := &plan.PoolPlan{
		Forward: []plan.LoweredLayer{
			{Primitive: plan.PrimAllReduce, Role: plan.RoleAllReduceNorm, KernelImpl: fused, Shape: plan.PrimitiveShape{N: hidden}, Collective: col},
			{Primitive: plan.PrimAllGather, Role: plan.RoleLogitsGather, KernelImpl: impl(t, "all_gather", "nccl", "ncclDevKernel"), Shape: plan.PrimitiveShape{N: vocab}, Collective: col},
		},
		ForwardRows: []plan.KernelImpl{impl(t, "all_reduce", "vllm-csrc", "_C.custom_all_reduce")},
	}
	lo, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	id, err := lo.RowFor("vllm-csrc", "_C.custom_all_reduce")
	if err != nil {
		t.Fatal(err)
	}
	h := r3.NewHarnessAt(t, lo.Rows(), rules.Chooser{allreduce.Set(), ncclsel.Set()}, layeredtest.Theta(t))
	return fixture{lo: lo, arNorm: &p.Forward[0], logits: &p.Forward[1], arRow: id, h: h}
}

func counts(tokens, requests int, graph bool) *op.Counts {
	c := &op.Counts{Tokens: tokens, Padded: tokens, Requests: requests, Launch: plan.LaunchEager}
	if graph {
		c.Launch = plan.LaunchGraph
	}
	return c
}

// GIVEN round 3's lowering of gpt-oss-120b on H200 at TP 1, 2, 4, 8 (the frozen fixture): every
// key of L:<kind>/ar_norm (two all-reduce+norms per layer), head/embedding's all-reduce (the
// launches after embedding_gather) and head/logits_all_gather
// WHEN Layer 5 lowers the plan's entries, Layer 4 (vLLM's all-reduce rules, ncclsel) chooses and
// Layer 3 (motif/coll) costs, priced by the waves form at the θ of record
// THEN each op's host time equals round 3's to 1e-9 relative, and an op round 3 runs on the GPU runs on it. (Its device time
// is no reference: round 3 fitted these kernels, and motif/coll counts their rounds from the source.)
func TestCollectivesPayRound3sHostTime(t *testing.T) {
	fx := r3.Load(t)
	th, err := theta.Resolve(layeredtest.Theta(t), theta.Target{Chip: layeredtest.Chip(t)})
	if err != nil {
		t.Fatal(err)
	}
	env := &motif.Env{Chip: layeredtest.Chip(t), SMs: layeredtest.Chip(t).SMCount}
	ref := func(ls []r3.Launch, skip string) (G, H float64, n int) {
		for _, la := range ls {
			if la.Name == skip {
				continue
			}
			v := th.Read()
			p := waves.Pricer{}.Price(la.Work(), env, &v)
			G, H, n = G+p.Device, H+p.Host, n+1
		}
		return G, H, n
	}
	worst, n := 0.0, 0
	seen := map[int]bool{}
	for ci := range fx.Configs {
		c := &fx.Configs[ci]
		hidden, vocab := int(c.Cfg["H"].(float64)), int(c.Cfg["V"].(float64))
		f := setup(t, c.TP, hidden, vocab)
		for _, l := range c.Lowered {
			var probs []op.Problem
			var skip string
			mult := 1.0
			T, graph := int(l.Key[0]), l.Key[1] == 1
			switch {
			case strings.HasSuffix(l.Op, "/ar_norm"):
				if c.TP == 2 && int64(T)*int64(hidden)*2 > 32*mib {
					continue // round 3 priced the one-shot kernel at every size; vLLM runs the two-shot one here
				}
				probs, err = f.lo.Counts(f.arNorm, counts(T, 1, graph), nil)
				mult = 2
			case l.Op == "head/embedding":
				gf := forward.GraphFlag(f.arNorm, counts(T, 1, graph).Launch)
				probs = fcoll.AppendAllReduce(nil, f.arRow, int64(T), int64(hidden), c.TP, gf)
				skip = "embedding_gather"
			case l.Op == "head/logits_all_gather":
				probs, err = f.lo.Counts(f.logits, counts(T, T, graph), nil)
			default:
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			wantG, wantH, nl := ref(l.Launches, skip)
			if nl == 0 {
				if len(probs) != 0 {
					t.Errorf("tp%d %s %v: round 3 runs nothing, Layer 5 lowers %d problems", c.TP, l.Op, l.Key, len(probs))
				}
				continue
			}
			G, H := f.h.Price(t, probs)
			G, H = mult*G, mult*H
			e := rel(H, wantH)
			worst = max(worst, e)
			if e > 1e-9 || (G > 0) != (wantG > 0) {
				names := []string{}
				for _, la := range l.Launches {
					names = append(names, la.Name)
				}
				t.Errorf("tp%d %s %v: G %.12g H %.12g, round 3 %.12g %.12g (%v)", c.TP, l.Op, l.Key, G, H, wantG, wantH, names)
			}
			n++
			seen[c.TP] = true
		}
	}
	t.Logf("%d ops compared, worst relative error %.3g", n, worst)
	if n < 150 || len(seen) != 4 {
		t.Fatalf("only %d ops over TPs %v compared", n, seen)
	}
}
