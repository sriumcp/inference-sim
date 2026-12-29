// EXPERIMENTAL (DESIGN_R4 §2): MiniMax-M3.1-Flash and its DSpark drafter under SGLang's layered core.

package cmd

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

const (
	m31Routed = "moe_runner_backend: flashinfer_trtllm_routed, "
	m31Mega   = "env: {SGLANG_OPT_DEEPGEMM_MEGA_MOE_NUM_MAX_TOKENS_PER_RANK: 32768}, "
	m31DSpark = "speculative_algorithm: DSPARK, speculative_dspark_block_size: 7, "
	m31Block  = 7
)

func m31Doc(chip string, tp int, eng string) string {
	doc := sglDoc("minimax-m3.1-flash", tp, "mem_fraction_static: 0.8, max_running_requests: 64, cuda_graph_backend_prefill: breakable, "+eng)
	return strings.Replace(doc, "h200", chip, 1)
}

func m31On(t *testing.T, chip string, tp int, eng string) func(kernel.Batch) float64 {
	t.Helper()
	l, err := sglangLayeredOfDoc(m31Doc(chip, tp, eng))
	if err != nil {
		t.Fatalf("%s tp %d %s: %v", chip, tp, eng, err)
	}
	return func(b kernel.Batch) float64 { return l.StepTime(b).Overlap.Seconds() }
}

// blockVerify is n requests that each verify a drafted block after ctx tokens.
func blockVerify(n, ctx int) kernel.Batch {
	var x kernel.Batch
	for range n {
		x.Reqs = append(x.Reqs, kernel.ReqShape{Scheduled: m31Block + 1, Computed: ctx, PromptLen: ctx})
	}
	return x
}

// GIVEN MiniMax-M3.1-Flash on two and four ranks of B200 and B300, its experts on either runner, with its drafter
// WHEN its prefills and verifies grow in tokens, requests or context
// THEN no larger step costs less, and four ranks prefill sooner than two.
func TestSGLangMiniMaxM31StepsGrowWithTheirWork(t *testing.T) {
	for _, chip := range []string{"b200", "b300"} {
		for _, runner := range []string{m31Routed, m31Mega} {
			prefill := map[int]float64{}
			for _, tp := range []int{2, 4} {
				price := m31On(t, chip, tp, runner+m31DSpark)
				grows := func(what string, bs ...kernel.Batch) {
					last := 0.0
					for i, b := range bs {
						if c := price(b); c < last || c <= 0 {
							t.Errorf("%s tp %d %s: %s %d costs %v s, the one before %v", chip, tp, runner, what, i, c, last)
						} else {
							last = c
						}
					}
				}
				grows("prefill", prefills(1, 256), prefills(1, 2048), prefills(1, 8192), prefills(2, 8192))
				grows("context", blockVerify(8, 1024), blockVerify(8, 32768), blockVerify(8, 131072))
				grows("batch", blockVerify(1, 4096), blockVerify(16, 4096), blockVerify(64, 4096))
				prefill[tp] = price(prefills(1, 16384))
			}
			if prefill[4] >= prefill[2] {
				t.Errorf("%s %s: a prefill over four ranks costs %v s, over two %v", chip, runner, prefill[4], prefill[2])
			}
		}
	}
}

// GIVEN the same server with its experts on MegaMoE, which splits the rows over the ranks, and on the routed kernel, which
// runs every row on each
// WHEN a long prompt is prefilled
// THEN MegaMoE is the cheaper, and by more over four ranks than over two.
func TestSGLangMiniMaxM31MegaMoESplitsLongPrefills(t *testing.T) {
	saved := map[int]float64{}
	for _, tp := range []int{2, 4} {
		mega, routed := m31On(t, "b200", tp, m31Mega), m31On(t, "b200", tp, m31Routed)
		m, r := mega(prefills(1, 16384)), routed(prefills(1, 16384))
		if m >= r {
			t.Errorf("tp %d: a prefill costs %v s on MegaMoE and %v on the routed kernel", tp, m, r)
		}
		saved[tp] = 1 - m/r
	}
	if saved[4] <= saved[2] {
		t.Errorf("MegaMoE saves %v of a prefill over four ranks and %v over two", saved[4], saved[2])
	}
}

// GIVEN MiniMax-M3.1-Flash with its DSpark drafter and without, its experts on DeepGEMM's kernel (FlashInfer's are timed at
// start-up at the token counts a server runs, which are a verify's only where there is a drafter)
// WHEN the same verifies run
// THEN the drafter costs less than a fifth of the step, five dense layers beside sixty, and saves no more than a hundredth
// where the two servers launch some of the target's kernels apart; and what it
// costs grows with the context up to its attention window, and not past it.
func TestSGLangMiniMaxM31DrafterReadsAWindow(t *testing.T) {
	for _, tp := range []int{2, 4} {
		drafts, plain := m31On(t, "b200", tp, m31Mega+m31DSpark), m31On(t, "b200", tp, m31Mega)
		share := func(ctx int) float64 {
			d, p := drafts(blockVerify(64, ctx)), plain(blockVerify(64, ctx))
			if d < 0.99*p || d-p > d/5 {
				t.Errorf("tp %d: 64 verifies after %d tokens cost %v s with the drafter and %v without", tp, ctx, d, p)
			}
			return d - p
		}
		short, window, long := share(512), share(8192), share(65536)
		if window <= short {
			t.Errorf("tp %d: the drafter costs %v s after 8192 tokens and %v after 512", tp, window, short)
		}
		if r := long / window; r < 0.99 || r > 1.01 {
			t.Errorf("tp %d: the drafter costs %v s after 65536 tokens and %v after 8192, past its window both", tp, long, window)
		}
	}
}

// GIVEN a drafter whose own cache is FP8 instead of bf16
// WHEN 64 requests verify
// THEN the drafter reads half the bytes, and the target's price is untouched: the step's price moves, by less than the
// drafter costs.
func TestSGLangMiniMaxM31DraftCacheTypePricesTheDrafterAlone(t *testing.T) {
	b := blockVerify(64, 8192)
	plain := m31On(t, "b200", 4, m31Mega)(b)
	bf16 := m31On(t, "b200", 4, m31Mega+m31DSpark)(b)
	fp8 := m31On(t, "b200", 4, m31Mega+m31DSpark+"speculative_draft_kv_cache_dtype: fp8_e4m3, ")(b)
	if fp8 == bf16 || fp8 <= plain {
		t.Errorf("a verify costs %v s with an FP8 draft cache, %v with a bf16 one and %v without a drafter", fp8, bf16, plain)
	}
}

// GIVEN deployments whose layers are not read from SGLang's source here
// WHEN the pool is built
// THEN each is refused by name.
func TestSGLangMiniMaxM31RefusesWhatItDoesNotLower(t *testing.T) {
	for _, c := range []struct {
		chip string
		tp   int
		eng  string
		want string
	}{
		{"h200", 8, "", "outside quantization minimax_m3_nvfp4"},
		{"b200", 8, m31Routed, "8 query and 1 key-value heads"},
	} {
		if _, err := sglangLayeredOfDoc(m31Doc(c.chip, c.tp, c.eng)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s tp %d %q: %v, want a refusal naming %q", c.chip, c.tp, c.eng, err, c.want)
		}
	}
}
