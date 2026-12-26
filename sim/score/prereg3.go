package score

// PREREG3 (round 4, e2e/PREREG3.md with amendments 1-2): the e2e metrics, errors, pooled
// statistics, noise floors and gates E1/E2, per source.

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// PREREG3 sources.
const (
	SourceSGLangNightly = "sglang-nightly"
	SourceSGLangWeekly  = "sglang-weekly"
)

// BaseSource is a source without its hardware suffix: amendment 3's H100/B200/B300 sources are
// the same measurement protocols as the H200 ones ("vllm-ci-perf-b200" is "vllm-ci-perf" on a
// B200), reported as their own sources.
func BaseSource(s string) string {
	for _, hw := range []string{"-h100", "-b200", "-b300"} {
		if t, ok := strings.CutSuffix(s, hw); ok {
			return t
		}
	}
	return s
}

// hwSuffix is the hardware suffix BaseSource drops ("" for an H200 source).
func hwSuffix(s string) string { return strings.TrimPrefix(s, BaseSource(s)) }

// E1Max is the held-out median |error| gate (PREREG3 section 5).
const E1Max = 0.10

// MetricsOf are the metrics a source reports (PREREG3 section 4.1).
func MetricsOf(source string) ([]Metric, error) {
	switch BaseSource(source) {
	case SourceVLLMCI, SourceInferenceX, SourceConfigIQ:
		return ServingMetrics, nil
	case SourceSGLangNightly, SourceSGLangWeekly:
		return StaticBatchMetrics, nil
	}
	return nil, fmt.Errorf("score: unknown source %q", source)
}

// Pooled are a core's errors on one metric over a set of cells.
type Pooled struct {
	N int `json:"n"`
	// MedianAbs is the median |err|; P90Abs its 90th percentile; Bias the median signed error
	// (+ = sim high).
	MedianAbs *float64 `json:"median_abs"`
	P90Abs    *float64 `json:"p90_abs"`
	Bias      *float64 `json:"bias"`
}

// Cell3 is one scored cell.
type Cell3 struct {
	ID        string            `json:"id"`
	Source    string            `json:"source"`
	Model     string            `json:"model"`
	BatchSize int               `json:"batch_size,omitempty"`
	MTP       bool              `json:"mtp"`
	Gated     bool              `json:"gated"`
	NRows     int               `json:"n_rows"`
	Commits   int               `json:"commits"`
	Measured  Values            `json:"measured"`
	Sims      map[string]Values `json:"sims"`
	Why       map[string]string `json:"why,omitempty"`
	// Err are the signed errors sim/measured - 1, per core.
	Err map[string]Values `json:"err"`
	// UngatedErr, for a cell the like-for-like gate left unscored, are the errors its runs
	// would have had: a diagnostic, in no pooled statistic or gate.
	UngatedErr map[string]Values `json:"ungated_err,omitempty"`
}

// Stratum are pooled errors over a subset of a source's cells.
type Stratum struct {
	Name   string                       `json:"name"`
	Cells  int                          `json:"cells"`
	Pooled map[string]map[string]Pooled `json:"pooled"`
}

// Gate is one gate's verdict on one source and metric.
type Gate struct {
	Gate   string   `json:"gate"`
	Metric string   `json:"metric"`
	N      int      `json:"n"`
	Value  *float64 `json:"value"`
	// Against is the threshold (E1) or the baseline's median |err| (E2).
	Against *float64 `json:"against"`
	Pass    bool     `json:"pass"`
	// WithinNoise: the verdict is within the source's floor (0.674 sigma) of flipping.
	WithinNoise bool     `json:"within_noise"`
	Floor       *float64 `json:"floor"`
	// Diagnostic: scored on cells the gate is not decided on (development cells).
	Diagnostic bool `json:"diagnostic"`
}

// Source3 is one source's score.
type Source3 struct {
	Source  string   `json:"source"`
	Metrics []Metric `json:"metrics"`
	Cells   int      `json:"cells"`
	// Scored are the gated cells every core has a result for; Pooled is over them.
	Scored int                          `json:"scored"`
	Pooled map[string]map[string]Pooled `json:"pooled"`
	// Floors are sigma per floor and metric; FloorErr the matching 0.674 sigma.
	Floors   map[string]map[string]FloorStat `json:"floors"`
	FloorErr map[string]map[string]*float64  `json:"floor_err"`
	Strata   []Stratum                       `json:"strata"`
	Gates    []Gate                          `json:"gates"`
	// Pass: every gate of the source passes (development: diagnostic only).
	Pass bool `json:"pass"`
}

