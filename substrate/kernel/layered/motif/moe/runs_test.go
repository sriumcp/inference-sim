package moe

import (
	"math"
	"testing"
)

// GIVEN a step whose requests each verify a run of consecutive tokens, on one rank and on a rank of an expert group, with experts
// used evenly and unevenly
// WHEN the runs grow longer at the same number of tokens
// THEN the step reaches fewer experts, never fewer than one token of each request does, and its rows still all have a place.
func TestRunsOfTokensShareExperts(t *testing.T) {
	const experts, topK, tile = 256, 8, 32
	for _, spread := range []int64{0, 700} {
		for _, local := range []int64{0, 32} {
			for _, tokens := range []int64{8, 64, 512} {
				reach := math.Inf(1)
				for run := int64(1); run <= 8; run *= 2 {
					r := Routing{T: tokens, E: experts, K: topK, L: local, Spread: spread, Fresh: FreshOfRuns(tokens, tokens, tokens/run)}
					one := Routing{T: tokens / run, E: experts, K: topK, L: local, Spread: spread}
					switch a := r.Active(); {
					case a >= reach:
						t.Errorf("%d tokens in runs of %d reach %.2f experts, in shorter runs %.2f", tokens, run, a, reach)
					case a < one.Active()*(1-1e-9):
						t.Errorf("%d tokens in runs of %d reach %.2f experts, one token of each %.2f", tokens, run, a, one.Active())
					default:
						reach = a
					}
					if rows := r.Tiles(tile) * tile; rows < r.LocalPairs()*(1-1e-9) {
						t.Errorf("%d tokens in runs of %d: tiles for %.1f rows, %.1f to place", tokens, run, rows, r.LocalPairs())
					}
				}
			}
		}
	}
}

// GIVEN tokens that come one a request, or a prompt whose rows are not verified
// WHEN their routing is counted
// THEN every token picks for itself, and a step of both lies between the two.
func TestOnlyVerifiedRowsComeInRuns(t *testing.T) {
	if f := FreshOfRuns(64, 64, 64); f != 0 {
		t.Errorf("one token a request: %d thousandths independent, want all (0)", f)
	}
	if f := FreshOfRuns(4096, 0, 2); f != 0 {
		t.Errorf("a prompt: %d thousandths independent, want all (0)", f)
	}
	alone, mixed := FreshOfRuns(32, 32, 4), FreshOfRuns(4096+32, 32, 4)
	if alone <= 0 || mixed <= alone || mixed >= 1000 {
		t.Errorf("a verify is %d thousandths independent and beside a prompt %d", alone, mixed)
	}
}
