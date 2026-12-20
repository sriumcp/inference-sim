package cmd

// The cell -> scenario translation of `blis score` (DESIGN_R4 8.5). A measured run's launch
// command, env, and the engine config its server log prints are translated into the scenario by
// one authority: the engine port's own field list (engines/<engine>/fields.json, which the engine
// reports through engine.Engine.Fields, the list `blis fields` prints). Every flag and env var
// becomes one entry of the cell's config diff; none is dropped. Defaults the run did not state
// are left to the port, which resolves them as the engine at the pin does.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/inference-sim/inference-sim/sim/score"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/fields"
)

// runFact is one statement of a measured run's artifacts: an engine argument (by the engine's
// own name, nested keys dotted), or an env var.
type runFact struct {
	Key    string
	Env    bool
	Value  any
	Source string
}

func (f runFact) entryKey() string {
	if f.Env {
		return "env." + f.Key
	}
	return "engine." + f.Key
}

// translation is a cell's facts as the scenario states them, and the diff entry of each.
type translation struct {
	Engine   map[string]any // engine-block path -> value
	Env      map[string]any
	Parallel map[string]any // pool.parallel path -> value
	Flags    []string       // replay flags (write_as flag)
	Diff     score.Diff
	// set records which fact set each path, so a second fact for a path is compared.
	set map[string]runFact
}

// surface indexes an engine's field list.
type surface struct {
	byName map[string]fields.Field // config fields by name
	byEnv  map[string]fields.Field // env fields by name
	byPath map[string]fields.Field // config fields by write_as engine path
	pin    string                  // the engine release the list is of
	cc     string                  // the part's compute capability, for valid_when clauses
	// flagKnown says whether replay accepts a flag (write_as flag).
	flagKnown func(string) bool
}

func newSurface(list fields.FieldList, cc string, flagKnown func(string) bool) *surface {
	s := &surface{byName: map[string]fields.Field{}, byEnv: map[string]fields.Field{}, byPath: map[string]fields.Field{},
		pin: list.Engine.Kind + " " + list.Engine.Version, cc: cc, flagKnown: flagKnown}
	for _, f := range list.Fields {
		if f.Source == fields.SourceEnv {
			s.byEnv[f.Name] = f
			continue
		}
		s.byName[f.Name] = f
		if w := f.WriteAs; w != nil && w.In == fields.PlacementEngine && w.Path != "" {
			s.byPath[w.Path] = f
		}
	}
	return s
}

func (s *surface) lookup(f runFact) (fields.Field, bool) {
	if f.Env {
		x, ok := s.byEnv[f.Key]
		return x, ok
	}
	if x, ok := s.byName[f.Key]; ok {
		return x, true
	}
	x, ok := s.byPath[f.Key]
	return x, ok
}

// translate classifies every fact against the surface and builds the scenario's settings. The
// cell's own parallel widths are the pool's; a fact that states a width is compared with them.
func (s *surface) translate(c *scoreCell, facts []runFact) *translation {
	t := &translation{Engine: map[string]any{}, Env: map[string]any{}, Parallel: c.poolParallel(), set: map[string]runFact{}}
	facts = s.expand(facts)
	sort.SliceStable(facts, func(i, j int) bool { return facts[i].entryKey() < facts[j].entryKey() })
	for _, f := range facts {
		t.Diff.Add(s.one(t, f, 0))
	}
	return t
}

// expand splits a fact whose value is a mapping into one fact per key, down to the first key the
// surface names as a field (compilation_config.pass_config is a field of its own; a key under it
// that the surface does not name stays one fact). An empty mapping states nothing.
func (s *surface) expand(facts []runFact) []runFact {
	var out []runFact
	var walk func(f runFact)
	walk = func(f runFact) {
		m, isMap := f.Value.(map[string]any)
		if _, known := s.lookup(f); known || !isMap || f.Env {
			out = append(out, f)
			return
		}
		for _, k := range scoreSortedKeys(m) {
			walk(runFact{Key: f.Key + "." + k, Value: m[k], Source: f.Source})
		}
	}
	for _, f := range facts {
		walk(f)
	}
	return out
}