// Report3 is the PREREG3 score.
type Report3 struct {
	Protocol  string    `json:"protocol"`
	Split     string    `json:"split"`
	Cores     []string  `json:"cores"`
	Baseline  string    `json:"baseline"`
	Candidate string    `json:"candidate"`
	Cells     []Cell3   `json:"cells"`
	Sources   []Source3 `json:"sources"`
	// LikeForLike is every cell's config diff, the cells it left unscored and the coverage gaps.
	LikeForLike *LikeForLike `json:"like_for_like,omitempty"`
}

// Options name the cores a PREREG3 score compares.
type Options struct {
	// Cores in report order; Baseline is today's BLIS, Candidate the model under test.
	Cores               []string
	Baseline, Candidate string
	// GatedIDs, when set, are the cells the gates count (cells files' split.gated).
	NotGated map[string]bool
}

// ScorePrereg3 scores in under PREREG3.
func ScorePrereg3(in *Input, o Options) (*Report3, error) {
	if len(o.Cores) == 0 {
		return nil, fmt.Errorf("score: no cores to score")
	}
	lfl := in.likeForLike()
	in, ungated := in.Gate()
	rep := &Report3{Protocol: "prereg3", Split: in.Split, Cores: o.Cores, Baseline: o.Baseline, Candidate: o.Candidate, LikeForLike: lfl}
	bySource := map[string][]int{}
	var sources []string
	for _, c := range in.Cells {
		metrics, err := MetricsOf(c.Source)
		if err != nil {
			return nil, fmt.Errorf("cell %s: %w", c.ID, err)
		}
		rec := Cell3{ID: c.ID, Source: c.Source, Model: c.Model, BatchSize: c.BatchSize, MTP: c.MTP,
			Gated: !o.NotGated[c.ID], Measured: measured3(c, metrics), Sims: map[string]Values{}, Err: map[string]Values{}}
		commits := map[string]bool{}
		for _, r := range c.Rows {
			if !r.FloorOnly {
				rec.NRows++
				commits[r.Commit] = true
			}
		}
		rec.Commits = len(commits)
		for _, core := range o.Cores {
			s := lookup(in.Sims, core, c.ID)
			sm := s.pick(metrics, "")
			rec.Sims[core] = sm
			if sm == nil {
				if rec.Why == nil {
					rec.Why = map[string]string{}
				}
				rec.Why[core] = s.why()
			}
			rec.Err[core] = errs(sm, rec.Measured, metrics)
			if u, ok := ungated[core][c.ID]; ok {
				if rec.UngatedErr == nil {
					rec.UngatedErr = map[string]Values{}
				}
				rec.UngatedErr[core] = errs(u.pick(metrics, ""), rec.Measured, metrics)
			}
		}
		if _, ok := bySource[c.Source]; !ok {
			sources = append(sources, c.Source)
		}
		bySource[c.Source] = append(bySource[c.Source], len(rep.Cells))
		rep.Cells = append(rep.Cells, rec)
	}
	sort.Strings(sources)
	// The weekly source's F1 proxy is the nightly source of the same hardware.
	nightlyF1 := map[string]map[string]map[string]FloorStat{}
	for src, idx := range bySource {
		if BaseSource(src) == SourceSGLangNightly {
			nightlyF1[hwSuffix(src)] = f1ByBatch(pick(in.Cells, idx), StaticBatchMetrics)
		}
	}
	for _, src := range sources {
		metrics, _ := MetricsOf(src)
		idx := bySource[src]
		cells := make([]Cell3, len(idx))
		for i, j := range idx {
			cells[i] = rep.Cells[j]
		}
		s := Source3{Source: src, Metrics: metrics, Cells: len(cells), Pooled: map[string]map[string]Pooled{}}
		s.Floors = floors3(src, pick(in.Cells, idx), metrics, nightlyF1[hwSuffix(src)])
		s.FloorErr = map[string]map[string]*float64{}
		for name, d := range s.Floors {
			s.FloorErr[name] = map[string]*float64{}
			for m, f := range d {
				if f.Sigma != nil {
					s.FloorErr[name][m] = ptr(FloorFactor * *f.Sigma)
				} else {
					s.FloorErr[name][m] = nil
				}
			}
		}
		scored := scoredCells(cells, o.Cores)
		s.Scored = len(scored)
		s.Pooled = pooledAll(scored, o.Cores, metrics)
		s.Strata = strata(scored, o.Cores, metrics)
		s.Gates, s.Pass = gates3(in.Split, scored, o, metrics, s.FloorErr)
		rep.Sources = append(rep.Sources, s)
	}
	return rep, nil
}

