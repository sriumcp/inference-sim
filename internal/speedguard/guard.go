// Package speedguard keeps both simulators fast: BLIS (the standard pricing core) and Tripod
// (the layered one). It holds the repository's representative runs to committed limits on the
// work they do, so a change that makes a run do more fails a test and states where the work went.
//
// Work is counted, not timed, so the verdict is the same on a loaded laptop and a shared CI
// machine. A run's work is the Go statements it executes in this module (the build's coverage
// counters, weighted by the statements in each block) and what it asks of the memory allocator.
// Repeated runs agree to about one part in a million on statements. What the counts cannot see,
// such as a slower library call or a loop that misses the processor's cache, the timing
// comparison sees: `go run ./internal/speedguard/speedab` runs two builds in turn on one machine.
//
// The committed limits only fall. A run that does less work than its limit says fails too, until
// the lower number is recorded, so a gain is kept. Raising a limit needs a reason, which the file
// keeps. See testdata/speedguard/limits.yaml.
package speedguard

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// Work is what one run cost.
type Work struct {
	Statements int64 `yaml:"statements"`
	Objects    int64 `yaml:"objects"`
	Bytes      int64 `yaml:"bytes"`
}

// Sub is w less an earlier or smaller run's work.
func (w Work) Sub(o Work) Work {
	return Work{w.Statements - o.Statements, w.Objects - o.Objects, w.Bytes - o.Bytes}
}

// measures are the counted quantities, by the name the limits and the tolerances use.
var measures = []struct {
	name string
	of   func(*Work) *int64
}{
	{"statements", func(w *Work) *int64 { return &w.Statements }},
	{"objects", func(w *Work) *int64 { return &w.Objects }},
	{"bytes", func(w *Work) *int64 { return &w.Bytes }},
}

// Limit is one case's committed work: starting it (a run of one request), and serving its load
// (the full run less that start), which does not grow with the catalog.
type Limit struct {
	Start Work `yaml:"start,flow"`
	Serve Work `yaml:"serve,flow"`
}

// phases are a Limit's two parts, by name.
var phases = []struct {
	name string
	of   func(*Limit) *Work
}{
	{"start", func(l *Limit) *Work { return &l.Start }},
	{"serve", func(l *Limit) *Work { return &l.Serve }},
}

// Raise records why limits were raised: the cases, and the reason.
type Raise struct {
	Cases  []string `yaml:"cases"`
	Reason string   `yaml:"reason"`
}

// Tolerance is how far a measure may move from its limit, as a fraction, by phase and measure.
type Tolerance map[string]map[string]float64

// File is the committed limits.
type File struct {
	Tolerance Tolerance        `yaml:"tolerance"`
	Raised    []Raise          `yaml:"raised"`
	Limits    map[string]Limit `yaml:"limits"`
}

// Parse reads a limits file, and refuses one that would let a run pass unheld: a missing or
// non-positive tolerance or limit, or a raise without a reason.
func Parse(b []byte) (*File, error) {
	var f File
	d := yaml.NewDecoder(bytes.NewReader(b))
	d.KnownFields(true)
	if err := d.Decode(&f); err != nil {
		return nil, err
	}
	var errs []error
	for _, p := range phases {
		for _, m := range measures {
			if tol := f.Tolerance[p.name][m.name]; !(tol > 0 && tol < 1) {
				errs = append(errs, fmt.Errorf("tolerance.%s.%s is %v: state a fraction between 0 and 1", p.name, m.name, tol))
			}
			for _, c := range slices.Sorted(maps.Keys(f.Limits)) {
				l := f.Limits[c]
				if v := *m.of(p.of(&l)); v <= 0 {
					errs = append(errs, fmt.Errorf("limits.%s.%s.%s is %d: state the work counted", c, p.name, m.name, v))
				}
			}
		}
	}
	for i, r := range f.Raised {
		if strings.TrimSpace(r.Reason) == "" || len(r.Cases) == 0 {
			errs = append(errs, fmt.Errorf("raised[%d]: state the cases and the reason", i))
		}
	}
	return &f, errors.Join(errs...)
}

// Move is a measure that left its limit's tolerance.
type Move struct {
	Case, Phase, Measure string
	Limit, Got           int64
}

// More reports whether the run did more work than its limit allows, and not less.
func (m Move) More() bool { return m.Got > m.Limit }

func (m Move) String() string {
	word := "less"
	if m.More() {
		word = "more"
	}
	return fmt.Sprintf("%s: %s %s: %d against %d (%.1f%% %s)", m.Case, m.Phase, m.Measure, m.Got, m.Limit,
		100*max(float64(m.Got)/float64(m.Limit)-1, 1-float64(m.Got)/float64(m.Limit)), word)
}

// Check compares measured work with the limits: every measure outside its tolerance, in case
// order, and an error for a case without a limit or a limit without a case.
func (f *File) Check(got map[string]Limit) ([]Move, error) {
	var moves []Move
	var errs []error
	for _, c := range slices.Sorted(maps.Keys(got)) {
		lim, ok := f.Limits[c]
		if !ok {
			errs = append(errs, fmt.Errorf("%s has no limit: record it", c))
			continue
		}
		g := got[c]
		for _, p := range phases {
			for _, m := range measures {
				l, v := *m.of(p.of(&lim)), *m.of(p.of(&g))
				tol := f.Tolerance[p.name][m.name]
				if float64(v) > float64(l)*(1+tol) || float64(v) < float64(l)*(1-tol) {
					moves = append(moves, Move{c, p.name, m.name, l, v})
				}
			}
		}
	}
	for _, c := range slices.Sorted(maps.Keys(f.Limits)) {
		if _, ok := got[c]; !ok {
			errs = append(errs, fmt.Errorf("%s has a limit and no run: remove it", c))
		}
	}
	return moves, errors.Join(errs...)
}

// Update records measured work as the new limits. A measure within its tolerance keeps its limit,
// so small steps up cannot add to a large one. A measure over it is a raise, refused without a
// reason; with one, the reason and the cases it covers join f.Raised. New cases need no reason,
// and a limit whose case is gone goes.
func (f *File) Update(got map[string]Limit, reason string) error {
	moves, _ := f.Check(got)
	var raised []string
	var over []string
	for _, m := range moves {
		if m.More() {
			over = append(over, m.String())
			if !slices.Contains(raised, m.Case) {
				raised = append(raised, m.Case)
			}
		}
	}
	reason = strings.TrimSpace(reason)
	if len(raised) > 0 && reason == "" {
		return fmt.Errorf("these runs do more work than their limits, which rise only for a stated reason:\n  %s", strings.Join(over, "\n  "))
	}
	next := map[string]Limit{}
	for c, g := range got {
		next[c] = cmp.Or(f.Limits[c], g)
	}
	for _, m := range moves {
		l := next[m.Case]
		for _, p := range phases {
			for _, q := range measures {
				if p.name == m.Phase && q.name == m.Measure {
					*q.of(p.of(&l)) = m.Got
				}
			}
		}
		next[m.Case] = l
	}
	f.Limits = next
	if len(raised) > 0 {
		f.Raised = append(f.Raised, Raise{Cases: raised, Reason: reason})
	}
	return nil
}
