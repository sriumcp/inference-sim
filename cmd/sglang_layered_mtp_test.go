// EXPERIMENTAL (DESIGN_R4 §2): the DeepSeek family under speculation on its checkpoints' own draft layer.

package cmd

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	sglanglower "github.com/inference-sim/inference-sim/engines/sglang/lower"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const mtpThree = "speculative_algorithm: EAGLE, speculative_num_steps: 3, speculative_eagle_topk: 1, speculative_num_draft_tokens: 4"

// The family's pools, each a scenario file with replacements.
var mtpPools = map[string][]string{
	"deepseek-r1 h200": {"deepseek-r1-fp8-h200-tp8-sglang.yaml"},
	"deepseek-r1 b200": {"deepseek-r1-fp8-h200-tp8-sglang.yaml", "h200", "b200", "cuda_graph_max_bs_prefill: 2048", "cuda_graph_backend_prefill: disabled",
		"attention_backend: flashinfer, moe_runner_backend: auto", "attention_backend: trtllm_mla, kv_cache_dtype: fp8_e4m3, moe_runner_backend: flashinfer_trtllm"},
	"glm-5 h200":       {"glm-5-fp8-h200-tp8-sglang.yaml"},
	"glm-5 b200":       glm5OnB200("glm-5", ""),
	"glm-5-nvfp4 b200": glm5OnB200("glm-5-nvfp4", "quantization: modelopt_fp4, "),
}

func glm5OnB200(model, quantization string) []string {
	return []string{"glm-5-fp8-h200-tp8-sglang.yaml", "h200", "b200", "model: glm-5\n", "model: " + model + "\n", "attention_backend: dsa, moe_runner_backend: auto",
		quantization + "attention_backend: dsa, dsa_prefill_backend: trtllm, dsa_decode_backend: trtllm, kv_cache_dtype: fp8_e4m3, moe_runner_backend: flashinfer_trtllm"}
}

// mtpDoc is pool's scenario with settings added to its engine block.
func mtpDoc(t *testing.T, pool []string, settings string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, pool[0]))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Replace(strings.NewReplacer(pool[1:]...).Replace(string(b)), "engine: {trust", "engine: {"+settings+"trust", 1)
}

// mtpPrice opens the pool and prices a step in ms.
func mtpPrice(t *testing.T, pool []string, settings string) func(kernel.Batch) float64 {
	t.Helper()
	k, err := sglangLayeredOfDoc(mtpDoc(t, pool, settings))
	if err != nil {
		t.Fatal(err)
	}
	return func(b kernel.Batch) float64 { return k.StepTimeInto(b, nil).Overlap.Seconds() * 1e3 }
}

// GIVEN each pool of the family with its checkpoint's draft layer and without
// WHEN verifies of three drafted tokens, plain decodes and prompts are priced
// THEN a verify costs more than a decode of the same requests and less than its four rows one step after another; a larger or
// longer-context step is never cheaper; a prompt costs the target's prefill and a small part more, for the one pass that
// writes the draft layer's cache; and a verify is no prompt continued by four tokens, which expands its cached prefix.
func TestADraftLayerAddsItsPassesToAVerify(t *testing.T) {
	for name, pool := range mtpPools {
		t.Run(name, func(t *testing.T) {
			plain, drafts := mtpPrice(t, pool, ""), mtpPrice(t, pool, mtpThree+", ")
			for _, n := range []int{1, 8, 32} {
				one, v := plain(decodeBatch(n, 8000)), drafts(rowsBatch(n, 4, 8000))
				if v <= one || v >= 4*one {
					t.Errorf("a verify of %d requests takes %.3f ms, a decode %.3f", n, v, one)
				}
			}
			for i, grow := range [][3]kernel.Batch{
				{rowsBatch(2, 4, 8000), rowsBatch(8, 4, 8000), rowsBatch(64, 4, 8000)},
				{rowsBatch(8, 4, 1000), rowsBatch(8, 4, 16000), rowsBatch(8, 4, 100000)},
				{prefillBatch(512), prefillBatch(2048), prefillBatch(8192)},
			} {
				a, b, c := drafts(grow[0]), drafts(grow[1]), drafts(grow[2])
				if b < a || c <= b {
					t.Errorf("growing steps %d take %.3f, %.3f, %.3f ms", i, a, b, c)
				}
			}
			if p, d := plain(prefillBatch(8192)), drafts(prefillBatch(8192)); d <= p || d > 1.1*p {
				t.Errorf("a prompt takes %.3f ms, with the draft layer's pass %.3f", p, d)
			}
		})
	}
}

// GIVEN DeepSeek-R1, whose latent attention reads the whole context, in a pool with its draft layer
// WHEN a request's four rows verify at a long context, and when they are the last four of a prompt behind a cached prefix
// THEN the verify, which reads the latent cache as a decode does, is far cheaper than the prompt's end, which expands the
// prefix into every head's keys and values.
func TestAVerifyReadsTheLatentCacheAsADecodeDoes(t *testing.T) {
	drafts := mtpPrice(t, mtpPools["deepseek-r1 b200"], mtpThree+", ")
	tail := kernel.Batch{Reqs: []kernel.ReqShape{{Scheduled: 4, Computed: 60000, PromptLen: 60004}}}
	if v, p := drafts(rowsBatch(1, 4, 60000)), drafts(tail); 3*v > p {
		t.Errorf("a verify takes %.3f ms, the end of a prompt as long %.3f", v, p)
	}
}

