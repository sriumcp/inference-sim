// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3).

package moe

import "math"

// Routing is what a step's routing does to its experts under uniform routing: each of T tokens
// picks k distinct experts of E uniformly (round 3's uniform_random, step/compose.py
// _uniform_random: "per-token top-k of distinct experts drawn uniformly", expert placement linear,
// EPLB off). An expert is picked by a token with probability k/E, independently across tokens, so
// its count is Binomial(T, k/E). Round 3 averaged five seeded draws; these are the expectations
// those draws estimate, exact where the draws are deterministic (T = 1: k experts, one row each).
//
// Under expert parallelism a rank holds L of the E experts (vLLM's linear placement, rank r owning
// [r·E/ep, (r+1)·E/ep), EPLB off): every expert's count is still Binomial(T, k/E), so a rank's
// statistics are those of its L experts. L 0 is every expert (one rank). This is the evenly loaded
// rank (kernel.Batch.ExpertRankTokens 0); a drawn busiest-rank load is not read here.
type Routing struct {
	T, E, K int64
	L       int64
}

// local is the experts this rank holds: L, or E when L is 0.
func (r Routing) local() int64 {
	if r.L > 0 {
		return r.L
	}
	return r.E
}

// LocalPairs is the token-expert rows this rank's experts receive, in expectation: T·k·L/E (T·k on
// one rank).
func (r Routing) LocalPairs() float64 {
	return float64(r.T*r.K) * float64(r.local()) / float64(r.E)
}

// Pairs is the token-expert rows the experts run: T·k (one rank, no expert parallelism).
func (r Routing) Pairs() int64 { return r.T * r.K }

// p is an expert's chance of being picked by one token, and its log and log complement.
func (r Routing) p() (p, lp, lq float64) {
	p = float64(r.K) / float64(r.E)
	return p, math.Log(p), math.Log1p(-p)
}

// Active is the expected number of this rank's experts with at least one row: L·(1 − (1 − k/E)^T).
func (r Routing) Active() float64 {
	if r.T <= 0 || r.K <= 0 {
		return 0
	}
	if r.K >= r.E {
		return float64(r.local())
	}
	_, _, lq := r.p()
	return -float64(r.local()) * math.Expm1(float64(r.T)*lq)
}

// Tiles is the expected number of bm-row tiles this rank's experts' rows fill, Σ_e ⌈c_e / bm⌉:
// L · Σ_c P(c)·⌈c / bm⌉ over the binomial count of one expert. The sum runs from c = 1 and stops
// once past the mean a term no longer changes it.
func (r Routing) Tiles(bm int64) float64 {
	if r.T <= 0 || r.K <= 0 || bm <= 0 {
		return 0
	}
	if r.K >= r.E {
		return float64(r.local() * ((r.T + bm - 1) / bm))
	}
	_, lp, lq := r.p()
	t := float64(r.T)
	// log P(c) by the recurrence P(c+1) = P(c)·(T − c)/(c + 1)·p/q, from P(0) = q^T.
	lpc := t * lq
	mean := r.T * r.K / r.E
	s := float64(0)
	for c := int64(1); c <= r.T; c++ {
		lpc += math.Log(float64(r.T-c+1)) - math.Log(float64(c)) + lp - lq
		term := math.Exp(lpc) * float64((c+bm-1)/bm)
		if c > mean && s+term == s {
			break
		}
		s += term
	}
	return float64(r.local()) * s
}
