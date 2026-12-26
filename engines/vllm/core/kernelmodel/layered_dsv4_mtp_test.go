package kernelmodel

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const draftScenarioDoc = `kind: Scenario
name: parity
model: MODEL
engine: {kind: vllm}
cluster: {hardware: HARDWARE, nodes: 1, gpus_per_node: 8}
coefficients: [cost-model-primitives, cost-model-collectives, cost-model-host-overheads, cost-model-attention, cost-model-recurrent, cost-model-memory]
---
kind: Deployment
name: parity
pricing: {core: layered}
pools:
  - role: colocated
    nodes: 1
    parallel: {PARALLEL}
    engine: {max_num_seqs: 512, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 2048, enable_prefix_caching: false, max_model_len: 9472, kv_cache_dtype: fp8ENGINE}
`

func draftDoc(model, hardware, parallel, engine string) string {
	return strings.NewReplacer("MODEL", model, "HARDWARE", hardware, "PARALLEL", parallel, "ENGINE", engine).Replace(draftScenarioDoc)
}

func openErr(t *testing.T, doc string) error {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	r := DefaultRepos()
	r.Scenarios = dir
	_, err := Open("s.yaml", r)
	return err
}

func listedVerifies(n, width, computed int) []ReqShape {
	reqs := make([]ReqShape, n)
	for i := range reqs {
		reqs[i] = kernel.ReqShape{Scheduled: width, Computed: computed, PromptLen: computed}
	}
	return reqs
}

const tp8 = "tp: 8, pp: 1, dp: 1"

func spec(k string) string { return ", speculative_config: {method: mtp, num_spec_tokens: " + k + "}" }

// GIVEN DeepSeek-V4-Pro drafting with its own layer on each release's layer and both GPU families
// WHEN a prompt chunk and a steady step are priced with no drafts, one and two
// THEN each drafted token costs time; on a prompt chunk the first pass, which runs every scheduled token, costs more than the
// second, which runs one token a request; and the whole of drafting stays below the target's own pass, one layer against 61.
func TestDSV4DraftingAddsAPassPerToken(t *testing.T) {
	for _, hw := range []string{"h200", "b200"} {
		for _, build := range []string{"", ", vllm_build: deepseek-v4-v0.21", ", vllm_build: deepseek-v4-v0.20"} {
			if hw == "h200" {
				build += ", moe_backend: marlin"
			}
			price := func(engine string, steps ...[]ReqShape) []float64 {
				return mustPrice(t, openDSV4(t, draftDoc("deepseek-v4-pro", hw, tp8, build+engine)), nil, steps...)
			}
			chunk := prefills(1, 2048)
			none, one, two := price("", chunk, listedVerifies(8, 1, 4000)), price(spec("1"), chunk, listedVerifies(8, 2, 4000)), price(spec("2"), chunk, listedVerifies(8, 3, 4000))
			for i, what := range []string{"prompt chunk", "steady step"} {
				if !(none[i] < one[i] && one[i] < two[i] && two[i] < 2*none[i]) {
					t.Errorf("%s%s, %s: %g s undrafted, %g with one draft, %g with two", hw, build, what, none[i], one[i], two[i])
				}
			}
			if first, second := one[0]-none[0], two[0]-one[0]; second >= first {
				t.Errorf("%s%s: the pass over the chunk costs %g s, the pass over its last token %g", hw, build, first, second)
			}
		}
	}
}

