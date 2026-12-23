package result

import (
	"math"

	"github.com/inference-sim/inference-sim/substrate/contracts/check"
)

// Anchored is the run's prediction by change: a measurement of another setup of the same model, times the
// change BLIS predicts between the two. A cost both simulations get wrong by the same factor cancels. It never replaces
// Metrics, which hold the simulation's own figures.
type Anchored struct {
	// Anchor is the Result that simulated the measured setup.
	Anchor Reference `yaml:"anchor"`
	// Source says where the measurement comes from.
	Source string `yaml:"source"`
	// Figures are keyed by metric-registry identifier, for the metrics the measurement states.
	Figures map[string]AnchoredFigure `yaml:"figures"`
}

// AnchoredFigure is one metric: Value = Measured * Ratio.
type AnchoredFigure struct {
	Measured float64 `yaml:"measured"` // of the anchor's setup
	Ratio    float64 `yaml:"ratio"`    // this run's simulated figure over the anchor's
	Value    float64 `yaml:"value"`    // the prediction for this run's setup
}

func (a *Anchored) validate(p *validate.Problems, metrics map[string]Figure) {
	if a.Source == "" {
		p.Field("source", "required: say where the measurement comes from")
	}
	if len(a.Figures) == 0 {
		p.Field("figures", "required: at least one measured metric")
	}
	for k, f := range a.Figures {
		if _, ok := metrics[k]; !ok {
			p.Field("figures."+k, "not a metric this run reports")
		}
		for _, v := range []float64{f.Measured, f.Ratio, f.Value} {
			if !(v > 0) || math.IsInf(v, 0) {
				p.Field("figures."+k, "measured, ratio and value must be positive and finite")
				break
			}
		}
	}
}