// GIVEN DeepSeek-R1's latent attention, dense on both GPUs' kernels
// WHEN a step of verifies is lowered, its requests listed or stated by totals
// THEN both state the same launches, whose attention and products each cover every request's four rows, and no other.
func TestAVerifysAttentionCoversEveryDraftedRow(t *testing.T) {
	for _, name := range []string{"deepseek-r1 h200", "deepseek-r1 b200"} {
		in, _, err := sglangOpenDoc(mtpDoc(t, mtpPools[name], mtpThree+", "))
		if err != nil {
			t.Fatal(err)
		}
		pl := &in.Lowered.Plan
		o, err := forward.New(pl)
		if err != nil {
			t.Fatal(err)
		}
		o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
		const n, w, ctx = 5, 4, 9000
		counts := op.Counts{Tokens: n * w, Padded: n * w, Requests: n, Launch: plan.LaunchGraph}
		listed, totals := &op.Shape{Counts: counts, Prefill: rowsBatch(n, w, ctx).Reqs}, &op.Shape{Counts: counts}
		totals.Verifies.Count, totals.Verifies.Width, totals.Verifies.Context = n, w, n*(ctx+w)
		for i := range pl.Forward {
			l := &pl.Forward[i]
			if l.Role != plan.RoleMLAAttention && l.Role != plan.RoleMLAAttentionQV {
				continue
			}
			a, err := o.Context(l, listed, nil)
			if err != nil {
				t.Fatal(err)
			}
			b, err := o.Context(l, totals, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(a, b) {
				t.Errorf("%s: listed verifies launch %+v, the same stated by totals %+v", name, a, b)
			}
			for _, p := range a {
				s := p.Desc.Shape
				rows := s.M
				switch p.Desc.Kind {
				case dispatch.ProblemAttention:
					rows *= s.Batch
				case dispatch.ProblemGEMM:
				default:
					continue
				}
				if rows != n*w {
					t.Errorf("%s: a launch of kind %d covers %d rows of %d", name, p.Desc.Kind, rows, n*w)
				}
			}
			break
		}
	}
}

// GIVEN a release that runs the draft layer's experts on Triton where the target's run on FlashInfer (up to v0.5.11), and v0.5.12
// WHEN a pool speculates and when it does not
// THEN on the same linear layers only the speculating pool's steps change with the release, and only by a small part.
func TestAnOlderReleaseRunsTheDraftExpertsOnTriton(t *testing.T) {
	const flashinfer = "fp8_gemm_runner_backend: flashinfer_trtllm, "
	pool := mtpPools["deepseek-r1 b200"]
	price := func(build, s string) func(kernel.Batch) float64 {
		return mtpPrice(t, pool, flashinfer+s+sglangBuildKey+": "+build+", ")
	}
	oldPlain, newPlain := price("v0.5.11", ""), price("v0.5.12", "")
	old, now, first := price("v0.5.11", mtpThree+", "), price("v0.5.12", mtpThree+", "), price("v0.5.8", mtpThree+", ")
	if a, b := oldPlain(decodeBatch(8, 8000)), newPlain(decodeBatch(8, 8000)); a != b {
		t.Errorf("a decode without drafts takes %.4f ms at v0.5.11, %.4f at v0.5.12", a, b)
	}
	v := rowsBatch(8, 4, 8000)
	if a, b := old(v), now(v); a == b || a < 0.9*b || a > 1.1*b {
		t.Errorf("a verify takes %.4f ms at v0.5.11, %.4f at v0.5.12", a, b)
	}
	if a, b := first(v), old(v); a != b {
		t.Errorf("a verify takes %.4f ms at v0.5.8, %.4f at v0.5.11", a, b)
	}
}

// GIVEN GLM-5 in 4 bits launched as fp8, which SGLang replaces by the checkpoint's own method
// WHEN its steps are priced THEN they cost what they do launched as modelopt_fp4.
func TestAFourBitCheckpointIsServedAsStoredWhateverMethodIsStated(t *testing.T) {
	stated, own := mtpPrice(t, glm5OnB200("glm-5-nvfp4", "quantization: fp8, "), ""), mtpPrice(t, mtpPools["glm-5-nvfp4 b200"], "")
	for _, b := range []kernel.Batch{decodeBatch(8, 8000), prefillBatch(4096)} {
		if x, y := stated(b), own(b); x != y {
			t.Errorf("launched as fp8 a step takes %.4f ms, as its own method %.4f", x, y)
		}
	}
}

// GIVEN a drafting pool of the family whose drafter is not lowered: attention data parallelism, or a tree of drafts
// WHEN it is opened THEN it is refused, naming speculation.
func TestADraftLayerNotLoweredIsRefusedByName(t *testing.T) {
	for name, c := range map[string]struct {
		pool     []string
		settings string
	}{
		"data parallel": {[]string{"deepseek-r1-fp4-b200-tp1dp4ep-sglang.yaml"}, mtpThree},
		"tree":          {mtpPools["deepseek-r1 b200"], strings.NewReplacer("topk: 1", "topk: 2", "tokens: 4", "tokens: 6").Replace(mtpThree)},
	} {
		if _, err := sglangLayeredOfDoc(mtpDoc(t, c.pool, c.settings+", ")); err == nil || !strings.Contains(err.Error(), "speculat") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
