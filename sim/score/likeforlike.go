package score

import (
	"fmt"
	"sort"
	"strings"
)

// Like-for-like comparison (DESIGN_R4 section 8.5, revision 2.6). A measured cell is compared
// only with a simulation of the same thing: each fact of the measured run (its manifest) is
// classified against what BLIS states, and a cell with an unexpressible or mismatched fact is
// reported with its diff and not scored.

// The classes of a manifest entry.
const (
	// ClassIdentical: BLIS's value is the run's, with nothing to carry.
	ClassIdentical = "identical"
	// ClassExpressed: carried into the scenario, workload, frame or command line by a knob.
	ClassExpressed = "expressed"
	// ClassIrrelevant: declared not to affect timing, with the reason.
	ClassIrrelevant = "irrelevant"
	// ClassUnexpressible: BLIS has no knob for it, or the fact is not understood.
	ClassUnexpressible = "unexpressible"
	// ClassMismatch: BLIS states or resolves a different value than the run used, such as a
	// backend the server log names that the plan did not select (section 8.5.4).
	ClassMismatch = "mismatch"
	// ClassInvalid: the measured run itself is invalid by its own log (PREREG3 amendment 10): the
	// cell is excluded from scoring under every core.
	ClassInvalid = "invalid"
	// ClassUnverified: the run's fact cannot be checked against BLIS (the plan names no
	// choice to compare with). Reported as a coverage gap; it does not block.
	ClassUnverified = "unverified"
)

// Entry is one fact of the measured run and how BLIS meets it.
type Entry struct {
	// Key names the fact: engine.<field>, env.<VAR>, backend.<role>, parallel.<width>,
	// client.<fact>, run.<fact>, note.<n> (a cells file's unexpressed note).
	Key string `json:"key"`
	// Run is the measured run's value; BLIS is what BLIS states or resolved, when known.
	Run  string `json:"run"`
	BLIS string `json:"blis,omitempty"`
	// Knob names what carries the fact: a scenario path, a workload or frame construct, a flag.
	Knob   string `json:"knob,omitempty"`
	Class  string `json:"class"`
	Reason string `json:"reason,omitempty"`
	// Source is the artifact the fact was read from (cells, server.log, derived_settings).
	Source string `json:"source"`
	// Gap, on an unexpressible or unverified entry, is the knob BLIS would need: an additive
	// optional field whose default keeps today's behaviour (R10), and where the engine needs it.
	Gap string `json:"gap,omitempty"`
}

// Blocks reports whether the entry keeps its cell from being scored.
func (e Entry) Blocks() bool {
	return e.Class == ClassUnexpressible || e.Class == ClassMismatch || e.Class == ClassInvalid
}

// Diff is a cell's manifest classified against BLIS.
type Diff struct {
	Entries []Entry `json:"entries"`
}

// Add appends entries.
func (d *Diff) Add(e ...Entry) { d.Entries = append(d.Entries, e...) }

// Sort orders the entries by key then source, so a diff reads the same however it was built.
func (d *Diff) Sort() {
	sort.SliceStable(d.Entries, func(i, j int) bool {
		a, b := d.Entries[i], d.Entries[j]
		if a.Key != b.Key {
			return a.Key < b.Key
		}
		return a.Source < b.Source
	})
}

// Blocking are the keys of the entries that keep the cell from being scored, sorted.
func (d *Diff) Blocking() []string {
	if d == nil {
		return nil
	}
	var out []string
	for _, e := range d.Entries {
		if e.Blocks() {
			out = append(out, e.Key)
		}
	}
	sort.Strings(out)
	return out
}

// Scoreable reports whether no entry blocks. A cell with no diff (none was built) is
// scoreable: the gate applies to the manifests the input carries.
func (d *Diff) Scoreable() bool { return len(d.Blocking()) == 0 }

// Reason is the text a cell left unscored carries.
func (d *Diff) Reason() string {
	if inv := d.InvalidRuns(); len(inv) > 0 {
		return "invalid measured run (PREREG3 amendment 10): " + strings.Join(inv, "; ")
	}
	return "not like-for-like: " + strings.Join(d.Blocking(), ", ")
}

// InvalidRuns are the "rule: evidence" texts of the entries that mark a measured run invalid.
func (d *Diff) InvalidRuns() []string {
	var out []string
	for _, e := range d.Entries {
		if e.Class == ClassInvalid {
			out = append(out, e.Reason+" ["+e.Source+"]")
		}
	}
	return out
}

