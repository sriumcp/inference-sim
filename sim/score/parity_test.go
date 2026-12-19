package score

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// The parity fixtures (testdata/):
//
//   - r3-{dev,heldout}-input.json.gz: the inputs e2e/score_dev.py and e2e/score_heldout.py read
//     for round 3's r11a scores (cells, measured rows as their loaders returned them, and the
//     baseline-dev-ir2 / hook-dev-r11a / *-heldout-r11a run summaries), frozen by a one-off
//     export with those scripts' own loaders before they were retired.
//   - score-{dev,heldout}-r11a.py.json.gz: those scripts' JSON output, byte-equal to the
//     results committed beside score-dev-r11a.md and score-heldout-r11a.md.
//
// Round 3's held-out values were opened and scored at r11a (ROUND3.md); no round-4 held-out
// value is in testdata.

func readGz(t *testing.T, name string) []byte {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// sameJSON compares two decoded JSON values: equal structure, strings and booleans, numbers
// within tol (relative to max(1, |want|)). It returns the first difference.
func sameJSON(path string, got, want any, tol float64) error {
	switch w := want.(type) {
	case map[string]any:
		g, ok := got.(map[string]any)
		if !ok {
			return fmt.Errorf("%s: got %T, want object", path, got)
		}
		keys := map[string]bool{}
		for k := range w {
			keys[k] = true
		}
		for k := range g {
			keys[k] = true
		}
		names := make([]string, 0, len(keys))
		for k := range keys {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			gv, gok := g[k]
			wv, wok := w[k]
			if gok != wok {
				return fmt.Errorf("%s.%s: present in got=%v, want=%v", path, k, gok, wok)
			}
			if err := sameJSON(path+"."+k, gv, wv, tol); err != nil {
				return err
			}
		}
		return nil
	case []any:
		g, ok := got.([]any)
		if !ok || len(g) != len(w) {
			return fmt.Errorf("%s: got %v, want %d items", path, got, len(w))
		}
		for i := range w {
			if err := sameJSON(fmt.Sprintf("%s[%d]", path, i), g[i], w[i], tol); err != nil {
				return err
			}
		}
		return nil
	case float64:
		g, ok := got.(float64)
		if !ok {
			return fmt.Errorf("%s: got %v, want %v", path, got, w)
		}
		if math.Abs(g-w) > tol*math.Max(1, math.Abs(w)) {
			return fmt.Errorf("%s: got %.17g, want %.17g", path, g, w)
		}
		return nil
	default:
		if got != want {
			return fmt.Errorf("%s: got %v, want %v", path, got, want)
		}
		return nil
	}
}

func TestPrereg2_ParityWithRound3PythonScores(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"r3-dev-input.json.gz", "score-dev-r11a.py.json.gz"},
		{"r3-heldout-input.json.gz", "score-heldout-r11a.py.json.gz"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			var in Input
			if err := json.Unmarshal(readGz(t, tc.input), &in); err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(ScorePrereg2(&in))
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			if err := json.Unmarshal(b, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(readGz(t, tc.want), &want); err != nil {
				t.Fatal(err)
			}
			if err := sameJSON("$", got, want, 1e-9); err != nil {
				t.Fatal(err)
			}
		})
	}
}
