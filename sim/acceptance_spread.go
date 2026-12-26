package sim

import (
	"math"

	"gonum.org/v1/gonum/stat/distuv"
)

// acceptanceClasses is how many rates requests of different acceptance take. A few rates, each
// shared by many requests, let an engine keep one table of verifies for each.
const acceptanceClasses = 32

// acceptanceLevels are the acceptance rates of a run whose requests accept drafts at different
// rates, nil when they all accept at alpha. A request that accepts at rate a takes 1/(1+a*drafts)
// verifies for an output token; that number is log-normal over requests, with coefficient of
// variation cv, cut to what a verify can do (from one token to drafts+1), and its mean is
// 1/(1+alpha*drafts). The run as a whole therefore still emits 1+alpha*drafts tokens a verify,
// which is what a server's mean acceptance length counts.
func acceptanceLevels(alpha float64, drafts int, cv float64) []float64 {
	if alpha <= 0 || alpha >= 1 || drafts <= 0 || cv <= 0 {
		return nil
	}
	k := float64(drafts)
	least, want := 1/(1+k), 1/(1+alpha*k)
	sigma := math.Sqrt(math.Log(1 + cv*cv))
	at := func(scale float64, i int) float64 {
		z := distuv.UnitNormal.Quantile((float64(i) + 0.5) / acceptanceClasses)
		return min(max(scale*math.Exp(sigma*z), least), 1)
	}
	mean := func(scale float64) float64 {
		s := 0.0
		for i := range acceptanceClasses {
			s += at(scale, i)
		}
		return s / acceptanceClasses
	}
	lo, hi := 0.0, 1.0
	for mean(hi) < want {
		hi *= 2
	}
	for range 60 {
		if mid := (lo + hi) / 2; mean(mid) < want {
			lo = mid
		} else {
			hi = mid
		}
	}
	out := make([]float64, acceptanceClasses)
	for i := range out {
		// A rate of zero would read as none stated (engine.Request.Acceptance).
		out[i] = max((1/at(hi, i)-1)/k, 1e-9)
	}
	return out
}

// nextAcceptance is the acceptance rate of the next request the driver adds, 0 when requests take
// the run's. Requests come in pairs, one as far above the middle rate as the other is below, and
// the pairs in the order of the golden-ratio sequence, which covers the rates evenly over any few
// in a row. A short run's mean is then near the run's stated one, and no random draw is needed.
func (d *EngineDriver) nextAcceptance() float64 {
	if d.levels == nil {
		return 0
	}
	n := len(d.levels)
	_, f := math.Modf((float64(d.accepting/2) + 0.5) * (math.Phi - 1))
	i := int(f * float64(n/2))
	if d.accepting%2 == 1 {
		i = n - 1 - i
	}
	d.accepting++
	return d.levels[i]
}
