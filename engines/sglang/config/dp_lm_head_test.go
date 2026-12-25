// Original to blis-sglang.

package config

import "testing"

// --enable-dp-lm-head keeps the whole vocabulary on each attention data-parallel rank: it holds with two such ranks and
// is dropped with one (overrides.py _data_parallelism_defaults).
func TestDPLMHeadNeedsDataParallelRanks(t *testing.T) {
	c := readAnswers(t).Cases[0]
	for ranks, want := range map[int]bool{1: false, 2: true} {
		in := Input{Args: map[string]any{"model_path": "<model>", "tp_size": 2, "attn_dp_size": ranks, "enable_dp_lm_head": true}, Chip: c.Chip, Model: c.ModelFacts}
		res, err := Resolve(in)
		if err != nil {
			t.Fatalf("%d ranks: %v", ranks, err)
		}
		if res.Args.EnableDpLmHead != want {
			t.Errorf("%d ranks: the head's setting resolves to %v, want %v", ranks, res.Args.EnableDpLmHead, want)
		}
	}
}
