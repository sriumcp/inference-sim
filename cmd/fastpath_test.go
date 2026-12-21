package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/internal/fastpath"
	"github.com/inference-sim/inference-sim/sim/score"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"
)

// TestGuardFastPath is `blis score`'s guard: a cell on the fast path, one falling back for a
// listed reason, and one that did not run pass; a cell falling back for an unlisted reason, one
// with full steps and no reason, and one that ran with no report fail, each named.
func TestGuardFastPath(t *testing.T) {
	list, err := fastpath.Embedded()
	if err != nil {
		t.Fatal(err)
	}
	listed := list.Reasons()[0]
	ok := []cellSim{
		{ID: "fast", Core: "standard", FastPath: &result.FastPath{DeltaSteps: 9}},
		{ID: "listed", Core: "standard", FastPath: &result.FastPath{FullSteps: 9, Refusals: map[string]int64{listed: 1}}},
		{ID: "failed", Core: "standard", Sim: score.Sim{Error: "refused"}},
		{ID: "skipped", Core: "standard", Sim: score.Sim{Skipped: "not scoreable"}},
	}
	if err := guardFastPath(ok); err != nil {
		t.Fatalf("the guard refused passing cells: %v", err)
	}
	for name, c := range map[string]cellSim{
		"unlisted":  {ID: "u", Core: "layered", FastPath: &result.FastPath{FullSteps: 3, Refusals: map[string]int64{"new reason": 1}}},
		"silent":    {ID: "s", Core: "standard", FastPath: &result.FastPath{FullSteps: 3}},
		"no report": {ID: "n", Core: "standard"},
	} {
		err := guardFastPath(append(append([]cellSim(nil), ok...), c))
		if err == nil || !strings.Contains(err.Error(), c.ID+" ("+c.Core+")") {
			t.Errorf("%s: the guard let it pass or did not name it: %v", name, err)
		}
	}
}

// TestCheckBuildCommit: a clean build of the commit passes; another commit, a dirty tree and a
// short prefix are refused; no expectation checks nothing.
func TestCheckBuildCommit(t *testing.T) {
	const sha = "f86fa8dc4ed9a0b1c2d3e4f5a6b7c8d9e0f1a2b3"
	clean := "v0.26.4-0.20261220140953-f86fa8dc4ed9"
	if err := checkBuildCommit(sha, clean); err != nil {
		t.Fatalf("clean build refused: %v", err)
	}
	if err := checkBuildCommit("", "anything+dirty"); err != nil {
		t.Fatalf("no expectation: %v", err)
	}
	for name, c := range map[string][2]string{
		"other commit": {"0123456789ab" + sha[12:], clean},
		"dirty":        {sha, clean + "+dirty"},
		"short":        {sha[:7], clean},
	} {
		if checkBuildCommit(c[0], c[1]) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestCellFastPathJSONIsTheHarnessForm: a --sims-only line states the fast-path report under the
// names the Result uses (delta_steps, full_steps, refusals), the form r4fit/fastpath_guard.py
// reads; under Go's field names the harness would read no fallback at all.
func TestCellFastPathJSONIsTheHarnessForm(t *testing.T) {
	b, err := json.Marshal(cellSim{ID: "c", Core: "layered", FastPath: &result.FastPath{FullSteps: 2, Refusals: map[string]int64{"r": 1}}})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		FastPath map[string]any `json:"fast_path"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"delta_steps", "full_steps", "refusals", "window_events", "memo_hits"} {
		if _, ok := got.FastPath[k]; !ok {
			t.Errorf("the cell's fast_path has no %q: %s", k, b)
		}
	}
}