// Gap is one knob BLIS lacks, with the cells that need it.
type Gap struct {
	Key   string   `json:"key"`
	Class string   `json:"class"`
	Need  string   `json:"need"`
	Cells []string `json:"cells"`
}

// LikeForLike is a score document's like-for-like section: every cell's diff, the cells the
// gate left unscored, the count per class, and the coverage gaps.
type LikeForLike struct {
	Cells    map[string]*Diff `json:"cells"`
	Unscored []string         `json:"unscored"`
	Classes  map[string]int   `json:"classes"`
	Gaps     []Gap            `json:"gaps"`
	// Invalid are the cells excluded for an invalid measured run, with the log evidence (PREREG3
	// amendment 10).
	Invalid []InvalidCell `json:"invalid,omitempty"`
}

// InvalidCell is a cell excluded because a measured run of it is invalid.
type InvalidCell struct {
	Cell     string   `json:"cell"`
	Evidence []string `json:"evidence"`
}

// Summarize builds the like-for-like section of the diffs, in cell order.
func Summarize(diffs map[string]*Diff, order []string) *LikeForLike {
	out := &LikeForLike{Cells: map[string]*Diff{}, Unscored: []string{}, Classes: map[string]int{}, Gaps: []Gap{}}
	gaps := map[string]*Gap{}
	for _, id := range order {
		d := diffs[id]
		if d == nil {
			continue
		}
		out.Cells[id] = d
		if !d.Scoreable() {
			out.Unscored = append(out.Unscored, id)
		}
		if inv := d.InvalidRuns(); len(inv) > 0 {
			out.Invalid = append(out.Invalid, InvalidCell{Cell: id, Evidence: inv})
		}
		for _, e := range d.Entries {
			out.Classes[e.Class]++
			if e.Gap == "" {
				continue
			}
			k := e.Key + "\x00" + e.Gap
			g := gaps[k]
			if g == nil {
				g = &Gap{Key: e.Key, Class: e.Class, Need: e.Gap}
				gaps[k] = g
			}
			if len(g.Cells) == 0 || g.Cells[len(g.Cells)-1] != id {
				g.Cells = append(g.Cells, id)
			}
		}
	}
	for _, g := range gaps {
		out.Gaps = append(out.Gaps, *g)
	}
	sort.Slice(out.Gaps, func(i, j int) bool {
		if len(out.Gaps[i].Cells) != len(out.Gaps[j].Cells) {
			return len(out.Gaps[i].Cells) > len(out.Gaps[j].Cells)
		}
		if out.Gaps[i].Key != out.Gaps[j].Key {
			return out.Gaps[i].Key < out.Gaps[j].Key
		}
		return out.Gaps[i].Need < out.Gaps[j].Need
	})
	return out
}

// Text renders a value as a manifest entry records it: Python's literals as their JSON-ish
// spelling (true, false, null), numbers without a trailing zero fraction, maps and lists sorted.
func Text(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case Enum:
		return x.Name
	case bool:
		if x {
			return "true"
		}
		return "false"
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return fmt.Sprintf("%d", int64(x))
		}
		return fmt.Sprintf("%v", x)
	case int:
		return fmt.Sprintf("%d", x)
	case int64:
		return fmt.Sprintf("%d", x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = Text(e)
		}
		return "[" + strings.Join(parts, ",") + "]"
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			parts[i] = k + ":" + Text(x[k])
		}
		return "{" + strings.Join(parts, ",") + "}"
	}
	return fmt.Sprintf("%v", v)
}

// SameValue reports whether two values are the same setting: equal as Text, or equal
// ignoring case for words (vLLM logs enum members upper case, the field list lower case).
func SameValue(a, b any) bool {
	ta, tb := Text(a), Text(b)
	if ta == tb || strings.EqualFold(ta, tb) {
		return true
	}
	for _, p := range [][2]any{{a, b}, {b, a}} { // an enum member stated by its value
		if e, ok := p[0].(Enum); ok && strings.EqualFold(e.Value, Text(p[1])) {
			return true
		}
	}
	return false
}

// IsZero reports whether a value is its type's zero: what an omitempty encoder leaves out.
func IsZero(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return !x
	case float64:
		return x == 0
	case int:
		return x == 0
	case string:
		return x == ""
	case []any:
		return len(x) == 0
	case map[string]any:
		return len(x) == 0
	}
	return false
}
