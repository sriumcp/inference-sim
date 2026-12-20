package misc_test

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/misc"
)

// gpt-oss-120b's attention geometry (substrate/catalog/models/gpt-oss-120b/graph.yaml:39-41).
const nq, nkv, dh = 64, 8, 64

var row = plan.KernelImpl{Library: "vllm-csrc", Version: "3b3ffc977c2acdaebfd3b02ac61ad88584266408", Variant: "triton.elementwise[jit]", Arch: "sm_90a", CodeHash: "915ec7f6", Toolkit: "triton"}
var kvRow = plan.KernelImpl{Library: "vllm-csrc", Version: row.Version, Variant: "_C.reshape_and_cache_flash", Arch: "sm_90a", CodeHash: "26a99230", Toolkit: "cuda"}

var chooser = rules.Chooser{{
	ByRow: map[rules.RowKey]rules.Rule{{Library: kvRow.Library, Variant: kvRow.Variant}: rules.Fixed(motifs.KernelKVStore)},
}, rules.Streaming}

func rel(a, b float64) float64 {
	if a == b {
		return 0
	}
	return math.Abs(a-b) / math.Max(math.Abs(a), math.Abs(b))
}

// GIVEN every key round 3's pin recipe lowered for gpt-oss-120b's streaming operators (rotary,
// KV write, embedding gather, final norm, sampler, input preparation) at TP 1, 2, 4 and 8
// WHEN the forward role lowers the same counts, Layer 4 chooses and the motif builds its work
// THEN each launch's work vector equals the recipe's field by field (differential test against
// the frozen reference; the same launch count, in order).
func TestStreamingRolesMatchTheRound3Recipe(t *testing.T) {
	fx := r3.Load(t)
	ops := map[string]struct {
		role  string
		first int // compare only the first launches (the rest is another entry), 0: all
	}{
		"rope": {role: plan.RoleRotary}, "kv_write": {role: plan.RoleKVWrite},
		"head/embedding": {role: plan.RoleEmbedding, first: 1}, "head/final_norm": {role: plan.RoleFinalNorm},
		"head/sampler": {role: plan.RoleSampler}, "head/prepare_inputs": {role: plan.RolePrepareInputs},
	}
	n := 0
	for _, cfg := range fx.Configs {
		tp := cfg.TP
		H, V := int(cfg.Cfg["H"].(float64)), int(cfg.Cfg["V"].(float64))
		for _, lw := range cfg.Lowered {
			name := lw.Op
			if i := len("L:swa_moe/"); len(name) > i && name[:2] == "L:" {
				name = name[len(name)-len(lastSeg(name)):]
			}
			spec, ok := ops[name]
			if !ok {
				continue
			}
			l := plan.LoweredLayer{Role: spec.role, KernelImpl: row}
			l.Shape = plan.PrimitiveShape{Heads: nq / tp, KVHeads: max(nkv/tp, 1), HeadDim: dh, N: H, Format: units.QuantFormat{PayloadBits: 16}}
			if spec.role == plan.RoleKVWrite {
				l.KernelImpl = kvRow
			}
			if spec.role == plan.RoleSampler {
				l.Shape.N = V
			}
			p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, HostActions: plan.HostActions{Async: true, EagerAttention: plan.HostCount{Ops: 41}}}
			o, err := forward.New(p)
			if err != nil {
				t.Fatal(err)
			}
			k0, k1 := int(lw.Key[0]), int(lw.Key[1])
			c := op.Counts{Tokens: k0, Padded: k0, Requests: k0}
			if k1 == 1 {
				c.Launch = plan.LaunchPiecewise
			}
			switch spec.role {
			case plan.RoleKVWrite:
				if k1 == 1 {
					c.Launch = plan.LaunchGraph
				}
			case plan.RoleSampler:
				c = op.Counts{Requests: k1}
			case plan.RolePrepareInputs:
				c = op.Counts{Requests: k0, Tokens: k1}
			}
			probs, err := o.Counts(&o.Plan.Forward[0], &c, nil)
			if err != nil {
				t.Fatal(err)
			}
			var got []motif.Work
			rows := o.Rows()
			for i := range probs {
				q := dispatch.Query{Row: rows[probs[i].Row], Desc: probs[i].Desc}
				ch, err := chooser.Choose(&q, nil)
				if err != nil {
					t.Fatal(err)
				}
				if got, err = (motifs.Coster{}).CostAll(ch.Instance(), probs[i].Desc.Shape, probs[i].Load, facts.KernelFacts{}, nil, got); err != nil {
					t.Fatal(err)
				}
			}
			want := lw.Launches
			if spec.first > 0 {
				want = want[:spec.first]
			}
			if len(got) != len(want) {
				t.Fatalf("tp %d %s %v: %d launches, want %d", tp, lw.Op, lw.Key, len(got), len(want))
			}
			for i := range want {
				w := want[i].Work()
				if d := diff(got[i], w); d != "" {
					t.Fatalf("tp %d %s %v launch %d (%s): %s\n got %+v\nwant %+v", tp, lw.Op, lw.Key, i, want[i].Name, d, got[i], w)
				}
				n++
			}
		}
	}
	if n < 500 {
		t.Fatalf("compared %d launches; the fixture should give hundreds", n)
	}
}

func lastSeg(s string) string {
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] == '/' {
			return s[i+1:]
		}
	}
	return s
}

func diff(a, b motif.Work) string {
	f := func(n string, x, y float64) string {
		if rel(x, y) > 1e-12 {
			return n
		}
		return ""
	}
	for _, c := range [][3]any{
		{"Grid", a.Grid, b.Grid}, {"Occ", a.Occ, b.Occ}, {"Units", a.Units, b.Units}, {"CC", a.CC, b.CC}, {"SFU", a.SFU, b.SFU},
		{"HBM", a.HBM, b.HBM}, {"L2", a.L2, b.L2}, {"Dep", a.Dep, b.Dep}, {"Graph", a.Graph, b.Graph},
		{"PCIeBytes", a.PCIeBytes, b.PCIeBytes}, {"PCIeSteps", a.PCIeSteps, b.PCIeSteps}, {"HostOps", a.HostOps, b.HostOps},
		{"Skew", a.Skew, b.Skew}, {"ILP", a.ILP, b.ILP},
	} {
		if s := f(c[0].(string), c[1].(float64), c[2].(float64)); s != "" {
			return s
		}
	}
	if a != b {
		return "another field"
	}
	return ""
}