// GIVEN a pool that drafts two tokens
// WHEN 1, 8 and 64 requests verify three tokens each
// THEN the step costs more than the same requests decoding one token in a pool that drafts nothing, and less than three such
// steps: a verify is one pass on the decode path.
func TestADSV4VerifyIsCheaperThanTheStepsItReplaces(t *testing.T) {
	for _, hw := range []string{"b200", "b300"} {
		drafting, plain := openDSV4(t, draftDoc("deepseek-v4-pro", hw, tp8, spec("2"))), openDSV4(t, draftDoc("deepseek-v4-pro", hw, tp8, ""))
		for _, n := range []int{1, 8, 64} {
			verify, decode := mustPrice(t, drafting, nil, listedVerifies(n, 3, 8000))[0], mustPrice(t, plain, nil, listedVerifies(n, 1, 8000))[0]
			if !(decode < verify && verify < 3*decode) {
				t.Errorf("%s, %d requests: a verify of three costs %g s, one token %g", hw, n, verify, decode)
			}
		}
	}
}

// GIVEN one deployment with graphs for its decode steps alone and one with piecewise graphs beside them
// WHEN the same verify is priced
// THEN it is dearer in the first: the target replays the same full graph in both, but the draft layer has no graph in the
// first and launches every kernel from Python.
func TestTheDSV4DraftLayerIsEagerWithoutPiecewiseGraphs(t *testing.T) {
	step := listedVerifies(4, 3, 2000)
	price := func(mode, k string) float64 {
		return mustPrice(t, openDSV4(t, draftDoc("deepseek-v4-pro", "b200", tp8, k+", compilation_config: {cudagraph_mode: "+mode+"}")), nil, step)[0]
	}
	if a, b := price("FULL_DECODE_ONLY", spec("2")), price("FULL_AND_PIECEWISE", spec("2")); a <= b {
		t.Errorf("the drafted verify costs %g s with decode graphs alone, %g with piecewise graphs too", a, b)
	}
	decode := listedVerifies(4, 1, 2000)
	undrafted := func(mode string) float64 {
		return mustPrice(t, openDSV4(t, draftDoc("deepseek-v4-pro", "b200", tp8, ", compilation_config: {cudagraph_mode: "+mode+"}")), nil, decode)[0]
	}
	if a, b := undrafted("FULL_DECODE_ONLY"), undrafted("FULL_AND_PIECEWISE"); a != b {
		t.Errorf("an undrafted decode costs %g s and %g; the comparison above measures more than the drafter", a, b)
	}
}

// GIVEN what the draft layer is not lowered for
// WHEN the layered core opens the scenario
// THEN it is refused by name, never priced as something else.
func TestDSV4DraftingRefusesWhatItDoesNotLower(t *testing.T) {
	doc := draftDoc("deepseek-v4-pro", "b200", "tp: 1, pp: 1, dp: 8, enable_expert_parallel: true", spec("2"))
	if err := openErr(t, doc); err == nil || !strings.Contains(err.Error(), "draft layer") {
		t.Errorf("drafting across data-parallel ranks: %v", err)
	}
}

// GIVEN Kimi-K2.5's NVFP4 checkpoint on four and eight GPUs of one tensor-parallel group
// WHEN its experts are split among the ranks whole (expert parallelism) or each cut across them
// THEN each rank holds the same share of the experts' weights either way, a prompt chunk is no slower with whole experts,
// whose multiplies are fewer and larger, and every other entry of the forward is the same launch.
func TestKimiExpertParallelismChangesTheExpertsAlone(t *testing.T) {
	for _, hw := range []string{"b200", "b300"} {
		for _, tp := range []string{"4", "8"} {
			cut := openDSV4(t, draftDoc("kimi-k2.5-nvfp4", hw, "tp: "+tp+", pp: 1, dp: 1", ""))
			whole := openDSV4(t, draftDoc("kimi-k2.5-nvfp4", hw, "tp: "+tp+", pp: 1, dp: 1, enable_expert_parallel: true", ""))
			step := prefills(1, 8000)
			if a, b := mustPrice(t, whole, nil, step)[0], mustPrice(t, cut, nil, step)[0]; a >= b {
				t.Errorf("%s, %s GPUs: whole experts %g s, cut experts %g", hw, tp, a, b)
			}
			a, b := whole.Lowered().Plan.Forward, cut.Lowered().Plan.Forward
			if len(a) != len(b) {
				t.Fatalf("%s, %s GPUs: %d entries with whole experts, %d with cut ones", hw, tp, len(a), len(b))
			}
			for i := range a {
				held := func(l *plan.LoweredLayer) int { return l.Shape.N * l.Shape.Experts / max(l.Shape.KVHeads, 1) }
				if a[i].Role == plan.RoleExperts && held(&a[i]) != held(&b[i]) {
					t.Errorf("%s, %s GPUs: a rank holds %d rows of whole experts and %d of cut ones", hw, tp, held(&a[i]), held(&b[i]))
				}
				if a[i].Role != plan.RoleExperts && (a[i].Role != b[i].Role || a[i].Shape != b[i].Shape) {
					t.Errorf("%s, %s GPUs: entry %d is %s %+v, and %s %+v", hw, tp, i, a[i].Role, a[i].Shape, b[i].Role, b[i].Shape)
				}
			}
		}
	}
}

