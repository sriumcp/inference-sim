// Original to blis-vllm.

package lowering

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
)

const glmTP8 = "tp: 8, pp: 1, dp: 1"

func glmMTP(k int) string {
	return fmt.Sprintf("speculative_config: {method: mtp, num_speculative_tokens: %d}", k)
}

func lowerGLM(t *testing.T, name, eng string) *plan.PoolPlan {
	t.Helper()
	l, err := lowerLayeredWith(t, name, "h200", glmTP8, "{"+eng+"}", "")
	if err != nil {
		t.Fatal(err)
	}
	return &l.Plan
}

// glmModels are the family's block-FP8 checkpoints with the drafts each is served with.
var glmModels = map[string]int{"glm-5": 3, "glm-5.1-fp8": 3, "glm-5.2-fp8": 3, "glm-5.3": 5}

// GIVEN the family's block-FP8 checkpoints over 8 ranks
// WHEN steps of any token count run
// THEN every layer runs each of its parts once whatever the count: one norm of its input, one projection to the latents, one
// norm between its halves, one gate and one experts launch set; from 1024 tokens on, and not before, the ranks scatter each
// partial sum instead of reducing it and gather before each half, and what they do on their own tokens is stated over 8.
func TestGLMRunsEachPartOnceAtEveryTokenCount(t *testing.T) {
	for name, k := range glmModels {
		p := lowerGLM(t, name, glmMTP(k))
		layers := 0
		for _, e := range p.Forward {
			layers = max(layers, e.Layer+1)
		}
		type part struct {
			layer int
			what  string
		}
		for _, tokens := range []int64{1, 16, 17, 200, 768, 769, 1023, 1024, 3000, 3583, 3584, 8192, 20000} {
			n := map[part]int{}
			for i := range p.Forward {
				e := &p.Forward[i]
				if !e.When.Holds(tokens > 200, tokens) {
					continue
				}
				if e.Ranks > 1 && tokens < residualSPTokens {
					t.Errorf("%s, %d tokens, layer %d: %s runs on an eighth of them", name, tokens, e.Layer, e.Role)
				}
				n[part{e.Layer, e.Role}]++
				if e.Role == plan.RoleRouter {
					n[part{e.Layer, plan.RoleGateFP32}]++ // one gate or the other
				}
				if e.Role == plan.RoleLinear && e.Shape.K == 6144 && e.Shape.N == 2048+512+64 {
					n[part{e.Layer, "latents"}]++
				}
			}
			split := tokens >= residualSPTokens
			for i := range layers {
				moe := n[part{i, plan.RoleExperts}]
				boundaries := 2
				if i == 0 {
					boundaries--
				}
				if i == layers-1 {
					boundaries++ // the model's own norm
				}
				reduced, scattered := n[part{i, plan.RoleAllReduceNorm}], n[part{i, plan.RoleReduceScatter}]
				if reduced+scattered != boundaries || split != (reduced == 0) || split != (scattered > 0) {
					t.Errorf("%s, %d tokens, layer %d: %d fused all-reduces and %d reduce-scatters, want %d in all", name, tokens, i, reduced, scattered, boundaries)
				}
				gathers := 0
				if split {
					gathers = 2 // the latents' and the MLP's input
					if i == layers-1 {
						gathers++
					}
				}
				if got := n[part{i, plan.RoleAllGather}]; got != gathers {
					t.Errorf("%s, %d tokens, layer %d: %d all-gathers, want %d", name, tokens, i, got, gathers)
				}
				if n[part{i, "latents"}] != 1 || n[part{i, plan.RoleTokenAttention}] != 1 || moe > 1 || n[part{i, plan.RoleGateFP32}] != moe {
					t.Errorf("%s, %d tokens, layer %d: %d projections, %d attentions, %d gates of %d experts", name, tokens, i,
						n[part{i, "latents"}], n[part{i, plan.RoleTokenAttention}], n[part{i, plan.RoleGateFP32}], moe)
				}
			}
			if n[part{layers - 1, plan.RoleExperts}] != 1 || n[part{0, plan.RoleExperts}] != 0 {
				t.Errorf("%s: the first layer is dense and the last a mixture of experts", name)
			}
		}
	}
}

