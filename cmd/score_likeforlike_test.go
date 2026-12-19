package cmd

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/fields"
	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/sim/score"
)

// a1Cell is the attribution's A1 shape: gpt-oss on H200 whose run selected the Marlin MXFP4 MoE
// backend through an env var that the pin no longer reads.
func a1Cell(env map[string]any) *scoreCell {
	return &scoreCell{ID: "a1-gpt-oss", Model: "gpt-oss-120b", Engine: "vllm", Version: "0.35.0", Hardware: "h200", GPUsPerNode: 8,
		TP: 4, DP: 1, PP: 1, GPUs: 4, ISL: 1024, OSL: 64, Concurrency: 8, NumPrompts: 16, Env: env,
		Measured: scoreMeasured{Source: "inferencex", Records: []any{1}}}
}

// translateWithLog translates c with a one-record server log holding lines.
func translateWithLog(t *testing.T, c *scoreCell, log string) *translation {
	t.Helper()
	work := t.TempDir()
	logs := filepath.Join(work, "logs")
	if err := os.MkdirAll(logs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logs, "server_1.log"), []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	prev := scoreServerLogs
	scoreServerLogs = logs
	t.Cleanup(func() { scoreServerLogs = prev })
	list, err := cellFieldList(c, work)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(work, "cell")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tr, _, _, err := c.translateCell(list, dir, coreStandard)
	if err != nil {
		t.Fatal(err)
	}
	return tr
}

func entryOf(d score.Diff, key string) (score.Entry, bool) {
	for _, e := range d.Entries {
		if e.Key == key {
			return e, true
		}
	}
	return score.Entry{}, false
}

const a1Log = "INFO 01-01 00:00:00 [core.py:1] Initializing a V1 LLM engine (v0.35.0) with config\n" +
	"INFO 01-01 00:00:01 [mxfp4.py:1] Using 'MARLIN' Mxfp4 MoE backend.\n"

// GIVEN a run that selected the Marlin MoE backend through VLLM_MXFP4_USE_MARLIN=1, an env var the
// pin no longer reads (attribution A1) WHEN the cell is translated THEN the env var is expressed
// through the pin's knob (moe_backend=marlin), the scenario states that knob, the plan's MoE
// backend equals the log's, and the cell is scoreable. Before DESIGN_R4 8.5 the var was dropped
// as not modelled and the plan priced another backend: the A1 failure.
func TestScore_A1_EnvSelectedMoEBackendIsExpressedAndCrossChecked(t *testing.T) {
	tr := translateWithLog(t, a1Cell(map[string]any{"VLLM_MXFP4_USE_MARLIN": "1"}), a1Log)
	env, ok := entryOf(tr.Diff, "env.VLLM_MXFP4_USE_MARLIN")
	if !ok || env.Class != score.ClassExpressed || !strings.Contains(env.Knob, "moe_backend=marlin") {
		t.Fatalf("env entry %+v (found %v), want expressed via moe_backend=marlin", env, ok)
	}
	if got := tr.Engine["moe_backend"]; got != "marlin" {
		t.Fatalf("scenario moe_backend %v, want marlin", got)
	}
	if be, ok := entryOf(tr.Diff, "backend.moe"); !ok || be.Class != score.ClassIdentical {
		t.Fatalf("backend.moe %+v (found %v), want identical", be, ok)
	}
	if !tr.Diff.Scoreable() {
		t.Fatalf("A1 cell blocked: %s", tr.Diff.Reason())
	}
}

// GIVEN the same run with the env var missing from the cells file (the selection is only in the
// log) WHEN translated THEN the backend cross-check finds the plan's default differs from the
// log, states the knob, and the plan then agrees: backend.moe is expressed and the scenario names
// marlin. GIVEN a log naming an attention backend the port cannot select THEN the cell is not scored
// and the refused knob is taken back.
func TestScore_A1_LogOnlyBackendIsStatedOrBlocks(t *testing.T) {
	tr := translateWithLog(t, a1Cell(nil), a1Log)
	be, ok := entryOf(tr.Diff, "backend.moe")
	if !ok || be.Class != score.ClassExpressed || tr.Engine["moe_backend"] != "marlin" {
		t.Fatalf("backend.moe %+v (found %v), engine %v; want expressed with moe_backend marlin", be, ok, tr.Engine)
	}
	bad := a1Log + "INFO 01-01 00:00:01 [cuda.py:1] Using NO_SUCH_ATTN attention backend.\n"
	tr = translateWithLog(t, a1Cell(nil), bad)
	be, _ = entryOf(tr.Diff, "backend.attention")
	if !be.Blocks() || tr.Diff.Scoreable() {
		t.Fatalf("unselectable backend: %+v; want the cell blocked", be)
	}
	if _, set := tr.Engine["attention_backend"]; set {
		t.Fatalf("a refused backend stays written: %v", tr.Engine)
	}
}

