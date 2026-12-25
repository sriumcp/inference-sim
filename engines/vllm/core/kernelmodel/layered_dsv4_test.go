package kernelmodel

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const dsv4ScenarioDoc = `kind: Scenario
name: parity
model: deepseek-v4-pro
engine: {kind: vllm}
cluster: {hardware: h200, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: parity
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {tp: 8, pp: 1, dp: 1}
    engine: {moe_backend: marlin, max_num_seqs: 512, max_num_batched_tokens: 512, enable_prefix_caching: false, max_model_len: 9472, kv_cache_dtype: fp8,
      compilation_config: {cudagraph_mode: FULL_DECODE_ONLY}}
`

func openDSV4(t *testing.T, doc string) *Model {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// GIVEN round 3's frozen step prices of DeepSeek-V4-Pro at TP 8 from both branches of its recipe
// (31 batches: decode, prefill, mixed): v0.25.1's, whose kernels the port lowers, and v0.21.0's,
// the one branch that counts the eager forward's Python host work (compilation mode NONE)
// WHEN the engine builds the layered core for the same deployment and prices each batch
// THEN, on round 3's stream structure (round3Streams), an eager step whose device time exceeds
// v0.21.0's host time is within 2.5% of v0.25.1's step (1% before DECODE_GAP §15; the composer's
// SM bound now keeps an 8192-token prefill's aux-stream kernels from overlapping kernels that fill
// the SMs); a host-bound eager step is within 1.5% of v0.21.0's, whose two extra RMSNorm calls a
// layer the pin fuses into mHC (about 1.0% of the step); and a graph-replayed decode departs from
// round 3 by at most 5%, where §15 corrects round 3 against measured timelines: FlashMLA's
// per-split fixed work, which round 3 omitted, makes every decode of at most 16 requests slower
// than round 3's, and the combine no longer reads splits of requests the scheduler leaves whole.
func TestLayeredDSV4StepMatchesTheRound3Recipe(t *testing.T) {
	Round3MarlinIssue(t)
	chain := csa.SinkhornChain
	csa.SinkhornChain = 4 // round 3's hand count of a hyper-connection round
	t.Cleanup(func() { csa.SinkhornChain = chain })
	round3Attributions(t)
	v25 := r3.LoadFile(t, "r3_dsv4_pro_fixture.json.gz").Configs[0].Steps
	v21 := r3.LoadFile(t, "r3_dsv4_pro_v21_fixture.json.gz").Configs[0].Steps
	m := openDSV4(t, dsv4ScenarioDoc)
	for i, st := range v25 {
		if oneTokenPrefillBatch(st.Batch) {
			continue // round 3 ran these eagerly; vLLM's dispatcher (and the core) a full decode graph
		}
		var reqs []kernel.ReqShape
		for _, b := range st.Batch {
			prompt := b[1] + b[0]
			if b[0] == 1 && b[1] > 0 {
				prompt = b[1]
			}
			reqs = append(reqs, kernel.ReqShape{Scheduled: b[0], Computed: b[1], PromptLen: prompt})
		}
		want, tol, which := st.T, 0.025, "v0.25.1"
		if st.Mode == "EAGER" && v21[i].H > st.T {
			want, tol, which = v21[i].T, 0.015, "v0.21.0"
		}
		graphed := st.Mode != "EAGER"
		if graphed {
			tol = 0.05
		}
		got := mustPrice(t, m, func(p *plan.PoolPlan) { round3Streams(p); round3Host(p) }, reqs)[0]
		e := got/want - 1
		t.Logf("%s B %d %v: got %.1f us want %.1f us (%s, %+.2f%%)", st.Mode, len(st.Batch), st.Batch[:min(2, len(st.Batch))], got*1e6, want*1e6, which, 100*e)
		if math.Abs(e) > tol {
			t.Errorf("%s B %d %v: %+.2f%% from round 3's %s step", st.Mode, len(st.Batch), st.Batch[:min(2, len(st.Batch))], 100*e, which)
		}
		if graphed && len(st.Batch) <= 16 && !(e > 0) {
			t.Errorf("%s B %d: %+.2f%% from round 3, yet round 3 omits FlashMLA's per-split fixed work", st.Mode, len(st.Batch), 100*e)
		}
	}
}

// round3Streams puts a DeepSeek-V4 plan back on round 3's stream structure, which the pin's lowering
// corrects (forward_dsv4.go): the indexer's scoring on the indexer's aux stream (round 3, after
// v0.21.0's indexer forward, which returned indexer_op's result) and the Marlin experts in the region
// of the shared expert's aux stream. The step prices nothing else differently.
func round3Streams(p *plan.PoolPlan) {
	for i := range p.Forward {
		switch l := &p.Forward[i]; l.Role {
		case plan.RoleSparseIndexer:
			l.Join, l.Stream, l.StreamMaxTokens = false, 1, 0
		case plan.RoleExperts:
			l.Join = false
		}
	}
}

// BenchmarkLayeredDSV4Step is one steady step of DeepSeek-V4-Pro's layered core (decode and mixed).
func BenchmarkLayeredDSV4Step(b *testing.B) { benchSteps(b, dsv4ScenarioDoc) }

func benchSteps(b *testing.B, doc string) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		b.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		b.Fatal(err)
	}
	for _, c := range []struct {
		name string
		reqs []kernel.ReqShape
	}{
		{"decode64", repeatReq(kernel.ReqShape{Scheduled: 1, Computed: 2000, PromptLen: 1024}, 64)},
		{"mixed", append(repeatReq(kernel.ReqShape{Scheduled: 1, Computed: 2000, PromptLen: 1024}, 32),
			kernel.ReqShape{Scheduled: 480, Computed: 512, PromptLen: 1024})},
	} {
		b.Run(c.name, func(b *testing.B) {
			m.StepTimeOfShapes(c.reqs)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				m.StepTimeOfShapes(c.reqs)
			}
		})
	}
}

