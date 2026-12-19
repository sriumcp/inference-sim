// Original to blis-vllm.

package lowering

import (
	"math"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

func f64(x float64) *float64 { return &x }
func i(x int) *int           { return &x }

// GIVEN default sampling parameters (override_generation_config) WHEN the sampler path is resolved
// THEN it is the passes vLLM's sampler runs at the pin for rows on those defaults
// (v1/worker/gpu/sample/states.py:62-155, sampler.py:277-330@3b3ffc97): nil for greedy and for the
// neutral defaults, the temperature kernel off at 0 and 1, top-k off at 0, -1 and the vocabulary,
// and the fused FlashInfer sampler only where FlashInfer's sampler is supported.
func TestRequestSampler_ThePinsPasses(t *testing.T) {
	const vocab = 1000
	h200 := func(d *vllmsettings.SamplingDefaults) (*SamplerPath, error) {
		return requestSampler(d, vocab, "", 9, 0, 132)
	}
	for _, tc := range []struct {
		name string
		d    *vllmsettings.SamplingDefaults
		want *SamplerPath
	}{
		{"unstated", nil, nil},
		{"neutral defaults (gpt-oss, kimi)", &vllmsettings.SamplingDefaults{Temperature: f64(1), TopK: i(0), TopP: f64(1)}, nil},
		{"greedy resets top-k, top-p, min-p", &vllmsettings.SamplingDefaults{Temperature: f64(0), TopK: i(20), TopP: f64(0.5), MinP: f64(0.3)}, nil},
		{"below eps is greedy", &vllmsettings.SamplingDefaults{Temperature: f64(5e-6), TopP: f64(0.9)}, nil},
		{"top_k -1 is off", &vllmsettings.SamplingDefaults{TopK: i(-1)}, nil},
		{"top_k at the vocabulary is off", &vllmsettings.SamplingDefaults{TopK: i(vocab)}, nil},
		{"top_k above the vocabulary is off", &vllmsettings.SamplingDefaults{TopK: i(vocab + 5)}, nil},
		{"gemma-4: top-k and top-p", &vllmsettings.SamplingDefaults{Temperature: f64(1), TopK: i(64), TopP: f64(0.95)},
			&SamplerPath{TopKTopP: true, Fused: true}},
		{"glm-5.1: top-p alone", &vllmsettings.SamplingDefaults{Temperature: f64(1), TopK: i(0), TopP: f64(0.95)},
			&SamplerPath{TopKTopP: true, Fused: true}},
		{"qwen3.5: temperature and top-k/top-p", &vllmsettings.SamplingDefaults{Temperature: f64(0.6), TopK: i(20), TopP: f64(0.95)},
			&SamplerPath{Temperature: true, TopKTopP: true, Fused: true}},
		{"temperature alone", &vllmsettings.SamplingDefaults{Temperature: f64(0.7)}, &SamplerPath{Temperature: true}},
		{"min-p alone", &vllmsettings.SamplingDefaults{MinP: f64(0.05)}, &SamplerPath{MinP: true}},
	} {
		got, err := h200(tc.d)
		if err != nil || (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) || (got != nil && got.String() == "") {
			t.Errorf("%s: got %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	topk := &vllmsettings.SamplingDefaults{TopK: i(50)}
	for _, tc := range []struct {
		name         string
		env          string
		major, minor int
		sms          int
		fused        bool
	}{
		{"H200", "", 9, 0, 132, true}, {"A100", "", 8, 0, 108, true}, {"sm 12.1", "", 12, 1, 48, true},
		{"env off", "0", 9, 0, 132, false}, {"env on", "1", 9, 0, 132, true},
		{"sm 7.5", "", 7, 5, 68, false}, {"sm 12.2", "", 12, 2, 48, false},
		{"16 SMs", "", 9, 0, 16, false}, {"17 SMs", "", 9, 0, 17, true},
	} {
		got, err := requestSampler(topk, vocab, tc.env, tc.major, tc.minor, tc.sms)
		if err != nil || got == nil || !got.TopKTopP || got.Fused != tc.fused {
			t.Errorf("%s: got %+v, %v; want fused=%v", tc.name, got, err, tc.fused)
		}
	}
}

// GIVEN a default sampling parameter vLLM refuses (SamplingParams._verify_args,
// vllm/sampling_params.py:696-730@3b3ffc97) WHEN the sampler path is resolved THEN it is refused
// naming the key, and the boundary values vLLM accepts are accepted.
func TestRequestSampler_RefusesWhatVLLMRefuses(t *testing.T) {
	for _, tc := range []struct {
		d   vllmsettings.SamplingDefaults
		key string
	}{
		{vllmsettings.SamplingDefaults{Temperature: f64(math.NaN())}, "temperature"},
		{vllmsettings.SamplingDefaults{Temperature: f64(math.Inf(1))}, "temperature"},
		{vllmsettings.SamplingDefaults{Temperature: f64(-0.1)}, "temperature"},
		{vllmsettings.SamplingDefaults{Temperature: f64(2.01)}, "temperature"},
		{vllmsettings.SamplingDefaults{TopP: f64(0)}, "top_p"},
		{vllmsettings.SamplingDefaults{TopP: f64(1.01)}, "top_p"},
		{vllmsettings.SamplingDefaults{TopK: i(-2)}, "top_k"},
		{vllmsettings.SamplingDefaults{MinP: f64(-0.01)}, "min_p"},
		{vllmsettings.SamplingDefaults{MinP: f64(1.01)}, "min_p"},
	} {
		if _, err := requestSampler(&tc.d, 1000, "", 9, 0, 132); err == nil || !strings.Contains(err.Error(), "override_generation_config."+tc.key) {
			t.Errorf("%+v: err %v, want a refusal naming %s", tc.d, err, tc.key)
		}
	}
	for _, ok := range []vllmsettings.SamplingDefaults{{Temperature: f64(2)}, {Temperature: f64(0)}, {TopP: f64(1)},
		{TopP: f64(1e-9)}, {TopK: i(-1)}, {MinP: f64(0)}, {MinP: f64(1)}} {
		if _, err := requestSampler(&ok, 1000, "", 9, 0, 132); err != nil {
			t.Errorf("%+v: refused %v; vLLM accepts it", ok, err)
		}
	}
}