// GIVEN server stats lines WHEN the server held more requests (running + waiting) than the client's
// concurrency (attribution A6: warm-up overlap or another client) THEN run.in_flight blocks the
// cell; at exactly the concurrency it is identical. The boundary is the law: one more request
// flips the class.
func TestScore_A6_InFlightAboveConcurrencyBlocks(t *testing.T) {
	stats := func(run, wait int) string {
		return a1Log + fmt.Sprintf("INFO 01-01 00:00:02 [loggers.py:1] Engine 000: Avg prompt throughput: 1.0 tokens/s, "+
			"Running: %d reqs, Waiting: %d reqs, GPU KV cache usage: 12.5%%, Prefix cache hit rate: 0.0%%\n", run, wait)
	}
	c := a1Cell(map[string]any{"VLLM_MXFP4_USE_MARLIN": "1"})
	for _, tc := range []struct {
		run, wait int
		blocks    bool
	}{{8, 0, false}, {5, 3, false}, {8, 1, true}, {6, 3, true}} {
		tr := translateWithLog(t, c, stats(tc.run, tc.wait))
		e, ok := entryOf(tr.Diff, "run.in_flight")
		if !ok || e.Blocks() != tc.blocks || tr.Diff.Scoreable() == tc.blocks {
			t.Fatalf("running %d waiting %d at concurrency 8: %+v (found %v), scoreable %v; want blocks=%v",
				tc.run, tc.wait, e, ok, tr.Diff.Scoreable(), tc.blocks)
		}
	}
}

// valuesOf are values a field accepts by its value classes: every enumerated value, both
// booleans, and each numeric threshold.
func valuesOf(f fields.Field) []string {
	vc := f.ValueClasses
	if vc == nil {
		return nil
	}
	switch {
	case len(vc.Values) > 0:
		return vc.Values
	case vc.Type == "boolean":
		return []string{"true", "false"}
	}
	var out []string
	for _, th := range vc.Thresholds {
		out = append(out, score.Text(th.Value))
	}
	return out
}