// put states value at a placement's path, or reports the conflict with the fact that set it.
func (t *translation) put(where map[string]any, ns, path string, f runFact) (string, bool) {
	k := ns + ":" + path
	if prev, ok := t.set[k]; ok && !score.SameValue(prev.Value, f.Value) {
		return fmt.Sprintf("%s states %s, %s states %s", prev.Source, score.Text(prev.Value), f.Source, score.Text(f.Value)), false
	}
	t.set[k] = f
	where[path] = f.Value
	return "", true
}

func (s *surface) one(t *translation, f runFact, depth int) score.Entry {
	e := score.Entry{Key: f.entryKey(), Run: score.Text(f.Value), Source: f.Source}
	field, ok := s.lookup(f)
	if !ok {
		e.Class = score.ClassUnexpressible
		e.Reason = "not a field of the engine's surface (" + s.pin + " fields.json)"
		e.Gap = "the port's surface lacks " + f.Key + ": add it to engines/" + strings.Fields(s.pin)[0] + "/fields.json with the upstream file:line that reads it"
		return e
	}
	// vLLM's top-level engine arguments that set a compilation_config key (max_cudagraph_capture_size,
	// cudagraph_capture_sizes: EngineArgs moves them into CompilationConfig, vllm/engine/arg_utils.py
	// at the pin) are the port's knob for that key when the nested name has none.
	if suffix, nested := strings.CutPrefix(f.Key, "compilation_config."); nested && !f.Env && (field.WriteAs == nil || field.WriteAs.In == fields.PlacementNone) {
		if twin, ok := s.byName[suffix]; ok && twin.WriteAs != nil && twin.WriteAs.In == fields.PlacementEngine {
			field = twin
		}
	}
	w := field.WriteAs
	in := fields.PlacementNone
	if w != nil {
		in = w.In
	}
	switch in {
	case fields.PlacementEngine, fields.PlacementEngineEnv:
		where, ns := t.Engine, "engine"
		if in == fields.PlacementEngineEnv {
			where, ns = t.Env, "env"
		}
		path := w.Path
		if in == fields.PlacementEngineEnv && path == "" {
			path = field.Name
		}
		if why, ok := t.put(where, ns, path, f); !ok {
			e.Class, e.Reason = score.ClassMismatch, why
			return e
		}
		// Every field with a knob is written, inert ones included: stream_interval changes no step,
		// but it is how many tokens each streamed chunk carries, so the client's chunk gaps are
		// its multiple. The port is the authority on what it refuses (rejectRefused).
		e.Class, e.Knob, e.BLIS = score.ClassExpressed, "scenario "+string(in)+"."+path, score.Text(f.Value)
		if field.Status == fields.StatusNotModelled {
			e.Reason = "status not_modelled: the port reads it and prices it as its estimation states"
			if a, ok := fields.Approximate(field.Estimation, fields.Facts{Value: score.Text(f.Value), ComputeCapability: s.cc}); ok {
				e.Reason += " (" + firstSentence(a.Differs) + ")"
			}
		}
		return e
	case fields.PlacementPoolParallel:
		have, known := t.Parallel[w.Path]
		switch {
		case known && score.SameValue(have, f.Value):
			e.Class, e.Knob, e.BLIS = score.ClassIdentical, "scenario pool.parallel."+w.Path, score.Text(have)
		case known:
			e.Class, e.BLIS = score.ClassMismatch, score.Text(have)
			e.Reason = "the cell's parallel width differs from the run's"
		default:
			if why, ok := t.put(t.Parallel, "parallel", w.Path, f); !ok {
				e.Class, e.Reason = score.ClassMismatch, why
				return e
			}
			e.Class, e.Knob, e.BLIS = score.ClassExpressed, "scenario pool.parallel."+w.Path, score.Text(f.Value)
		}
		return e
	case fields.PlacementFlag:
		name := strings.TrimPrefix(w.Path, "--")
		if s.flagKnown != nil && s.flagKnown(name) {
			t.Flags = append(t.Flags, w.Path, score.Text(f.Value))
			e.Class, e.Knob, e.BLIS = score.ClassExpressed, "replay "+w.Path, score.Text(f.Value)
			return e
		}
		e.Class, e.Reason = score.ClassUnexpressible, "the field is the flag "+w.Path+", which replay does not take"
		e.Gap = "replay flag " + w.Path
		return e
	case fields.PlacementDerived:
		if strings.HasPrefix(s.pin, "sglang ") {
			if d, ok := sglangDerived(field.Name, t, f); ok {
				return d
			}
		}
		e.Class, e.Knob = score.ClassUnverified, "derived from "+w.From
		e.Reason = "BLIS derives it from " + w.From + "; the scorer does not compare the derivation"
		e.Gap = "compare " + f.Key + " with BLIS's " + w.From
		return e
	}
	// No knob writes it. A substitute is a knob for another field; a stand-in that leaves it
	// unset, a proven-inert field and an inert one are irrelevant with the field list's reason.
	est := field.Estimation
	facts := fields.Facts{Value: score.Text(f.Value), ComputeCapability: s.cc}
	if est.Rule == fields.RuleSubstitute && fields.Exact(est, facts) && depth == 0 {
		var knobs []string
		for _, k := range scoreSortedKeys(est.Setting) {
			sub := s.one(t, runFact{Key: k, Value: est.Setting[k], Source: f.Source + " (substitute for " + f.Key + ")"}, depth+1)
			if sub.Blocks() || sub.Class == score.ClassUnverified {
				e.Class, e.Reason = sub.Class, "its substitute "+k+": "+sub.Reason
				e.Gap = sub.Gap
				return e
			}
			knobs = append(knobs, sub.Knob+"="+score.Text(est.Setting[k]))
		}
		e.Class, e.Knob = score.ClassExpressed, strings.Join(knobs, ", ")
		e.Reason = "fields.json substitute: " + firstSentence(est.Reason)
		return e
	}
	switch {
	case field.Status == fields.StatusProvenInert:
		e.Class, e.Reason = score.ClassIrrelevant, "proven_inert: "+evidenceText(field.Evidence)
		return e
	case est.Rule == fields.RuleLeaveUnset && est.Preserves != "" && fields.Exact(est, facts):
		e.Class, e.Reason = score.ClassIrrelevant, "leave_unset preserves "+firstSentence(est.Preserves)
		return e
	case field.Status == fields.StatusInertUnproven:
		e.Class, e.Reason = score.ClassIrrelevant, "inert_unproven: "+evidenceText(field.Evidence)
		return e
	}
	e.Class = score.ClassUnexpressible
	e.Reason = "status " + string(field.Status) + ", and no knob writes it"
	if field.Evidence.Issue != "" {
		e.Reason += " (" + field.Evidence.Issue + ")"
	}
	e.Gap = "an optional field " + f.Key + " (default unset: today's behaviour) in the " + strings.Fields(s.pin)[0] + " port"
	if field.Evidence.Issue != "" {
		e.Gap += "; " + field.Evidence.Issue
	}
	return e
}

