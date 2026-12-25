package cmd

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// GIVEN DeepSeek-R1 with attention data parallelism WHEN one rank's step is priced THEN it waits for the experts of the
// whole group: it costs more as the other ranks bring more tokens, though its own requests stay the same, and more as its
// own do.
func TestDPAttentionStepPricesTheGroupsExperts(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(sglLayeredDir, "deepseek-r1-fp4-b200-tp1dp4ep-sglang.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	k, err := sglangLayeredOfDoc(string(b))
	if err != nil {
		t.Fatal(err)
	}
	step := func(own, group int) float64 {
		reqs := make([]kernel.ReqShape, own)
		for i := range reqs {
			reqs[i] = kernel.ReqShape{Scheduled: 1, Computed: 2000, PromptLen: 1500}
		}
		return k.StepTime(kernel.Batch{Reqs: reqs, DecodeThreshold: 1, GroupTokens: group}).Overlap.Seconds() * 1e3
	}
	if a, b, c := step(16, 64), step(16, 128), step(16, 256); !(a < b && b < c) {
		t.Errorf("a rank of 16 decoders steps in %.3f, %.3f and %.3f ms as the group brings 64, 128 and 256 tokens: it must rise", a, b, c)
	}
	if a, b := step(16, 256), step(64, 256); a >= b {
		t.Errorf("16 decoders of the group's 256 step in %.3f ms, 64 in %.3f: a rank's own work must count", a, b)
	}
}
