package score

// PREREG2 (round 3, e2e/PREREG2.md sections 3-7): the definitions e2e/score_dev.py and
// e2e/score_heldout.py implemented, kept so that round 3's published numbers are reproducible
// from their inputs. Its output has exactly those scripts' JSON form; the parity test proves the
// values equal theirs.

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
)

// PREREG2 sources.
const (
	SourceInferenceX = "inferencex"
	SourceVLLMCI     = "vllm-ci-perf"
	// SourceConfigIQ is Red Hat's ConfigIQ dataset (GuideLLM concurrent runs of upstream vLLM
	// releases, summary rows); its client's metric definitions are GuideLLMServing's.
	SourceConfigIQ = "configiq"
)

// FloorStat is one floor: sigma (nil when under two residuals), residual count, group count. It
// is written as the Python tuple [sigma, n, groups].
type FloorStat struct {
	Sigma  *float64
	N      int
	Groups int
}

// MarshalJSON writes [sigma, n, groups].
func (f FloorStat) MarshalJSON() ([]byte, error) { return json.Marshal([]any{f.Sigma, f.N, f.Groups}) }

// UnmarshalJSON reads [sigma, n, groups].
func (f *FloorStat) UnmarshalJSON(b []byte) error {
	var t []json.RawMessage
	if err := json.Unmarshal(b, &t); err != nil {
		return err
	}
	if len(t) != 3 {
		return fmt.Errorf("floor: want [sigma, n, groups], got %d items", len(t))
	}
	if err := json.Unmarshal(t[0], &f.Sigma); err != nil {
		return err
	}
	if err := json.Unmarshal(t[1], &f.N); err != nil {
		return err
	}
	return json.Unmarshal(t[2], &f.Groups)
}

// Floors are floors by source, floor name and metric.
type Floors map[string]map[string]map[string]FloorStat

// P2Cell is one scored cell in score_dev.py's JSON form.
type P2Cell struct {
	ID       string          `json:"id"`
	Source   string          `json:"source"`
	Model    string          `json:"model"`
	Version  json.RawMessage `json:"version"`
	TP       int             `json:"tp"`
	DP       int             `json:"dp"`
	EP       bool            `json:"ep"`
	MTP      *bool           `json:"mtp,omitempty"`
	Hosts    []string        `json:"hosts,omitempty"`
	NRows    int             `json:"n_rows"`
	Missing  json.RawMessage `json:"missing"`
	Measured Values          `json:"measured"`
	// Per core: "<core>", "<core>_err", "<core>_why", "<core>_rep1_err".
	Cores map[string]any `json:"-"`
}

// MarshalJSON flattens the per-core fields beside the cell's own.
func (c P2Cell) MarshalJSON() ([]byte, error) {
	type plain P2Cell
	b, err := json.Marshal(plain(c))
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	for k, v := range c.Cores {
		m[k] = v
	}
	return json.Marshal(m)
}

// P2Report is score_dev.py's JSON ({cells, floors}); a held-out score adds freeze and e1.
type P2Report struct {
	Freeze json.RawMessage `json:"freeze,omitempty"`
	E1     map[string]bool `json:"e1,omitempty"`
	Cells  []P2Cell        `json:"cells"`
	Floors Floors          `json:"floors"`
	// LikeForLike is every cell's config diff (DESIGN_R4 8.5); absent when the input has none.
	LikeForLike *LikeForLike `json:"like_for_like,omitempty"`
}

// p2Cores are the two configurations round 3 compared.
var p2Cores = []string{"baseline", "hook"}

// p2Primary are the metrics PREREG2's E1 gates.
var p2Primary = []string{MedianTTFTms, MedianITLms, OutputTputPerGPU}

// ScorePrereg2 scores in under PREREG2.
func ScorePrereg2(in *Input) *P2Report {
	heldout := in.Split == "heldout"
	lfl := in.likeForLike()
	in, _ = in.Gate()
	rep := &P2Report{LikeForLike: lfl}
	for _, c := range in.Cells {
		rec := P2Cell{ID: c.ID, Source: c.Source, Model: c.Model, Version: c.Version, TP: c.TP, DP: c.DP, EP: c.EP,
			NRows: len(c.Rows), Missing: c.Missing, Measured: cellMedian(c.Rows, ServingMetrics), Cores: map[string]any{}}
		if rec.Missing == nil {
			rec.Missing = json.RawMessage("[]")
		}
		if heldout {
			mtp := c.MTP
			rec.MTP = &mtp
		} else {
			rec.Hosts = sortedSet(c.Hosts)
		}
		for _, core := range p2Cores {
			s := lookup(in.Sims, core, c.ID)
			sm := s.pick(ServingMetrics, "")
			rec.Cores[core] = sm
			if sm == nil {
				rec.Cores[core+"_why"] = s.why()
			}
			rec.Cores[core+"_err"] = errs(sm, rec.Measured, ServingMetrics)
			if !heldout && c.Source == SourceVLLMCI { // diagnostic: repetition 1 alone (cold cache)
				rec.Cores[core+"_rep1_err"] = errs(s.pick(ServingMetrics, "main1"), rec.Measured, ServingMetrics)
			}
		}
		rep.Cells = append(rep.Cells, rec)
	}
	rep.Floors = p2Floors(in.Cells)
	if heldout {
		rep.Floors[SourceVLLMCI]["F1 (post-hoc: within-commit re-runs)"] = keyedF1(in.CIAllRows)
		delete(rep.Floors[SourceVLLMCI], "F1 (proxy: Source A all repeats)")
		rep.Freeze = in.Freeze
		rep.E1 = map[string]bool{}
		for _, src := range []string{SourceInferenceX, SourceVLLMCI} {
			ok := true
			for _, m := range p2Primary {
				x := pooledAbsMedian(rep.Cells, src, "hook", m)
				ok = ok && x != nil && *x <= 0.10
			}
			rep.E1[src] = ok
		}
	}
	return rep
}

