package workload

import "testing"

// Every start agxMessageStarts states is a role token of the rendered prompt, and there are no others.
func TestAgxMessageStarts_AreTheRenderedRoleTokens(t *testing.T) {
	h := runAgentX(t, agxCorpus(t, threeTurnTrace(t, "A")), agxCfg(1, 0.5, 20), fixedService(sec))
	if len(h.issued) == 0 {
		t.Fatal("no request issued")
	}
	for _, is := range h.issued {
		var want []int32
		for i, tok := range is.req.InputTokens {
			if tok == agxTokUser || tok == agxTokAssistant || tok == agxTokSystem {
				want = append(want, int32(i))
			}
		}
		got := is.req.MessageStarts
		if len(got) != len(want) {
			t.Fatalf("%s: %d starts, want %d", is.req.ID, len(got), len(want))
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s: start %d is %d, want %d", is.req.ID, i, got[i], want[i])
			}
		}
	}
}
