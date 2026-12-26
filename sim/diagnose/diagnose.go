// Package diagnose traces the error of whole runs to the kind of cost that causes it.
//
// Each run has an error in several metrics and, for each kind of cost, the response of the same
// metrics when that cost alone is raised. If one cost is wrong by one factor in all runs of a
// group, the errors are a multiple of that cost's responses. The package finds, for each cost, the
// multiple that leaves the least error, ranks the costs by what they leave, and says whether the
// data can tell the best cost from the others: two costs whose responses point the same way
// explain the same errors, and an error below the noise can be no one's.
//
// The verdict names a suspect. The cause must still be confirmed in the engine's source, a kernel
// timing or a server log, and repaired where that kind of cost is analyzed.
//
// The package is pure: it reads the values it is handed. It never runs a simulation, opens a file
// or terminates the process.
package diagnose

import (
	"fmt"
	"math"
	"sort"
)

// Run is one measured run. Error holds, for each metric, the log of simulated over measured time
// (a throughput enters with its sign reversed, so that above zero is always too slow). Response
// holds, for each cost, the change of the same logs per unit of log cost.
type Run struct {
	ID       string
	Group    string
	Error    []float64
	Response map[string][]float64
}

// Options state the costs to choose from and, for each metric, the log difference that two runs
// of one setup typically show (the noise floor).
type Options struct {
	Costs []string
	Noise []float64
}

// Verdict is what the errors of a group allow one to say.
type Verdict string

const (
	// AtFloor: the typical error is within the noise and no cost explains it. There is nothing to
	// trace. (An error in a few metrics or setups only can be traced although the typical one is small.)
	AtFloor Verdict = "at the noise floor"
	// Traced: one cost explains the errors, and no other explains them nearly as well.
	Traced Verdict = "traced"
	// Ambiguous: another cost explains the errors nearly as well, or the runs do not separate it
	// from the best one. Runs with other loads, lengths or GPU counts would.
	Ambiguous Verdict = "ambiguous"
	// Unexplained: no single cost explains much of the errors. The cause lies elsewhere: in an input
	// the record lacks, in work the analysis missed for some runs only, or in several costs at once.
	Unexplained Verdict = "unexplained"
)

// The thresholds of the verdicts, as shares of the error in excess of the noise.
const (
	leastExplained = 0.25 // a best cost that explains less leaves the group unexplained
	leastMargin    = 0.10 // a runner-up within this share of the best is as good
	clip           = 8.0  // residuals beyond this many times the noise count no more (outliers)
)

// Suspect is one cost and what correcting it alone does to the group's errors.
type Suspect struct {
	Cost string `json:"cost"`
	// Factor is what the simulator's cost must be multiplied by.
	Factor float64 `json:"factor"`
	// Explained is the share of the group's error that the correction removes.
	Explained float64 `json:"explained"`
	// Separation is the sine of the angle between this cost's responses and the best suspect's:
	// 0 when the runs cannot tell the two apart. It is 0 for the best suspect itself.
	Separation float64 `json:"separation"`
}

// Group is the diagnosis of one group of runs.
type Group struct {
	Name string `json:"group"`
	Runs int    `json:"runs"`
	// Before and After are the median absolute relative errors, by metric, as simulated and with
	// the best suspect corrected.
	Before []float64 `json:"error"`
	After  []float64 `json:"error_corrected"`
	// Excess is the group's error over its noise, summed over runs: what a repair could win. Groups
	// are listed by it.
	Excess   float64   `json:"excess"`
	Verdict  Verdict   `json:"verdict"`
	Suspects []Suspect `json:"suspects"`
	// SmallestTraceable is the least relative error of the best suspect that noise of the stated size
	// could not make look like the nearest other cost; 0 when no other cost responds.
	SmallestTraceable float64 `json:"smallest_traceable,omitempty"`
}

