package cmd

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	latencykernel "github.com/inference-sim/inference-sim/substrate/kernel"
)

const (
	qwen38B200 = "qwen3.8-nvfp4-b200-tp1-sglang.yaml"
	qwen38H200 = "qwen3.8-fp8-h200-tp2-ep2-sglang.yaml"
)

// qwen38 opens Qwen3.8 from one of its fixtures with settings.
func qwen38(t *testing.T, file, settings string) (*latencykernel.Layered, error) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, file))
	if err != nil {
		t.Fatal(err)
	}
	return sglangLayeredOfDoc(strings.Replace(string(b), "engine: {trust", "engine: {"+settings+"trust", 1))
}

// us38 is the microseconds batch takes with settings.
func us38(t *testing.T, file, settings string, batch kernel.Batch) float64 {
	t.Helper()
	k, err := qwen38(t, file, settings)
	if err != nil {
		t.Fatalf("%s, %s: %v", file, settings, err)
	}
	return k.StepTimeInto(batch, nil).Overlap.Seconds() * 1e6
}

// GIVEN Qwen3.8 on one B200 and on two H200, whose attention reads at most a fixed number of selected tokens and whose
// other layers keep a state of fixed size
// WHEN decodes of growing batches and contexts, verifies of growing width and long prefills are priced
// THEN each takes longer than a smaller one; sixteen times the context, past the tokens selected, adds less than a quarter; and
// a prefill of twice the tokens takes less than 2.2 times as long, for the scores of its index are all that grows faster.
func TestQwen38PaysForTheTokensItSelectsNotForItsContext(t *testing.T) {
	for _, file := range []string{qwen38B200, qwen38H200} {
		last := 0.0
		for _, n := range []int{1, 8, 32, 64} {
			near, far := us38(t, file, "", rowsBatch(n, 1, 8000)), us38(t, file, "", rowsBatch(n, 1, 128000))
			if near <= last || far < near || far > 1.25*near {
				t.Errorf("%s: %d requests take %.0f us at 8,000 tokens of context and %.0f at 128,000; fewer took %.0f", file, n, near, far, last)
			}
			last = near
		}
		if two, four := us38(t, file, chain2, rowsBatch(8, 2, 8000)), us38(t, file, chain4, rowsBatch(8, 4, 8000)); four <= two {
			t.Errorf("%s: a verify of 4 tokens a request takes %.0f us, of 2 %.0f", file, four, two)
		}
		if one, two := us38(t, file, "", prefillBatch(8192)), us38(t, file, "", prefillBatch(16384)); two <= one || two > 2.2*one {
			t.Errorf("%s: a prefill of 16,384 tokens takes %.0f us, of 8,192 %.0f", file, two, one)
		}
	}
}

// GIVEN Qwen3.8's settings that choose where or how a part of its forward runs
// WHEN one is changed
// THEN the steps that run the part move and the others do not: an 8-bit index is read faster by long contexts and not at all by
// ones whose tokens are all selected; the n-gram table is in host memory unless the
// flag says otherwise, read while the layer before it runs, and one on the GPU adds its lookup to a prefill; the sum inside the experts' second
// GEMM moves H200, whose experts run Triton's kernels, and not B200, whose experts run FlashInfer's; and the drafter's own cache
// width moves verifies alone.
func TestQwen38SettingsMoveTheStepsTheyRunIn(t *testing.T) {
	far, all, prefill, verify := rowsBatch(32, 1, 128000), rowsBatch(32, 1, 300), prefillBatch(16384), rowsBatch(8, 4, 8000)
	for _, c := range []struct {
		file, base, setting string
		batch               kernel.Batch
		want                int // the sign of the change
	}{
		{qwen38B200, "", "qsa_indexer_dtype: fp8_e4m3, ", far, -1},
		{qwen38B200, "", "qsa_indexer_dtype: fp8_e4m3, ", all, 0},
		{qwen38B200, "", "ple_offload_embedding: true, ", prefill, 0},
		{qwen38B200, "", "ple_offload_embedding: false, ", prefill, 1},
		{qwen38H200, "", "enable_fused_moe_sum_all_reduce: true, ", prefill, -1},
		{qwen38B200, "", "enable_fused_moe_sum_all_reduce: true, ", prefill, 0},
		{qwen38B200, chain4, "speculative_draft_kv_cache_dtype: bf16, ", verify, 1},
		{qwen38B200, chain4, "speculative_draft_kv_cache_dtype: auto, ", verify, 0},
	} {
		was, is := us38(t, c.file, c.base, c.batch), us38(t, c.file, c.base+c.setting, c.batch)
		got := 0
		if math.Abs(was-is) > 1e-5*was {
			if got = 1; is < was {
				got = -1
			}
		}
		if got != c.want {
			t.Errorf("%s, %s: %.2f us, %.2f without; want a change of sign %d", c.file, c.setting, is, was, c.want)
		}
	}
}