func repeatReq(r kernel.ReqShape, n int) []kernel.ReqShape {
	out := make([]kernel.ReqShape, n)
	for i := range out {
		out[i] = r
	}
	return out
}

// BenchmarkLayeredMiniMaxStep is the same steps on MiniMax-M2.5's (the reference cost).
func BenchmarkLayeredMiniMaxStep(b *testing.B) { benchSteps(b, minimaxScenarioDoc) }

// GIVEN DeepSeek-V4-Pro's layered core, whose sparse-attention classes are remembered across steps
// by what they read of the step (op.ContextKeyer) and whose repeated layers are composed once per
// distinct segment
// WHEN one model prices a run of decode and mixed steps, contexts growing, twice over, and a fresh
// model prices each step alone
// THEN every price is the same: nothing remembered from another step changes a step's price.
func TestLayeredDSV4PricesDoNotDependOnEarlierSteps(t *testing.T) {
	var steps [][]kernel.ReqShape
	for _, ctx := range []int{900, 4100, 4101, 9000, 9001, 9064, 20000} { // the same counts, contexts growing
		d := repeatReq(kernel.ReqShape{Scheduled: 1, Computed: ctx, PromptLen: 1024}, 8)
		steps = append(steps, d, append(d[:len(d):len(d)], kernel.ReqShape{Scheduled: 200, Computed: ctx / 2, PromptLen: ctx}))
	}
	alone := make([]int64, len(steps))
	for i, s := range steps {
		alone[i] = openDSV4(t, dsv4ScenarioDoc).StepTimeOfShapes(s)
	}
	m := openDSV4(t, dsv4ScenarioDoc)
	for pass := 0; pass < 2; pass++ {
		for i, s := range steps {
			if got := m.StepTimeOfShapes(s); got != alone[i] {
				t.Fatalf("pass %d step %d: %d after earlier steps, %d alone", pass, i, got, alone[i])
			}
		}
	}
}

