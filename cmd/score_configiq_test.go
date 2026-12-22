package cmd

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/sim/score"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"
)

const ciqCells = "cells_r5_ciq_dev.yaml"

func loadCIQ(t *testing.T) []*scoreCell {
	t.Helper()
	cs, err := loadScoreCells(e2eDir+ciqCells, e2eDir+"derived_settings.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) == 0 {
		t.Fatal("no ConfigIQ cell")
	}
	return cs
}

// GIVEN the committed ConfigIQ development cells WHEN they load with the derived rules THEN every
// cell is a configiq cell of a development pair on H200, its id ends in the first digits of its
// ledger unit, a multi-turn, shared-prefix or pre-v0.19 cell is not scoreable with its reason, and
// every other cell is scoreable by the derived rules (the scorer's own classification follows).
func TestScore_ConfigIQCellsAreDevOnlyAndShapedByTheirRules(t *testing.T) {
	cs := loadCIQ(t)
	dev := map[string]bool{"deepseek-v4-pro": true, "gemma-4-31b-it": true, "nemotron-3-super-120b-a12b-fp8": true}
	old := regexp.MustCompile(`-v0\.1[78]\.`)
	unsc := map[string]int{}
	for _, c := range cs {
		if c.Measured.Source != score.SourceConfigIQ || c.Hardware != "h200" || !dev[c.Model] || c.Split.Role != "dev" {
			t.Fatalf("%s: source %q hardware %q model %q split %q", c.ID, c.Measured.Source, c.Hardware, c.Model, c.Split.Role)
		}
		if u := c.Measured.LedgerUnits.([]any); !strings.HasSuffix(c.ID, "-"+u[0].(string)[:8]) {
			t.Errorf("%s does not end in its unit %v", c.ID, u[0])
		}
		shaped := strings.Contains(c.ID, "-mt") || strings.Contains(c.ID, "-pfx") || old.MatchString(c.ID)
		if shaped != (c.notScoreable != "") {
			t.Errorf("%s: shaped %v but notScoreable %q", c.ID, shaped, c.notScoreable)
		}
		if c.notScoreable != "" {
			unsc[strings.SplitN(c.notScoreable, ":", 2)[1]]++
		}
		if c.protocol() != protoClosed || c.Lengths != "constant" || c.NumPrompts < 25 || c.NumPrompts < 10*c.Concurrency {
			t.Errorf("%s: protocol %s lengths %s prompts %d", c.ID, c.protocol(), c.Lengths, c.NumPrompts)
		}
	}
	if len(unsc) != 3 {
		t.Errorf("not-scoreable reasons %v, want multi-turn, shared-prefix and pre-v0.19", unsc)
	}
}

