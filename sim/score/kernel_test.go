package score

import (
	"encoding/json"
	"testing"
)

// TestKernel_ParityWithRound3Fit scores the r11a physical-safe waves fit's rows (exported once
// from its checkpoint: breadth/kernel_score.py score_input) and compares the table with the one
// run_breadth.py assemble() committed in breadth/results/breadth-h200_sxm-r11a-physical-safe.json,
// and the gate statistics with loop.py kernel_stats() on that file.
func TestKernel_ParityWithRound3Fit(t *testing.T) {
	var in KernelInput
	if err := json.Unmarshal(readGz(t, "r11a-kernel-input.json.gz"), &in); err != nil {
		t.Fatal(err)
	}
	rep, err := ScoreKernel(&in)
	if err != nil {
		t.Fatal(err)
	}
	var want struct {
		PerFamily   any            `json:"per_family"`
		PerGroup    any            `json:"per_group"`
		KernelStats map[string]any `json:"kernel_stats"`
	}
	if err := json.Unmarshal(readGz(t, "r11a-kernel.py.json.gz"), &want); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(rep)
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if err := sameJSON("per_family", got["per_family"], want.PerFamily, 1e-9); err != nil {
		t.Fatal(err)
	}
	if err := sameJSON("per_group", got["per_group"], want.PerGroup, 1e-9); err != nil {
		t.Fatal(err)
	}
	gates := got["gates"].(map[string]any)
	for _, k := range []string{"K1", "K1_n", "K1_closed", "K2", "K2_n", "K3"} {
		if err := sameJSON(k, gates[k], want.KernelStats[k], 1e-9); err != nil {
			t.Fatal(err)
		}
	}
	if err := sameJSON("groups", got["groups"], want.KernelStats["groups"], 1e-9); err != nil {
		t.Fatal(err)
	}
	if gates["K2_pass"] != false || gates["K1_pass"] != false {
		t.Fatalf("round 3 failed K1 and K2 (ROUND3.md); got %v", gates)
	}
}