// GIVEN Kimi-K2.5's NVFP4 checkpoint with its experts spread over eight data-parallel ranks
// WHEN one rank's step is priced as its group hands the experts more tokens
// THEN the step grows with the group's tokens, and unlike the tensor-parallel group's it cannot be priced without them moving.
func TestKimiExpertsAcrossRanksRunTheGroupsTokens(t *testing.T) {
	m := openDSV4(t, draftDoc("kimi-k2.5-nvfp4", "b200", "tp: 1, pp: 1, dp: 8, enable_expert_parallel: true", ""))
	low := m.Lowered()
	c, err := m.layered.core(clonePlan(&low.Plan))
	if err != nil {
		t.Fatal(err)
	}
	last := 0.0
	for _, group := range []int{512, 2048, 8192, 32768} {
		got := c.StepTime(kernel.Batch{Reqs: prefills(1, 512), GroupTokens: group}).Overlap.Seconds()
		if got <= last {
			t.Errorf("a group of %d tokens costs %g s, a smaller one %g", group, got, last)
		}
		last = got
	}
	without := mustPrice(t, m, func(p *plan.PoolPlan) {
		eachEntry(p, plan.RoleMoEDispatch, func(l *plan.LoweredLayer) { l.Shape.N /= 2 })
	}, prefills(1, 4096))[0]
	if with := mustPrice(t, m, nil, prefills(1, 4096))[0]; with <= without {
		t.Errorf("the dispatch of the whole hidden states costs %g s, of half %g", with, without)
	}
}

