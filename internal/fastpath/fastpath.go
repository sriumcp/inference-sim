// Package fastpath holds the fast-path exemption list (testdata/fastpath/exemptions.yaml) and the
// rules that read it: the coverage gate (TestEveryScenarioRunsFastOrIsListed) holds every testdata
// scenario to the fast path or to a listed reason, and `blis score` refuses a run that leaves the
// fast path for a reason the list does not name. The list may only shrink: a new reason fails the
// gate, and so does an entry that no longer refuses.
//
// exemptions.yaml beside this file is a byte copy of testdata/fastpath/exemptions.yaml (Go embeds
// no file outside a package's directory, and none under testdata); TestCopyIsTheList holds the two
// equal.
package fastpath

import (
	"bytes"
	_ "embed"
	"fmt"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed exemptions.yaml
var embedded []byte

// LayeredSuffix marks a scenario run under the layered pricing core (pricing: {core: layered}).
// No layered scenario may be exempt (DESIGN_R4 §2.9).
const LayeredSuffix = "@layered"

// Exemption is one reason a listed scenario may leave the fast path.
type Exemption struct {
	// Reason is the refusal exactly as the run reports it (result.FastPath.Refusals' key).
	Reason string `yaml:"reason"`
	// Ref is the issue or RFC that tracks covering it.
	Ref string `yaml:"ref"`
	// Scenarios are the scenarios that refuse for Reason, by path from the repository root.
	Scenarios []string `yaml:"scenarios"`
}

// NotRunnable is a scenario the engine refuses at startup under the gate's load.
type NotRunnable struct {
	Scenario string `yaml:"scenario"`
	// Because is the start of the refusal's message.
	Because string `yaml:"because"`
}

// List is the exemption list.
type List struct {
	// WindowFloor is the least share of instance events a fast run's macro windows must cover.
	WindowFloor float64       `yaml:"window_floor"`
	Exemptions  []Exemption   `yaml:"exemptions"`
	NotRunnable []NotRunnable `yaml:"not_runnable"`
}

// Parse reads a list strictly and checks it is well formed: every exemption has a reason, a
// reference and scenarios; no reason, and no scenario under one reason, appears twice; no
// layered scenario is exempt.
func Parse(b []byte) (*List, error) {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var l List
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("fast-path exemptions: %w", err)
	}
	if !(l.WindowFloor > 0 && l.WindowFloor < 1) {
		return nil, fmt.Errorf("fast-path exemptions: window_floor %v is not in (0, 1)", l.WindowFloor)
	}
	reasons := map[string]bool{}
	for _, e := range l.Exemptions {
		switch {
		case strings.TrimSpace(e.Reason) == "":
			return nil, fmt.Errorf("fast-path exemptions: an exemption states no reason")
		case strings.TrimSpace(e.Ref) == "":
			return nil, fmt.Errorf("fast-path exemptions: %q names no issue or RFC (ref)", e.Reason)
		case len(e.Scenarios) == 0:
			return nil, fmt.Errorf("fast-path exemptions: %q lists no scenario", e.Reason)
		case reasons[e.Reason]:
			return nil, fmt.Errorf("fast-path exemptions: %q is listed twice", e.Reason)
		}
		reasons[e.Reason] = true
		seen := map[string]bool{}
		for _, s := range e.Scenarios {
			if seen[s] {
				return nil, fmt.Errorf("fast-path exemptions: %q lists %s twice", e.Reason, s)
			}
			seen[s] = true
			if strings.HasSuffix(s, LayeredSuffix) {
				return nil, fmt.Errorf("fast-path exemptions: %s runs the layered core, which is fast by construction "+
					"(DESIGN_R4 §2.9): it may not be exempt (%q)", s, e.Reason)
			}
		}
	}
	seen := map[string]bool{}
	for _, n := range l.NotRunnable {
		if n.Scenario == "" || strings.TrimSpace(n.Because) == "" || seen[n.Scenario] {
			return nil, fmt.Errorf("fast-path exemptions: not_runnable entry %+v is empty or repeated", n)
		}
		seen[n.Scenario] = true
	}
	return &l, nil
}

// Embedded is the list this binary was built with.
func Embedded() (*List, error) { return Parse(embedded) }

