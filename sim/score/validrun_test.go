package score

import (
	"fmt"
	"strings"
	"testing"
)

func statsLine(engine string, run, wait int) string {
	return fmt.Sprintf("(APIServer pid=1) INFO 01-01 00:00:02 [loggers.py:271] Engine %s: Avg prompt throughput: 1.0 tokens/s, "+
		"Running: %d reqs, Waiting: %d reqs, GPU KV cache usage: 1.0%%, Prefix cache hit rate: 0.0%%\n", engine, run, wait)
}

const (
	startLine = "(APIServer pid=1) INFO:     Application startup complete.\n"
	okLine    = "(APIServer pid=1) INFO:     127.0.0.1:1 - \"POST /v1/completions HTTP/1.1\" 200 OK\n"
	badLine   = "(APIServer pid=1) INFO:     127.0.0.1:2 - \"POST /v1/completions HTTP/1.1\" 400 Bad Request\n"
)

func rules(t *testing.T, log string, conc int) []string {
	t.Helper()
	l, err := ParseVLLMLog(log)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, v := range l.Violations(conc) {
		out = append(out, v.Rule)
	}
	return out
}

// GIVEN a run's server log WHEN it is judged at the client's concurrency THEN it is invalid exactly
// for the three rules of PREREG3 amendment 10 and for nothing a metric could tell: one request
// answered 4xx, a missing startup line, and a mean Running count below half the concurrency while
// nothing waits. Each rule's boundary is the law: at exactly half it is valid, one request under it
// is not; any waiting request, or a second engine making up the load, makes it valid.
func TestViolations_AreTheThreeRulesAndTheirBoundaries(t *testing.T) {
	sample := func(run, wait int) string { return statsLine("000", run, wait) }
	for _, tc := range []struct {
		name string
		log  string
		conc int
		want []string
	}{
		{"valid", startLine + sample(16, 0) + okLine, 16, nil},
		{"one rejection", startLine + sample(16, 0) + okLine + badLine, 16, []string{"rejected"}},
		{"a 4xx outside /v1 is not a request", startLine + sample(16, 0) + "\"GET /health HTTP/1.1\" 404 Not Found\n", 16, nil},
		{"no startup line", sample(16, 0), 16, []string{"no_start"}},
		{"half the concurrency is not starved", startLine + sample(8, 0), 16, nil},
		{"one under half is starved", startLine + sample(7, 0), 16, []string{"starved"}},
		{"a waiting request on most lines is not starvation", startLine + sample(1, 1) + sample(1, 1) + sample(1, 0), 16, nil},
		{"one warm-up burst line does not hide starvation", startLine + sample(6, 17) + sample(3, 0) + sample(3, 0), 16, []string{"starved"}},
		{"half the lines waiting is the boundary", startLine + sample(1, 1) + sample(1, 0), 16, []string{"starved"}},
		{"idle lines do not count", startLine + sample(0, 0) + sample(16, 0) + sample(0, 0), 16, nil},
		{"two engines make up the load", startLine + statsLine("000", 4, 0) + statsLine("001", 4, 0), 16, nil},
		{"two engines, still short", startLine + statsLine("000", 3, 0) + statsLine("001", 4, 0), 16, []string{"starved"}},
		{"concurrency 1 is never starved", startLine + sample(1, 0), 1, nil},
		{"rejections and no start", badLine + sample(16, 0), 16, []string{"rejected", "no_start"}},
	} {
		if got := rules(t, tc.log, tc.conc); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s: rules %v, want %v", tc.name, got, tc.want)
		}
	}
}

// The verdict is a function of the log and the concurrency alone, so it is stable under reordering
// the log's lines, and a longer client concurrency can only add the starvation rule.
func TestViolations_DoNotDependOnLineOrderAndConcurrencyOnlyAddsStarvation(t *testing.T) {
	lines := []string{startLine, statsLine("000", 5, 0), statsLine("000", 7, 0), okLine, badLine}
	base := rules(t, strings.Join(lines, ""), 10)
	for i := range lines {
		rot := append(append([]string{}, lines[i:]...), lines[:i]...)
		if got := rules(t, strings.Join(rot, ""), 10); strings.Join(got, ",") != strings.Join(base, ",") {
			t.Fatalf("rotation %d: %v, want %v", i, got, base)
		}
	}
	for conc := 1; conc < 40; conc++ {
		for _, r := range rules(t, strings.Join(lines, ""), conc) {
			if r != "rejected" && r != "starved" {
				t.Fatalf("concurrency %d: unexpected rule %s", conc, r)
			}
		}
	}
}