// GIVEN GLM-5.3, some of whose layers have no indexer, and GLM-5.1, all of whose layers have one
// WHEN they are lowered
// THEN a layer scores the index exactly where its checkpoint gives it an indexer, and another reads its predecessor's choice;
// DeepGEMM's kernel takes GLM-5.1's 4 verified rows as they come and GLM-5.3's 6 one at a time.
func TestGLMLayersWithoutAnIndexerReadAnEarlierChoice(t *testing.T) {
	for name, shared := range map[string]bool{"glm-5.1-fp8": false, "glm-5.3": true} {
		p := lowerGLM(t, name, glmMTP(glmModels[name]))
		scores, reads := map[int]*plan.LoweredLayer{}, 0
		for i := range p.Forward {
			if e := &p.Forward[i]; e.Role == plan.RoleTokenIndex {
				scores[e.Layer] = e
				if paired := e.Shape.K&shapeflag.TokenPairedRows != 0; paired == shared {
					t.Errorf("%s, layer %d: takes a verify's rows as they come: %v", name, e.Layer, paired)
				}
			}
		}
		for _, e := range p.Forward {
			if e.Role != plan.RoleTokenAttention {
				continue
			}
			if remapped := e.Shape.Experts&shapeflag.TokenRemapped != 0; remapped == (scores[e.Layer] != nil) {
				t.Errorf("%s, layer %d: scores %v and reads an earlier choice %v", name, e.Layer, scores[e.Layer] != nil, remapped)
			} else if remapped {
				reads++
			}
		}
		if scores[0] == nil || (reads > 0) != shared {
			t.Errorf("%s: %d layers score, %d read an earlier choice", name, len(scores), reads)
		}
	}
}

// GIVEN the checkpoints of the family in the catalog
// WHEN the drafter is lowered from the graph
// THEN its passes share the first one's choice of rows exactly where the checkpoint's own configuration says so
// (index_share_for_mtp_iteration).
func TestGLMDraftPassesShareTheirChoiceWhereTheCheckpointSays(t *testing.T) {
	seen := map[bool]int{}
	files, err := filepath.Glob("../../../../substrate/catalog/models/glm-5*/config.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var c struct {
			Architectures []string `json:"architectures"`
			Shares        bool     `json:"index_share_for_mtp_iteration"`
		}
		if err := json.Unmarshal(raw, &c); err != nil {
			t.Fatal(err)
		}
		if len(c.Architectures) == 0 || c.Architectures[0] != "GlmMoeDsaForCausalLM" {
			continue
		}
		name := filepath.Base(filepath.Dir(f))
		g, err := data.Model(name)
		if err != nil {
			t.Fatal(err)
		}
		if got := glmSharesChoice(g); got != c.Shares {
			t.Errorf("%s: shares %v, its configuration says %v", name, got, c.Shares)
		}
		seen[c.Shares]++
	}
	if seen[true] < 2 || seen[false] < 2 {
		t.Fatalf("checkpoints seen: %v", seen)
	}
}

