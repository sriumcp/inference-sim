// Original to blis-vllm.

package lowering

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
)

// GIVEN MiniMax-M2's attention on the layered forward
// WHEN the stated backend, the device, the cache, attention_config.use_trtllm_attention and the head dim vary
// THEN the decode runs XQA over an fp8 cache (fp8 KV write) exactly when vLLM's FlashInfer backend selects
// it (FLASHINFER, in any case or through attention_config.backend; sm_90a; fp8 cache; TRT-LLM attention not
// forced off; head dim 16-256 in steps of 16), TRT-LLM's generated attention over the stated cache on sm_100a and sm_103a, and
// FA3 over a bf16 cache otherwise.
func TestMiniMaxAttentionRunsXQAWhereFlashInferSelectsIt(t *testing.T) {
	off, on := false, true
	for _, c := range []struct {
		eng   vllmsettings.Settings
		arch  string
		bytes float64
		d     int
		xqa   bool
	}{
		{vllmsettings.Settings{AttentionBackend: "FLASHINFER"}, "sm_90a", 1, 128, true},
		{vllmsettings.Settings{AttentionBackend: "flashinfer"}, "sm_90a", 1, 128, true},
		{vllmsettings.Settings{AttentionConfigBackend: "FLASHINFER"}, "sm_90a", 1, 128, true},
		{vllmsettings.Settings{AttentionBackend: "FLASHINFER", UseTRTLLMAttention: &on}, "sm_90a", 1, 128, true},
		{vllmsettings.Settings{AttentionBackend: "FLASHINFER", UseTRTLLMAttention: &off}, "sm_90a", 1, 128, false},
		{vllmsettings.Settings{AttentionBackend: "FLASHINFER"}, "sm_100a", 1, 128, false},
		{vllmsettings.Settings{AttentionBackend: "FLASHINFER"}, "sm_103a", 1, 128, false},
		{vllmsettings.Settings{AttentionBackend: "FLASHINFER"}, "sm_90a", 2, 128, false},
		{vllmsettings.Settings{AttentionBackend: "FLASHINFER"}, "sm_90a", 1, 512, false},
		{vllmsettings.Settings{AttentionBackend: "FLASHINFER"}, "sm_90a", 1, 72, false},
		{vllmsettings.Settings{AttentionBackend: "FLASH_ATTN"}, "sm_90a", 1, 128, false},
		{vllmsettings.Settings{}, "sm_90a", 1, 128, false},
	} {
		f := &forwardBuilder{eng: c.eng, arch: c.arch, kvBytes: c.bytes}
		r, cache, dt, err := f.minimaxAttention(c.d)
		if err != nil {
			t.Fatalf("%+v: %v", c, err)
		}
		want, fp8 := rowFA3, c.xqa
		if c.xqa {
			want = rowXQA
		}
		if computeCapability10(c.arch) {
			want, fp8 = rowTRTAttn, c.bytes == 1
		}
		if r != want || fp8 != (dt == plan.DtypeFP8) || fp8 != (cache == fp8CacheFormat) || !fp8 && cache != bf16Format {
			t.Errorf("%+v %s %g d%d: row %v, cache %+v, dtype %s", c.eng, c.arch, c.bytes, c.d, r, cache, dt)
		}
	}
}

// GIVEN the Triton experts row and another experts row
// WHEN VLLM_USE_DEEP_GEMM and VLLM_USE_DEEP_GEMM_E8M0 vary
// THEN the fused activation-quant mode is stated exactly when DeepGEMM's E8M0 scales are not in use
// (either env off), never for another row, and a value vLLM's int() refuses is refused.
func TestTritonActQuantFollowsDeepGEMME8M0(t *testing.T) {
	for _, c := range []struct {
		dg, e8 string
		want   int
	}{{"", "", 0}, {"1", "1", 0}, {"0", "", tritonActQuantFused}, {"", "0", tritonActQuantFused}, {"0", "0", tritonActQuantFused}} {
		f := &forwardBuilder{eng: vllmsettings.Settings{UseDeepGEMM: c.dg, UseDeepGEMME8M0: c.e8}}
		if got, err := f.tritonActQuant(rowTritonMoE); err != nil || got != c.want {
			t.Errorf("DEEP_GEMM %q E8M0 %q: %d, %v; want %d", c.dg, c.e8, got, err, c.want)
		}
		if got, err := f.tritonActQuant(rowFICutlassMoE); err != nil || got != 0 {
			t.Errorf("FlashInfer CUTLASS row: %d, %v", got, err)
		}
	}
	f := &forwardBuilder{eng: vllmsettings.Settings{UseDeepGEMME8M0: "yes"}}
	if _, err := f.tritonActQuant(rowTritonMoE); err == nil {
		t.Error("E8M0 \"yes\": accepted, want a refusal")
	}
}
