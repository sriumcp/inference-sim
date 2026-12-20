// Original to blis-sglang.

package blissglang

import (
	"strings"
	"testing"
)

// GIVEN the layered table
// WHEN a launch names a row the table lists and one it does not
// THEN the first resolves with its pinned version and code hash, and the second is refused naming
// the missing row (DESIGN_R4 §2.5.2: no launch is priced without a row).
func TestLayeredImplementationResolvesOnlyListedRows(t *testing.T) {
	k, err := LayeredImplementation("attention.decode", "sgl-flash-attn3", "flash_attn_varlen_func", "sm_90a")
	if err != nil {
		t.Fatal(err)
	}
	if k.Version != "v1" || k.CodeHash == "" || k.Arch != "sm_90a" {
		t.Fatalf("resolved %+v", k)
	}
	if _, err := LayeredImplementation("attention.decode", "sgl-flash-attn3", "flash_attn_varlen_func", "sm_80"); err == nil || !strings.Contains(err.Error(), "sm_80") {
		t.Fatalf("an unlisted arch resolved: %v", err)
	}
	if _, err := LayeredImplementation("gemm", "vllm-csrc", "_C.custom_all_reduce", "sm_90a"); err == nil {
		t.Fatal("a vLLM row resolved in the SGLang table")
	}
}
