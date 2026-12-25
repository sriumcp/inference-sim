package main

import (
	"bytes"
	"strings"
	"testing"
)

// The command answers one question for a script: is anything missing for these models? The exit
// status says so, and each printed line names the model it is about.
func TestTheExitStatusSaysWhetherAMeasurementIsMissing(t *testing.T) {
	var all bytes.Buffer
	if code := run(nil, &all, &bytes.Buffer{}); code != 1 {
		t.Skipf("no model of the catalog lacks a measurement (exit %d)", code)
	}
	name, _, _ := strings.Cut(strings.Fields(all.String())[0], ":")
	var one bytes.Buffer
	if code := run([]string{name}, &one, &bytes.Buffer{}); code != 1 || !strings.HasPrefix(one.String(), name) {
		t.Errorf("%s alone: exit %d, output %q; it lacks a measurement in the full list", name, code, one.String())
	}
	if one.Len() > all.Len() {
		t.Errorf("naming one model printed more than naming none")
	}

	const dense = "llama-3.1-8b-instruct" // no routed experts and no draft layer
	var none bytes.Buffer
	if code := run([]string{dense}, &none, &bytes.Buffer{}); code != 0 || none.Len() != 0 {
		t.Errorf("%s: exit %d, output %q; it needs neither measurement", dense, code, none.String())
	}
}

func TestAnUnknownModelIsMisuse(t *testing.T) {
	var out, errs bytes.Buffer
	if code := run([]string{"no-such-model"}, &out, &errs); code != 2 || !strings.Contains(errs.String(), "no-such-model") {
		t.Errorf("exit %d, stderr %q", code, errs.String())
	}
}