// refusalWrap matches the wrappers a replay refusal carries before the port's own message: the
// driver's prefix and the scenario's name, which differs per cell and is not part of the reason.
var refusalWrap = regexp.MustCompile(`^(blis replay refused the cell: |scenario "[^"]*": )+`)

// refusalText is the port's message without the per-cell wrappers.
func refusalText(msg string) string { return refusalWrap.ReplaceAllString(strings.TrimSpace(msg), "") }

func firstSentence(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.Index(s, ". "); i > 0 && i < 240 {
		return s[:i]
	}
	if len(s) > 240 {
		return s[:240] + "..."
	}
	return s
}

func evidenceText(ev fields.Evidence) string {
	switch {
	case ev.Proof != "":
		return firstSentence(ev.Proof)
	case ev.Note != "":
		return firstSentence(ev.Note)
	case ev.Issue != "":
		return ev.Issue
	case len(ev.Traces) > 0:
		return "traces " + strings.Join(ev.Traces, ", ")
	}
	return "the field list gives no evidence"
}

// argvFacts translates an engine launch command's arguments to facts by the engine's own
// spelling: --max-num-seqs 4, --max-num-seqs=4, --no-enable-prefix-caching, a bare boolean flag,
// a JSON value (--compilation-config '{"mode": 0}', flattened to compilation_config.mode), and
// vLLM's short forms -tp, -pp, -dp and -O<n> (vllm/engine/arg_utils.py and
// vllm/utils/argparse_utils.py at the pin). The positional model argument is the fact model.
func argvFacts(argv []string, source string) ([]runFact, error) {
	short := map[string]string{"-tp": "tensor_parallel_size", "-pp": "pipeline_parallel_size", "-dp": "data_parallel_size"}
	var out []runFact
	add := func(k string, v any) {
		if m, ok := v.(map[string]any); ok {
			for kk, vv := range score.Flatten(map[string]any{k: m}) {
				out = append(out, runFact{Key: kk, Value: vv, Source: source})
			}
			return
		}
		out = append(out, runFact{Key: k, Value: v, Source: source})
	}
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		switch {
		// -O<n>, -O=<n> and -O <n> are --optimization-level at the pin, not the compilation mode
		// (vllm/utils/argparse_utils.py:395-406@3b3ffc97).
		case strings.HasPrefix(a, "-O") && len(a) > 2 && !strings.HasPrefix(a, "--"):
			add("optimization_level", argValue(strings.TrimPrefix(a[2:], "=")))
			continue
		case a == "-O" && i+1 < len(argv) && strings.Contains("0123", argv[i+1]) && len(argv[i+1]) == 1:
			add("optimization_level", argValue(argv[i+1]))
			i++
			continue
		case short[a] != "":
			if i+1 >= len(argv) {
				return nil, fmt.Errorf("%s: no value", a)
			}
			add(short[a], argValue(argv[i+1]))
			i++
			continue
		case !strings.HasPrefix(a, "--"):
			if len(out) == 0 && i == 0 {
				add("model", a)
				continue
			}
			return nil, fmt.Errorf("unexpected argument %q", a)
		}
		name, val, hasVal := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		key := strings.ReplaceAll(name, "-", "_")
		if !hasVal {
			if i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "--") && !isShortFlag(argv[i+1]) {
				val, hasVal = argv[i+1], true
				i++
			}
		}
		switch {
		case !hasVal && strings.HasPrefix(key, "no_"):
			add(strings.TrimPrefix(key, "no_"), false)
		case !hasVal:
			add(key, true)
		default:
			add(key, argValue(val))
		}
	}
	return out, nil
}