// BenchmarkLayeredDSV4StepGrowing is steady decode as a run sees it: 64 decoders whose contexts
// grow by one token a step (the context-keyed classes miss whenever a key moves).
func BenchmarkLayeredDSV4StepGrowing(b *testing.B) {
	dir := b.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(dsv4ScenarioDoc), 0o644); err != nil {
		b.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	m, err := Open("s.yaml", r)
	if err != nil {
		b.Fatal(err)
	}
	reqs := repeatReq(kernel.ReqShape{Scheduled: 1, Computed: 2000, PromptLen: 1024}, 64)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for j := range reqs {
			reqs[j].Computed = 2000 + i%4000
		}
		m.StepTimeOfShapes(reqs)
	}
}

// GIVEN DeepSeek-V4-Pro's context entries (compressors, indexer, sparse MLA, metadata) and steps
// that differ in one figure at a time (decode rows, their context, a prefill's prefix, query and
// rows, the launch)
// WHEN each entry states its context key (op.ContextKeyer) and lowers its problems for every step
// THEN two steps with the same key and launch lower the same problems: the key holds everything
// the entry reads, which is what lets the core reuse a class's priced terms across steps.
func TestDSV4ContextKeysHoldWhatTheEntriesRead(t *testing.T) {
	m := openDSV4(t, dsv4ScenarioDoc)
	low := m.Lowered()
	p := &low.Plan
	ls, err := layers(p)
	if err != nil {
		t.Fatal(err)
	}
	o := ls.Ops.(*forward.Lowerer)
	var shapes []op.Shape
	for _, launch := range []plan.Launch{plan.LaunchGraph, plan.LaunchEager} {
		for _, bd := range []int{0, 3, 40} {
			for _, ctx := range []int{900, 901, 4100, 4103, 9001} {
				for _, pf := range [][3]int{{}, {1, 202, 450}, {1, 202, 2050}, {1, 202, 4000}, {1, 330, 450}, {2, 202, 450}, {2, 101, 450}} {
					var s op.Shape
					s.Launch = launch
					s.Decodes.Count, s.Decodes.Context = bd, int64(bd*ctx)
					tok := bd
					for i := 0; i < pf[0]; i++ {
						s.Prefill = append(s.Prefill, kernel.ReqShape{Scheduled: pf[1], Computed: pf[2], PromptLen: pf[1] + pf[2]})
						tok += pf[1]
					}
					if tok == 0 {
						continue
					}
					s.Tokens, s.Padded, s.Requests = tok, tok, bd+pf[0]
					shapes = append(shapes, s)
				}
			}
		}
	}
	seen := map[string]bool{}
	checked := 0
	for i := range p.Forward {
		l := &p.Forward[i]
		if o.ContextClass(l) < 0 || seen[l.Role+fmt.Sprint(o.ContextClass(l))] {
			continue
		}
		seen[l.Role+fmt.Sprint(o.ContextClass(l))] = true
		byKey := map[string][]op.Problem{}
		for j := range shapes {
			k, ok := o.ContextKey(l, &shapes[j])
			if !ok {
				t.Fatalf("%s: no context key", l.Role)
			}
			probs, err := o.Context(l, &shapes[j], nil)
			if err != nil {
				t.Fatal(err)
			}
			id := fmt.Sprint(k, shapes[j].Launch)
			if prev, ok := byKey[id]; ok {
				checked++
				if !reflect.DeepEqual(prev, probs) {
					t.Fatalf("%s (layer %d): key %v gives two problem lists", l.Role, l.Layer, k)
				}
				continue
			}
			byKey[id] = probs
		}
	}
	if checked == 0 {
		t.Fatal("no two steps shared a key")
	}
}

