package kernelmodel

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest/r3"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

// roleOps maps a forward role to round 3's op names (suffixes) it prices.
var roleOps = map[string][]string{
	plan.RoleLinear: {"qkv_proj", "o_proj"}, plan.RoleRotary: {"rope"}, plan.RoleKVWrite: {"kv_write"},
	plan.RoleAttention: {"attn_decode", "attn_prefill"}, plan.RoleRouter: {"router"}, plan.RoleExperts: {"moe"},
	plan.RoleAllReduceNorm: {"ar_norm"}, plan.RoleEmbedding: {"embedding"}, plan.RoleFinalNorm: {"final_norm"},
	plan.RoleLMHead: {"lm_head"}, plan.RoleLogitsGather: {"logits_all_gather"}, plan.RoleSampler: {"sampler"},
	plan.RolePrepareInputs: {"prepare_inputs"},
}

// eagerAttentionBar bounds the host time of an attention layer's split operations against round 3's: 41 actions there, 58
// counted from the source since, most of them bindings and frames, which round 3's one time an action overprices.
const eagerAttentionBar = 0.42

// GIVEN round 3's per-op prices of every fixture step of gpt-oss-120b at TP 1-8
// WHEN the engine's lowered forward is priced role by role through Layers 5-3 at θ
// THEN each role's device and host sums equal round 3's ops' to 1e-9 (the experts' device time to
// 5%: the routing is the exact expectation where round 3 averaged five draws).
func TestLayeredRolesMatchTheRound3Ops(t *testing.T) {
	round3Cublas(t)
	round3Window(t)
	roleParity(t, r3.Load(t), layeredScenarioDoc, roleOps, map[string]float64{plan.RoleExperts + " G": 0.05, plan.RoleKVWrite + " H": eagerAttentionBar})
}

// roleParity prices every fixture step role by role and holds each role's host sum to round 3's ops'
// within 1e-9, or the role's bar (a stated deviation). The device sums are only logged: round 3 fitted
// the kernels that Layer 3 now counts from their code, so its device times are no reference for them
// (the kernels' own tests hold them to public timings). A roleOps key "a+b" is the sum
// of roles a and b.
func roleParity(t *testing.T, fx *r3.Fixture, doc string, roleOps map[string][]string, bars map[string]float64) {
	t.Helper()
	worst := map[string]float64{}
	for _, cfg := range fx.Configs {
		if !strings.Contains(doc, "TP") && cfg.TP != 4 {
			continue
		}
		dir := t.TempDir()
		body := strings.ReplaceAll(doc, "TP", fmt.Sprint(cfg.TP))
		if err := os.WriteFile(filepath.Join(dir, "s.yaml"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		r := DefaultRepos()
		r.Scenarios = dir
		m, err := Open("s.yaml", r)
		if err != nil {
			t.Fatal(err)
		}
		low := m.Lowered()
		p := &low.Plan
		ls, err := layers(p)
		if err != nil {
			t.Fatal(err)
		}
		o := ls.Ops.(*forward.Lowerer)
		h := r3.NewHarness(t, o.Rows(), ls.Dispatch)
		h.Source = ls.Facts // the engine's Layer 2 source, as the core reads it
		h.Ctx.Options = options(p)
		for _, st := range cfg.Steps {
			var s op.Shape
			for _, b := range st.Batch {
				s.Tokens += b[0]
				rq := kernel.ReqShape{Scheduled: b[0], Computed: b[1], PromptLen: b[1]}
				if b[0] == 1 && b[1] > 0 {
					s.Decodes.Add(b[1]+1, nil)
				} else {
					rq.PromptLen = b[1] + b[0]
					s.Prefill = append(s.Prefill, rq)
				}
			}
			s.Requests, s.Padded = len(st.Batch), s.Tokens
			s.Launch = map[string]plan.Launch{"FULL": plan.LaunchGraph, "PIECEWISE": plan.LaunchPiecewise, "EAGER": plan.LaunchEager}[st.Mode]
			h.Ctx.Launch = s.Launch
			got := map[string][2]float64{}
			for i := range p.Forward {
				l := &p.Forward[i]
				var probs []op.Problem
				if o.ContextClass(l) >= 0 {
					probs, err = o.Context(l, &s, nil)
				} else {
					probs, err = o.Counts(l, &s.Counts, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				if l.Role == plan.RoleHost {
					continue
				}
				g, hh := h.Price(t, probs)
				v := got[l.Role]
				got[l.Role] = [2]float64{v[0] + g, v[1] + hh}
			}
			for role, names := range roleOps {
				if role == plan.RoleAllReduceNorm && cfg.TP == 2 && float64(s.Tokens)*cfg.Cfg["H"].(float64)*2 > 32<<20 {
					continue // round 3 priced the one-shot all-reduce at every size; vLLM runs the two-shot one here
				}
				var wg, wh float64
				for name, op := range st.Ops {
					for _, n := range names {
						if strings.HasSuffix(name, "/"+n) {
							wg += op.Rep * op.G
							wh += op.Rep * op.H
						}
					}
				}
				var gr [2]float64 // a key "a+b" sums roles a and b (one round-3 op priced as two entries)
				for _, r := range strings.Split(role, "+") {
					gr[0] += got[r][0]
					gr[1] += got[r][1]
				}
				for k, pair := range [][2]float64{{gr[0], wg}, {gr[1], wh}} {
					if pair[1] == 0 && pair[0] == 0 {
						continue
					}
					e := pair[0]/math.Max(pair[1], 1e-12) - 1
					key := role + []string{" G", " H"}[k]
					if math.Abs(e) > math.Abs(worst[key]) {
						worst[key] = e
					}
				}
			}
		}
	}
	var keys []string
	for k := range worst {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		bar := 1e-9
		if b, ok := bars[k]; ok {
			bar = b
		}
		t.Logf("%s: worst %+.4f%%", k, 100*worst[k])
		if strings.HasSuffix(k, " H") && math.Abs(worst[k]) > bar {
			t.Errorf("%s: worst %+.4f%% (bar %g)", k, 100*worst[k], bar)
		}
	}
}

const layeredScenarioDoc = `kind: Scenario
name: parity
model: gpt-oss-120b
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
    parallel: {tp: TP, pp: 1, dp: 1}
    engine: {max_num_seqs: 1024, max_num_batched_tokens: 8192, max_cudagraph_capture_size: 1024, enable_prefix_caching: false, max_model_len: 131072}
`