// GIVEN any engine field the vLLM port writes into the engine block, and a value its value classes
// name, stated as a launch flag WHEN the flag is translated THEN (a) the fact gets exactly one
// diff entry (nothing is dropped), (b) a written value is reported back by the port's own decoder
// and encoder (the round trip), or the port refuses it by name. GIVEN a flag the surface does not
// name THEN it is unexpressible with a gap, never dropped. Fields and values are drawn from a
// seeded stream; every field is visited.
func TestScore_TranslatorRoundTripsTheFlagSurface(t *testing.T) {
	c := a1Cell(nil)
	list, err := cellFieldList(c, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sf := newSurface(list, "9.0", func(string) bool { return false })
	r := rand.New(rand.NewSource(8))
	written, refused := 0, 0
	for _, f := range list.Fields {
		if f.Source != fields.SourceConfig || f.WriteAs == nil || f.WriteAs.In != fields.PlacementEngine || f.WriteAs.Path == "" {
			continue
		}
		vals := valuesOf(f)
		if len(vals) == 0 {
			continue
		}
		v := vals[r.Intn(len(vals))]
		argv := []string{"--" + strings.ReplaceAll(f.Name, "_", "-"), v}
		facts, err := argvFacts(argv, "launch")
		if err != nil {
			t.Fatalf("%v: %v", argv, err)
		}
		tr := sf.translate(c, facts)
		if len(tr.Diff.Entries) != len(facts) {
			t.Fatalf("%v: %d facts, %d entries %+v", argv, len(facts), len(tr.Diff.Entries), tr.Diff.Entries)
		}
		e := tr.Diff.Entries[0]
		if e.Class != score.ClassExpressed && e.Class != score.ClassIdentical {
			t.Fatalf("%v: a writable field is %s: %+v", argv, e.Class, e)
		}
		back, err := vllmEngineRoundTrip(nestPaths(tr.Engine))
		if err != nil {
			refused++ // the decoder's validation refuses the value alone: the driver reports it
			continue
		}
		got, ok := score.Flatten(back)[f.WriteAs.Path]
		if reported := ok && score.SameValue(got, facts[0].Value); !reported && (ok || !score.IsZero(facts[0].Value)) {
			t.Fatalf("%v: the port reports back %v (present %v), want %v", argv, got, ok, facts[0].Value)
		}
		written++
	}
	if written < 20 {
		t.Fatalf("only %d fields round-tripped (%d refused): the property is vacuous", written, refused)
	}
	t.Logf("%d fields round-tripped, %d refused by validation", written, refused)
	unknown, _ := argvFacts([]string{"--no-such-knob-at-all", "3", "--another-unknown"}, "launch")
	tr := sf.translate(c, unknown)
	if len(tr.Diff.Entries) != 2 {
		t.Fatalf("unknown flags: %+v", tr.Diff.Entries)
	}
	for _, e := range tr.Diff.Entries {
		if e.Class != score.ClassUnexpressible || e.Gap == "" || !e.Blocks() {
			t.Fatalf("unknown flag %+v: want unexpressible with a gap", e)
		}
	}
}

// GIVEN a fields.json entry stated proven inert but written into the engine block
// (stream_interval sets tokens per streamed chunk, and the client's ITL is the gap between
// chunks) WHEN translated THEN it is written: inert for the scheduler is not inert for the
// client's metric.
func TestScore_ProvenInertFieldsAreWritten(t *testing.T) {
	c := a1Cell(nil)
	list, err := cellFieldList(c, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	sf := newSurface(list, "9.0", func(string) bool { return false })
	tr := sf.translate(c, []runFact{{Key: "stream_interval", Value: 20, Source: "launch"}})
	if tr.Engine["stream_interval"] != 20 || tr.Diff.Entries[0].Class != score.ClassExpressed {
		t.Fatalf("stream_interval: engine %v, entry %+v", tr.Engine, tr.Diff.Entries)
	}
}

// GIVEN a replay refusal wrapped in the driver's prefix and the per-cell scenario name WHEN the
// refused setting is taken back THEN its reason carries the port's message only: two cells
// refused alike get the same reason, so the coverage-gap summary groups them.
func TestScore_RefusalReasonIsTheCellIndependentPortMessage(t *testing.T) {
	reason := func(scn string) string {
		tr := &translation{Engine: map[string]any{"max_model_len": "auto"}, Env: map[string]any{},
			set: map[string]runFact{"engine:max_model_len": {Key: "max_model_len", Value: "auto"}}}
		tr.Diff.Add(score.Entry{Key: "engine.max_model_len", Class: score.ClassExpressed, Knob: "scenario engine.max_model_len"})
		if !tr.rejectRefused(fmt.Sprintf(`blis replay refused the cell: scenario %q: engine.max_model_len: "auto" is not a number. More text.`, scn)) {
			t.Fatal("refusal not taken back")
		}
		if _, ok := tr.Engine["max_model_len"]; ok || tr.Diff.Entries[0].Class != score.ClassUnexpressible {
			t.Fatalf("after refusal: %v %+v", tr.Engine, tr.Diff.Entries)
		}
		return tr.Diff.Entries[0].Reason
	}
	a, b := reason("cell-a.yaml"), reason("cell-b.yaml")
	if a != b || strings.Contains(a, "cell-a") || !strings.HasPrefix(a, "the port refuses it: engine.max_model_len") {
		t.Fatalf("reasons %q and %q", a, b)
	}
}

// GIVEN a named deviation in derived_settings.yaml WHEN it is read THEN only a mapping with a
// note, a reason and a class of irrelevant or unexpressible is accepted (a hand-written entry
// must justify itself); an unknown key, a bare string, or another class is refused.
func TestScore_DerivedNoteIsStrict(t *testing.T) {
	for _, tc := range []struct {
		doc string
		ok  bool
	}{
		{"note: n\nclass: irrelevant\nreason: r", true},
		{"note: n\nclass: unexpressible\nreason: r\ngap: g\ntranslated: [a]", true},
		{"n", false},
		{"note: n\nclass: expressed\nreason: r", false},
		{"note: n\nclass: irrelevant", false},
		{"class: irrelevant\nreason: r", false},
		{"note: n\nclass: irrelevant\nreason: r\nextra: 1", false},
	} {
		var n derivedNote
		err := yaml.Unmarshal([]byte(tc.doc), &n)
		if (err == nil) != tc.ok {
			t.Fatalf("%q: err %v, want ok=%v", tc.doc, err, tc.ok)
		}
	}
}

// GIVEN a server log WHEN it shows no engine start (a truncated log) THEN run.engine_starts is
// unverified and does not block; WHEN it shows two (a restart between repetitions) THEN the
// cell is blocked, since the driver runs one engine for the whole cell.
func TestScore_EngineRestartsBlockATruncatedLogDoesNot(t *testing.T) {
	c := a1Cell(map[string]any{"VLLM_MXFP4_USE_MARLIN": "1"})
	start := "INFO 01-01 00:00:00 [core.py:1] Initializing a V1 LLM engine (v0.35.0) with config\n"
	for _, tc := range []struct {
		starts int
		class  string
	}{{0, score.ClassUnverified}, {1, score.ClassIdentical}, {2, score.ClassUnexpressible}} {
		tr := translateWithLog(t, c, strings.Repeat(start, tc.starts)+"INFO [mxfp4.py:1] Using 'MARLIN' Mxfp4 MoE backend.\n")
		e, _ := entryOf(tr.Diff, "run.engine_starts")
		if e.Class != tc.class || tr.Diff.Scoreable() != (tc.starts <= 1) {
			t.Fatalf("%d starts: %+v, scoreable %v", tc.starts, e, tr.Diff.Scoreable())
		}
	}
}
