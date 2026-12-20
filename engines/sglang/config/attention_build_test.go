// Original to blis-sglang.

package config

import (
	"errors"
	"fmt"
	"testing"
)

// Behaviour contract (inference-sim/inference-sim#3168): a backend that server-args resolution
// accepts but ModelRunner refuses to build is refused, with the builder's message, before the
// pool runs. engineBuildRefusal restates the builders at c4af57ff from their source, independently
// of CheckAttentionBackendBuild, and the two must agree on every chip, attention architecture and
// (prefill, decode) pair:
//   - attention_backend_setup.py:92-102: an SSM model builds no attention backend;
//   - :216-245: the decode backend is built first, the prefill one after it when they differ;
//   - attention_registry.py:292-301: fa3 needs major 9, or major 8 on a model that is not MLA;
//   - :114-117: trtllm_mla needs an MLA model; :340-344: trtllm_mha needs one that is not.
func engineBuildRefusal(prefill, decode string, major int, arch string) string {
	if arch == "SSM" {
		return ""
	}
	mla := arch == "MLA"
	build := func(b string) string {
		switch {
		case b == "fa3" && !((major == 8 && !mla) || major == 9):
			return "FlashAttention v3 Backend requires SM>=80 and SM<=90. Please use `--attention-backend flashinfer`."
		case b == "trtllm_mla" && !mla:
			return "trtllm_mla backend can only be used with MLA models."
		case b == "trtllm_mha" && mla:
			return "trtllm_mha backend can only be used with non-MLA models."
		}
		return ""
	}
	if m := build(decode); m != "" {
		return m
	}
	if prefill != decode {
		return build(prefill)
	}
	return ""
}

func TestAttentionBackendsSGLangRefusesToBuildAreRefused(t *testing.T) {
	backends := []string{"flashinfer", "fa3", "fa4", "triton", "trtllm_mha", "trtllm_mla", "dsa", "dsv4"}
	refused, accepted := 0, 0
	for _, cc := range [][2]int{{8, 0}, {8, 9}, {9, 0}, {10, 0}, {10, 3}, {12, 0}} {
		for _, arch := range []string{"MHA", "MLA", "SSM"} {
			for _, p := range backends {
				for _, d := range backends {
					want := engineBuildRefusal(p, d, cc[0], arch)
					err := CheckAttentionBackendBuild(p, d, Chip{Capability: cc}, ModelFacts{AttentionArch: arch})
					name := fmt.Sprintf("sm%d%d %s prefill=%s decode=%s", cc[0], cc[1], arch, p, d)
					if want == "" {
						accepted++
						if err != nil {
							t.Errorf("%s: SGLang builds it; refused with %v", name, err)
						}
						continue
					}
					refused++
					var up *UpstreamRefusal
					if !errors.As(err, &up) || up.Message != want {
						t.Errorf("%s: SGLang refuses it with %q; got %v", name, want, err)
					}
				}
			}
		}
	}
	if refused == 0 || accepted == 0 {
		t.Fatalf("the sweep holds %d refused and %d accepted cases; it tests nothing", refused, accepted)
	}
}

// The oracle's server-args cases resolve each backend SGLang accepts; the build refuses exactly
// those the engine's builders refuse, among them qwen35-bf16-b200-tp8-attention-fa3 (FA3 on SM100).
func TestTheOraclesResolvedBackendsBuildAsSGLangBuildsThem(t *testing.T) {
	refusedNames := 0
	for _, c := range readAnswers(t).Cases {
		if c.Refused != nil || c.Resolved == nil {
			continue
		}
		str := func(k string) string { s, _ := c.Resolved[k].(string); return s }
		base, p, d := str("attention_backend"), str("prefill_attention_backend"), str("decode_attention_backend")
		if p == "" {
			p = base
		}
		if d == "" {
			d = base
		}
		want := engineBuildRefusal(p, d, c.Chip.Capability[0], c.ModelFacts.AttentionArch)
		err := CheckAttentionBackendBuild(p, d, c.Chip, c.ModelFacts)
		if (err != nil) != (want != "") {
			t.Errorf("%s (prefill %s, decode %s): SGLang's builders refuse %q; got %v", c.Name, p, d, want, err)
		}
		if want != "" {
			refusedNames++
		}
	}
	if refusedNames == 0 {
		t.Error("no oracle case resolves a backend SGLang refuses to build; the FA3-on-SM100 case is gone")
	}
}
