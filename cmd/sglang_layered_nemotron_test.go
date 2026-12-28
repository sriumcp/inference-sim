// EXPERIMENTAL (DESIGN_R4 §2): the SGLang layered core over Nemotron-H (Nemotron-3 Super, #3179).

package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"

	sgldispatch "github.com/inference-sim/inference-sim/engines/sglang/kernels/dispatch"
	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

const sglLayeredNemotron = "nemotron-3-super-bf16-h200-tp8-sglang.yaml"

// nemotronLayered is the Nemotron pool's layered kernel, the plan's forward filtered by keep (nil keeps all).
func nemotronLayered(t *testing.T, keep func(l *plan.LoweredLayer) bool) (*plan.PoolPlan, kernel.Kernel) {
	t.Helper()
	in, k := sglangPoolOf(t, sglLayeredNemotron, "layered")
	if keep != nil {
		var f []plan.LoweredLayer
		for i := range in.Lowered.Plan.Forward {
			if keep(&in.Lowered.Plan.Forward[i]) {
				f = append(f, in.Lowered.Plan.Forward[i])
			}
		}
		in.Lowered.Plan.Forward = f
	}
	l, err := sglangLayeredKernel(in, k, sglangLayers{Rules: sgldispatch.Set, Facts: sgldispatch.Facts{Next: motifs.FactFree{}},
		Aliases: sglanglower.LayeredAliases(), RoleAliases: sglanglower.LayeredRoleAliases()})
	if err != nil {
		t.Fatal(err)
	}
	return &in.Lowered.Plan, l
}

// GIVEN Nemotron-3 Super at tp 8 on SGLang under the layered core
// WHEN the pool is lowered
// THEN every layer of the stack has its mixer: one Mamba2 core and gated norm per Mamba layer, one
// attention per attention layer, one routed-experts entry per MoE layer, on the alternate stream with
// its router and latent projection while the shared expert stays on the main stream; every role is in
// the closed vocabulary and every alias the roles reach is a row of the plan.
func TestSGLangLayeredNemotronPlanIsComplete(t *testing.T) {
	p, _ := nemotronLayered(t, nil)
	if len(p.Forward) == 0 || !p.HostActions.Async || len(p.Launches) != 0 {
		t.Fatalf("forward %d entries, host %+v, launches %d", len(p.Forward), p.HostActions, len(p.Launches))
	}
	roles := map[string]bool{}
	for _, r := range plan.ForwardRoles {
		roles[r] = true
	}
	byLayer := map[int]map[string]int{}
	for _, l := range p.Forward {
		if !roles[l.Role] {
			t.Fatalf("entry role %q is not in plan.ForwardRoles", l.Role)
		}
		if byLayer[l.Layer] == nil {
			byLayer[l.Layer] = map[string]int{}
		}
		byLayer[l.Layer][l.Role]++
		if l.Role == plan.RoleExperts || l.Role == plan.RoleRouter {
			if l.Stream != 1 {
				t.Errorf("layer %d %s on stream %d, want the alternate stream", l.Layer, l.Role, l.Stream)
			}
		}
	}
	var mamba, attn, moe int
	for layer, r := range byLayer {
		kinds := 0
		if r[plan.RoleMamba2Core] > 0 {
			kinds++
			mamba++
			if r[plan.RoleMamba2Core] != 1 || r[plan.RoleMamba2Norm] != 1 {
				t.Errorf("layer %d: %d Mamba2 cores, %d gated norms", layer, r[plan.RoleMamba2Core], r[plan.RoleMamba2Norm])
			}
		}
		if r[plan.RoleAttention] > 0 {
			kinds++
			attn++
		}
		if r[plan.RoleExperts] > 0 {
			kinds++
			moe++
		}
		if kinds > 1 {
			t.Errorf("layer %d has %d mixers: %v", layer, kinds, r)
		}
	}
	// Nemotron-3 Super's hybrid_override_pattern: 40 Mamba, 8 attention and 40 MoE layers.
	if mamba != 40 || attn != 8 || moe != 40 {
		t.Errorf("%d Mamba, %d attention, %d MoE layers; want 40, 8, 40", mamba, attn, moe)
	}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
	ex := &plan.LoweredLayer{Role: plan.RoleExperts}
	for from := range o.RoleAliases[plan.RoleExperts] {
		if _, err := o.RowIn(ex, from[0], from[1]); err != nil {
			t.Errorf("experts alias %v: %v", from, err)
		}
	}
	// the bf16 FlashInfer CUTLASS experts' alias resolves on this plan (Kimi's states no such row)
	if _, err := o.RowFor("flashinfer", "cutlass_fused_moe"); err != nil {
		t.Errorf("the FlashInfer CUTLASS alias: %v", err)
	}
}

