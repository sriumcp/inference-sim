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
	return translateWithRawLog(t, c, log+"INFO:     Application startup complete.\n")
}

// translateWithRawLog is translateWithLog with the log exactly as given.
func translateWithRawLog(t *testing.T, c *scoreCell, log string) *translation {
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
// marlin. GIVEN a log naming an attention or MoE backend the engine refuses THEN the cell is not
// scored and the refused knob is taken back.
func TestScore_A1_LogOnlyBackendIsStatedOrBlocks(t *testing.T) {
	tr := translateWithLog(t, a1Cell(nil), a1Log)
	be, ok := entryOf(tr.Diff, "backend.moe")
	if !ok || be.Class != score.ClassExpressed || tr.Engine["moe_backend"] != "marlin" {
		t.Fatalf("backend.moe %+v (found %v), engine %v; want expressed with moe_backend marlin", be, ok, tr.Engine)
	}
	for role, bad := range map[string]string{
		"attention": a1Log + "INFO 01-01 00:00:01 [cuda.py:1] Using NO_SUCH_ATTN attention backend.\n",
		// vLLM refuses a moe_backend outside its literal (vllm/config/kernel.py:128-172@3b3ffc97);
		// so does the port's enum-values-known rule, which the cross-check must apply.
		"moe": strings.Replace(a1Log, "'MARLIN'", "'NO_SUCH_BACKEND'", 1),
	} {
		tr = translateWithLog(t, a1Cell(nil), bad)
		be, _ = entryOf(tr.Diff, "backend."+role)
		if !be.Blocks() || tr.Diff.Scoreable() {
			t.Fatalf("unselectable %s backend: %+v; want the cell blocked", role, be)
		}
		if _, set := tr.Engine[backendKnobs[role].field]; set {
			t.Fatalf("a refused %s backend stays written: %v", role, tr.Engine)
		}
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

// GIVEN a cell whose client sends no sampling field, so the server's generation_config defaults
// apply (derived_settings.yaml's sampling mapping) WHEN translated THEN client.sampling is expressed
// through override_generation_config, the port reports the values back, and the plan states the
// sampler passes vLLM runs for them (the lowering's request_sampler note): top-k/top-p for
// {top_k 64, top_p 0.95}, none for the neutral defaults. GIVEN a greedy client THEN nothing is
// written and the plan states no pass. A cell is not blocked by its sampling in any of the three.
func TestScore_SamplingIsStatedAndReachesThePlan(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sampling any
		write    bool
		topKTopP bool
	}{
		{"gemma-4 defaults", map[string]any{"temperature": 1.0, "top_k": 64, "top_p": 0.95}, true, true},
		{"neutral defaults", map[string]any{"temperature": 1.0, "top_k": 0, "top_p": 1.0}, true, false},
		{"greedy client", "greedy", false, false},
	} {
		c := a1Cell(map[string]any{"VLLM_MXFP4_USE_MARLIN": "1"})
		c.sampling = tc.sampling
		tr := translateWithLog(t, c, a1Log)
		e, ok := entryOf(tr.Diff, "client.sampling")
		if !ok || e.Class != score.ClassExpressed || !tr.Diff.Scoreable() {
			t.Fatalf("%s: client.sampling %+v (found %v); blocking %v", tc.name, e, ok, tr.Diff.Blocking())
		}
		_, written := tr.Engine["override_generation_config"]
		if written != tc.write {
			t.Fatalf("%s: override_generation_config written %v, want %v", tc.name, written, tc.write)
		}
		dir := t.TempDir()
		name, err := c.writeScenario(dir, tr, coreStandard)
		if err != nil {
			t.Fatal(err)
		}
		p, err := scorePlanOf(name, dir)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(p.Sampler, "top_k_top_p"); got != tc.topKTopP {
			t.Fatalf("%s: plan sampler %+v, want top-k/top-p %v", tc.name, p.Sampler, tc.topKTopP)
		}
	}
}

// GIVEN a launch command WHEN it is read into facts THEN each flag is the engine argument vLLM's
// parser makes of it at the pin: -O<n>, -O=<n> and -O <n> are optimization_level
// (vllm/utils/argparse_utils.py:395-406@3b3ffc97), not the compilation mode; a JSON value is
// flattened; --no-x is x false.
func TestScore_ArgvFactsReadFlagsAsThePinDoes(t *testing.T) {
	facts, err := argvFacts([]string{"model-x", "-O3", "-O=1", "-O", "0", "--compilation-config", `{"mode": 0}`, "--no-enable-prefix-caching"}, "launch")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, f := range facts {
		got[f.Key] = append(got[f.Key], score.Text(f.Value))
	}
	want := map[string][]string{"model": {"model-x"}, "optimization_level": {"3", "1", "0"},
		"compilation_config.mode": {"0"}, "enable_prefix_caching": {"false"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("facts %v, want %v", got, want)
	}
}

// GIVEN a run that states VLLM_DEEP_GEMM_WARMUP WHEN its cell is classified THEN the fact is
// irrelevant exactly where the pin's DeepGEMM warm-up has no target (no 128x128 block-FP8 weight,
// no mega-MoE or einsum layer) or never runs (VLLM_USE_DEEP_GEMM=0); a model with a target keeps
// the fact blocking, since 'skip' can leave a JIT compile inside a timed phase.
func TestScore_DeepGEMMWarmupIsIrrelevantOnlyWithoutATarget(t *testing.T) {
	for _, tc := range []struct {
		model  string
		env    map[string]any
		blocks bool
	}{
		{"gpt-oss-120b", nil, false},               // MXFP4 experts, BF16 linears
		{"gemma-4-31b-it-fp8-dynamic", nil, false}, // per-channel FP8
		{"kimi-k2.5", nil, false},                  // int4 group-32 experts
		{"qwen3.5-397b-a17b-fp8", nil, true},       // 128x128 block FP8
		{"minimax-m2.5", nil, true},                // 128x128 block FP8
		{"minimax-m2.5", map[string]any{"VLLM_USE_DEEP_GEMM": "0"}, false},
		{"minimax-m3", nil, true}, // BF16, but a mega-MoE target
	} {
		env := map[string]any{"VLLM_DEEP_GEMM_WARMUP": "skip"}
		for k, v := range tc.env {
			env[k] = v
		}
		c := &scoreCell{ID: "w", Model: tc.model, Engine: "vllm", Env: env}
		d := score.Diff{Entries: []score.Entry{{Key: "env.VLLM_DEEP_GEMM_WARMUP", Run: "skip", Class: score.ClassUnexpressible}}}
		c.classifyStartupFacts(&d)
		if got := d.Entries[0].Blocks(); got != tc.blocks {
			t.Errorf("%s %v: blocks %v, want %v (%s)", tc.model, tc.env, got, tc.blocks, d.Entries[0].Reason)
		}
	}
}

// GIVEN the A1 cell whose run also states VLLM_DEEP_GEMM_WARMUP=skip WHEN translated THEN the
// warm-up no longer blocks (gpt-oss has no DeepGEMM target), and the A1 failure is still caught:
// a log naming a MoE backend the port cannot select keeps the cell from being scored.
func TestScore_A1_StillCaughtWithTheWarmupIrrelevant(t *testing.T) {
	env := map[string]any{"VLLM_DEEP_GEMM_WARMUP": "skip"}
	tr := translateWithLog(t, a1Cell(env), a1Log)
	if e, _ := entryOf(tr.Diff, "env.VLLM_DEEP_GEMM_WARMUP"); e.Class != score.ClassIrrelevant {
		t.Fatalf("warm-up entry %+v, want irrelevant", e)
	}
	if !tr.Diff.Scoreable() {
		t.Fatalf("cell blocked: %s", tr.Diff.Reason())
	}
	tr = translateWithLog(t, a1Cell(env), strings.Replace(a1Log, "'MARLIN'", "'NO_SUCH_BACKEND'", 1))
	if be, _ := entryOf(tr.Diff, "backend.moe"); !be.Blocks() || tr.Diff.Scoreable() {
		t.Fatalf("A1 not caught: backend.moe %+v, scoreable %v", be, tr.Diff.Scoreable())
	}
}

// GIVEN a server log in which the engine set an env var itself ("Auto-enabling X=1") WHEN the cell is
// translated THEN the var is a run fact from the log, written to the scenario's engine env; a derived note
// that names it as translated is superseded; without the line the note keeps blocking.
func TestScore_AutoEnabledEnvIsARunFactFromTheLog(t *testing.T) {
	const auto = "INFO 01-01 00:00:00 [vllm.py:1128] Auto-enabling VLLM_USE_BREAKABLE_CUDAGRAPH=1. Set VLLM_USE_BREAKABLE_CUDAGRAPH=0 to opt out.\n"
	note := derivedNote{Note: "breakable graphs auto-enabled", Class: score.ClassUnexpressible, Reason: "r",
		Translated: []string{"env.VLLM_USE_BREAKABLE_CUDAGRAPH"}}
	for _, tc := range []struct {
		log    string
		blocks bool
	}{{a1Log + auto, false}, {a1Log, true}} {
		c := a1Cell(nil)
		c.derivedNotes = []derivedNote{note}
		tr := translateWithLog(t, c, tc.log)
		e, ok := entryOf(tr.Diff, "env.VLLM_USE_BREAKABLE_CUDAGRAPH")
		if tc.blocks {
			if ok || tr.Diff.Scoreable() {
				t.Errorf("no auto line: env entry %+v (found %v), scoreable %v; want none and the note blocking", e, ok, tr.Diff.Scoreable())
			}
			continue
		}
		if !ok || e.Class != score.ClassExpressed || !strings.HasPrefix(e.Source, "server.log 1 [vllm.py:1128]") || tr.Env["VLLM_USE_BREAKABLE_CUDAGRAPH"] != "1" {
			t.Errorf("auto line: env entry %+v (found %v), scenario env %v", e, ok, tr.Env)
		}
		if _, left := entryOf(tr.Diff, "derived_note[0]"); left || !tr.Diff.Scoreable() {
			t.Errorf("auto line: the translated note is left (%v) or the cell blocked: %s", left, tr.Diff.Reason())
		}
	}
}

// GIVEN a log in which the engine found no tuned fused-MoE config file WHEN the manifest is built THEN
// backend.moe_config is identical where the pin ships no file of that name either (the port selects
// get_default_config), a mismatch where the pin ships it, and unverified outside the port's file set.
func TestScore_MoEDefaultConfigIsComparedWithThePinsFiles(t *testing.T) {
	line := func(f string) *score.VLLMLog {
		l, err := score.ParseVLLMLog("WARNING 01-01 00:00:00 [fused_moe.py:1073] Using default MoE config. Performance might be sub-optimal! Config file not found at /x/configs/" + f + "\n")
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	for f, want := range map[string]string{
		"E=256,N=384,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128].json": score.ClassIdentical,
		"E=128,N=384,device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128].json": score.ClassMismatch,
		"E=256,N=384,device_name=NVIDIA_H100,dtype=fp8_w8a8,block_shape=[128,128].json": score.ClassUnverified,
	} {
		e, ok := moeConfigEntry(serverLog{Record: "1", Log: line(f)})
		if !ok || e.Class != want || e.Source != "server.log 1 [fused_moe.py:1073]" {
			t.Errorf("%s: %+v (found %v), want class %s", f, e, ok, want)
		}
	}
	if _, ok := moeConfigEntry(serverLog{Record: "1", Log: &score.VLLMLog{}}); ok {
		t.Error("a log with no default-config line gave an entry")
	}
}

// GIVEN a DeepSeek-V4 cell on H200 whose server log names the Marlin MXFP4 backend, with moe_backend
// unstated (the cells' env is empty, the engine's own choice) WHEN translated on each pricing core
// THEN the plan's unstated selection is Humming (the pin: humming/priority.py:9,23, oracle/mxfp4.py:501-526),
// the translator states moe_backend=marlin, the plan then agrees with the log and the cell is scoreable.
func TestScore_DeepSeekV4MarlinLogIsStatedLikeForLike(t *testing.T) {
	for _, core := range []string{coreStandard, coreLayered} {
		c := &scoreCell{ID: "dsv4-" + core, Model: "deepseek-v4-pro", Engine: "vllm", Version: "0.35.0", Hardware: "h200", GPUsPerNode: 8,
			TP: 8, DP: 1, PP: 1, GPUs: 8, ISL: 1024, OSL: 64, Concurrency: 8, NumPrompts: 16,
			Measured: scoreMeasured{Source: "inferencex", Records: []any{1}}}
		work := t.TempDir()
		logs := filepath.Join(work, "logs")
		if err := os.MkdirAll(logs, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(logs, "server_1.log"), []byte(a1Log), 0o644); err != nil {
			t.Fatal(err)
		}
		prev := scoreServerLogs
		scoreServerLogs = logs
		list, err := cellFieldList(c, work)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(work, "cell")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		tr, _, _, err := c.translateCell(list, dir, core)
		scoreServerLogs = prev
		if err != nil {
			t.Fatalf("%s: %v", core, err)
		}
		be, ok := entryOf(tr.Diff, "backend.moe")
		if !ok || be.Class != score.ClassExpressed || tr.Engine["moe_backend"] != "marlin" || !strings.Contains(be.Reason, "humming") {
			t.Errorf("%s: backend.moe %+v (found %v), engine %v; want expressed over the pin's humming", core, be, ok, tr.Engine)
		}
	}
}

// GIVEN a vLLM CI perf-eval cell whose own workload states num_warmups and repetitions WHEN its
// VLLM_DEEP_GEMM_WARMUP=skip fact is classified on a model with DeepGEMM targets THEN the fact is
// irrelevant exactly where num_warmups fills every concurrency slot and the reported value is the
// median of at least 3 repetitions; any workload short of that keeps the fact blocking, and
// TRITON_PTXAS_PATH keeps blocking either way.
func TestScore_DeepGEMMWarmupCoveredByBenchWarmupsAndMedian(t *testing.T) {
	for _, tc := range []struct {
		name              string
		source            string
		warmups, reps, cc int
		wantIrrelevant    bool
	}{
		{"covered", "vllm-ci-perf", 128, 3, 128, true},
		{"more warm-ups than slots", "vllm-ci-perf", 256, 5, 128, true},
		{"warm-ups below concurrency", "vllm-ci-perf", 64, 3, 128, false},
		{"warm-ups not stated", "vllm-ci-perf", 0, 3, 128, false},
		{"two repetitions", "vllm-ci-perf", 128, 2, 128, false},
		{"repetitions not stated", "vllm-ci-perf", 128, 0, 128, false},
		{"not a CI perf-eval run", "vllm-sweep", 128, 3, 128, false},
	} {
		c := &scoreCell{ID: "w", Model: "qwen3.5-397b-a17b-fp8", Engine: "vllm", Concurrency: tc.cc,
			NumWarmups: tc.warmups, Repetitions: tc.reps, Measured: scoreMeasured{Source: tc.source},
			Env: map[string]any{"VLLM_DEEP_GEMM_WARMUP": "skip", "TRITON_PTXAS_PATH": "/usr/local/cuda/bin/ptxas"}}
		d := score.Diff{Entries: []score.Entry{
			{Key: "env.VLLM_DEEP_GEMM_WARMUP", Run: "skip", Class: score.ClassUnexpressible},
			{Key: "env.TRITON_PTXAS_PATH", Run: "/usr/local/cuda/bin/ptxas", Class: score.ClassUnexpressible},
		}}
		c.classifyStartupFacts(&d)
		if got := d.Entries[0].Class == score.ClassIrrelevant && !d.Entries[0].Blocks(); got != tc.wantIrrelevant {
			t.Errorf("%s: warm-up entry irrelevant=%v, want %v (%s)", tc.name, got, tc.wantIrrelevant, d.Entries[0].Reason)
		}
		if tc.wantIrrelevant && !strings.Contains(d.Entries[0].Reason, "aggregate_perf.py:47") {
			t.Errorf("%s: reason lacks its citation: %s", tc.name, d.Entries[0].Reason)
		}
		if !d.Entries[1].Blocks() {
			t.Errorf("%s: TRITON_PTXAS_PATH must stay unscorable: %+v", tc.name, d.Entries[1])
		}
	}
}