// GIVEN DeepSeek-V4-Pro TP8 on the layered core (Marlin MXFP4 experts, the fp8 shared expert on an aux
// stream, the C4 layers' indexer on aux streams)
// WHEN the engine lowers its decoder layers and prices uniform decodes
// THEN every experts entry opens its own overlap region and no side-stream entry shares it (the
// Marlin MoE launch holds every SM's shared memory, so nothing of another stream is resident beside
// it); every indexer scoring entry runs on the default stream and opens a region (indexer_op runs
// after the aux streams' join); and so a decode is priced at least round 3's structure (credit is only
// taken away) and strictly above it at batches 1 and 8, and never above the all-default-stream price.
func TestDSV4MarlinAndIndexerScoringOverlapNoSideStream(t *testing.T) {
	m := openDSV4(t, dsv4ScenarioDoc)
	f := m.Lowered().Plan.Forward
	experts, scoring := 0, 0
	for i := range f {
		switch f[i].Role {
		case plan.RoleExperts, plan.RoleSparseIndexer:
			if f[i].Role == plan.RoleExperts {
				experts++
			} else {
				scoring++
			}
			if !f[i].Join || f[i].Stream != 0 {
				t.Fatalf("%s entry %d (layer %d): join %v, stream %d", f[i].Role, i, f[i].Layer, f[i].Join, f[i].Stream)
			}
			for j := i + 1; j < len(f) && !f[j].Join && f[j].Layer == f[i].Layer; j++ {
				if f[j].Stream != 0 {
					t.Fatalf("%s entry %d (layer %d) shares its region with %s on stream %d", f[i].Role, i, f[i].Layer, f[j].Role, f[j].Stream)
				}
			}
		}
	}
	if experts == 0 || scoring == 0 {
		t.Fatalf("%d experts entries, %d indexer scoring entries", experts, scoring)
	}
	steps := [][]ReqShape{uniformDecodes(1, 1500), uniformDecodes(8, 1500), uniformDecodes(64, 1500)}
	now := mustPrice(t, m, nil, steps...)
	r3 := mustPrice(t, m, round3Streams, steps...)
	serial := mustPrice(t, m, func(p *plan.PoolPlan) { eachEntry(p, "", func(l *plan.LoweredLayer) { l.Stream = 0 }) }, steps...)
	for i := range steps {
		if now[i] < r3[i]*(1-1e-12) || now[i] > serial[i]*(1+1e-12) {
			t.Errorf("decode %d: %.1f us, outside [round 3's %.1f, serial %.1f]", i, now[i]*1e6, r3[i]*1e6, serial[i]*1e6)
		}
	}
	for _, i := range []int{0, 1} {
		if now[i] <= r3[i] {
			t.Errorf("decode %d: %.1f us, not above round 3's structure %.1f us", i, now[i]*1e6, r3[i]*1e6)
		}
	}
}

// dropSideStreams removes every Forward entry on an auxiliary stream: the step as its default stream
// alone would run it (the critical stream of each region, with the side work gone).
func dropSideStreams(p *plan.PoolPlan) {
	out := p.Forward[:0]
	for _, l := range p.Forward {
		if l.Stream == 0 {
			out = append(out, l)
		}
	}
	p.Forward = out
}