// lookup is the core's sim for a cell, nil when absent.
func lookup(sims map[string]map[string]Sim, core, id string) *Sim {
	s, ok := sims[core][id]
	if !ok {
		return nil
	}
	return &s
}

// cellMedian is each metric's median over the rows (score_dev.py: med of the rows' values).
func cellMedian(rows []Row, metrics []Metric) Values {
	out := Values{}
	for _, m := range metrics {
		var xs []*float64
		for _, r := range rows {
			if r.FloorOnly {
				continue
			}
			xs = append(xs, r.Metrics[m.Key])
		}
		out[m.Key] = MedianOpt(xs)
	}
	return out
}

// pooledAbsMedian is the median |err| of a core on the cells of a source that both cores
// scored and that have measured rows (score_heldout.py's "both" set).
func pooledAbsMedian(cells []P2Cell, src, core, m string) *float64 {
	var xs []float64
	for _, c := range cells {
		if c.Source != src || c.NRows == 0 || c.Cores["baseline"] == nil || c.Cores["hook"] == nil ||
			c.Cores["baseline"].(Values) == nil || c.Cores["hook"].(Values) == nil {
			continue
		}
		if e := c.Cores[core+"_err"].(Values)[m]; e != nil {
			xs = append(xs, math.Abs(*e))
		}
	}
	v, ok := Median(xs)
	if !ok {
		return nil
	}
	return &v
}

func sortedSet(xs []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	sort.Strings(out)
	return out
}

// truthyVals are the truthy values of one metric over the rows.
func truthyVals(rows []Row, m string) []float64 {
	var out []float64
	for _, r := range rows {
		if v := r.Metrics[m]; truthy(v) {
			out = append(out, *v)
		}
	}
	return out
}

var (
	reVersion = regexp.MustCompile(`-v\d+\.\d+\.\d+`)
	reCommit  = regexp.MustCompile(`-[0-9a-f]{12}-`)
)

// p2Floors is score_dev.py floors(): F1 from same-config repeats (Source A), split by host;
// F2 from neighbour cells (Source A across releases, Source B across commits).
func p2Floors(cells []Cell) Floors {
	out := Floors{SourceInferenceX: {}, SourceVLLMCI: {}}
	sameHost := func(hk []string) bool { return len(sortedSet(hk)) == 1 && !strings.Contains(hk[0], "|") }
	for _, f := range []struct {
		tag  string
		keep func([]string) bool
	}{
		{"F1 same host", sameHost},
		{"F1 cross-host (flagged)", func(hk []string) bool { return !sameHost(hk) }},
		{"F1 all repeats", func([]string) bool { return true }},
	} {
		d := map[string]FloorStat{}
		for _, m := range ServingMetrics {
			var res []float64
			ng := 0
			for _, c := range cells {
				if c.Source != SourceInferenceX || len(c.Rows) < 2 || !f.keep(c.Hosts) {
					continue
				}
				vals := truthyVals(c.Rows, m.Key)
				if len(vals) < 2 {
					continue
				}
				res = append(res, LogResiduals(vals)...)
				ng++
			}
			d[m.Key] = floorStat(res, ng)
		}
		out[SourceInferenceX][f.tag] = d
	}
	for _, s := range []struct {
		src  string
		stem *regexp.Regexp
		repl string
	}{{SourceInferenceX, reVersion, ""}, {SourceVLLMCI, reCommit, "-"}} {
		type gkey struct{ stem, settings string }
		groups := map[gkey][]Cell{}
		var order []gkey
		for _, c := range cells {
			if c.Source != s.src || len(c.Rows) == 0 {
				continue
			}
			k := gkey{s.stem.ReplaceAllString(c.ID, s.repl), c.SettingsKey}
			if _, ok := groups[k]; !ok {
				order = append(order, k)
			}
			groups[k] = append(groups[k], c)
		}
		d := map[string]FloorStat{}
		for _, m := range ServingMetrics {
			var res []float64
			ng := 0
			for _, k := range order {
				g := groups[k]
				versions := map[string]bool{}
				var vals []float64
				for _, c := range g {
					versions[string(c.Version)] = true
					if v := cellMedian(c.Rows, []Metric{m})[m.Key]; truthy(v) {
						vals = append(vals, *v)
					}
				}
				if len(versions) < 2 || len(vals) < 2 {
					continue
				}
				res = append(res, LogResiduals(vals)...)
				ng++
			}
			d[m.Key] = floorStat(res, ng)
		}
		out[s.src]["F2 neighbours"] = d
	}
	out[SourceVLLMCI]["F1 (proxy: Source A all repeats)"] = out[SourceInferenceX]["F1 all repeats"]
	return out
}

// keyedF1 is the F1 of rows that share a key (score_heldout.py ci_f1).
func keyedF1(groups []KeyedRows) map[string]FloorStat {
	d := map[string]FloorStat{}
	for _, m := range ServingMetrics {
		var res []float64
		ng := 0
		for _, g := range groups {
			vals := truthyVals(g.Rows, m.Key)
			if len(vals) < 2 {
				continue
			}
			res = append(res, LogResiduals(vals)...)
			ng++
		}
		d[m.Key] = floorStat(res, ng)
	}
	return d
}

func floorStat(res []float64, groups int) FloorStat {
	f := FloorStat{N: len(res), Groups: groups}
	if s, ok := Sigma(res); ok {
		f.Sigma = &s
	}
	return f
}