// Reasons is every exempt reason, sorted.
func (l *List) Reasons() []string {
	out := make([]string, 0, len(l.Exemptions))
	for _, e := range l.Exemptions {
		out = append(out, e.Reason)
	}
	sort.Strings(out)
	return out
}

// Unlisted is the refusals of a run whose reason the list does not name, sorted: the reasons a
// harness must fail on.
func (l *List) Unlisted(refusals map[string]int64) []string {
	var out []string
	for why := range refusals {
		if !slices.ContainsFunc(l.Exemptions, func(e Exemption) bool { return e.Reason == why }) {
			out = append(out, why)
		}
	}
	sort.Strings(out)
	return out
}

// Outcome is one scenario's short run, as the gate saw it.
type Outcome struct {
	Scenario string
	// StartErr is the run's refusal when it did not run ("" when it ran).
	StartErr string
	// DeltaSteps, FullSteps and Refusals are the run's (result.FastPath).
	DeltaSteps, FullSteps int64
	Refusals              map[string]int64
	// WindowShare is the share of instance events its windows covered.
	WindowShare float64
}

// Check holds outcomes to the list. A scenario passes when it ran on the fast path (every step a
// delta, no refusal, its windows covering at least WindowFloor of its events), or when it left it
// only for reasons the list names for it, or when it did not run and is listed as not runnable.
// The list may only shrink: an entry whose scenario now passes without it, or that names a
// scenario no outcome is, is stale. A run with full steps and no stated reason is a silent
// fallback, which no entry exempts. The problems come back sorted.
func (l *List) Check(outcomes []Outcome) []string {
	var problems []string
	bad := func(f string, a ...any) { problems = append(problems, fmt.Sprintf(f, a...)) }
	exempt := map[string]map[string]bool{} // scenario -> reasons listed for it
	for _, e := range l.Exemptions {
		for _, s := range e.Scenarios {
			if exempt[s] == nil {
				exempt[s] = map[string]bool{}
			}
			exempt[s][e.Reason] = true
		}
	}
	notRun := map[string]bool{}
	for _, n := range l.NotRunnable {
		notRun[n.Scenario] = true
	}
	seen := map[string]bool{}
	for _, o := range outcomes {
		seen[o.Scenario] = true
		listed := exempt[o.Scenario]
		if o.StartErr != "" {
			if !notRun[o.Scenario] {
				bad("%s: does not run, and is not listed as not runnable: %s", o.Scenario, o.StartErr)
			}
			for why := range listed {
				bad("%s: stale exemption %q: the scenario does not run", o.Scenario, why)
			}
			continue
		}
		if notRun[o.Scenario] {
			bad("%s: stale not_runnable entry: the scenario runs", o.Scenario)
		}
		if o.FullSteps > 0 && len(o.Refusals) == 0 {
			bad("%s: silent fallback: %d full steps and no stated reason (R1)", o.Scenario, o.FullSteps)
		}
		for why := range o.Refusals {
			if !listed[why] {
				bad("%s: leaves the fast path for an unlisted reason: %q", o.Scenario, why)
			}
		}
		for why := range listed {
			if _, ok := o.Refusals[why]; !ok && why != WindowReason {
				bad("%s: stale exemption %q: the scenario no longer refuses for it", o.Scenario, why)
			}
		}
		low := len(o.Refusals) == 0 && o.WindowShare < l.WindowFloor
		switch {
		case low && !listed[WindowReason]:
			bad("%s: macro windows cover %.3f of its events, under the floor %.3f", o.Scenario, o.WindowShare, l.WindowFloor)
		case !low && listed[WindowReason]:
			bad("%s: stale exemption %q: its windows cover %.3f", o.Scenario, WindowReason, o.WindowShare)
		}
	}
	for s := range exempt {
		if !seen[s] {
			bad("%s: stale exemption: no such scenario was run", s)
		}
	}
	for s := range notRun {
		if !seen[s] {
			bad("%s: stale not_runnable entry: no such scenario was run", s)
		}
	}
	sort.Strings(problems)
	return problems
}

// WindowReason is the exemption reason for a fast run whose windows cover less than the floor.
const WindowReason = "macro windows cover less than window_floor of the events"