func pick(cells []Cell, idx []int) []Cell {
	out := make([]Cell, len(idx))
	for i, j := range idx {
		out[i] = cells[j]
	}
	return out
}

// measured3 is a cell's measured value (PREREG3 sections 2.1-2.2): vLLM CI first collapses
// same-commit executions to their median, then takes the median over commits; the SGLang
// sources take the median over the cell's rows. Floor-only rows never enter it.
func measured3(c Cell, metrics []Metric) Values {
	if BaseSource(c.Source) != SourceVLLMCI {
		return cellMedian(c.Rows, metrics)
	}
	out := Values{}
	for _, m := range metrics {
		var xs []*float64
		for _, vals := range byCommit(c.Rows, m.Key, false) {
			xs = append(xs, MedianOpt(vals))
		}
		out[m.Key] = MedianOpt(xs)
	}
	return out
}

// byCommit groups one metric's values by commit, in first-seen order; floor-only rows are
// included only when withFloorOnly.
func byCommit(rows []Row, m string, withFloorOnly bool) [][]*float64 {
	pos := map[string]int{}
	var out [][]*float64
	for _, r := range rows {
		if r.FloorOnly && !withFloorOnly {
			continue
		}
		i, ok := pos[r.Commit]
		if !ok {
			i = len(out)
			pos[r.Commit] = i
			out = append(out, nil)
		}
		out[i] = append(out[i], r.Metrics[m])
	}
	return out
}

// f1Res are the same-commit residuals (F1) of one metric over cells, and the group count.
func f1Res(cells []Cell, m string) ([]float64, int) {
	var res []float64
	ng := 0
	for _, c := range cells {
		for _, vals := range byCommit(c.Rows, m, true) {
			v := finite(vals)
			var pos []float64
			for _, x := range v {
				if x > 0 {
					pos = append(pos, x)
				}
			}
			if len(pos) < 2 {
				continue
			}
			res = append(res, LogResiduals(pos)...)
			ng++
		}
	}
	return res, ng
}

// f2Res are the residuals of each cell's per-commit values about the cell's median (F2).
func f2Res(cells []Cell, m string) ([]float64, int) {
	var res []float64
	ng := 0
	for _, c := range cells {
		var vals []float64
		for _, g := range byCommit(c.Rows, m, false) {
			if v := MedianOpt(g); v != nil && *v > 0 {
				vals = append(vals, *v)
			}
		}
		if len(vals) < 2 {
			continue
		}
		res = append(res, LogResiduals(vals)...)
		ng++
	}
	return res, ng
}

// f1ByBatch are SGLang nightly's F1 per batch size (key "bs<N>") and pooled ("all").
func f1ByBatch(cells []Cell, metrics []Metric) map[string]map[string]FloorStat {
	out := map[string]map[string]FloorStat{}
	bss := map[int]bool{}
	for _, c := range cells {
		bss[c.BatchSize] = true
	}
	for bs := range bss {
		var sub []Cell
		for _, c := range cells {
			if c.BatchSize == bs {
				sub = append(sub, c)
			}
		}
		d := map[string]FloorStat{}
		for _, m := range metrics {
			d[m.Key] = floorStat(f1Res(sub, m.Key))
		}
		out[fmt.Sprintf("bs%d", bs)] = d
	}
	d := map[string]FloorStat{}
	for _, m := range metrics {
		d[m.Key] = floorStat(f1Res(cells, m.Key))
	}
	out["all"] = d
	return out
}

// floors3 are a source's floors (PREREG3 section 6).
func floors3(src string, cells []Cell, metrics []Metric, nightlyF1 map[string]map[string]FloorStat) map[string]map[string]FloorStat {
	out := map[string]map[string]FloorStat{}
	f2 := map[string]FloorStat{}
	for _, m := range metrics {
		f2[m.Key] = floorStat(f2Res(cells, m.Key))
	}
	switch BaseSource(src) {
	case SourceSGLangWeekly:
		out["F2 (2-commit spread)"] = f2
		// No weekly F1: nightly F1 for the same metric and batch size is the stated proxy.
		for k, d := range nightlyF1 {
			out["F1 (proxy: nightly "+k+")"] = d
		}
	default:
		f1 := map[string]FloorStat{}
		for _, m := range metrics {
			f1[m.Key] = floorStat(f1Res(cells, m.Key))
		}
		out["F1 (same commit)"] = f1
		out["F2 (window commits)"] = f2
	}
	return out
}

