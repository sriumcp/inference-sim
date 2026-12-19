package sim

import (
	"slices"
	"testing"

	"pgregory.net/rapid"
)

// TestRequestGapsAreTheEagerLists is the law of a request's latency lists' compact forms
// (AppendStepGap, AppendChunk). GIVEN any interleaving of engine steps (each recorded for the
// client or not, of any token count) and client-only chunks, WHEN a request records them, THEN
// after every operation its ITL, ClientITL and chunk counts (ChunkTokens) are exactly the lists
// of the eager form that appends every entry to three separate slices, and ClientTokenGaps is the
// eager form's expansion. The compact forms are a client view sharing ITL's array and a nil
// ClientChunk for one-token chunks; neither may show in any value.
func TestRequestGapsAreTheEagerLists(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		r := &Request{OutputTokens: make([]TokenID, rapid.IntRange(0, 50).Draw(t, "output tokens"))}
		var itl, clientITL []int64
		var chunks []int
		r.ClientFirstTokens = rapid.IntRange(0, 3).Draw(t, "first tokens")
		ops := rapid.IntRange(0, 60).Draw(t, "ops")
		for i := range ops {
			gap := rapid.Int64Range(0, 1e6).Draw(t, "gap")
			n := rapid.SampledFrom([]int{1, 1, 1, 2, 5}).Draw(t, "tokens")
			switch rapid.IntRange(0, 3).Draw(t, "op") {
			case 0, 1: // an engine step the client sees as a chunk
				r.AppendStepGap(gap, n, true)
				itl, clientITL, chunks = append(itl, gap), append(clientITL, gap), append(chunks, n)
			case 2: // an engine step the client does not see (grouped, or the first)
				r.AppendStepGap(gap, n, false)
				itl = append(itl, gap)
			case 3: // a client chunk with no engine step of its own
				r.AppendChunk(gap, n)
				clientITL, chunks = append(clientITL, gap), append(chunks, n)
			}
			if !slices.Equal(r.ITL, itl) || !slices.Equal(r.ClientITL, clientITL) {
				t.Fatalf("op %d: ITL %v ClientITL %v, eager %v %v", i, r.ITL, r.ClientITL, itl, clientITL)
			}
			for j := range chunks {
				if r.ChunkTokens(j) != chunks[j] {
					t.Fatalf("op %d: chunk %d holds %d tokens, eager %d", i, j, r.ChunkTokens(j), chunks[j])
				}
			}
		}
		eager := &Request{ClientFirstTokens: r.ClientFirstTokens, ClientITL: clientITL, ClientChunk: chunks}
		if want, got := eager.ClientTokenGaps(), r.ClientTokenGaps(); !slices.Equal(got, want) {
			t.Fatalf("client token gaps %v, eager %v", got, want)
		}
	})
}
