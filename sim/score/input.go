package score

import (
	"encoding/json"
	"fmt"
)

// Input is everything an e2e score reads: the cells with their measured rows, and each pricing
// core's simulated metrics per cell. It is a plain document so that a score can be redone from
// it alone (`blis score --input`), with no run and no measured cache.
type Input struct {
	// Protocol is the pre-registration whose definitions apply: "prereg2" (round 3) or
	// "prereg3" (round 4).
	Protocol string `json:"protocol"`
	// Split is "dev" or "heldout".
	Split string `json:"split"`
	// Freeze is the held-out freeze record, carried into the output unchanged.
	Freeze json.RawMessage `json:"freeze,omitempty"`
	Cells  []Cell          `json:"cells"`
	// CIAllRows are every H200 vLLM CI row of the held-out models at the cells' shapes, by
	// (model, commit, tp, conc, isl, osl): PREREG2's post-hoc held-out F1.
	CIAllRows []KeyedRows `json:"ci_all_rows,omitempty"`
	// Sims are each core's simulated result per cell id.
	Sims map[string]map[string]Sim `json:"sims"`
	// LikeForLike are the cells' config diffs (DESIGN_R4 8.5). A cell whose diff blocks is not
	// scored under any core (Gate).
	LikeForLike map[string]*Diff `json:"like_for_like,omitempty"`
}

// Gate returns in with every cell whose config diff blocks left unscored under every core
// (DESIGN_R4 8.5.3): its sims are replaced by a skip naming the blocking entries. The input is
// not modified. Ungated holds the replaced sims, for the report's diagnostics only.
func (in *Input) Gate() (gated *Input, ungated map[string]map[string]Sim) {
	out := *in
	out.Sims = map[string]map[string]Sim{}
	ungated = map[string]map[string]Sim{}
	for core, byID := range in.Sims {
		out.Sims[core] = map[string]Sim{}
		for id, s := range byID {
			if d := in.LikeForLike[id]; d != nil && !d.Scoreable() {
				if ungated[core] == nil {
					ungated[core] = map[string]Sim{}
				}
				ungated[core][id] = s
				s = Sim{Skipped: d.Reason()}
			}
			out.Sims[core][id] = s
		}
	}
	return &out, ungated
}

// likeForLike is the input's like-for-like section, nil when the input carries no diffs.
func (in *Input) likeForLike() *LikeForLike {
	if len(in.LikeForLike) == 0 {
		return nil
	}
	order := make([]string, len(in.Cells))
	for i, c := range in.Cells {
		order[i] = c.ID
	}
	return Summarize(in.LikeForLike, order)
}

// Cell is one scored cell: what identifies and groups it, and its measured rows.
type Cell struct {
	ID      string          `json:"id"`
	Source  string          `json:"source"`
	Model   string          `json:"model"`
	Version json.RawMessage `json:"version"`
	TP      int             `json:"tp"`
	DP      int             `json:"dp"`
	EP      bool            `json:"ep"`
	MTP     bool            `json:"mtp"`
	// BatchSize is a static-batch cell's batch size (0 for a serving cell).
	BatchSize int `json:"batch_size,omitempty"`
	// Hosts are the serving host key of each measured repeat (PREREG2 F1 split).
	Hosts []string `json:"hosts,omitempty"`
	// SettingsKey is the cell's engine settings, canonical JSON without block_size: cells
	// with the same key and id stem are neighbours for PREREG2's F2.
	SettingsKey string          `json:"settings_key,omitempty"`
	Rows        []Row           `json:"rows"`
	Missing     json.RawMessage `json:"missing,omitempty"`
}

// Row is one measured row.
type Row struct {
	Commit  string `json:"commit,omitempty"`
	Date    string `json:"date,omitempty"`
	Metrics Values `json:"metrics"`
	// FloorOnly rows enter the noise floor but not the cell's measured value (PREREG3 6:
	// a same-commit pair outside the cell's window).
	FloorOnly bool `json:"floor_only,omitempty"`
}

