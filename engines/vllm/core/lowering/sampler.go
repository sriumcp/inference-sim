// Original to blis-vllm.

package lowering

import (
	"fmt"
	"math"
	"strings"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// SamplerPath is which of the sampler's optional passes a step runs over the logits rows of
// requests on the default sampling parameters. The lowering states it as the request_sampler note
// for a cost model that prices it; no price reads it yet.
type SamplerPath struct {
	// Temperature is the temperature kernel: a temperature other than 0 and 1.
	Temperature bool
	// MinP is the min-p kernel: a min_p above 0.
	MinP bool
	// TopKTopP is the top-k/top-p pass: a top_k below the vocabulary or a top_p below 1.
	TopKTopP bool
	// Fused is that pass run as FlashInfer's fused top-k/top-p sampler, which replaces both the
	// masking pass and the argmax; false runs the masking pass, then the argmax.
	Fused bool
}

// String is the note's value: the passes beyond the argmax, joined by "+".
func (p SamplerPath) String() string {
	var out []string
	if p.Temperature {
		out = append(out, "temperature")
	}
	if p.MinP {
		out = append(out, "min_p")
	}
	switch {
	case p.TopKTopP && p.Fused:
		out = append(out, "top_k_top_p_fused")
	case p.TopKTopP:
		out = append(out, "top_k_top_p")
	}
	return strings.Join(out, "+")
}

// samplingEps is vLLM's _SAMPLING_EPS: a temperature below it is greedy (vllm/sampling_params.py:32@3b3ffc97).
const samplingEps = 1e-5

// requestSampler is the sampler path vLLM runs each step for requests on the default sampling
// parameters d (override_generation_config), with a vocabulary of vocab tokens, on a part of compute capability major.minor with sms
// streaming multiprocessors; nil is the path with no pass beyond the argmax. A value vLLM refuses is
// refused with its message.
//
//   - A request's parameters are checked and a greedy one normalised as SamplingParams does
//     (vllm/sampling_params.py:654-659, 696-730@3b3ffc97): temperature in [0, 2], top_p in (0, 1],
//     top_k at least -1, min_p in [0, 1]; below samplingEps top_p, top_k and min_p are reset.
//   - The temperature kernel launches unless every row is at 0 or 1 (states.py:108-119); min-p
//     unless every min_p is 0 (:121-130); top-k/top-p unless every top_k is the vocabulary (0, -1
//     and any above it are, :62-76) and every top_p 1 (:132-144).
//   - With top-k/top-p, the fused FlashInfer sampler replaces the masking pass and the Gumbel argmax
//     when no row is greedy or seeded (sampler.py:302-330@3b3ffc97, so rows on the defaults
//     qualify) and FlashInfer's sampler is supported: VLLM_USE_FLASHINFER_SAMPLER not 0, compute
//     capability 8.0 through 12.1, more than 16 SMs (v1/sample/ops/topk_topp_sampler.py:83-140,
//     v1/attention/backends/flashinfer.py:871-879@3b3ffc97).
func requestSampler(d *vllmsettings.SamplingDefaults, vocab int, flashInferEnv string, major, minor, sms int) (*SamplerPath, error) {
	if d == nil {
		return nil, nil
	}
	temp, topP, minP, topK := 1.0, 1.0, 0.0, 0
	if d.Temperature != nil {
		temp = *d.Temperature
	}
	if d.TopP != nil {
		topP = *d.TopP
	}
	if d.MinP != nil {
		minP = *d.MinP
	}
	if d.TopK != nil {
		topK = *d.TopK
	}
	switch {
	case math.IsNaN(temp) || math.IsInf(temp, 0):
		return nil, fmt.Errorf("override_generation_config.temperature: vLLM refuses it: temperature must be a finite number, got %v (vllm/sampling_params.py:696-700@3b3ffc97)", temp)
	case temp < 0 || temp > 2:
		return nil, fmt.Errorf("override_generation_config.temperature: vLLM refuses it: temperature must be in [0, 2], got %v (vllm/sampling_params.py:702-713@3b3ffc97)", temp)
	case !(topP > 0 && topP <= 1):
		return nil, fmt.Errorf("override_generation_config.top_p: vLLM refuses it: top_p must be in (0, 1], got %v (vllm/sampling_params.py:714-719@3b3ffc97)", topP)
	case topK < -1:
		return nil, fmt.Errorf("override_generation_config.top_k: vLLM refuses it: top_k must be -1 (disable), or at least 1, got %d (vllm/sampling_params.py:721-724@3b3ffc97)", topK)
	case !(minP >= 0 && minP <= 1):
		return nil, fmt.Errorf("override_generation_config.min_p: vLLM refuses it: min_p must be in [0, 1], got %v (vllm/sampling_params.py:729-730@3b3ffc97)", minP)
	}
	if temp < samplingEps {
		return nil, nil // greedy: top_p 1, top_k 0, min_p 0, and no temperature kernel
	}
	p := SamplerPath{Temperature: temp != 1, MinP: minP > 0, TopKTopP: (topK > 0 && topK < vocab) || topP != 1}
	if p.TopKTopP {
		cc := major*10 + minor
		p.Fused = flashInferEnv != "0" && cc >= 80 && cc <= 121 && sms > 16
	}
	if p == (SamplerPath{}) {
		return nil, nil
	}
	return &p, nil
}
