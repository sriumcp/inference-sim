// Original to blis-sglang.

package lower

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/deployment"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

const dsparkBlock = "sglang_build: v0.5.19\nspeculative_algorithm: DSPARK\nspeculative_dspark_block_size: 6\nspeculative_num_draft_tokens: 7\n"

func v4DSpark(t *testing.T, tp, dp int, extra string) (*plan.PoolPlan, error) {
	t.Helper()
	d := pool(t, tp, "mem_fraction_static: 0.88\nattention_backend: dsv4\nmax_running_requests: 64\nchunked_prefill_size: 8192\n"+extra)
	d.Pools[0].Parallel = deployment.Parallelism{TP: tp, PP: 1, DP: dp, EnableExpertParallel: dp > 1}
	d.Pricing = &deployment.Pricing{Core: deployment.PricingLayered}
	l, err := Pool(PoolInput{Deployment: d, Model: catalogGraph(t, "deepseek-v4-pro-0813"), Chip: chipFile(t, "b200")})
	if err != nil {
		return nil, err
	}
	return &l.Plan, nil
}

func ofPart(ls []plan.LoweredLayer, p plan.DraftPart) (out []plan.LoweredLayer) {
	for _, l := range ls {
		if l.DraftPart == p {
			out = append(out, l)
		}
	}
	return out
}

// GIVEN DeepSeek-V4-Pro-0813 drafting blocks of six with its own DSpark drafter, tensor parallel and on data-parallel ranks
// WHEN it is lowered THEN the drafter's launches fall in the three parts; its stages are the checkpoint's three, each with the
// target's experts and an attention that reads the window alone, a query row a token; the products of a part multiply what the
// graph states over the ranks that share them; and only ranks that share the vocabulary gather a drafted token's logits.
func TestDeepSeekV4DSparkRunsItsThreeParts(t *testing.T) {
	g := catalogGraph(t, "deepseek-v4-pro-0813")
	role := func(kind, role string) *model.Node {
		for i := range g.LayerKinds {
			if g.LayerKinds[i].ID == kind {
				return nodeOf(&g.LayerKinds[i], model.Op("GEMM"), role)
			}
		}
		return nil
	}
	V := g.Global.VocabSize
	for _, c := range []struct {
		tp, dp int
		extra  string
	}{{8, 1, ""}, {1, 8, "moe_a2a_backend: megamoe\nenable_dp_lm_head: true\n"}} {
		p, err := v4DSpark(t, c.tp, c.dp, dsparkBlock+c.extra)
		if err != nil {
			t.Fatal(err)
		}
		if p.Drafts.Chain != 6 || p.Drafts.BlockQueries != 6 {
			t.Errorf("tp %d dp %d: drafts %+v", c.tp, c.dp, p.Drafts)
		}
		context, block, draw := ofPart(p.DraftLayers, plan.DraftContext), ofPart(p.DraftLayers, plan.DraftBlock), ofPart(p.DraftLayers, plan.DraftSequential)
		if len(context) == 0 || len(block) == 0 || len(draw) == 0 || len(context)+len(block)+len(draw) != len(p.DraftLayers) {
			t.Fatalf("tp %d dp %d: %d context, %d block and %d sampling launches of %d", c.tp, c.dp, len(context), len(block), len(draw), len(p.DraftLayers))
		}
		macs := func(ls []plan.LoweredLayer, r string) (n int) {
			for _, l := range ofRole(ls, r) {
				n += l.Shape.N * l.Shape.K
			}
			return n
		}
		main, keys := role("dspark_context", "dspark_main_proj"), role("dspark_context", "dspark_context_wkv")
		if got, want := macs(context, plan.RoleLinear), main.N*main.K+keys.N*keys.K; got != want {
			t.Errorf("tp %d dp %d: the context multiplies %d a row, the graph states %d", c.tp, c.dp, got, want)
		}
		a, b, oa, ob := role("dspark_0", "fused_wqa_wkv"), role("dspark_0", "wq_b"), role("dspark_0", "wo_a"), role("dspark_0", "wo_b")
		if got, want := macs(block, plan.RoleLinear), 3*(a.N*a.K+(b.N*b.K+oa.N*oa.K+ob.N*ob.K)/c.tp); got != want {
			t.Errorf("tp %d dp %d: the stages' attentions multiply %d a row, the graph states %d", c.tp, c.dp, got, want)
		}
		attends, experts := ofRole(block, plan.RoleSparseMLA), ofRole(block, plan.RoleExperts)
		if len(attends) != 3 || len(experts) != 3 || experts[0].Shape != ofRole(p.Forward, plan.RoleExperts)[0].Shape {
			t.Errorf("tp %d dp %d: %d attentions, experts %+v beside the target's %+v", c.tp, c.dp, len(attends), experts, ofRole(p.Forward, plan.RoleExperts)[0].Shape)
		}
		for _, l := range attends {
			if l.Shape.K != 0 || l.Shape.M != 0 || l.Shape.Window <= 0 {
				t.Errorf("tp %d dp %d: stage %d attends %+v beyond its window", c.tp, c.dp, l.Layer, l.Shape)
			}
		}
		for _, l := range ofRole(block, plan.RoleHyperConn) {
			if l.Shape.Heads != shapeflag.SeparateMix && l.Shape.Heads != shapeflag.FirstBlock || l.Shape.Window == shapeflag.NormFused {
				t.Errorf("tp %d dp %d: stage %d fuses its mixes: %+v", c.tp, c.dp, l.Layer, l.Shape)
			}
		}
		gathers := ofRole(draw, plan.RoleLogitsGather)
		if head := ofRole(block, plan.RoleLMHead); len(head) != 1 || head[0].Shape.N != V/c.tp || (len(gathers) > 0) != (c.tp > 1) {
			t.Errorf("tp %d dp %d: heads %+v, %d gathers", c.tp, c.dp, head, len(gathers))
		}
	}
	for _, c := range []struct {
		tp, dp int
		extra  string
		names  string
	}{{1, 8, dsparkBlock + "moe_a2a_backend: megamoe\n", "DSpark"}, {8, 1, strings.ReplaceAll(dsparkBlock, "DSPARK", "EAGLE"), ""}} {
		if _, err := v4DSpark(t, c.tp, c.dp, c.extra); err == nil || !strings.Contains(err.Error(), c.names) {
			t.Errorf("%q on %d by %d: %v", c.extra, c.dp, c.tp, err)
		}
	}
}
