// EXPERIMENTAL (DESIGN_R4 §2): Muse Spark and its DFlash2 drafter under SGLang, on both cores.

package cmd

import (
	"strings"
	"testing"
)

const museDrafts = "speculative_algorithm: DFLASH, speculative_draft_model_path: RadixArk/Muse-Spark-Open-DFlash2, "

// runMuse runs Muse Spark on eight B200s with the engine settings eng and accepted tokens a step ("" for no drafter).
func runMuse(t *testing.T, core, eng, accepted string) (dsparkRun, string, error) {
	t.Helper()
	doc := museDoc("b200", 8, "max_running_requests: 32, "+eng)
	if core == "standard" {
		doc = strings.Replace(doc, "layered", "standard", 1)
	}
	var args []string
	if accepted != "" {
		args = acceptedPerStep(accepted)
	}
	return runBlockDrafter(t, doc, args...)
}

func museRun(t *testing.T, core, eng, accepted string) dsparkRun {
	t.Helper()
	r, msg, err := runMuse(t, core, eng, accepted)
	if err != nil {
		t.Fatalf("%s, %s: %v %s", core, eng, err, msg)
	}
	return r
}

// GIVEN Muse Spark on both cores, alone and with a drafter whose block is 4 or 8 rows wide
// WHEN nothing it drafts is accepted, and when four tokens a step are
// THEN the drafter costs time, a wider block more of it, and accepted drafts pay it back; and its KV is held for every
// token beside the target's: 5 layers of 8 KV heads of 128 over eight ranks, 5 x (128 + 128) values in the
// target's fp8, or in bfloat16 where the pool states it (dflash_draft_cell_size_per_token, speculative/dflash_utils.py:122-158@c4af57ff).
func TestSGLangDFlashCostsItsBlockAndPaysInAcceptedTokens(t *testing.T) {
	for _, core := range []string{"standard", "layered"} {
		plain := museRun(t, core, "", "")
		narrow, wide := museRun(t, core, museDrafts+"speculative_num_draft_tokens: 4", "1.0"), museRun(t, core, museDrafts+"speculative_num_draft_tokens: 8", "1.0")
		four := museRun(t, core, museDrafts+"speculative_num_draft_tokens: 8", "4.0")
		if !(plain.tpot < narrow.tpot && narrow.tpot < wide.tpot && four.tpot < plain.tpot) {
			t.Errorf("%s: mean TPOT %.3f ms alone; with nothing accepted %.3f at 4 rows and %.3f at 8; %.3f at four accepted; want the drafter to cost, more when wider, then pay",
				core, plain.tpot, narrow.tpot, wide.tpot, four.tpot)
		}
		unquantized := museRun(t, core, museDrafts+"speculative_num_draft_tokens: 8, speculative_draft_kv_cache_dtype: bfloat16", "4.0")
		if fp8, bf16 := wide.kvPerToken-plain.kvPerToken, unquantized.kvPerToken-plain.kvPerToken; fp8 != 1280 || bf16 != 2560 {
			t.Errorf("%s: the drafter adds %.0f KV bytes a token as the target stores them, in fp8, and %.0f in bfloat16; want 1280 and 2560", core, fp8, bf16)
		}
		if !(wide.weights > plain.weights) {
			t.Errorf("%s: weights per GPU %.0f with the drafter, %.0f without", core, wide.weights, plain.weights)
		}
	}
}

// The attention kernel a DFlash drafter names, its verify's rule, and a verify width stated by its other name change no
// prediction; a setting SGLang refuses is refused with its reason.
func TestSGLangDFlashSettings(t *testing.T) {
	base := museRun(t, "layered", museDrafts+"speculative_num_draft_tokens: 8", "4.0")
	for _, same := range []string{"speculative_dflash_block_size: 8", "speculative_num_draft_tokens: 8, speculative_draft_attention_backend: fa4",
		"speculative_num_draft_tokens: 8, speculative_use_block_verification: true", "speculative_num_draft_tokens: 8, incremental_streaming_output: true"} {
		if got := museRun(t, "layered", museDrafts+same, "4.0"); got != base {
			t.Errorf("%s: %+v, want %+v", same, got, base)
		}
	}
	for want, eng := range map[string]string{
		"must match":                     museDrafts + "speculative_num_draft_tokens: 8, speculative_dflash_block_size: 7",
		"only supports":                  museDrafts + "speculative_num_draft_tokens: 8, speculative_num_steps: 2",
		"speculative_num_draft_tokens":   strings.TrimSuffix(museDrafts, ", "),
		"--speculative-draft-model-path": "speculative_algorithm: DFLASH, speculative_num_draft_tokens: 8",
		"flashinfer_autotune_skip_ops":   "flashinfer_autotune_skip_ops: [\"flashinfer::other\"]",
		"fp4_gemm_runner_backend":        "fp4_gemm_runner_backend: marlin",
	} {
		if _, msg, err := runMuse(t, "layered", eng, "1.0"); err == nil || !strings.Contains(msg, want) {
			t.Errorf("%s: error %v, stderr %q; want a refusal that says %q", eng, err, msg, want)
		}
	}
}

// GIVEN the 4-bit experts' kernel left out of FlashInfer's start-up tuning
// THEN no step gets cheaper by more than the tuner's own miss, a hundredth (it times experts drawn evenly, which this model does not use so),
// and one whose tuned tile is wider than the default costs more.
func TestSGLangMuseSparkUntunedExperts(t *testing.T) {
	tuned, untuned := museOn(t, "b200", 8, ""), museOn(t, "b200", 8, `flashinfer_autotune_skip_ops: ["flashinfer::trtllm_fp4_block_scale_moe"]`)
	dearer := false
	for n := 512; n <= 65536; n *= 2 {
		a, b := tuned(prefills(1, n)), untuned(prefills(1, n))
		if b < 0.99*a {
			t.Errorf("a %d-token prefill costs %v s tuned and %v untuned", n, a, b)
		}
		dearer = dearer || b > a
	}
	if !dearer {
		t.Error("no prefill costs more untuned")
	}
	if a, b := tuned(decodeBatch(1, 4096)), untuned(decodeBatch(1, 4096)); b < 0.99*a {
		t.Errorf("one decode costs %v s tuned and %v untuned", a, b)
	}
}
