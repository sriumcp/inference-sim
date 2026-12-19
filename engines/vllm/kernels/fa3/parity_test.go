package fa3_test

import (
	"math"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fa3"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/attention"
)

// gpt-oss-120b's attention (substrate/catalog/models/gpt-oss-120b/graph.yaml:39-42): 64 query
// heads, 8 KV heads, head dim 64, sliding window 128 on the sliding layers.
const nq, nkv, dh, window = 64, 8, 64, 128

var row = plan.KernelImpl{Library: fa3.Library, Version: "8bfb5666d31549b235ff0889d7ae65e64cc514fc", Variant: fa3.Variant, Arch: "sm_90a", CodeHash: "52374649", Toolkit: "cuda"}

func rel(a, b float64) float64 {
	if a == b {
		return 0
	}
	return math.Abs(a-b) / math.Max(math.Abs(a), math.Abs(b))
}

// GIVEN every attention key round 3's pin recipe lowered for gpt-oss-120b (decode and prefill
// groups, sliding and full layers, TP 1-8, split cap in and out, full graph or not)
// WHEN the attention role states the same group, the FA3 rule chooses and the FA3 motif builds
// THEN every launch's work equals the recipe's field by field (main kernel, combine, bookkeeping).
func TestFA3MatchesTheRound3Recipe(t *testing.T) {
	fx := r3.Load(t)
	chip := layeredtest.Chip(t)
	env := &motif.Env{Chip: chip, SMs: chip.SMCount}
	n := 0
	for _, cfg := range fx.Configs {
		tp := cfg.TP
		for _, lw := range cfg.Lowered {
			dec, pre := strings.HasSuffix(lw.Op, "/attn_decode"), strings.HasSuffix(lw.Op, "/attn_prefill")
			if !dec && !pre {
				continue
			}
			l := plan.LoweredLayer{Role: plan.RoleAttention, KernelImpl: row, Shape: plan.PrimitiveShape{
				Heads: nq / tp, KVHeads: max(nkv/tp, 1), HeadDim: dh, Dtype: plan.DtypeBF16}}
			if strings.Contains(lw.Op, "swa") {
				l.Shape.Window = window
			}
			p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, Graphs: plan.GraphPolicy{Ceiling: 1024}}
			o, err := forward.New(p)
			if err != nil {
				t.Fatal(err)
			}
			b, q, sk, small, g := int(lw.Key[0]), int(lw.Key[1]), int(lw.Key[2]), lw.Key[3] == 1, lw.Key[4] == 1
			var s op.Shape
			if dec {
				s.Decodes = kernel.DecodeTotals{Count: b, Context: int64(b * sk), Longest: sk}
			} else {
				for range b {
					s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: q, Computed: sk - q, PromptLen: sk})
				}
			}
			s.Tokens = 2048
			if small {
				s.Tokens = 1
			}
			s.Launch = plan.LaunchPiecewise
			if g {
				s.Launch = plan.LaunchGraph
			}
			probs, err := o.Context(&o.Plan.Forward[0], &s, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(probs) != 1 {
				t.Fatalf("%s %v: %d problems", lw.Op, lw.Key, len(probs))
			}
			qr := dispatch.Query{Row: o.Rows()[probs[0].Row], Desc: probs[0].Desc, Ctx: dispatch.Ctx{SMs: int32(chip.SMCount), Launch: s.Launch}}
			ch, err := fa3.Set().ByRow[fa3RowKey()](&qr, nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := motifs.Coster{}.CostAll(ch.Instance(), probs[0].Desc.Shape, probs[0].Load, facts.KernelFacts{}, env, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(lw.Launches) {
				t.Fatalf("tp %d %s %v: %d launches, want %d (%+v)", tp, lw.Op, lw.Key, len(got), len(lw.Launches), ch.Instance())
			}
			for i := range got {
				if d := diff(got[i], lw.Launches[i].Work()); d != "" {
					t.Fatalf("tp %d %s %v launch %d (%s): %s\n got %+v\nwant %+v\ninst %+v", tp, lw.Op, lw.Key, i, lw.Launches[i].Name, d, got[i], lw.Launches[i].Work(), ch.Instance())
				}
				n++
			}
		}
	}
	if n < 200 {
		t.Fatalf("compared %d launches", n)
	}
	t.Logf("%d launches equal", n)
}

func diff(a, b motif.Work) string {
	for _, c := range []struct {
		n    string
		x, y float64
	}{
		{"Grid", a.Grid, b.Grid}, {"Occ", a.Occ, b.Occ}, {"Units", a.Units, b.Units}, {"TCBF16", a.TCBF16, b.TCBF16},
		{"CC", a.CC, b.CC}, {"SFU", a.SFU, b.SFU}, {"Skew", a.Skew, b.Skew}, {"HBM", a.HBM, b.HBM}, {"L2", a.L2, b.L2},
		{"Dep", a.Dep, b.Dep}, {"Graph", a.Graph, b.Graph}, {"ILP", a.ILP, b.ILP}, {"UMchain", a.UMchain, b.UMchain},
		{"HostOps", a.HostOps, b.HostOps},
	} {
		if rel(c.x, c.y) > 1e-12 {
			return c.n
		}
	}
	a.Grid, a.Occ, a.Units, a.TCBF16, a.CC, a.SFU, a.Skew, a.HBM, a.L2, a.Dep, a.Graph, a.ILP, a.UMchain, a.HostOps = b.Grid, b.Occ, b.Units, b.TCBF16, b.CC, b.SFU, b.Skew, b.HBM, b.L2, b.Dep, b.Graph, b.ILP, b.UMchain, b.HostOps
	if a != b {
		return "another field"
	}
	return ""
}

func fa3RowKey() (k struct{ Library, Variant string }) {
	k.Library, k.Variant = fa3.Library, fa3.Variant
	return k
}