// KeyedRows are rows sharing one key.
type KeyedRows struct {
	Key  json.RawMessage `json:"key"`
	Rows []Row           `json:"rows"`
}

// Sim is one core's result for one cell: its metrics, or why it has none.
type Sim struct {
	Error   string      `json:"error,omitempty"`
	Skipped string      `json:"skipped,omitempty"`
	Metrics *SimMetrics `json:"metrics,omitempty"`
}

// SimMetrics are a cell's simulated metrics, and per benchmark phase where the protocol has
// phases (vLLM CI's repetitions).
type SimMetrics struct {
	Values Values
	Phases map[string]Values
}

// MarshalJSON writes the metrics flat, with the phases under "phases" (run_e2e's summary form).
func (m SimMetrics) MarshalJSON() ([]byte, error) {
	out := map[string]any{}
	for k, v := range m.Values {
		out[k] = v
	}
	if len(m.Phases) > 0 {
		out["phases"] = m.Phases
	}
	return json.Marshal(out)
}

// UnmarshalJSON reads the flat form; keys that hold no number are ignored (run_e2e's summary
// also carries counts, problems and BLIS's own figures beside the metrics).
func (m *SimMetrics) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	m.Values = Values{}
	for k, v := range raw {
		if k == "phases" {
			if err := json.Unmarshal(v, &m.Phases); err != nil {
				// A phase record holds counts beside the metrics: keep the numbers only.
				var ph map[string]map[string]json.RawMessage
				if err2 := json.Unmarshal(v, &ph); err2 != nil {
					return fmt.Errorf("phases: %w", err)
				}
				m.Phases = map[string]Values{}
				for name, fields := range ph {
					m.Phases[name] = numbers(fields)
				}
			}
			continue
		}
		var f *float64
		if json.Unmarshal(v, &f) == nil {
			m.Values[k] = f
		}
	}
	return nil
}

func numbers(fields map[string]json.RawMessage) Values {
	out := Values{}
	for k, v := range fields {
		var f *float64
		if json.Unmarshal(v, &f) == nil {
			out[k] = f
		}
	}
	return out
}

// pick returns the metrics of the listed keys (score_dev.py sim_metrics), from the cell's
// values or from one phase; nil when the sim has none.
func (s *Sim) pick(metrics []Metric, phase string) Values {
	if s == nil || s.Error != "" || s.Skipped != "" || s.Metrics == nil || len(s.Metrics.Values)+len(s.Metrics.Phases) == 0 {
		return nil
	}
	src := s.Metrics.Values
	if phase != "" {
		src = s.Metrics.Phases[phase]
		if len(src) == 0 {
			return nil
		}
	}
	out := Values{}
	for _, m := range metrics {
		out[m.Key] = src[m.Key]
	}
	return out
}

// why is the reason a core has no metrics for a cell.
func (s *Sim) why() string {
	switch {
	case s == nil:
		return "not run"
	case s.Skipped != "":
		return s.Skipped
	case s.Error != "":
		return s.Error
	}
	return "not run"
}

// truthy is Python truthiness for an optional number: present and non-zero (NaN is truthy).
func truthy(x *float64) bool { return x != nil && *x != 0 }

// relErr is sim/measured - 1 when both are truthy (score_dev.py's rule), else nil.
func relErr(sim, meas *float64) *float64 {
	if !truthy(sim) || !truthy(meas) {
		return nil
	}
	return ptr(*sim / *meas - 1)
}

// errs is relErr for every metric; nil sims give nil errors.
func errs(sim, meas Values, metrics []Metric) Values {
	out := Values{}
	for _, m := range metrics {
		if sim == nil {
			out[m.Key] = nil
			continue
		}
		out[m.Key] = relErr(sim[m.Key], meas[m.Key])
	}
	return out
}
