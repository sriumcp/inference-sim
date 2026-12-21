package score

import (
	"fmt"
	"sort"
)

// Invalid measured runs (PREREG3 amendment 10, rule 1). A run is judged by its own vLLM server
// log and the client's concurrency alone: no measured metric is read, and the same rule applies to
// every cell, in dev and in held-out, under every core.

// StarvationFraction is the share of the client's concurrency below which a run's mean Running
// count marks the engine starved (amendment 10, rule 1c).
const StarvationFraction = 0.5

// Violation is one way a run is invalid: the rule and the log evidence.
type Violation struct {
	Rule     string `json:"rule"`
	Evidence string `json:"evidence"`
}

// Violations lists why the run is invalid (none when it is valid), for a client at the given
// concurrency:
//
//	rejected        a POST /v1 answered with status >= 400 (a request over max_model_len);
//	no_start        the log never prints "Application startup complete" (the engine failed to start);
//	starved         over the stats lines with Running + Waiting > 0, the mean Running count, summed
//	                over the engines, is below StarvationFraction x concurrency while the median
//	                Waiting count is zero (at least half of those lines show no waiting request).
func (l *VLLMLog) Violations(concurrency int) []Violation {
	var out []Violation
	if l.Rejected > 0 {
		out = append(out, Violation{"rejected", fmt.Sprintf("%d requests answered with status >= 400 (first: %s)", l.Rejected, l.RejectedExample)})
	}
	if !l.Started {
		out = append(out, Violation{"no_start", "the log never prints \"Application startup complete\" (engine failed to start)"})
	}
	if concurrency > 0 && len(l.Engines) > 0 {
		var run float64
		zero, lines := 0, 0
		names := make([]string, 0, len(l.Engines))
		for n := range l.Engines {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			e := l.Engines[n]
			run += float64(e.SumRun) / float64(e.N)
			zero += e.WaitZero
			lines += e.N
		}
		if zero*2 >= lines && run < StarvationFraction*float64(concurrency) {
			out = append(out, Violation{"starved", fmt.Sprintf("mean Running %.1f over %d engine(s) < %.0f%% of concurrency %d, median Waiting 0 (%d of %d lines)",
				run, len(names), 100*StarvationFraction, concurrency, zero, lines)})
		}
	}
	return out
}
