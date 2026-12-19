// Original to blis-sglang.

package sglangengine

import (
	"errors"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// The engine refuses at start-up a backend SGLang's ModelRunner refuses to build
// (inference-sim/inference-sim#3168): the oracle case that states fa3 on a B200 resolves, and
// SGLang then asserts in create_flashattention_v3_backend (attention_registry.py:292-301@c4af57ff).
// The same arguments on an H100 start.
func TestStartUpRefusesFA3WhereSGLangCannotBuildIt(t *testing.T) {
	start := func(oracleCase string) error {
		b, err := yaml.Marshal(map[string]any{"model_path": "m", "attention_backend": "fa3", "tp_size": 8})
		if err != nil {
			t.Fatal(err)
		}
		h := newHost()
		h.oracleCase = oracleCase
		h.arch = "Qwen3_5MoeForConditionalGeneration"
		_, err = FactoryFor(hybridHost{fakeHost: h}).New(specOf(t, string(b)))
		return err
	}
	err := start("qwen35-bf16-b200-tp8-attention-fa3")
	var up *config.UpstreamRefusal
	if !errors.As(err, &up) || !strings.HasPrefix(up.Message, "FlashAttention v3 Backend requires SM>=80 and SM<=90") {
		t.Fatalf("fa3 on SM100: want SGLang's build refusal, got %v", err)
	}
	if err := start("qwen-h100-defaults"); errors.As(err, &up) && strings.Contains(up.Message, "FlashAttention v3") {
		t.Fatalf("fa3 on SM90 builds in SGLang; refused: %v", err)
	}
}
