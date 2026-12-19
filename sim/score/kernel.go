package score

// Kernel-level scoring (GATES.md amendments 4 and 7; PREREG3 section 5, K1-K3): the per-family
// table of a kernel fit's errors against its noise floor, the per-group medians, and the gates.
// It is what breadth/run_breadth.py assemble() and loop.py kernel_stats() computed; the fit
// harness now hands its per-row predictions here (breadth/kernel_score.py).

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// KernelInput is one fit's rows, columnar, with the fit's own outputs the table reports.
type KernelInput struct {
	Rows KernelRows `json:"rows"`
	// Offsets are the hierarchical fit's per-family offsets (reported beside each family).
	Offsets map[string]float64 `json:"offsets,omitempty"`
	// AtBound are the fitted coefficients at a physical bound (K3).
	AtBound []string `json:"at_bound"`
}

// KernelRows are the measured rows: group, family, measured time t, the row's noise sigma,
// whether sigma came from the row's own family, and the in-sample, S1 (unseen release) and S2
// (unseen family) predictions, nil where the row was in no test fold.
type KernelRows struct {
	Group         []string   `json:"group"`
	Family        []string   `json:"family"`
	T             []float64  `json:"t"`
	Sigma         []float64  `json:"sigma"`
	SigmaMeasured []float64  `json:"sigma_measured"`
	In            []*float64 `json:"in"`
	S1            []*float64 `json:"S1"`
	S2            []*float64 `json:"S2"`
}

// KernelFamily is one row of the per-family table, rounded to 4 decimals.
type KernelFamily struct {
	Group    string   `json:"group"`
	Family   string   `json:"family"`
	N        int      `json:"n"`
	Floor    *float64 `json:"floor"`
	Measured *float64 `json:"measured"`
	In       *float64 `json:"in"`
	S1       *float64 `json:"S1"`
	S2       *float64 `json:"S2"`
	BiasIn   *float64 `json:"bias_in"`
	Offset   *float64 `json:"offset"`
}

// KernelGroupStats are medians over a group's families (loop.py kernel_stats).
type KernelGroupStats struct {
	Families int      `json:"families"`
	In       *float64 `json:"in"`
	S1       *float64 `json:"S1"`
	S2       *float64 `json:"S2"`
	BiasIn   *float64 `json:"bias_in"`
	Floor    *float64 `json:"floor"`
}

// KernelGates are K1-K3 (amendment 7).
type KernelGates struct {
	// K1: median |err| over families whose configuration is readable from code (cuBLAS's
	// heuristic selection is closed and reported apart), per split; gate <= 8%.
	K1       map[string]*float64 `json:"K1"`
	K1N      int                 `json:"K1_n"`
	K1Closed int                 `json:"K1_closed"`
	K1Pass   bool                `json:"K1_pass"`
	// K2: families whose S1 error is within 2x their floor; gate >= 40.
	K2     int  `json:"K2"`
	K2N    int  `json:"K2_n"`
	K2Pass bool `json:"K2_pass"`
	// K3: coefficients at a physical bound; gate: none.
	K3     []string `json:"K3"`
	K3Pass bool     `json:"K3_pass"`
}

// KernelReport is the kernel score.
type KernelReport struct {
	NRows     int                            `json:"n_rows"`
	PerFamily []KernelFamily                 `json:"per_family"`
	PerGroup  map[string]map[string]*float64 `json:"per_group"`
	Groups    map[string]KernelGroupStats    `json:"groups"`
	Gates     KernelGates                    `json:"gates"`
}

// Kernel gate thresholds (amendment 7).
const (
	K1Max      = 0.08
	K2Min      = 40
	K2FloorMul = 2.0
)

func (r KernelRows) validate() error {
	n := len(r.T)
	for name, l := range map[string]int{"group": len(r.Group), "family": len(r.Family), "sigma": len(r.Sigma),
		"sigma_measured": len(r.SigmaMeasured), "in": len(r.In), "S1": len(r.S1), "S2": len(r.S2)} {
		if l != n {
			return fmt.Errorf("kernel rows: column %s has %d values, t has %d", name, l, n)
		}
	}
	return nil
}

// medianNaN is pandas' median: NaN values skipped, nil when none is left.
func medianNaN(xs []float64) *float64 {
	var v []float64
	for _, x := range xs {
		if !math.IsNaN(x) {
			v = append(v, x)
		}
	}
	m, ok := Median(v)
	if !ok {
		return nil
	}
	return &m
}

func round4(x *float64) *float64 {
	if x == nil {
		return nil
	}
	return ptr(RoundHalfEven(*x, 4))
}

