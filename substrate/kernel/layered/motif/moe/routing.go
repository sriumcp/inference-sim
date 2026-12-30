// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3).

package moe

import (
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// Routing is what a step's routing does to its experts under uniform routing: each of T tokens
// picks k distinct experts of E uniformly (round 3's uniform_random, step/compose.py
// _uniform_random: "per-token top-k of distinct experts drawn uniformly", expert placement linear,
// EPLB off). An expert is picked by a token with probability k/E, independently across tokens, so
// its count is Binomial(T, k/E). Round 3 averaged five seeded draws; these are the expectations
// those draws estimate, exact where the draws are deterministic (T = 1: k experts, one row each).
//
// The busiest rank of an expert-parallel group is Busy's (below).
//
// Under expert parallelism a rank holds L of the E experts (vLLM's linear placement, rank r owning
// [r·E/ep, (r+1)·E/ep), EPLB off): every expert's count is still Binomial(T, k/E), so a rank's
// statistics are those of its L experts. L 0 is every expert (one rank). This is the evenly loaded
// rank (kernel.Batch.ExpertRankTokens 0).
//
// A of the T tokens carry one input (a data-parallel group's dummy rows, motif.Shape.Alike): they
// pick the same k experts, one pattern of A rows, so the experts see T − A independent tokens and
// that pattern. A 0 is every token independent.
type Routing struct {
	T, E, K int64
	L       int64
	A       int64
	// Picks above 0, on a rank of an expert-parallel group, makes the statistics those of the rank that holds the pattern:
	// that many of its k picks, in thousandths, are on this rank's experts (motif.Shape.AlikePicks).
	Picks int64
	// Balanced is AISimulate's balanced routing (collector/helper.py balanced_logits@8ae6b658): the T·k
	// token-expert rows spread evenly over min(E, T·k) experts, no draw. The exact counts, not the
	// binomial expectation. Alike is not read.
	Balanced bool
	// Spread is how unevenly the experts are used, in thousandths: an expert's pick probability is
	// Beta(a, a(E/k - 1)) across experts, a = Spread/1000, so its count is beta-binomial. 0 is uniform.
	Spread int64
	// Growth makes Spread that of model.SpreadTokens tokens: over n independent tokens a is Spread/1000 (n/SpreadTokens)^(Growth/1000).
	Growth int64
	// Fresh is how many of the tokens pick their experts independently of the others, in thousandths of T; 0 is all of them.
	// The tokens of one request that a step runs in a row pick alike (FreshOfRuns).
	Fresh int64
	// Busy above T, on a rank of an expert-parallel group (L < E), makes the statistics the busiest rank's: its
	// rows are an even rank's at Busy tokens, and its experts with a row are busiest's (motif.Shape.Busy).
	Busy int64
	// Sink is rows a token that all go to the first of this rank's experts, beside the K it picks.
	Sink int64
}

// uneven is whether the statistics are the busiest rank's.
func (r Routing) uneven() bool { return r.Busy > r.T && r.local() < r.E && !r.Balanced }

// busiest is the expected number of experts with a row on the rank that has the most, of the E/L ranks: each
// expert has one with the mean rank's chance, independently of the others (its popularity is already averaged in
// that chance), so a rank's count is binomial and this is the largest of E/L such counts.
func (r Routing) busiest() float64 {
	r.Busy = 0
	mean, m := r.Active(), r.local()
	p, n := mean/float64(m), float64(r.E/m)
	if p <= 0 || p >= 1 {
		return mean
	}
	pmf, cdf, most := math.Exp(float64(m)*math.Log1p(-p)), 0.0, 0.0
	for c := int64(0); c < m; c++ {
		cdf += pmf
		most -= math.Expm1(n * math.Log(min(cdf, 1))) // P(max > c)
		pmf *= float64(m-c) / float64(c+1) * p / (1 - p)
	}
	return max(most, mean)
}

// beta is the Beta parameters (a, b) of the spread over n independent tokens; a 0 is uniform routing.
func (r Routing) beta(n float64) (a, b float64) {
	a = plan.SpreadOf(r.Spread)
	if r.Growth != 0 {
		a *= math.Pow(max(n, 1)/model.SpreadTokens, plan.SpreadOf(r.Growth))
	}
	return a, a * float64(r.E-r.K) / float64(r.K)
}

// FreshOfRuns is Routing.Fresh of a step of tokens rows, of which verified rows come in runs, one a request.
func FreshOfRuns(tokens, verified, requests int64) int64 {
	verified = min(verified, tokens)
	if requests <= 0 || verified <= requests {
		return 0
	}
	run := float64(verified) / float64(requests)
	fresh := float64(tokens-verified) + float64(requests)*model.IndependentOfRun(run)
	return max(int64(math.Round(fresh/float64(tokens)/plan.SpreadOf(1))), 1)
}

// independent is how many independent tokens reach as many experts as n of the step's do.
func (r Routing) independent(n int64) float64 {
	if r.Fresh <= 0 || r.Fresh >= 1000 {
		return float64(n)
	}
	return max(float64(n)*plan.SpreadOf(r.Fresh), min(float64(n), 1))
}

// logMiss is log P(an expert receives none of n independent tokens).
func (r Routing) logMiss(n float64) float64 {
	a, b := r.beta(n)
	if a == 0 {
		_, _, lq := r.p()
		return n * lq
	}
	lg := func(x float64) float64 { v, _ := math.Lgamma(x); return v }
	return lg(b+n) - lg(b) + lg(a+b) - lg(a+b+n)
}

// BalancedRouting makes Marlin read its routing as Balanced. Off in every run (uniform routing); the
// kernel-row harnesses (attrib/marlin_refit.py) turn it on for AISimulate's balanced rows.
var BalancedRouting = false

// balanced is the routing's even split: a active experts, the first rem holding q+1 rows and the rest q.
func (r Routing) balanced() (a, q, rem int64) {
	pairs := r.T * r.K
	a = min(r.E, pairs)
	return a, pairs / a, pairs % a
}

// alike is the rows of the one pattern, at most T, and the independent tokens beside it.
func (r Routing) alike() (a, free int64) {
	a = min(max(r.A, 0), r.T)
	if a <= 1 {
		return 0, r.T
	}
	return a, r.T - a
}

// crowded is the rank that holds the alike pattern: the statistics of the independent tokens alone there, the pattern's rows and
// its picks on that rank. ok is false where no rank is singled out, or where the rank busiest with independent tokens has
// more rows than this one.
func (r Routing) crowded() (free Routing, a int64, picks float64, ok bool) {
	a, n := r.alike()
	if a == 0 || r.Picks <= 0 || r.Balanced || r.local() >= r.E {
		return r, 0, 0, false
	}
	picks = motifs.Ratio(r.Picks, 1000)
	free = r
	free.T, free.A, free.Picks, free.Busy = n, 0, 0, 0
	if r.Busy > r.T { // the busiest rank's rows were stated over every token alike
		busy := free
		busy.Busy = int64(math.Round(float64(n) * float64(r.Busy) / float64(r.T)))
		if n > 0 && busy.LocalPairs() >= free.LocalPairs()+picks*float64(a) {
			return busy, 0, 0, true
		}
	}
	return free, a, picks, true
}

// MostPicks is the expected number of k distinct experts of e, drawn without preference, that fall on the rank that holds the
// most of them, of ranks that hold l each.
func MostPicks(e, l, k int64) float64 {
	if l <= 0 || l >= e || k <= 0 || k >= e {
		return float64(min(k, max(l, 0)))
	}
	ranks, most := e/l, 0.0
	all := 1.0 // the ways to draw k of e, as the coefficient below at m = l
	for i := range k {
		all *= float64(e-i) / float64(i+1)
	}
	for m := int64(0); m < min(k, l); m++ { // P(no rank holds more than m)
		one := make([]float64, min(m, k)+1)
		for j, c := int64(0), 1.0; j < int64(len(one)); j++ {
			one[j] = c
			c *= float64(l-j) / float64(j+1)
		}
		sum := []float64{1}
		for range ranks {
			next := make([]float64, min(int64(len(sum)+len(one)-1), k+1))
			for a, x := range sum {
				for b, y := range one {
					if a+b < len(next) {
						next[a+b] += x * y
					}
				}
			}
			sum = next
		}
		p := 0.0
		if int64(len(sum)) > k {
			p = sum[k] / all
		}
		most += 1 - p
	}
	return most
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
	if free, a, picks, ok := r.crowded(); ok {
		return free.LocalPairs() + picks*float64(a)
	}
	t := r.T
	if r.uneven() {
		t = r.Busy
	}
	return float64(t*r.K)*float64(r.local())/float64(r.E) + float64(r.T*r.Sink)
}

// Pairs is the token-expert rows the experts run: T·k (one rank, no expert parallelism).
func (r Routing) Pairs() int64 { return r.T * (r.K + r.Sink) }

// sunk is the statistics of a rank whose first expert takes the sink's rows, from those of its experts without them: first is
// what that expert has with add rows more, and each what one expert has without.
func (r Routing) sunk(all, each, first float64) float64 { return all - each + first }

// p is an expert's chance of being picked by one token, and its log and log complement.
func (r Routing) p() (p, lp, lq float64) {
	p = float64(r.K) / float64(r.E)
	return p, math.Log(p), math.Log1p(-p)
}

// Active is the expected number of this rank's experts with at least one row: L·(1 − (1 − k/E)^T),
// the alike rows counting as one token (T − A + 1 patterns).
func (r Routing) Active() float64 {
	if r.T <= 0 || r.K <= 0 {
		return 0
	}
	if free, a, picks, ok := r.crowded(); ok {
		if a == 0 {
			return free.Active()
		}
		had := free.Active()
		return had + picks*(1-had/float64(r.local()))
	}
	if r.Sink > 0 {
		r.Sink = 0
		all := r.Active()
		return r.sunk(all, all/float64(r.local()), 1)
	}
	if r.uneven() {
		return r.busiest()
	}
	if r.Balanced {
		a, _, _ := r.balanced()
		return float64(a) * float64(r.local()) / float64(r.E)
	}
	if r.K >= r.E {
		return float64(r.local())
	}
	n := r.independent(r.T)
	if a, free := r.alike(); a > 0 {
		n = r.independent(free) + 1
	}
	return -float64(r.local()) * math.Expm1(r.logMiss(n))
}

// Tiles is the expected number of bm-row tiles this rank's experts' rows fill, Σ_e ⌈c_e / bm⌉:
// L · Σ_c P(c)·⌈c / bm⌉ over the binomial count of one expert. The sum runs from c = 1 and stops
// once past the mean a term no longer changes it.
//
// With A alike rows the independent count is Binomial(T − A, k/E), and the pattern adds A rows to
// each of its k experts: a fraction k/E of this rank's experts holds c + A rows.
func (r Routing) Tiles(bm int64) float64 {
	if r.T <= 0 || r.K <= 0 || bm <= 0 {
		return 0
	}
	if free, a, picks, ok := r.crowded(); ok {
		if a == 0 {
			return free.Tiles(bm)
		}
		return free.Tiles(bm) + picks*(free.tiles(free.T, a, bm)-free.tiles(free.T, 0, bm))
	}
	if add := r.T * r.Sink; add > 0 {
		r.Sink = 0
		all := r.Tiles(bm)
		return r.sunk(all, all/float64(r.local()), r.tiles(r.T, add, bm))
	}
	if r.uneven() {
		// The busiest rank's rows over its own experts: an even rank's tiles at its rows, spread over the more
		// experts it has a row for. Once every expert has one the second factor is 1.
		even := r
		even.T, even.Busy = r.Busy, 0
		return even.Tiles(bm) * max(r.busiest()/even.Active(), 1)
	}
	if r.Balanced {
		_, q, rem := r.balanced()
		a := min(r.E, r.T*r.K)
		return float64(rem*((q+bm)/bm)+(a-rem)*((q+bm-1)/bm)) * float64(r.local()) / float64(r.E)
	}
	if r.K >= r.E {
		return float64(r.local() * ((r.T + bm - 1) / bm))
	}
	if r.Fresh > 0 && r.Fresh < 1000 {
		// The same rows on fewer experts: an expert that has any has more of them, so the tiles fall with the experts, and to
		// no less than the rows fill.
		apart := r
		apart.Fresh = 0
		return max(apart.Tiles(bm)*r.Active()/apart.Active(), r.LocalPairs()/float64(bm))
	}
	a, free := r.alike()
	if a == 0 {
		return float64(r.local()) * r.tiles(r.T, 0, bm)
	}
	p, _, _ := r.p()
	return float64(r.local()) * ((1-p)*r.tiles(free, 0, bm) + p*r.tiles(free, a, bm))
}

// rescale is the binary orders of magnitude a sum of tiles moves into its scale, and rescaleAt the
// least sum that does.
const rescale = 600

var rescaleAt = math.Ldexp(1, rescale+1)

// tiles is E[⌈(c + add)/bm⌉] over c ~ Binomial(n, k/E), the c + add = 0 term contributing none.
// The sum stops once past the mean a term no longer changes it.
//
// The recurrence runs on P(c)/P(0), a product of ratios, so a term costs no logarithm: P(0) itself
// underflows for a long prompt, and a term that outgrows the floats moves its size into scale.
func (r Routing) tiles(n, add, bm int64) float64 {
	p, _, _ := r.p()
	al, be := r.beta(float64(r.T))
	if al > 0 {
		if v, ok := spreadTiles(al, be, n, add, bm); ok {
			return math.Exp(r.logMiss(float64(n)) + math.Log(v))
		}
	}
	s, term, scale := float64((add+bm-1)/bm), 1.0, 0
	mean := n * r.K / r.E
	odds := p / (1 - p)
	// fill is ⌈(c + add)/bm⌉ and left the rows until it grows.
	fill := (add + bm - 1) / bm
	left := fill*bm - add + 1
	for c := int64(1); c <= n; c++ {
		ratio := float64(n-c+1) / float64(c)
		if al > 0 { // the beta-binomial's: P(c+1)/P(c) = (n − c)/(c + 1) · (c + a)/(n − c − 1 + b)
			ratio *= (float64(c-1) + al) / (float64(n-c) + be)
		} else {
			ratio *= odds
		}
		term *= ratio
		if left--; left == 0 {
			fill, left = fill+1, bm
		}
		t := term * float64(fill)
		if c > mean && s+t == s {
			break
		}
		s += t
		if s >= rescaleAt { // math.Ilogb(s) > rescale
			s, term, scale = math.Ldexp(s, -rescale), math.Ldexp(term, -rescale), scale+rescale
		}
	}
	return math.Exp(r.logMiss(float64(n)) + math.Log(s) + float64(scale)*math.Log(math.Ldexp(1, 1)))
}
