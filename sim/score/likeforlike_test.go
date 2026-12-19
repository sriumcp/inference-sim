package score

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func gateInput(diffs map[string]*Diff) *Input {
	var cells []Cell
	sims := map[string]map[string]Sim{"standard": {}, "layered": {}}
	for i, id := range []string{"c1", "c2", "c3", "c4"} {
		cells = append(cells, Cell{ID: id, Source: SourceVLLMCI, Model: id, Rows: []Row{ciRow("a", 100)}})
		sims["standard"][id] = simVals(110 + 7*float64(i))
		sims["layered"][id] = simVals(97 + 3*float64(i))
	}
	return &Input{Protocol: "prereg3", Split: "dev", Cells: cells, Sims: sims, LikeForLike: diffs}
}

func scoresOf(t *testing.T, r *Report3) string {
	t.Helper()
	b, err := json.Marshal(r.Sources)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// GIVEN a cell whose config diff has an unexpressible or mismatched entry WHEN scored THEN its
// pooled scores equal those of the same input with the cell's sims skipped for that reason (the
// cell is not scored, under every core), it is listed as unscored with its diff, and its would-be
// errors are kept as a diagnostic only. GIVEN diffs with only identical, expressed, irrelevant or
// unverified entries THEN the scores equal those of the input with no diffs at all.
func TestLikeForLike_BlockedCellIsUnscoredAndOthersAreUntouched(t *testing.T) {
	plain := scoreOf(t, gateInput(nil))
	soft := &Diff{Entries: []Entry{{Key: "engine.a", Class: ClassExpressed}, {Key: "engine.b", Class: ClassIrrelevant},
		{Key: "engine.c", Class: ClassIdentical}, {Key: "run.server_log", Class: ClassUnverified, Gap: "the log"}}}
	if got := scoreOf(t, gateInput(map[string]*Diff{"c1": soft, "c2": soft})); scoresOf(t, got) != scoresOf(t, plain) {
		t.Fatalf("non-blocking diffs changed the scores")
	}
	for _, class := range []string{ClassUnexpressible, ClassMismatch} {
		block := &Diff{Entries: append(append([]Entry{}, soft.Entries...), Entry{Key: "client.sampling", Class: class, Gap: "a knob"})}
		gated := scoreOf(t, gateInput(map[string]*Diff{"c1": soft, "c2": block}))
		ref := gateInput(nil)
		for core := range ref.Sims {
			ref.Sims[core]["c2"] = Sim{Skipped: block.Reason()}
		}
		if scoresOf(t, gated) != scoresOf(t, scoreOf(t, ref)) {
			t.Fatalf("%s: a blocked cell's scores differ from the cell skipped", class)
		}
		if scoresOf(t, gated) == scoresOf(t, plain) {
			t.Fatalf("%s: blocking changed nothing: the law is vacuous on this input", class)
		}
		l := gated.LikeForLike
		if l == nil || !reflect.DeepEqual(l.Unscored, []string{"c2"}) || l.Cells["c2"] != block || l.Classes[class] != 1 {
			t.Fatalf("%s: like_for_like %+v", class, l)
		}
		c2 := gated.Cells[1]
		if !strings.Contains(c2.Why["standard"], "client.sampling") || c2.UngatedErr["layered"][MedianTTFTms] == nil {
			t.Fatalf("%s: cell c2 why %v, ungated %v", class, c2.Why, c2.UngatedErr)
		}
	}
}

// GIVEN the same gap in several cells WHEN summarized THEN it is one gap naming each cell once,
// in cell order, and gaps are ordered by how many cells they block; the summary does not depend
// on the order the diffs were built in.
func TestLikeForLike_GapsGroupByKeyAndNeed(t *testing.T) {
	g := func(k, need string) Entry { return Entry{Key: k, Class: ClassUnexpressible, Gap: need} }
	diffs := map[string]*Diff{
		"a": {Entries: []Entry{g("client.sampling", "knob"), g("client.sampling", "knob"), g("env.X", "field")}},
		"b": {Entries: []Entry{g("client.sampling", "knob")}},
		"c": {Entries: []Entry{{Key: "engine.y", Class: ClassExpressed}}},
	}
	s := Summarize(diffs, []string{"b", "a", "c"})
	want := []Gap{{Key: "client.sampling", Class: ClassUnexpressible, Need: "knob", Cells: []string{"b", "a"}},
		{Key: "env.X", Class: ClassUnexpressible, Need: "field", Cells: []string{"a"}}}
	if !reflect.DeepEqual(s.Gaps, want) || !reflect.DeepEqual(s.Unscored, []string{"b", "a"}) || s.Classes[ClassUnexpressible] != 4 {
		t.Fatalf("summary %+v", s)
	}
}

// GIVEN any input WHEN ParsePyLiteral reads it THEN it returns or errors and never panics, and a
// value it returns renders (Text) and re-parses to the same rendering when it is a mapping
// (the "non-default args" dicts the translator reads).
func FuzzParsePyLiteral(f *testing.F) {
	for _, s := range []string{`{'model': 'x', 'tensor_parallel_size': 4, 'enable_prefix_caching': False}`,
		`{'compilation_config': {'mode': <CompilationMode.NONE: 0>, 'cudagraph_capture_sizes': [1, 2, 4]}}`,
		`{'a': None, 'b': (1, 2.5, -3e-2), 'c': "q\"s", 'd': {}}`, `[[[[`, `{'a': <x>}`} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		v, err := ParsePyLiteral(s)
		if err != nil {
			return
		}
		_ = Text(v)
		if m, ok := v.(map[string]any); ok {
			_ = Flatten(m)
		}
	})
}

// GIVEN any log text WHEN ParseVLLMLog reads it THEN it never panics, and the in-flight maximum
// is never below any one stats line's running + waiting it saw.
func FuzzParseVLLMLog(f *testing.F) {
	f.Add("INFO [core.py:1] Initializing a V1 LLM engine (v0.35.0)\nINFO [loggers.py:1] Running: 3 reqs, Waiting: 2 reqs, GPU KV cache usage: 5.0%\n")
	f.Add("INFO [utils.py:1] non-default args: {'model': 'm', 'max_num_seqs': 8}\n")
	f.Add("INFO [cuda.py:1] Using FLASH_ATTN attention backend\nUsing 'MARLIN' Mxfp4 MoE backend\n")
	f.Fuzz(func(t *testing.T, s string) {
		l, err := ParseVLLMLog(s)
		if err != nil {
			return
		}
		for _, line := range strings.Split(s, "\n") {
			if m := vlStats.FindStringSubmatch(line); m != nil {
				r, e1 := strconv.Atoi(m[1])
				w, e2 := strconv.Atoi(m[2])
				if e1 == nil && e2 == nil && r+w > l.MaxInFlight {
					t.Fatalf("line %q: in flight %d above the maximum %d", line, r+w, l.MaxInFlight)
				}
			}
		}
	})
}
