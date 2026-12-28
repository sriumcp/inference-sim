// EXPERIMENTAL (DESIGN_R4 §2): the DeepSeek family under speculation on its checkpoints' own draft layer.

package cmd

import (
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"math"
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
		totals.Verifies.Count, totals.Verifies.Width, totals.Verifies.Context, totals.Verifies.Longest = n, w, n*(ctx+w), ctx+w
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

// GIVEN a release that runs the draft layer's experts on Triton where the target's run on FlashInfer (up to v0.5.11), and v0.5.12,
// over block-FP8 and unquantized draft layers
// WHEN a pool speculates and when it does not, on kernels of which only the all-reduce otherwise changes between the two
// THEN the speculating pool's steps change with the release by a small part, and the other pool's by less than a quarter of that; and a request more is never
// cheaper on Triton either.
func TestAnOlderReleaseRunsTheDraftExpertsOnTriton(t *testing.T) {
	pools := map[string][]string{
		"deepseek-r1":    mtpPools["deepseek-r1 b200"],
		"glm-5-nvfp4":    mtpPools["glm-5-nvfp4 b200"],
		"qwen3.5-nvfp4":  {"qwen3.5-nvfp4-b200-tp2-sglang.yaml"},
		"glm-5-nvfp4 x4": append(glm5OnB200("glm-5-nvfp4", "quantization: modelopt_fp4, "), "tp: 8", "tp: 4"),
	}
	for name, pool := range pools {
		t.Run(name, func(t *testing.T) {
			price := func(build, s string) func(kernel.Batch) float64 {
				return mtpPrice(t, pool, "fp8_gemm_runner_backend: flashinfer_trtllm, "+s+sglangBuildKey+": "+build+", ")
			}

			oldPlain, newPlain := price("v0.5.11", ""), price("v0.5.12", "")
			old, now, first := price("v0.5.11", mtpThree+", "), price("v0.5.12", mtpThree+", "), price("v0.5.8", mtpThree+", ")
			v := rowsBatch(8, 4, 8000)
			a, b := oldPlain(decodeBatch(8, 8000)), newPlain(decodeBatch(8, 8000))
			if drafting := math.Abs(old(v) - now(v)); name == "deepseek-r1" && math.Abs(a-b) > drafting/4 {
				t.Errorf("a decode without drafts takes %.4f ms at v0.5.11, %.4f at v0.5.12; a verify changes by %.4f", a, b, drafting)
			}
			if a, b := old(v), now(v); a == b || a < 0.9*b || a > 1.15*b {
				t.Errorf("a verify takes %.4f ms at v0.5.11, %.4f at v0.5.12", a, b)
			}
			if a, b := first(v), old(v); name == "deepseek-r1" && (a <= b || a > 1.1*b) { // its launches are dearer
				t.Errorf("a verify takes %.4f ms at v0.5.8, %.4f at v0.5.11", a, b)
			}
			for _, before := range []string{"v0.5.3", "v0.5.5", "v0.5.6", "v0.5.7"} { // images as old as v0.5.8's: no step is cheaper
				if a, b := price(before, "")(decodeBatch(8, 8000)), price("v0.5.8", "")(decodeBatch(8, 8000)); a < b {
					t.Errorf("a decode takes %.4f ms at %s, %.4f at v0.5.8", a, before, b)
				}
			}
			last := 0.0
			for _, n := range []int{1, 2, 8, 32, 64} {
				x := old(rowsBatch(n, 4, 8000))
				if x < last {
					t.Errorf("a verify of %d requests takes %.4f ms, of fewer %.4f", n, x, last)
				}
				last = x
			}
		})
	}
}

// GIVEN the family's pools and Qwen3.5's with a draft layer, by release, on the B200, for which SGLang ships tuned Triton files, and
// on the B300, for which it ships none
// WHEN they are lowered
// THEN every expert launch of the target names FlashInfer's kernel; the drafter's names Triton up to v0.5.11, on the tuned files on
// the B200 alone, and the target's kernel from v0.5.12.
func TestTheDraftersExpertRunnerFollowsTheRelease(t *testing.T) {
	const triton, flashinfer = "sglang triton.moe[jit]", "flashinfer-cubin trtllm_fused_moe"
	for name, pool := range map[string][]string{
		"deepseek-r1":   mtpPools["deepseek-r1 b200"],
		"glm-5-nvfp4":   mtpPools["glm-5-nvfp4 b200"],
		"qwen3.5-nvfp4": {"qwen3.5-nvfp4-b200-tp2-sglang.yaml"},
	} {
		for build, runner := range map[string]string{"v0.5.9": triton, "v0.5.11": triton, "v0.5.12": flashinfer} {
			for _, gpu := range []string{"b200", "b300"} {
				in, _, err := sglangOpenDoc(strings.ReplaceAll(mtpDoc(t, pool, mtpThree+", "+sglangBuildKey+": "+build+", "), "b200", gpu))
				if err != nil {
					t.Fatal(name, build, gpu, err)
				}
				pl := &in.Lowered.Plan
				check := func(who, want string, layers []plan.LoweredLayer) {
					n := 0
					for i := range layers {
						l := &layers[i]
						if l.Role != plan.RoleExperts {
							continue
						}
						n++
						if got := l.KernelImpl.Library + " " + l.KernelImpl.Variant; got != want {
							t.Errorf("%s %s %s: the %s's experts run on %s", name, build, gpu, who, got)
						}
						if untuned := l.Shape.HeadDim == shapeflag.AlwaysAlignedUntuned; want == triton && untuned != (gpu == "b300") {
							t.Errorf("%s %s %s: the drafter's experts state no tuned files: %t", name, build, gpu, untuned)
						}
					}
					if n == 0 {
						t.Errorf("%s %s %s: the %s launches no experts", name, build, gpu, who)
					}
				}
				check("target", flashinfer, pl.Forward)
				check("drafter", runner, pl.DraftLayers)
			}
		}
	}
}

// GIVEN drafters whose experts run on Triton, DeepSeek-R1's in block FP8 and GLM-5's unquantized
// WHEN one pass over the same rows is lowered
// THEN both align the rows once and run two products, all three on the drafter's own weight type, which picks one config; and the
// unquantized one leaves out what only quantized weights need, the two quantizations of the products' inputs.
func TestUnquantizedDraftExpertsQuantizeNothing(t *testing.T) {
	launches := map[string]int{}
	for name, in := range map[string]plan.Dtype{"deepseek-r1 b200": plan.DtypeFP8, "glm-5-nvfp4 b200": plan.DtypeBF16} {
		k, _, err := sglangOpenDoc(mtpDoc(t, mtpPools[name], mtpThree+", "+sglangBuildKey+": v0.5.11, "))
		if err != nil {
			t.Fatal(err)
		}
		pl := k.Lowered.Plan
		pl.Forward = pl.DraftLayers
		o, err := forward.New(&pl)
		if err != nil {
			t.Fatal(err)
		}
		o.Aliases, o.RoleAliases = sglanglower.LayeredAliases(), sglanglower.LayeredRoleAliases()
		for i := range pl.Forward {
			l := &pl.Forward[i]
			if l.Role != plan.RoleExperts {
				continue
			}
			ps, err := o.Counts(l, &op.Counts{Tokens: 32, Padded: 32, Requests: 8, Launch: plan.LaunchGraph}, nil)
			if err != nil {
				t.Fatal(err)
			}
			aligned, products := 0, 0
			for _, p := range ps {
				s := p.Desc.Shape
				switch p.Desc.Kind {
				case dispatch.ProblemScan:
					aligned++
					if (s.In == plan.DtypeBF16) != (in == plan.DtypeBF16) {
						t.Errorf("%s: aligned for %q weights", name, s.In)
					}
				case dispatch.ProblemGroupedGEMM:
					products++
					if s.In != in {
						t.Errorf("%s: a product over %q weights", name, s.In)
					}
				}
			}
			if aligned != 1 || products != 2 {
				t.Errorf("%s: %d alignments and %d products", name, aligned, products)
			}
			launches[name] = len(ps)
		}
	}
	if a, b := launches["deepseek-r1 b200"], launches["glm-5-nvfp4 b200"]; b == 0 || a != b+2 {
		t.Errorf("block-FP8 experts take %d launches, unquantized ones %d", a, b)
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

// GIVEN a drafting pool of the family whose drafter is not lowered, a tree of drafts
// WHEN it is opened THEN it is refused, naming speculation.
func TestADraftTreeIsRefusedByName(t *testing.T) {
	tree := strings.NewReplacer("topk: 1", "topk: 2", "tokens: 4", "tokens: 6").Replace(mtpThree)
	if _, err := sglangLayeredOfDoc(mtpDoc(t, mtpPools["deepseek-r1 b200"], tree+", ")); err == nil || !strings.Contains(err.Error(), "speculat") {
		t.Errorf("%v", err)
	}
}