// GIVEN Kimi-K2.5 on Blackwell, int4 and NVFP4, its experts cut across the ranks of one tensor-parallel group
// WHEN its layers are lowered to kernels, inside a graph of either kind
// THEN the experts are one FlashInfer call a layer, which routes the tokens itself: no top-k of vLLM's runs and nothing packs its choice.
func TestKimiOnFlashInferRoutesInsideTheExpertsCall(t *testing.T) {
	for _, name := range []string{"kimi-k2.5", "kimi-k2.5-nvfp4"} {
		m := openDSV4(t, strings.Replace(draftDoc(name, "b200", tp8, ""), ", kv_cache_dtype: fp8", "", 1))
		low := m.Lowered()
		ls, err := layers(&low.Plan)
		if err != nil {
			t.Fatal(err)
		}
		o := ls.Ops.(*forward.Lowerer)
		for _, launch := range []plan.Launch{plan.LaunchGraph, plan.LaunchPiecewise} {
			calls, c := 0, op.Counts{Tokens: 1024, Requests: 8, Padded: 1024, Launch: launch}
			for i := range low.Plan.Forward {
				l := &low.Plan.Forward[i]
				if l.Role != plan.RoleExperts {
					continue
				}
				calls++
				problems, err := o.Counts(l, &c, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(problems) != 1 || problems[0].Desc.Kind != dispatch.ProblemGroupedGEMM {
					t.Fatalf("%s, layer %d: the experts launch %+v", name, l.Layer, problems)
				}
			}
			if calls == 0 {
				t.Errorf("%s: no experts were lowered", name)
			}
		}
	}
}

// GIVEN DeepSeek-V4-Pro servers of each release on Blackwell that differ in one setting: graphs for decode steps alone, or
// piecewise graphs too, which reach 2,048 tokens
// WHEN a step that mixes a decode with a short prompt is priced, and one whose prompt chunk is past the graphs' reach
// THEN in the short one the layers' Python costs time with piecewise graphs, the attention op's, but under a fifth of what it
// costs without them; the long one runs that Python on both servers and costs the same.
func TestDSV4PaysInPiecewiseGraphsForTheAttentionOpAlone(t *testing.T) {
	for _, build := range []string{"", ", vllm_build: deepseek-v4-v0.21", ", vllm_build: deepseek-v4-v0.20"} {
		open := func(mode string) *Model {
			return openDSV4(t, draftDoc("deepseek-v4-pro", "b200", tp8, build+", compilation_config: {cudagraph_mode: "+mode+"}"))
		}
		eager, pieces := open("FULL_DECODE_ONLY"), open("FULL_AND_PIECEWISE")
		short, long := append(listedVerifies(1, 1, 2000), prefills(1, 32)...), prefills(1, 4096)
		a, b := mustPrice(t, eager, nil, short, long), mustPrice(t, pieces, nil, short, long)
		// python is what the layers' Python adds to the short step.
		python := func(m *Model, with float64) float64 {
			return with - mustPrice(t, m, func(p *plan.PoolPlan) {
				eachEntry(p, plan.RoleEagerHost, func(l *plan.LoweredLayer) { l.EagerHost = nil })
			}, short)[0]
		}
		if whole, op := python(eager, a[0]), python(pieces, b[0]); op <= 0 || op >= whole/5 {
			t.Errorf("%q: the layers' Python adds %g s to a short mixed step without piecewise graphs and %g with them", build, whole, op)
		}
		if d := b[1]/a[1] - 1; d < -1e-9 || d > 1e-9 {
			t.Errorf("%q: a chunk past the graphs costs %g s on one server and %g on the other", build, a[1], b[1])
		}
	}
}

// GIVEN DeepSeek-V4-Pro verifying one draft a request, all passes captured
// WHEN the plan states that the host starts on the next step only after the verify, and that it then also issues the
// drafter's first pass kernel by kernel
// THEN a steady step costs more with the wait, by less than the step itself, more again with the launches, by at most
// their time; host work shorter than that first pass stays hidden beside it; and a prompt chunk, which no graph holds, costs the same.
func TestAHostThatAwaitsTheVerifyDelaysTheNextStep(t *testing.T) {
	const issue, brief = 5 * time.Millisecond, time.Microsecond
	m := openDSV4(t, draftDoc("deepseek-v4-pro", "b200", tp8, spec("1")))
	price := func(awaits, uncaptured, idle bool, issue time.Duration) (steady, chunk float64) {
		low := m.Lowered()
		p := clonePlan(&low.Plan)
		if idle {
			p.HostActions.Chain, p.HostActions.ChainPerRequest = plan.HostCount{}, plan.HostCount{}
			p.HostActions.Update, p.HostActions.UpdatePerRequest = plan.HostCount{}, plan.HostCount{}
		}
		p.Drafts.HostAwaitsVerify, p.Drafts.FirstPassUncaptured = awaits, uncaptured
		c, err := m.layered.core(p)
		if err != nil {
			t.Fatal(err)
		}
		c.IssuesFirstPass(issue)
		at := func(reqs []ReqShape) float64 { return c.StepTime(kernel.Batch{Reqs: reqs}).Overlap.Seconds() }
		return at(listedVerifies(8, 2, 4000)), at(prefills(1, 2048))
	}
	base, chunk := price(false, false, false, issue)
	waits, waitsChunk := price(true, false, false, issue)
	issues, issuesChunk := price(true, true, false, issue)
	if waits <= base || waits >= 2*base {
		t.Errorf("a steady step: %g s, %g where the host awaits its verify", base, waits)
	}
	if issues <= waits || issues-waits > issue.Seconds()*1.001 {
		t.Errorf("a steady step: %g s, %g where the host also issues the first pass in %v", waits, issues, issue)
	}
	idle, _ := price(false, false, true, brief)
	if hidden, _ := price(true, true, true, brief); hidden != idle {
		t.Errorf("a host with a microsecond of work, which the drafter's first pass hides: %g s, %g where it awaits the verify", idle, hidden)
	}
	if chunk != waitsChunk || chunk != issuesChunk {
		t.Errorf("a prompt chunk: %g s, then %g and %g", chunk, waitsChunk, issuesChunk)
	}
}

// GIVEN a speculating pool WHEN its engine settles each verify outside its graphs THEN a step that verifies costs the same
// amount more for one request as for many, and a prompt chunk, which verifies nothing, costs the same.
func TestSettlingAVerifyIsChargedToTheStepsThatVerify(t *testing.T) {
	m := openDSV4(t, draftDoc("deepseek-v4-pro", "b200", tp8, spec("1")))
	price := func(settles bool, reqs []ReqShape) float64 {
		low := m.Lowered()
		p := clonePlan(&low.Plan)
		p.Drafts.SettlesOnDevice = settles
		return corePrice(t, m, p, reqs)
	}
	extra := func(reqs []ReqShape) float64 { return price(true, reqs) - price(false, reqs) }
	few, many := extra(listedVerifies(1, 2, 4000)), extra(listedVerifies(32, 2, 4000))
	if few <= 0 || math.Abs(many-few) > 2e-9 {
		t.Errorf("settling a verify adds %g s to a step of 1 request, %g to one of 32", few, many)
	}
	if x := extra(prefills(1, 2048)); x != 0 {
		t.Errorf("settling a verify adds %g s to a prompt chunk", x)
	}
}

// GIVEN engine builds the registry states a launch share for (1.27, 1 and 0.68 of the timed launches' time) WHEN a decode step
// is priced THEN the step is cheaper the smaller the share, in proportion to it, a plan that names no build launches as the
// kernels were timed, and a build the registry does not state is refused by name.
func TestTheStepFollowsTheLaunchTimeOfTheEngineBuild(t *testing.T) {
	m := openDSV4(t, dsv4ScenarioDoc)
	under := func(build string) *plan.PoolPlan {
		low := m.Lowered()
		p := clonePlan(&low.Plan)
		p.Host.Build = build
		return p
	}
	price := func(build string) float64 { return corePrice(t, m, under(build), uniformDecodes(8, 4000)) }
	slow, timed, fast := price("sglang-v0.5.10"), price("sglang-v0.5.12"), price("sglang-v0.5.18")
	if price("") != timed || slow <= timed || fast >= timed || math.Abs((slow-timed)/(timed-fast)-0.27/0.32) > 0.01 {
		t.Errorf("a decode step takes %g s under no named build, %g at 1.27 of the launch time, %g at 1, %g at 0.68", price(""), slow, timed, fast)
	}
	if _, err := m.layered.core(under("sglang-v9")); err == nil || !strings.Contains(err.Error(), "sglang-v9") {
		t.Errorf("a build with no launch share: %v, want a refusal that names it", err)
	}
}

// corePrice is the layered core's step time for reqs under plan p of m, in seconds.
func corePrice(t *testing.T, m *Model, p *plan.PoolPlan, reqs []ReqShape) float64 {
	t.Helper()
	c, err := m.layered.core(p)
	if err != nil {
		t.Fatal(err)
	}
	return c.StepTime(kernel.Batch{Reqs: reqs}).Overlap.Seconds()
}
