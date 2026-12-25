package config

import (
	"errors"
	"strings"
	"testing"
)

func refusedField(t *testing.T, in Input) string {
	t.Helper()
	_, err := Resolve(in)
	var nm *NotModelled
	if !errors.As(err, &nm) {
		t.Fatalf("got %v, want a refusal", err)
	}
	return nm.Name
}

// A stated list of decode graph sizes captures its largest, whatever order it is written in.
func TestTheLargestStatedDecodeGraphSizeIsTheOneCaptured(t *testing.T) {
	for _, sizes := range [][]any{{1, 8, 40}, {40, 1, 8}} {
		got, err := Resolve(caseInput(t, "qwen-h100-defaults", map[string]any{
			"cuda_graph_bs_decode": sizes, "cuda_graph_backend_decode": "full"}, nil))
		if err != nil {
			t.Fatal(err)
		}
		if n := got.Args.CudaGraphConfig.Decode.MaxBs; n == nil || *n != 40 {
			t.Errorf("sizes %v capture up to %v, want 40", sizes, n)
		}
	}
}

// Naming the kernel that auto selects changes nothing on Blackwell. On Hopper auto selects another, so the
// name is refused there.
func TestTheUnquantizedKernelMayBeNamedOnlyWhereItIsTheDefault(t *testing.T) {
	named := map[string]any{"bf16_gemm_backend": "cutedsl"}
	if _, err := Resolve(caseInput(t, "qwen-b200-defaults", named, nil)); err != nil {
		t.Errorf("on B200: %v", err)
	}
	if f := refusedField(t, caseInput(t, "qwen-h100-defaults", named, nil)); f != "bf16_gemm_backend" {
		t.Errorf("on H100 the refusal names %s", f)
	}
}

// The interval is one scheduler's own; the lockstep groups of attention data parallelism are refused.
func TestThePrefillDecodeIntervalNeedsOneScheduler(t *testing.T) {
	stated := map[string]any{"prefill_decode_interval": 16, "prefill_decode_interval_min_bs": 4}
	got, err := Resolve(caseInput(t, "glm53-h100-tp8", stated, nil))
	if err != nil {
		t.Fatal(err)
	}
	if n, b := got.Args.PrefillDecodeInterval, got.Args.PrefillDecodeIntervalMinBs; n == nil || *n != 16 || b != 4 {
		t.Errorf("resolved to %v and %v, want 16 and 4", n, b)
	}
	if f := refusedField(t, caseInput(t, "glm53-h100-tp8-dp8-attn", stated, nil)); f != "prefill_decode_interval" {
		t.Errorf("the refusal names %s", f)
	}
	stated["prefill_decode_interval"] = 0
	if _, err := Resolve(caseInput(t, "glm53-h100-tp8-dp8-attn", stated, nil)); err != nil {
		t.Errorf("an interval of zero defers nothing: %v", err)
	}
}

// The window pool's share is a fraction, as SGLang checks it, and DeepSeek-V4 sizes its pool otherwise.
func TestTheWindowPoolShareIsAFraction(t *testing.T) {
	for _, ratio := range []float64{0, -0.5, 1.5} {
		_, err := Resolve(caseInput(t, "qwen-h100-defaults", map[string]any{"swa_full_tokens_ratio": ratio}, nil))
		if err == nil || !strings.Contains(err.Error(), "swa-full-tokens-ratio") {
			t.Errorf("%v: got %v, want SGLang's range error", ratio, err)
		}
	}
	if _, err := Resolve(caseInput(t, "qwen-h100-defaults", map[string]any{"swa_full_tokens_ratio": 0.3}, nil)); err != nil {
		t.Error(err)
	}
	if f := refusedField(t, caseInput(t, "dsv4flash-b200-tp8", map[string]any{"swa_full_tokens_ratio": 0.3}, nil)); f != "swa_full_tokens_ratio" {
		t.Errorf("the refusal names %s", f)
	}
}

// The recorded recurrent state resolves to an fp32 checkpoint when none is named, keeps a named one, and is refused with
// what SGLang refuses beside it.
func TestTheRecordedRecurrentStateResolvesAsSGLangDoes(t *testing.T) {
	on := map[string]any{"enable_linear_replayssm_spec": true}
	for named, want := range map[string]string{"": "float32", "bfloat16": "bfloat16"} {
		in := caseInput(t, "qwen35-bf16-h100-tp4", on, nil)
		if named != "" {
			in.Args["mamba_ssm_dtype"] = named
		}
		got, err := Resolve(in)
		if err != nil {
			t.Fatal(err)
		}
		if d := got.Args.MambaSsmDtype; d == nil || *d != want {
			t.Errorf("named %q: resolved to %v, want %s", named, d, want)
		}
	}
	on["disaggregation_mode"] = "prefill"
	if _, err := Resolve(caseInput(t, "qwen35-bf16-h100-tp4", on, nil)); err == nil || !strings.Contains(err.Error(), "enable-linear-replayssm-spec") {
		t.Errorf("on a prefill node: %v", err)
	}
}