// GIVEN a ConfigIQ cell stating the recorded launch arguments WHEN it is translated THEN each argument
// is expressed, irrelevant or identical with its reason (none blocks), except an argument the port and
// the pin lack (--disable-log-requests), which blocks the cell with the port's own gap.
func TestScore_ConfigIQRecordedArgumentsAreClassified(t *testing.T) {
	mk := func(extra map[string]any) *scoreCell {
		s := map[string]any{"gpu_memory_utilization": 0.92, "max_model_len": 8192, "enable_prefix_caching": false,
			"trust_remote_code": true, "uvicorn_log_level": "debug", "enable_log_requests": false, "dtype": "auto",
			"reasoning_parser": "nemotron_v3", "tool_call_parser": "qwen3_coder", "enable_auto_tool_choice": true}
		for k, v := range extra {
			s[k] = v
		}
		c := &scoreCell{ID: "r5ciq-t-v-tp2-1000x1000-c1-deadbeef", Model: "nemotron-3-super-120b-a12b-fp8", Engine: "vllm", Version: "0.35.0",
			Hardware: "h200", GPUsPerNode: 8, TP: 2, DP: 1, PP: 1, GPUs: 2, ISL: 1000, OSL: 1000, Concurrency: 1, NumPrompts: 25, Lengths: "constant",
			Settings: s, Measured: scoreMeasured{Source: score.SourceConfigIQ}}
		rules, err := loadDerived(e2eDir + "derived_settings.yaml")
		if err != nil {
			t.Fatal(err)
		}
		rules.apply(c)
		return c
	}
	translate := func(c *scoreCell) *translation {
		work := t.TempDir()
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
	tr := translate(mk(nil))
	if b := tr.Diff.Blocking(); len(b) != 0 {
		t.Errorf("the recorded arguments block the cell: %v", b)
	}
	want := map[string]string{"engine.uvicorn_log_level": score.ClassIrrelevant, "engine.enable_log_requests": score.ClassIdentical,
		"engine.gpu_memory_utilization": score.ClassExpressed, "engine.trust_remote_code": score.ClassIrrelevant,
		"engine.reasoning_parser": score.ClassExpressed, "engine.kv_cache_dtype": ""}
	for k, class := range want {
		e, ok := entryOf(tr.Diff, k)
		switch {
		case class == "" && ok:
			t.Errorf("%s is in the diff though the run did not state it", k)
		case class != "" && (!ok || e.Class != class):
			t.Errorf("%s: %+v, want class %s", k, e, class)
		}
	}
	// the classification is of the value the run states: a different log setting is not the pin's default.
	if e, _ := entryOf(translate(mk(map[string]any{"enable_log_requests": true})).Diff, "engine.enable_log_requests"); !e.Blocks() {
		t.Errorf("--enable-log-requests classified %s, want it to block (the rule names the default only)", e.Class)
	}
	// a removed argument is no field of the engine: the cell is not like-for-like, naming it.
	if b := translate(mk(map[string]any{"disable_log_requests": true})).Diff.Blocking(); len(b) != 1 || b[0] != "engine.disable_log_requests" {
		t.Errorf("--disable-log-requests: blocking %v, want exactly engine.disable_log_requests", b)
	}
}

// GIVEN the same completed requests WHEN a ConfigIQ cell and an InferenceX cell compute their metrics
// THEN ConfigIQ's tpot is GuideLLM's (the request over all its output tokens) and the other's is vLLM's
// ((e2e - ttft) / (tokens - 1), the row's tpot): the cell's source selects the client's definitions.
func TestScore_ConfigIQMetricsAreGuideLLMs(t *testing.T) {
	ttft, e2e, tpot := int64(100_000), int64(1_100_000), 100_000.0
	res := &result.Result{RequestRows: []result.RequestRow{{ID: "request_0", Fate: result.FateCompleted, ArrivalUs: 0,
		TTFTUs: &ttft, E2EUs: &e2e, TPOTUs: &tpot, PromptTokens: 10, OutputTokens: 11}}}
	scored := map[int]scoredReq{0: {Phase: "main", Index: 0, Input: 10, Output: 11}}
	of := func(source string) float64 {
		c := &scoreCell{GPUs: 1, Measured: scoreMeasured{Source: source}}
		sm, problems := c.metricsOf(res, scored, map[string][]int64{"request_0": {100_000, 100_000}})
		if len(problems) != 0 || sm == nil || sm.Values[score.MedianTPOTms] == nil {
			t.Fatalf("%s: %v %v", source, problems, sm)
		}
		return *sm.Values[score.MedianTPOTms]
	}
	if g, v := of(score.SourceConfigIQ), of("inferencex"); g != 100 || v != 100 {
		// both are 100 here by construction (1000 ms over 10 gaps, 1100 ms over 11 tokens): make them differ
		t.Logf("configiq %v inferencex %v", g, v)
	}
	e2e2 := int64(2_000_000) // 1.9 s of decode over 10 gaps: vLLM 190 ms; GuideLLM 2 s over 11 tokens
	res.RequestRows[0].E2EUs, tpot = &e2e2, 190_000.0
	res.RequestRows[0].TPOTUs = &tpot
	if g, v := of(score.SourceConfigIQ), of("inferencex"); g < 181.8 || g > 181.9 || v != 190 {
		t.Errorf("configiq tpot %v ms (want 2000/11 = 181.8), inferencex %v ms (want 190)", g, v)
	}
}
