package cmd

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"
)

func anchorResult(model string, itl float64) *result.Result {
	r := &result.Result{Name: "a", Metrics: map[string]result.Figure{"itl_p50_ms": {Value: itl}}}
	r.Input.Scenario.Model = model
	return r
}

func writeAnchor(t *testing.T, from *result.Result, body string) string {
	t.Helper()
	dir := t.TempDir()
	raw, err := result.Marshal(from, result.FormatJSON)
	if err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"from.json": raw, "anchor.yaml": []byte(body)} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dir, "anchor.yaml")
}

const goodAnchor = "kind: Anchor\nresult: from.json\nsource: a benchmark\nmeasured: {itl_p50_ms: 10}\n"

// A simulator that is wrong by one factor on both setups still predicts the second setup exactly.
func TestAnchorCancelsAnErrorBothSimulationsShare(t *testing.T) {
	const trueThen, trueNow = 10.0, 14.0
	for _, wrong := range []float64{0.5, 1, 3} {
		r := anchorResult("m", trueNow*wrong)
		if err := applyAnchor(r, writeAnchor(t, anchorResult("m", trueThen*wrong), goodAnchor)); err != nil {
			t.Fatal(err)
		}
		if got := r.Anchored.Figures["itl_p50_ms"].Value; math.Abs(got-trueNow) > 1e-9 {
			t.Errorf("simulator off by %vx: predicted %v, the truth is %v", wrong, got, trueNow)
		}
		if r.Metrics["itl_p50_ms"].Value != trueNow*wrong {
			t.Error("the anchor changed the simulation's own figure")
		}
	}
}

func TestAnchorRefusals(t *testing.T) {
	other := anchorResult("m", 5)
	other.Revisions.Simulator = "another build"
	for name, c := range map[string]struct {
		from *result.Result
		body string
		want string
	}{
		"another model":   {anchorResult("n", 5), goodAnchor, "same model"},
		"another build":   {other, goodAnchor, "another build"},
		"zero simulated":  {anchorResult("m", 0), goodAnchor, "positive"},
		"negative value":  {anchorResult("m", 5), strings.Replace(goodAnchor, "10", "-1", 1), "positive"},
		"unknown metric":  {anchorResult("m", 5), strings.Replace(goodAnchor, "itl_p50_ms", "nope", 1), "not reported"},
		"misspelled key":  {anchorResult("m", 5), goodAnchor + "mesured: {}\n", "mesured"},
		"no source given": {anchorResult("m", 5), strings.Replace(goodAnchor, "source: a benchmark\n", "", 1), "source"},
	} {
		r := anchorResult("m", 5)
		err := applyAnchor(r, writeAnchor(t, c.from, c.body))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want an error naming %q", name, err, c.want)
		}
		if r.Anchored != nil {
			t.Errorf("%s: a refused anchor left figures in the Result", name)
		}
	}
}

func TestNoAnchorLeavesTheResultAlone(t *testing.T) {
	r := anchorResult("m", 5)
	if err := applyAnchor(r, ""); err != nil || r.Anchored != nil {
		t.Errorf("got %v, %v", r.Anchored, err)
	}
}
