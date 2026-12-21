package cmd

import (
	"fmt"
	"maps"
	"runtime/debug"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/inference-sim/inference-sim/internal/fastpath"
	"github.com/inference-sim/inference-sim/sim"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
)

// The fast-path report (sim/fastpath.go): every run states, in its Result's runtime section and on
// one line of standard error, which fast paths it took and why it left any it left. The runtime
// section is outside the determinism comparison (INV-6; the byte gate cuts it out), so the
// report changes no compared byte.

// memoAtStart is the memo counters when the run started (runStarted): the run's counts are the
// counters at its end less these.
var memoAtStart memo.Stats

// runStarted marks a run's start: its wall clock, and the memo counters its report subtracts.
func runStarted() time.Time {
	memoAtStart = memo.ReadStats()
	return time.Now()
}

// reportFastPath is the Result's fast-path block for the run's accounting fp, and states it on
// standard error.
func reportFastPath(fp sim.FastPathReport) *result.FastPath {
	ms := memo.ReadStats().Sub(memoAtStart)
	gc := debug.SetGCPercent(-1)
	debug.SetGCPercent(gc)
	out := &result.FastPath{
		DeltaSteps: fp.DeltaSteps, FullSteps: fp.FullSteps, Events: fp.Events, WindowEvents: fp.WindowEvents,
		Windows: fp.Windows, WindowBreaks: maps.Clone(fp.WindowBreaks), Observations: fp.Observations,
		MemoHits: ms.Hits(), MemoLookups: ms.Lookups(), GCPercent: gc, Instances: fp.Instances,
		Refusals: maps.Clone(fp.Refusals),
	}
	if lim := debug.SetMemoryLimit(-1); lim < 1<<62 {
		out.MemoryLimitBytes = lim
	}
	line := fp.Summary()
	if ms.Lookups() > 0 {
		line += fmt.Sprintf(", memo hits %.1f%% of %d", 100*float64(ms.Hits())/float64(ms.Lookups()), ms.Lookups())
	}
	if len(fp.Refusals) > 0 {
		logrus.Warn(line) // a fallback is loud at the default level
	} else {
		_, _ = fmt.Fprintln(logrus.StandardLogger().Out, "blis: "+line)
	}
	return out
}

// guardFastPath refuses a scoring run any of whose cells left the fast path for a reason the
// exemption list (testdata/fastpath/exemptions.yaml, embedded) does not name, or took full steps
// without stating a reason: a fit or score must not be computed on a silently slower path. A
// cell that did not run (skipped or failed) has no report and is not held.
func guardFastPath(sims []cellSim) error {
	list, err := fastpath.Embedded()
	if err != nil {
		return err
	}
	var bad []string
	for _, s := range sims {
		fp := s.FastPath
		if fp == nil {
			if s.Sim.Error == "" && s.Sim.Skipped == "" {
				bad = append(bad, fmt.Sprintf("%s (%s): the run states no fast-path report", s.ID, s.Core))
			}
			continue
		}
		if fp.FullSteps > 0 && len(fp.Refusals) == 0 {
			bad = append(bad, fmt.Sprintf("%s (%s): %d full steps and no stated reason", s.ID, s.Core, fp.FullSteps))
		}
		for _, why := range list.Unlisted(fp.Refusals) {
			bad = append(bad, fmt.Sprintf("%s (%s): falls back for an unlisted reason: %q", s.ID, s.Core, why))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("score: %d cell run(s) left the fast path for a reason testdata/fastpath/exemptions.yaml does not list "+
			"(cover the path, or list the reason with its issue):\n  %s", len(bad), strings.Join(bad, "\n  "))
	}
	return nil
}

// checkBuildCommit refuses a binary not built cleanly from commit want (a hex prefix of at least
// 12 characters; "" checks nothing). built is the build's revision (revisions.simulator): a
// pseudo-version carries the commit's first 12 characters, and "+dirty" a build from a modified
// tree.
func checkBuildCommit(want, built string) error {
	if want == "" {
		return nil
	}
	if len(want) < 12 {
		return fmt.Errorf("--expect-commit %q: give at least 12 hex characters", want)
	}
	if strings.Contains(built, "+dirty") || !strings.Contains(built, want[:12]) {
		return fmt.Errorf("this binary (%s) was not built cleanly from commit %s: rebuild it from that commit", built, want)
	}
	return nil
}