// floorOf is the floor (0.674 sigma) a source's verdicts are read against: F1, else its proxy,
// else F2 (PREREG3 section 7's rule).
func floorOf(fe map[string]map[string]*float64, m string) *float64 {
	for _, name := range []string{"F1 (same commit)", "F1 (proxy: nightly all)", "F2 (window commits)", "F2 (2-commit spread)"} {
		if d, ok := fe[name]; ok && d[m] != nil {
			return d[m]
		}
	}
	return nil
}

// scoredCells are the gated cells with measured rows that every core priced.
func scoredCells(cells []Cell3, cores []string) []Cell3 {
	var out []Cell3
	for _, c := range cells {
		ok := c.Gated && c.NRows > 0
		for _, core := range cores {
			ok = ok && c.Sims[core] != nil
		}
		if ok {
			out = append(out, c)
		}
	}
	return out
}

func pooled(cells []Cell3, core, m string) Pooled {
	var abs, signed []float64
	for _, c := range cells {
		if e := c.Err[core][m]; e != nil {
			abs = append(abs, math.Abs(*e))
			signed = append(signed, *e)
		}
	}
	p := Pooled{N: len(abs)}
	if v, ok := Median(abs); ok {
		p.MedianAbs = &v
	}
	if v, ok := Percentile(abs, 0.9); ok {
		p.P90Abs = &v
	}
	if v, ok := Median(signed); ok {
		p.Bias = &v
	}
	return p
}

func pooledAll(cells []Cell3, cores []string, metrics []Metric) map[string]map[string]Pooled {
	out := map[string]map[string]Pooled{}
	for _, m := range metrics {
		out[m.Key] = map[string]Pooled{}
		for _, core := range cores {
			out[m.Key][core] = pooled(cells, core, m.Key)
		}
	}
	return out
}

// strata are the per-model, per-batch-size and MTP breakdowns (PREREG3 sections 4.2, 4.4).
func strata(cells []Cell3, cores []string, metrics []Metric) []Stratum {
	groups := map[string][]Cell3{}
	for _, c := range cells {
		groups["model "+c.Model] = append(groups["model "+c.Model], c)
		if c.BatchSize > 0 {
			k := fmt.Sprintf("batch size %d", c.BatchSize)
			groups[k] = append(groups[k], c)
		}
		if c.MTP {
			groups["MTP"] = append(groups["MTP"], c)
		} else {
			groups["no MTP"] = append(groups["no MTP"], c)
		}
	}
	names := make([]string, 0, len(groups))
	for k := range groups {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make([]Stratum, 0, len(names))
	for _, n := range names {
		out = append(out, Stratum{Name: n, Cells: len(groups[n]), Pooled: pooledAll(groups[n], cores, metrics)})
	}
	return out
}

// gates3 are E1 (held-out median |err| <= 10% per gated metric, candidate) and E2 (candidate
// below baseline on every gated metric). Amendment 2 decides both on held-out cells; on
// development cells they are computed as diagnostics.
func gates3(split string, cells []Cell3, o Options, metrics []Metric, fe map[string]map[string]*float64) ([]Gate, bool) {
	diag := split != "heldout"
	var out []Gate
	pass := true
	for _, m := range metrics {
		if !m.Gated {
			continue
		}
		floor := floorOf(fe, m.Key)
		cand := pooled(cells, o.Candidate, m.Key)
		e1 := Gate{Gate: "E1", Metric: m.Key, N: cand.N, Value: cand.MedianAbs, Against: ptr(E1Max), Floor: floor, Diagnostic: diag}
		e1.Pass = cand.MedianAbs != nil && *cand.MedianAbs <= E1Max
		e1.WithinNoise = cand.MedianAbs != nil && floor != nil && math.Abs(*cand.MedianAbs-E1Max) <= *floor
		out = append(out, e1)
		pass = pass && e1.Pass
		if o.Baseline != "" && o.Baseline != o.Candidate {
			base := pooled(cells, o.Baseline, m.Key)
			e2 := Gate{Gate: "E2", Metric: m.Key, N: cand.N, Value: cand.MedianAbs, Against: base.MedianAbs, Floor: floor, Diagnostic: diag}
			e2.Pass = cand.MedianAbs != nil && base.MedianAbs != nil && *cand.MedianAbs < *base.MedianAbs
			e2.WithinNoise = cand.MedianAbs != nil && base.MedianAbs != nil && floor != nil &&
				math.Abs(*cand.MedianAbs-*base.MedianAbs) <= *floor
			out = append(out, e2)
			pass = pass && e2.Pass
		}
	}
	return out, pass
}

// Measured is a cell's measured value of each metric: the median over its rows, with the rows of
// one vLLM commit collapsed to one first (measured3). A metric no row states is nil.
func (c Cell) Measured(metrics []Metric) Values { return measured3(c, metrics) }
