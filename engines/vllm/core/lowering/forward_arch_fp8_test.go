// Original to blis-vllm.

package lowering

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// GIVEN the block-FP8 linear's kernel choice on sm90 with DeepGEMM off (CUTLASS blockwise)
// WHEN the depth is 16384, where an 8-bit weight with a 32-bit scale per 128 x 128 block has the
// size of a per-channel one (units.QuantFormat cannot tell them; the layered linear reads a CUTLASS
// entry of that size as per-channel)
// THEN the lowering refuses it naming Layer 6, and accepts every other depth with the CUTLASS row.
func TestTheBlockFP8CUTLASSLinearOfThePerChannelSizeIsRefused(t *testing.T) {
	f := &forwardBuilder{eng: vllmsettings.Settings{UseDeepGEMM: "0"}}
	if _, err := f.fp8BlockLinearRow(4096, 16384); err == nil || !strings.Contains(err.Error(), "layer 6") {
		t.Fatalf("depth 16384: %v, want a refusal", err)
	}
	for _, k := range []int{128, 1536, 3072, 16256, 16512} {
		if r, err := f.fp8BlockLinearRow(4096, k); err != nil || r != rowScaledMM {
			t.Fatalf("depth %d: %v, %v", k, r, err)
		}
	}
	// With DeepGEMM on, the same depth runs DeepGEMM (no ambiguity: its row tells the formats apart).
	g := &forwardBuilder{eng: vllmsettings.Settings{BlockScaleFP8FlashInfer: "0"}}
	if r, err := g.fp8BlockLinearRow(4096, 16384); err != nil || r != rowDeepGEMM {
		t.Fatalf("DeepGEMM depth 16384: %v, %v", r, err)
	}
}
