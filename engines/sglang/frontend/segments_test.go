package frontend

import "testing"

// prompt returns messages of the given lengths, each filled with its own token, and their starts.
func prompt(first int32, lengths ...int) (tokens, starts []int32) {
	for i, n := range lengths {
		starts = append(starts, int32(len(tokens)))
		for range n {
			tokens = append(tokens, first+int32(i))
		}
	}
	return tokens, starts
}

func TestSegmentCache_ConversationEncodesOnlyNewMessages(t *testing.T) {
	c := NewSegmentCache()
	if got := c.Encode(prompt(1, 100, 50)); got != 150 {
		t.Fatalf("first turn encoded %d tokens, want all 150", got)
	}
	if got := c.Encode(prompt(1, 100, 50, 7, 30)); got != 37 {
		t.Fatalf("second turn encoded %d tokens, want the 37 new ones", got)
	}
}

func TestSegmentCache_SizeLimit(t *testing.T) {
	for _, tc := range []struct {
		name         string
		opening, was int
	}{
		{"at the limit it is cached", MaxSegmentTokens, 10},
		{"one above it is encoded every time", MaxSegmentTokens + 1, MaxSegmentTokens + 11},
	} {
		c := NewSegmentCache()
		c.Encode(prompt(1, tc.opening))
		if got := c.Encode(prompt(1, tc.opening, 10)); got != tc.was {
			t.Errorf("%s: encoded %d, want %d", tc.name, got, tc.was)
		}
	}
}

func TestSegmentCache_EvictsLeastRecentlyUsed(t *testing.T) {
	c := NewSegmentCache()
	for i := range int32(8) { // fills the cache exactly
		c.Encode(prompt(i, MaxSegmentTokens))
	}
	c.Encode(prompt(0, MaxSegmentTokens)) // touch message 0
	c.Encode(prompt(100, 5))              // evicts message 1
	if got := c.Encode(prompt(0, MaxSegmentTokens)); got != 0 {
		t.Errorf("the message just used was evicted: encoded %d", got)
	}
	if got := c.Encode(prompt(1, MaxSegmentTokens)); got != MaxSegmentTokens {
		t.Errorf("the least recently used message survived: encoded %d", got)
	}
}

func TestSegmentCache_NoMessageBoundaries(t *testing.T) {
	c := NewSegmentCache()
	toks, _ := prompt(1, 64)
	if a, b := c.Encode(toks, nil), c.Encode(toks, nil); a != 64 || b != 0 {
		t.Errorf("encoded %d then %d, want 64 then 0", a, b)
	}
}

func TestLongestPiece_NeverMoreThanThePromptNorLessThanItsShare(t *testing.T) {
	was := 0
	for _, tokens := range []int{0, 1, 5000, 8191, 8192, 40000, 200000, 1000000} {
		got := LongestPiece(tokens)
		if got > tokens || got*maxPieces < tokens {
			t.Errorf("a prompt of %d tokens has a longest piece of %d", tokens, got)
		}
		if tokens < 8000 && got != tokens {
			t.Errorf("a prompt of %d tokens is cut, to %d", tokens, got)
		}
		if tokens >= 40000 && got < was {
			t.Errorf("%d tokens encode sooner than a shorter prompt: %d after %d", tokens, got, was)
		}
		if tokens >= 40000 {
			was = got
		}
	}
}