// GIVEN DeepSeek-V4-Pro at TP 8 on the layered core and uniform decode steps across both stream
// thresholds of the pin (the shared expert's aux stream at <= 256 padded tokens, the attention input
// GEMMs' at <= 1024: forward_dsv4.go)
// WHEN the step is priced as lowered, with its side-stream work dropped (the default stream alone),
// and with every entry put on the default stream (serial)
// THEN no step is faster than its default stream alone or slower than its serial sum (overlap only
// hides side work, never default-stream work, and never costs more than running it in series); below
// the shared expert's threshold the overlap is strict (a step that hides nothing has lost its side
// streams); and above it the shared expert's lane prices as the default stream to the bit (vLLM runs
// it inline, runner/shared_experts.py:130-140@3b3ffc97), while at or below it moving that lane onto the
// default stream makes the step slower.
func TestDSV4StepLiesBetweenItsDefaultStreamAndItsSerialSum(t *testing.T) {
	m := openDSV4(t, dsv4ScenarioDoc)
	sizes := []int{1, 8, 64, 200, 256, 257, 300, 512}
	var steps [][]ReqShape
	for _, b := range sizes {
		steps = append(steps, uniformDecodes(b, 1500))
	}
	now := mustPrice(t, m, nil, steps...)
	alone := mustPrice(t, m, dropSideStreams, steps...)
	serial := mustPrice(t, m, func(p *plan.PoolPlan) { eachEntry(p, "", func(l *plan.LoweredLayer) { l.Stream = 0 }) }, steps...)
	sharedInline := mustPrice(t, m, func(p *plan.PoolPlan) {
		eachEntry(p, "", func(l *plan.LoweredLayer) {
			if l.Stream != 0 && l.StreamMaxTokens == 256 {
				l.Stream = 0
			}
		})
	}, steps...)
	for i, b := range sizes {
		t.Logf("B %d: default stream %.1f us, step %.1f us, serial %.1f us", b, alone[i]*1e6, now[i]*1e6, serial[i]*1e6)
		if now[i] < alone[i]*(1-1e-12) || now[i] > serial[i]*(1+1e-12) {
			t.Errorf("B %d: %.1f us outside [default stream %.1f, serial %.1f]", b, now[i]*1e6, alone[i]*1e6, serial[i]*1e6)
		}
		if b <= 256 {
			if !(now[i] < serial[i]) {
				t.Errorf("B %d: %.1f us, no overlap against serial %.1f us", b, now[i]*1e6, serial[i]*1e6)
			}
			if !(sharedInline[i] > now[i]) {
				t.Errorf("B %d: the shared expert inline %.1f us is not slower than on its stream %.1f us", b, sharedInline[i]*1e6, now[i]*1e6)
			}
		} else if sharedInline[i] != now[i] {
			t.Errorf("B %d (above 256): the shared expert's lane moves the step (%.3f vs %.3f us)", b, sharedInline[i]*1e6, now[i]*1e6)
		}
	}
}

// GIVEN DeepSeek-V4-Pro at TP 8 on the layered core, and the same plan with each C4 attention
// input GEMM on its third stream (indexer weights_proj, cuBLAS) copied once more, onto a stream of
// its own beside it, or onto the default stream
// WHEN uniform decode steps are priced
// THEN at batch 1, where the region's kernels hold few SMs, the copy beside hides under the
// critical lane and the step does not move, while the copy inline lengthens it; at batch 256,
// where the region's kernels already hold more SM time than its critical lane lasts, the copy
// beside lengthens the step as much as inline does (concurrent kernels share the SMs: the
// composer's resource bound, compose.Program.segmentCost; which stream runs it no longer matters).
func TestDSV4SideStreamKernelsShareTheSMs(t *testing.T) {
	m := openDSV4(t, dsv4ScenarioDoc)
	steps := [][]ReqShape{uniformDecodes(1, 1000), uniformDecodes(256, 1000)}
	copies := func(stream int) func(*plan.PoolPlan) {
		return func(p *plan.PoolPlan) {
			out := make([]plan.LoweredLayer, 0, len(p.Forward)+64)
			for _, l := range p.Forward {
				out = append(out, l)
				if l.Stream == 2 && l.Role == plan.RoleLinear {
					c := l
					c.Stream, c.Join = stream, false
					out = append(out, c)
				}
			}
			p.Forward = out
		}
	}
	now := mustPrice(t, m, nil, steps...)
	beside := mustPrice(t, m, copies(5), steps...)
	inline := mustPrice(t, m, copies(0), steps...)
	t.Logf("step: as lowered %.1f / %.1f us, copy beside %.1f / %.1f us, copy inline %.1f / %.1f us",
		now[0]*1e6, now[1]*1e6, beside[0]*1e6, beside[1]*1e6, inline[0]*1e6, inline[1]*1e6)
	if beside[0] != now[0] || !(inline[0] > now[0]) {
		t.Errorf("batch 1: copy beside %.3f us, inline %.3f us; want the plan's %.3f us and above it", beside[0]*1e6, inline[0]*1e6, now[0]*1e6)
	}
	if !(beside[1] > now[1]) || math.Abs(beside[1]-inline[1]) > 1e-12*inline[1] {
		t.Errorf("batch 256: copy beside %.3f us, want above the plan's %.3f us and equal to inline %.3f us", beside[1]*1e6, now[1]*1e6, inline[1]*1e6)
	}
}