// GIVEN the family with its own draft layer
// WHEN the drafter is lowered
// THEN a pass is one layer with experts, one attention, two inputs joined by one projection, one head and one sampler, its
// tokens never split; its later passes replay a graph; where it shares its choice the index is scored in the first pass
// alone; and without speculation no drafter is stated.
func TestGLMStatesItsDraftLayer(t *testing.T) {
	for name, k := range glmModels {
		p := lowerGLM(t, name, glmMTP(k))
		if d := p.Drafts; d.Chain != k || d.FirstPassRows != plan.FirstPassScheduled || d.PassRequests != plan.PassRequestsAll || !d.LaterPassesCaptured {
			t.Errorf("%s: drafts %+v", name, d)
		}
		roles, first := map[string]int{}, 0
		for _, e := range p.DraftLayers {
			roles[e.Role]++
			if e.Ranks > 1 || e.When.MinTokens == residualSPTokens {
				t.Errorf("%s: a drafter's %s splits its tokens", name, e.Role)
			}
			if e.Role == plan.RoleTokenIndex && e.Shape.K&shapeflag.TokenFirstPass != 0 {
				first++
			}
		}
		for _, r := range []string{plan.RoleTokenAttention, plan.RoleTokenIndex, plan.RoleTokenSchedule, plan.RoleEmbedding, plan.RoleLMHead, plan.RoleSampler} {
			if roles[r] != 1 {
				t.Errorf("%s: %d entries of %s", name, roles[r], r)
			}
		}
		if roles[plan.RoleExperts] == 0 || (first == 1) != (name != "glm-5.1-fp8" && name != "glm-5") {
			t.Errorf("%s: %d experts entries, %d index entries of the first pass", name, roles[plan.RoleExperts], first)
		}
		if n := len(lowerGLM(t, name, "").DraftLayers); n != 0 {
			t.Errorf("%s without speculation: %d drafter entries", name, n)
		}
	}
}

// GIVEN each type of cache a deployment may state
// WHEN the attention is lowered
// THEN a bf16 cache, which an unstated type is on H200, runs FlashAttention 3 and an fp8 one FlashMLA.
func TestGLMCacheTypeChoosesTheAttention(t *testing.T) {
	for eng, want := range map[string]struct {
		variant string
		dtype   plan.Dtype
	}{"": {rowFA3.variant, plan.DtypeBF16}, "kv_cache_dtype: bfloat16": {rowFA3.variant, plan.DtypeBF16}, "kv_cache_dtype: fp8": {rowFlashMLA.variant, plan.DtypeFP8}} {
		for _, e := range lowerGLM(t, "glm-5.1-fp8", eng).Forward {
			if e.Role == plan.RoleTokenAttention && (e.KernelImpl.Variant != want.variant || e.Shape.Dtype != want.dtype) {
				t.Errorf("%q, layer %d: %s over %s", eng, e.Layer, e.KernelImpl.Variant, e.Shape.Dtype)
			}
		}
	}
}

// GIVEN deployments beside those that were read
// WHEN they are lowered
// THEN each is refused, by its own reason.
func TestGLMRefusesWhatWasNotRead(t *testing.T) {
	for _, x := range []struct{ name, chip, parallel, eng, want string }{
		{"glm-5.3", "b200", glmTP8, "", "compute capability 9.0"},
		{"glm-5.3", "h200", "tp: 4, pp: 1, dp: 1", "", "8 tensor-parallel ranks"},
		{"glm-5.3", "h200", "tp: 8, pp: 1, dp: 1, enable_expert_parallel: true", "", "expert parallelism"},
		{"glm-5.2", "h200", glmTP8, "", "block-FP8"},
		{"glm-5.1-nvfp4", "h200", glmTP8, "", "block-FP8"},
		{"glm-5.2-nvfp4-fp8", "h200", glmTP8, "", "block-FP8"},
		{"glm-5.3-mxfp4", "h200", glmTP8, "", "block-FP8"},
		{"glm-5.3", "h200", glmTP8, "attention_backend: FLASHMLA_SPARSE", "attention_backend"},
		{"glm-5.3", "h200", glmTP8, "moe_backend: flashinfer_cutlass", "moe_backend"},
	} {
		if _, err := lowerLayeredWith(t, x.name, x.chip, x.parallel, "{"+x.eng+"}", ""); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%s on %s, %s, {%s}: %v, want %q", x.name, x.chip, x.parallel, x.eng, err, x.want)
		}
	}
}
