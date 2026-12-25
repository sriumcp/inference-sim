package cmd

import (
	"strings"
	"testing"
)

const (
	routedRunner  = "moe_runner_backend: flashinfer_trtllm_routed"
	megaMoETokens = "SGLANG_OPT_DEEPGEMM_MEGA_MOE_NUM_MAX_TOKENS_PER_RANK"
	megaMoERoom   = "env: {" + megaMoETokens + ": 32768}"
)

func withEdits(sets ...map[string]string) map[string]string {
	all := map[string]string{}
	for _, m := range sets {
		for k, v := range m {
			all[k] = v
		}
	}
	return all
}

// GIVEN MiniMax-M3.1-Flash, whose checkpoint names packed NVFP4 experts beside MXFP8 projections, on Blackwell
// THEN SGLang packs its KV cache too: a page of 128 tokens holds, for each of 60 layers, one KV head's keys and values and
// one index key of 128 elements, each 16 elements in 9 bytes (minimax_m3_nvfp4_pool.py:32-74@c4af57ff), every token kept
// although the attention reads 16 blocks. A cache or a page of another form is refused with SGLang's reason.
func TestSGLangMiniMaxM31PacksItsKVCache(t *testing.T) {
	r, msg, err := runDSpark(t, withoutDSpark)
	if err != nil {
		t.Fatal(err, msg)
	}
	if want := 60 * (2*128 + 128) * 9. / 16; r.kvPerToken != want {
		t.Errorf("%.0f KV bytes a token on a rank, want %.0f", r.kvPerToken, want)
	}
	for name, c := range map[string]struct{ line, want string }{
		"a bfloat16 cache":   {"kv_cache_dtype: bf16", "requires --kv-cache-dtype fp8_e4m3"},
		"a page of 64":       {"page_size: 64", "requires --page-size 128"},
		"another all-to-all": {"moe_a2a_backend: deepep", "requires --moe-a2a-backend none or megamoe"},
	} {
		t.Run(name, func(t *testing.T) {
			edits := withEdits(withoutDSpark, map[string]string{routedRunner: routedRunner + "\n" + c.line})
			if _, msg, err := runDSpark(t, edits); err == nil || !strings.Contains(msg, c.want) {
				t.Errorf("error %v, stderr %q; want a refusal that says %q", err, msg, c.want)
			}
		})
	}
}

// GIVEN no expert runner stated
// THEN the experts run MegaMoE, as they do when it is named, and not the routed TRT-LLM kernel; and a buffer smaller
// than the largest verify step is refused, naming the variable that sizes it.
func TestSGLangMiniMaxM31RunsMegaMoEByDefault(t *testing.T) {
	routed, msg, err := runDSpark(t, withoutDSpark)
	if err != nil {
		t.Fatal(err, msg)
	}
	auto, msg, err := runDSpark(t, withEdits(withoutDSpark, map[string]string{routedRunner: megaMoERoom}))
	if err != nil {
		t.Fatal(err, msg)
	}
	named, msg, err := runDSpark(t, withEdits(withoutDSpark, map[string]string{routedRunner: "moe_a2a_backend: megamoe\nmoe_runner_backend: deep_gemm\n" + megaMoERoom}))
	if err != nil {
		t.Fatal(err, msg)
	}
	if auto != named || auto.tpot == routed.tpot {
		t.Errorf("unstated %+v, MegaMoE named %+v, routed TRT-LLM %+v; want the first two alike and the last apart", auto, named, routed)
	}
	// 64 requests of 8 verified tokens each are 512 rows.
	for tokens, want := range map[string]string{"511": "512 tokens", "512": "prefill token budget"} {
		_, msg, err = runDSpark(t, map[string]string{routedRunner: "env: {" + megaMoETokens + ": " + tokens + "}"}, acceptedPerStep("4.0")...)
		if err == nil || !strings.Contains(msg, megaMoETokens) || !strings.Contains(msg, want) {
			t.Errorf("room for %s tokens: error %v, stderr %q; want a refusal that says %q", tokens, err, msg, want)
		}
	}
}

// Below Blackwell the checkpoint runs Marlin's experts and FA3, and its cache stays in the model's own dtype.
func TestSGLangMiniMaxM31OnHopperKeepsAnUnpackedCache(t *testing.T) {
	edits := withEdits(withoutDSpark, map[string]string{routedRunner: "", "mem_fraction_static: 0.8": "mem_fraction_static: 0.9"})
	r, msg, err := runDSparkOn(t, "h200", edits)
	if err != nil {
		t.Fatal(err, msg)
	}
	if want := 60 * (2*128 + 128) * 2.; r.kvPerToken != want {
		t.Errorf("%.0f KV bytes a token on a rank, want %.0f", r.kvPerToken, want)
	}
}