// GIVEN the layered core over the Nemotron pool
// WHEN decode batches grow and contexts lengthen, and prefill chunks grow
// THEN every step costs time, a step never gets cheaper with more requests, more context or more
// prefill tokens (within one all-reduce backend), and the composed step never exceeds the serial sum
// of its terms.
func TestSGLangLayeredNemotronStepLaws(t *testing.T) {
	for _, name := range []string{sglLayeredNemotron, "nemotron-3-super-bf16-b200-tp8-sglang.yaml", "nemotron-3-super-nvfp4-b200-tp8-sglang.yaml"} {
		t.Run(name, func(t *testing.T) { nemotronStepLaws(t, name) })
	}
}

func nemotronStepLaws(t *testing.T, name string) {
	_, _, l := sglangLayeredOf(t, name)
	for _, ctx := range []int{1024, 8192, 8704} {
		prev := kernel.StepEstimate{}
		for _, b := range []int{1, 2, 4, 8, 16, 64} {
			e := l.StepTime(decodeBatch(b, ctx))
			if e.Overlap <= 0 || e.Overlap > e.NoOverlap {
				t.Fatalf("decode b %d ctx %d: overlap %v, serial %v", b, ctx, e.Overlap, e.NoOverlap)
			}
			if e.Overlap < prev.Overlap {
				t.Fatalf("decode ctx %d: %d requests %v < fewer requests %v", ctx, b, e.Overlap, prev.Overlap)
			}
			prev = e
		}
	}
	for _, b := range []int{1, 16} {
		if s, l2 := l.StepTime(decodeBatch(b, 1024)), l.StepTime(decodeBatch(b, 8704)); l2.Overlap < s.Overlap {
			t.Fatalf("decode b %d: a longer context is cheaper (%v < %v)", b, l2.Overlap, s.Overlap)
		}
	}
	// Monotone within each all-reduce regime: at 2049 tokens FlashInfer's fused all-reduce gives way to
	// NCCL's (the fusion's 2048-token limit), a backend switch that may cost less.
	for _, regime := range [][]int{{1, 512, 2048}, {2049, 4096, 8192, 16384}} {
		prev := kernel.StepEstimate{}
		for _, n := range regime {
			e := l.StepTime(prefillBatch(n))
			if e.Overlap <= 0 || e.Overlap > e.NoOverlap || e.Overlap < prev.Overlap {
				t.Fatalf("prefill %d tokens %+v after %+v", n, e, prev)
			}
			prev = e
		}
	}
}

// GIVEN the Nemotron pool with its attention layers removed (Mamba2 mixers and MoE only)
// WHEN decode steps of the same requests run at any context
// THEN the step's cost is the same at every context (the state update is constant work per request,
// priced from the decoder count alone, DESIGN_R4 §2.9), while the whole model's decode does read the
// context through its attention layers.
func TestSGLangLayeredNemotronMambaDecodeIsFlatInContext(t *testing.T) {
	_, noAttn := nemotronLayered(t, func(l *plan.LoweredLayer) bool { return l.Role != plan.RoleAttention })
	_, all := nemotronLayered(t, nil)
	for _, b := range []int{1, 8, 64} {
		base := noAttn.StepTime(decodeBatch(b, 512))
		for _, ctx := range []int{4096, 32768} {
			if e := noAttn.StepTime(decodeBatch(b, ctx)); e.Overlap != base.Overlap || e.NoOverlap != base.NoOverlap {
				t.Fatalf("decode b %d: ctx %d costs %+v, ctx 512 %+v", b, ctx, e, base)
			}
		}
		if s, l := all.StepTime(decodeBatch(b, 512)), all.StepTime(decodeBatch(b, 32768)); l.NoOverlap <= s.NoOverlap {
			t.Fatalf("decode b %d: the attention layers read no context (%v, %v)", b, s.NoOverlap, l.NoOverlap)
		}
	}
}

// GIVEN the Nemotron pool with the radix cache on, or with speculative decoding
// WHEN the pool is lowered for the layered core
// THEN the lowering refuses it naming what is not lowered, rather than pricing a different forward.
func TestSGLangLayeredNemotronRefusesWhatItDoesNotLower(t *testing.T) {
	for name, edit := range map[string][2]string{
		"radix cache": {"disable_radix_cache: true", "disable_radix_cache: false"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := sglangLowerErr(t, sglLayeredNemotron, edit); err == nil || !strings.Contains(err.Error(), "radix") {
				t.Fatalf("lowered with %s: %v", name, err)
			}
		})
	}
}