// Diagnose groups the runs and traces each group's errors. Groups come with the largest excess
// first, ties by name. The order of the runs does not matter.
func Diagnose(runs []Run, o Options) ([]Group, error) {
	if len(o.Costs) == 0 || len(o.Noise) == 0 {
		return nil, fmt.Errorf("diagnose: name at least one cost and one metric's noise")
	}
	for _, s := range o.Noise {
		if !(s > 0) || math.IsInf(s, 0) {
			return nil, fmt.Errorf("diagnose: noise must be positive, got %v", s)
		}
	}
	by := map[string][]Run{}
	for _, r := range runs {
		if err := check(r, o); err != nil {
			return nil, err
		}
		by[r.Group] = append(by[r.Group], r)
	}
	var out []Group
	for name, rs := range by {
		sort.Slice(rs, func(i, j int) bool { return rs[i].ID < rs[j].ID })
		out = append(out, trace(name, rs, o))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Excess != out[j].Excess {
			return out[i].Excess > out[j].Excess
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

func check(r Run, o Options) error {
	if len(r.Error) != len(o.Noise) {
		return fmt.Errorf("diagnose: run %s has %d metrics, want %d", r.ID, len(r.Error), len(o.Noise))
	}
	vs := append([]float64(nil), r.Error...)
	for _, c := range o.Costs {
		if len(r.Response[c]) != len(o.Noise) {
			return fmt.Errorf("diagnose: run %s has no response to cost %q for every metric", r.ID, c)
		}
		vs = append(vs, r.Response[c]...)
	}
	for _, v := range vs {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("diagnose: run %s holds a value that is not finite", r.ID)
		}
	}
	return nil
}

func trace(name string, rs []Run, o Options) Group {
	g := Group{Name: name, Runs: len(rs)}
	errs := column(rs, o.Noise, func(r Run) []float64 { return r.Error })
	total := left(errs, nil, 0)
	resp := map[string][]float64{}
	step := map[string]float64{}
	for _, c := range o.Costs {
		c := c
		resp[c] = column(rs, o.Noise, func(r Run) []float64 { return r.Response[c] })
		step[c] = fit(errs, resp[c])
		s := Suspect{Cost: c, Factor: math.Exp(-step[c])}
		if total > 0 {
			s.Explained = 1 - left(errs, resp[c], step[c])/total
		}
		g.Suspects = append(g.Suspects, s)
	}
	sort.SliceStable(g.Suspects, func(i, j int) bool { return g.Suspects[i].Explained > g.Suspects[j].Explained })
	best := g.Suspects[0]
	nearest := 1.0
	for i := range g.Suspects[1:] {
		s := &g.Suspects[i+1]
		s.Separation = sine(resp[best.Cost], resp[s.Cost])
		if norm(resp[s.Cost]) > 0 {
			nearest = math.Min(nearest, s.Separation)
		}
	}
	if d := norm(resp[best.Cost]) * nearest; d > 0 && len(o.Costs) > 1 {
		g.SmallestTraceable = math.Expm1(2 * math.Sqrt(float64(len(errs))) / d)
	}
	n := len(o.Noise)
	for m := range o.Noise {
		var a, b []float64
		for i, r := range rs {
			a = append(a, math.Abs(math.Expm1(r.Error[m])))
			b = append(b, math.Abs(math.Expm1(o.Noise[m]*(errs[i*n+m]-step[best.Cost]*resp[best.Cost][i*n+m]))))
		}
		g.Before, g.After = append(g.Before, median(a)), append(g.After, median(b))
	}
	abs := make([]float64, len(errs))
	for i, e := range errs {
		abs[i] = math.Abs(e)
		g.Excess += math.Max(0, math.Min(abs[i], clip)-1) / float64(n)
	}
	switch {
	case best.Explained < leastExplained && median(abs) <= 1:
		g.Verdict = AtFloor
	case best.Explained < leastExplained:
		g.Verdict = Unexplained
	case len(g.Suspects) > 1 && g.Suspects[1].Explained > best.Explained-leastMargin,
		g.SmallestTraceable > math.Abs(math.Expm1(step[best.Cost])):
		g.Verdict = Ambiguous
	default:
		g.Verdict = Traced
	}
	return g
}

// column strings the runs' values into one vector, each in units of its metric's noise.
func column(rs []Run, noise []float64, of func(Run) []float64) []float64 {
	out := make([]float64, 0, len(rs)*len(noise))
	for _, r := range rs {
		for m, v := range of(r) {
			out = append(out, v/noise[m])
		}
	}
	return out
}

// left is the error that remains after removing d times the response x.
func left(e, x []float64, d float64) float64 {
	t := 0.0
	for i, v := range e {
		if x != nil {
			v -= d * x[i]
		}
		t += math.Min(math.Abs(v), clip)
	}
	return t
}

// fit is the multiple of x closest to e in absolute value, by reweighted least squares.
func fit(e, x []float64) float64 {
	d := 0.0
	for it := 0; it < 25; it++ {
		num, den := 0.0, 0.0
		for i := range e {
			w := 1.0
			if it > 0 {
				w = 1 / math.Max(math.Abs(e[i]-d*x[i]), 0.5)
			}
			num += w * x[i] * e[i]
			den += w * x[i] * x[i]
		}
		if den == 0 {
			return 0
		}
		d = num / den
	}
	return d
}

func dot(a, b []float64) float64 {
	t := 0.0
	for i := range a {
		t += a[i] * b[i]
	}
	return t
}

func norm(a []float64) float64 { return math.Sqrt(dot(a, a)) }

func sine(a, b []float64) float64 {
	n := norm(a) * norm(b)
	if n == 0 {
		return 1
	}
	c := math.Min(math.Abs(dot(a, b))/n, 1)
	return math.Sqrt(1 - c*c)
}

func median(xs []float64) float64 {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	if n := len(s); n%2 == 1 {
		return s[n/2]
	} else {
		return (s[n/2-1] + s[n/2]) / 2
	}
}