func isShortFlag(s string) bool {
	return len(s) > 1 && s[0] == '-' && (s[1] < '0' || s[1] > '9') && s[1] != '.'
}

// argValue reads a command-line value: JSON (objects, lists, numbers, true/false), else text.
func argValue(s string) any {
	var v any
	if err := json.Unmarshal([]byte(s), &v); err == nil {
		return v
	}
	if b, err := strconv.ParseBool(s); err == nil && (s == "true" || s == "false" || s == "True" || s == "False") {
		return b
	}
	return s
}

// rejectRefused takes back the written setting a refusal names: the longest engine path or env
// var of the translation that the message names (as engine.<path> or by its own name). Its entry
// becomes unexpressible with the port's message. It reports whether it took one back.
func (t *translation) rejectRefused(msg string) bool {
	best, env := "", false
	for _, part := range []struct {
		m     map[string]any
		isEnv bool
	}{{t.Engine, false}, {t.Env, true}} {
		for k := range part.m {
			if len(k) > len(best) && (strings.Contains(msg, "engine."+k) || strings.Contains(msg, k+" ") || strings.Contains(msg, k+":")) {
				best, env = k, part.isEnv
			}
		}
	}
	if best == "" {
		return false
	}
	key, ns := "engine."+best, "engine:"
	if env {
		delete(t.Env, best)
		key, ns = "env."+best, "env:"
	} else {
		delete(t.Engine, best)
	}
	f := t.set[ns+best]
	delete(t.set, ns+best)
	why := "the port refuses it: " + firstSentence(refusalText(msg))
	found := false
	for i := range t.Diff.Entries {
		e := &t.Diff.Entries[i]
		if e.Class == score.ClassExpressed && (e.Key == key || e.Key == f.entryKey() || strings.HasSuffix(e.Knob, "."+best)) {
			e.Class, e.Reason, e.Gap, e.Knob = score.ClassUnexpressible, why, "the port's "+best+" for the value "+e.Run, ""
			found = true
		}
	}
	if !found {
		t.Diff.Add(score.Entry{Key: key, Run: score.Text(f.Value), Class: score.ClassUnexpressible, Source: f.Source, Reason: why})
	}
	return true
}