// sglangLowerErr lowers the scenario of sglLayeredDir with edit's first string replaced by its second,
// returning the error opening or lowering it gives.
func sglangLowerErr(t *testing.T, name string, edit [2]string) error {
	t.Helper()
	data, err := runData()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, name))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), edit[0]) {
		t.Fatalf("%s holds no %q", name, edit[0])
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(strings.Replace(string(b), edit[0], edit[1], 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	r := sglangRepos(dir, data)
	in, err := latencykernel.OpenInputs("s.yaml", r, 0)
	if err != nil {
		return err
	}
	if in.Lowered == nil {
		_, err = r.Lower(in)
	}
	return err
}

// GIVEN the Nemotron and Kimi pools on the same scheduler and worker code
// WHEN their host actions are stated
// THEN Nemotron's per-step chain is Kimi's plus the hybrid backend's Mamba metadata replay (3 ops, 4 views,
// 18 frames), and it states no piecewise-graph pieces (its prefill runs eager whole).
func TestSGLangLayeredNemotronHostAddsTheMambaMetadata(t *testing.T) {
	p, _ := nemotronLayered(t, nil)
	kimi, _ := sglangPool(t, "layered")
	n, k := p.HostActions, kimi.Lowered.Plan.HostActions
	if want := k.Chain.Add(plan.HostCount{Ops: 3, Views: 4, Frames: 18}); n.Chain != want {
		t.Errorf("chain %+v, want Kimi's %+v plus the metadata: %+v", n.Chain, k.Chain, want)
	}
	if n.Pieces != 0 || n.PieceGlue != (plan.HostCount{}) {
		t.Errorf("pieces %d, glue %+v", n.Pieces, n.PieceGlue)
	}
}

const sglLayeredNemotronMTP = "nemotron-3-super-bf16-h200-tp8-sglang-mtp.yaml"

// GIVEN Nemotron-3-Super under SGLang's MTP (EAGLE chain of 3, 4-row verifies) on the layered core
// WHEN verify steps of b requests are priced, listed and by width totals, beside the same deployment
// without speculation
// THEN each prices, listed and by totals alike (the fast path's spec width totals); a verify step costs
// more than the plain one-token decode of the same requests (it verifies 4 rows, commits the Mamba state
// and runs the drafter's 3 passes) and never less with more requests; and a prefill step costs at least
// the plain one (the drafter's extend over the prompt rides on it).
func TestSGLangLayeredNemotronMTPStepLaws(t *testing.T) {
	for _, names := range [][2]string{{sglLayeredNemotronMTP, sglLayeredNemotron},
		{"nemotron-3-super-bf16-b200-tp8-sglang-mtp.yaml", "nemotron-3-super-bf16-b200-tp8-sglang.yaml"},
		{"nemotron-3-super-nvfp4-b200-tp8-sglang-mtp.yaml", "nemotron-3-super-nvfp4-b200-tp8-sglang.yaml"}} {
		t.Run(names[0], func(t *testing.T) { nemotronMTPStepLaws(t, names[0], names[1]) })
	}
}

func nemotronMTPStepLaws(t *testing.T, mtp, plain string) {
	_, _, l := sglangLayeredOf(t, mtp)
	_, _, base := sglangLayeredOf(t, plain)
	const ctx, w = 8400, 4
	var prev time.Duration
	for _, b := range []int{1, 2, 3, 8, 16, 32} {
		var listed kernel.Batch
		var tot kernel.DecodeTotals
		for range b {
			listed.Reqs = append(listed.Reqs, kernel.ReqShape{Scheduled: w, Computed: ctx, PromptLen: 8192})
			tot.AddRows(ctx, w, nil)
		}
		e := l.StepTime(listed)
		if e.Overlap <= 0 || e.Overlap > e.NoOverlap {
			t.Fatalf("verify b %d: overlap %v, serial %v", b, e.Overlap, e.NoOverlap)
		}
		if got := l.StepTime(kernel.Batch{Decodes: tot}); got.Overlap != e.Overlap {
			t.Fatalf("verify b %d: totals %v, listed %v", b, got.Overlap, e.Overlap)
		}
		if p := base.StepTime(decodeBatch(b, ctx)); e.Overlap <= p.Overlap {
			t.Fatalf("verify b %d: %v, no more than the plain decode %v", b, e.Overlap, p.Overlap)
		}
		if e.Overlap < prev {
			t.Fatalf("verify b %d: %v < fewer requests %v", b, e.Overlap, prev)
		}
		prev = e.Overlap
	}
	if s, p := l.StepTime(prefillBatch(8192)), base.StepTime(prefillBatch(8192)); s.Overlap < p.Overlap {
		t.Fatalf("prefill: %v under the plain %v", s.Overlap, p.Overlap)
	}
}