// ScoreKernel scores one fit.
func ScoreKernel(in *KernelInput) (*KernelReport, error) {
	r := in.Rows
	if err := r.validate(); err != nil {
		return nil, err
	}
	n := len(r.T)
	val := func(p *float64) float64 {
		if p == nil {
			return math.NaN()
		}
		return *p
	}
	type acc struct {
		floor, meas, in, s1, s2, bias []float64
	}
	type key struct{ group, family string }
	fams := map[key]*acc{}
	groups := map[string]*acc{}
	for i := 0; i < n; i++ {
		k := key{r.Group[i], r.Family[i]}
		a := fams[k]
		if a == nil {
			a = &acc{}
			fams[k] = a
		}
		g := groups[r.Group[i]]
		if g == nil {
			g = &acc{}
			groups[r.Group[i]] = g
		}
		t := r.T[i]
		eIn, eS1, eS2 := math.Abs(val(r.In[i])/t-1), math.Abs(val(r.S1[i])/t-1), math.Abs(val(r.S2[i])/t-1)
		a.floor = append(a.floor, FloorFactor*r.Sigma[i])
		a.meas = append(a.meas, r.SigmaMeasured[i])
		a.in, a.s1, a.s2 = append(a.in, eIn), append(a.s1, eS1), append(a.s2, eS2)
		a.bias = append(a.bias, math.Log(val(r.In[i])/t))
		g.in, g.s1, g.s2 = append(g.in, eIn), append(g.s1, eS1), append(g.s2, eS2)
	}
	keys := make([]key, 0, len(fams))
	for k := range fams {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].group != keys[j].group {
			return keys[i].group < keys[j].group
		}
		return keys[i].family < keys[j].family
	})
	rep := &KernelReport{NRows: n, PerGroup: map[string]map[string]*float64{}, Groups: map[string]KernelGroupStats{}}
	for _, k := range keys {
		a := fams[k]
		mean := 0.0
		cnt := 0
		for _, x := range a.meas {
			if !math.IsNaN(x) {
				mean += x
				cnt++
			}
		}
		var meas *float64
		if cnt > 0 {
			meas = ptr(mean / float64(cnt))
		}
		var off *float64
		if o, ok := in.Offsets[k.family]; ok {
			off = ptr(o)
		}
		rep.PerFamily = append(rep.PerFamily, KernelFamily{
			Group: k.group, Family: k.family, N: len(a.in),
			Floor: round4(medianNaN(a.floor)), Measured: round4(meas),
			In: round4(medianNaN(a.in)), S1: round4(medianNaN(a.s1)), S2: round4(medianNaN(a.s2)),
			BiasIn: round4(medianNaN(a.bias)), Offset: round4(off),
		})
	}
	for name, g := range groups {
		rep.PerGroup[name] = map[string]*float64{"in": round4(medianNaN(g.in)), "S1": round4(medianNaN(g.s1)),
			"S2": round4(medianNaN(g.s2))}
	}
	rep.Groups, rep.Gates = kernelStats(rep.PerFamily, in.AtBound)
	return rep, nil
}

// kernelStats are loop.py kernel_stats over the (rounded) per-family table.
func kernelStats(fams []KernelFamily, atBound []string) (map[string]KernelGroupStats, KernelGates) {
	med := func(fs []KernelFamily, get func(KernelFamily) *float64) *float64 {
		var xs []*float64
		for _, f := range fs {
			xs = append(xs, get(f))
		}
		return MedianOpt(xs)
	}
	names := map[string]bool{"pooled": true}
	for _, f := range fams {
		names[f.Group] = true
	}
	groups := map[string]KernelGroupStats{}
	for g := range names {
		var fs []KernelFamily
		for _, f := range fams {
			if g == "pooled" || f.Group == g {
				fs = append(fs, f)
			}
		}
		groups[g] = KernelGroupStats{Families: len(fs),
			In: med(fs, func(f KernelFamily) *float64 { return f.In }), S1: med(fs, func(f KernelFamily) *float64 { return f.S1 }),
			S2: med(fs, func(f KernelFamily) *float64 { return f.S2 }), BiasIn: med(fs, func(f KernelFamily) *float64 { return f.BiasIn }),
			Floor: med(fs, func(f KernelFamily) *float64 { return f.Floor })}
	}
	var readable []KernelFamily
	k2 := 0
	for _, f := range fams {
		if !strings.Contains(f.Family, "cublas") {
			readable = append(readable, f)
		}
		if f.S1 != nil && truthy(f.Floor) && *f.S1 <= K2FloorMul**f.Floor {
			k2++
		}
	}
	gates := KernelGates{
		K1: map[string]*float64{"S1": med(readable, func(f KernelFamily) *float64 { return f.S1 }),
			"S2": med(readable, func(f KernelFamily) *float64 { return f.S2 })},
		K1N: len(readable), K1Closed: len(fams) - len(readable),
		K2: k2, K2N: len(fams), K2Pass: k2 >= K2Min,
		K3: append([]string{}, atBound...), K3Pass: len(atBound) == 0,
	}
	gates.K1Pass = true
	for _, v := range gates.K1 {
		gates.K1Pass = gates.K1Pass && v != nil && *v <= K1Max
	}
	return groups, gates
}
