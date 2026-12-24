package cmd

import "testing"

// A cell whose server split the client's text into more tokens than the client drew sends the longer prompts; the output
// targets are the client's own.
func TestScoreCell_PromptTokenScale(t *testing.T) {
	r := 0.8
	base := scoreCell{ISL: 1024, OSL: 1024, NumPrompts: 40, RangeRatio: &r}
	scaled := base
	scaled.PromptTokenScale = 5
	in, out := base.clientLengths()
	in5, out5 := scaled.clientLengths()
	for i := range in {
		if in5[i] != 5*in[i] || out5[i] != out[i] {
			t.Fatalf("request %d: %d/%d tokens, want %d/%d", i, in5[i], out5[i], 5*in[i], out[i])
		}
	}
}
