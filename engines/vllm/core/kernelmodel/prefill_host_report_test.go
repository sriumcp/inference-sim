package kernelmodel

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// TestPrefillHostReport prints both cores' prefill step estimates (one request of T prompt tokens,
// one step) for the DECODE_GAP configurations: experiment diagnostics, BLIS_PF_REPORT=1.
func TestPrefillHostReport(t *testing.T) {
	if os.Getenv("BLIS_PF_REPORT") == "" {
		t.Skip("report: BLIS_PF_REPORT=1")
	}
	cell := strings.ReplaceAll(minimaxScenarioDoc, "enable_prefix_caching: false, max_model_len: 131072, moe_backend: triton, block_size: 64,\n      override_generation_config: {temperature: 0.7, top_k: 40, top_p: 0.95}}",
		"enable_prefix_caching: false, max_model_len: 131072, moe_backend: triton, block_size: 16, attention_backend: FLASHINFER, compilation_config: {cudagraph_mode: PIECEWISE}, kv_cache_dtype: fp8}")
	cell = strings.ReplaceAll(cell, "max_num_batched_tokens: 8192", "max_num_batched_tokens: 32768")
	gpt := strings.ReplaceAll(layeredScenarioDoc, "TP", "1")
	gpt = strings.ReplaceAll(gpt, "enable_prefix_caching: false", "enable_prefix_caching: false, moe_backend: marlin, block_size: 16, attention_backend: FLASH_ATTN")
	for _, c := range []struct{ name, doc string }{{"minimax-tp4", cell}, {"gpt-oss-tp1", gpt}} {
		for _, layered := range []bool{true, false} {
			m := openDoc(t, c.doc, layered)
			for _, T := range []int{512, 1024, 8192} {
				reqs := []ReqShape{{Scheduled: T, Computed: 0, PromptLen: T}}
				e := m.Kernel().StepTime(kernel.Batch{Reqs: reqs})
				var keys []string
				for k, v := range e.PerResource {
					keys = append(keys, fmt.Sprintf("%s=%.0f", k, v.Seconds()*1e6))
				}
				sort.Strings(keys)
				t.Logf("%s layered=%v T=%d step=%dus overlap=%.0f nooverlap=%.0f res %v", c.name, layered, T,
					m.StepTimeOfShapes(reqs), e.Overlap.Seconds()*1e6, e.NoOverlap.Seconds()*1e6, keys)
			}
		}
	}
}
