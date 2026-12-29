package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/sim/score"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/fields"
)

// kimiDPACell is the SGLang weekly Kimi-K2.5 TP8+DP8 static-batch cell as the cells file states it:
// --tp 8 --attn-dp-size=8 on one 8-GPU node.
func kimiDPACell() *scoreCell {
	return &scoreCell{ID: "r4-sgl-weekly-kimi-k2.5-tp8-dp8-bs1-8192x512", Model: "kimi-k2.5", Engine: "sglang", Version: "1.0.0",
		Hardware: "h200", GPUsPerNode: 8, TP: 8, DP: 8, PP: 1, EnableDPAttention: true, Pattern: protoStaticBatch, BatchSize: 1,
		ISL: 8192, OSL: 512, Settings: map[string]any{"variant": "TP8+DP8"},
		ServerArgs: &cellServerArgs{Source: "test", Argv: []string{"--model-path", "moonshotai/Kimi-K2.5", "--trust-remote-code",
			"--model-loader-extra-config", `{"enable_multithread_load": true, "num_threads": 64}`, "--attn-dp-size=8", "--tp", "8",
			"--enable-multimodal", "--device", "cuda"}},
		Measured: scoreMeasured{Source: score.SourceSGLangWeekly}}
}

func translateSGLang(t *testing.T, c *scoreCell) *translation {
	t.Helper()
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

// GIVEN SGLang launch flags in each spelling the runs use WHEN they are read THEN each lands on
// its field: --tp (argparse abbreviation) on tp_size, --ep (alias) on ep_size, --k=v and --k v
// alike, a bare flag true, and a JSON-valued flag one string field (not a mapping).
func TestSGLangArgv_SpellingsLandOnTheirFields(t *testing.T) {
	fs, err := sglangArgvFacts([]string{"--tp", "8", "--ep=8", "--mem-fraction-static=0.85", "--disable-radix-cache",
		"--model-loader-extra-config", `{"num_threads": 50}`, "--speculative-algorithm=EAGLE"}, "src")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, f := range fs {
		got[f.Key] = f.Value
	}
	want := map[string]any{"tp_size": 8, "ep_size": 8, "mem_fraction_static": 0.85, "disable_radix_cache": true,
		"model_loader_extra_config": `{"num_threads": 50}`, "speculative_algorithm": "EAGLE"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %#v, want %#v", k, got[k], v)
		}
	}
	if len(got) != len(want) {
		t.Errorf("facts %v, want exactly %v", got, want)
	}
	// Law: the two spellings of a valued flag are one fact.
	a, _ := sglangArgvFacts([]string{"--tp=8"}, "s")
	b, _ := sglangArgvFacts([]string{"--tp", "8"}, "s")
	if len(a) != 1 || len(b) != 1 || a[0].Key != b[0].Key || a[0].Value != b[0].Value {
		t.Errorf("--tp=8 %v and --tp 8 %v differ", a, b)
	}
}

// GIVEN SGLang's attention data parallelism (--tp 8 --attn-dp-size=8 on 8 GPUs) WHEN the cell is
// translated THEN the pool states the group's tensor width (tp 1) and 8 groups, so it needs 8 GPUs,
// not 64; the run's tp_size and attn_dp_size are identical to what the port derives; the case label
// is irrelevant, and no fact of the launch blocks the cell.
func TestScore_SGLangDPAttentionIsTheGroupsWithinTP(t *testing.T) {
	c := kimiDPACell()
	if p := c.poolParallel(); p["tp"] != 1 || p["dp"] != 8 {
		t.Fatalf("pool parallel %v, want tp 1 dp 8", p)
	}
	// Metamorphic: without attention DP the same widths are the pool's own.
	plain := kimiDPACell()
	plain.EnableDPAttention = false
	if p := plain.poolParallel(); p["tp"] != 8 {
		t.Fatalf("without DP attention the pool tp is %v, want 8", p["tp"])
	}
	c.resolvedFacts = []resolvedFact{{Key: "engine.device", Value: "cuda", Class: score.ClassIdentical, Reason: "r", Citations: []string{"x"}},
		{Key: "engine.enable_multimodal", Value: true, Class: score.ClassIdentical, Reason: "r", Citations: []string{"x"}}}
	tr := translateSGLang(t, c)
	for _, k := range []string{"engine.tp_size"} {
		if e, ok := entryOf(tr.Diff, k); !ok || e.Class != score.ClassIdentical {
			t.Errorf("%s: %+v (found %v), want identical", k, e, ok)
		}
	}
	if e, ok := entryOf(tr.Diff, "engine.attn_dp_size"); !ok || e.Class != score.ClassIdentical {
		t.Errorf("attn_dp_size: %+v (found %v), want identical", e, ok)
	}
	if e, ok := entryOf(tr.Diff, "client.variant"); !ok || e.Class != score.ClassIrrelevant {
		t.Errorf("client.variant: %+v, want irrelevant", e)
	}
	for _, e := range tr.Diff.Entries {
		if e.Blocks() && !strings.HasPrefix(e.Key, "note[") {
			t.Errorf("blocking entry %+v", e)
		}
	}
}

// GIVEN a resolved-facts rule WHEN the run states exactly its value THEN the blocking entry is
// reclassified; a run that states another value stays blocking (the rule classifies a value, not a
// key).
func TestScore_ResolvedFactsClassifyOnlyTheirValue(t *testing.T) {
	rule := resolvedFact{Key: "engine.device", Value: "cuda", Class: score.ClassIdentical, Reason: "resolved", Citations: []string{"a.py:1"}}
	for _, tc := range []struct {
		run  string
		want string
	}{{"cuda", score.ClassIdentical}, {"cpu", score.ClassUnexpressible}} {
		c := &scoreCell{resolvedFacts: []resolvedFact{rule}}
		d := score.Diff{Entries: []score.Entry{{Key: "engine.device", Run: tc.run, Class: score.ClassUnexpressible}}}
		c.classifyResolved(&d)
		if d.Entries[0].Class != tc.want {
			t.Errorf("run %s: class %s, want %s", tc.run, d.Entries[0].Class, tc.want)
		}
	}
}

// GIVEN a speculative cell's rows WHEN its acceptance is read THEN it is the median of the rows'
// positive acc_length; a non-speculative row's -1 and floor-only rows do not enter it; a cell with
// none states none (0), and the driver then falls back to the registry profile, unexpressible.
func TestScore_AcceptanceIsTheRowsMedianAccLength(t *testing.T) {
	f := func(x float64) *float64 { return &x }
	rows := []score.Row{{Metrics: score.Values{"acc_length": f(3.5)}}, {Metrics: score.Values{"acc_length": f(3.9)}},
		{Metrics: score.Values{"acc_length": f(-1)}}, {Metrics: score.Values{"acc_length": f(3.7)}},
		{Metrics: score.Values{"acc_length": f(1.0)}, FloorOnly: true}}
	if got := acceptanceOf(rows); got != 3.7 {
		t.Errorf("acceptance %v, want 3.7", got)
	}
	if got := acceptanceOf(rows[2:3]); got != 0 {
		t.Errorf("acceptance of a non-speculative row %v, want 0", got)
	}
	c := kimiDPACell()
	c.ServerArgs.Argv = append(c.ServerArgs.Argv, "--speculative-algorithm=EAGLE")
	if !c.mtp() {
		t.Fatal("a launch with --speculative-algorithm is speculative")
	}
	dir := t.TempDir()
	tr := &translation{}
	c.acceptLength = 3.7
	args, _, err := c.writeDocs(dir, "s.yaml", tr, coreStandard, "")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--speculative-acceptance-length 3.7 --speculative-acceptance-realisation natural") ||
		strings.Contains(joined, "--speculative-category") {
		t.Errorf("args %q: want the run's acceptance, not the registry profile", joined)
	}
	c.acceptLength = 0
	args, _, _ = c.writeDocs(dir, "s.yaml", &translation{}, coreStandard, "")
	if !strings.Contains(strings.Join(args, " "), "--speculative-category coding") {
		t.Errorf("without a logged acceptance the registry profile is stated: %q", strings.Join(args, " "))
	}
}

// GIVEN the committed derived-settings rules and the round-4 held-out GLM-5.2 cells (dev from round 5), which
// launch with --enable-metrics WHEN their launch is translated THEN no entry blocks the cell, and
// engine.enable_metrics is classified irrelevant by the rule; the same launch with the flag removed has no such entry
// (the rule classifies a run's statement, it does not add one), and a run stating another value stays blocking.
func TestScore_GLM52EnableMetricsIsResolvedByTheCommittedRule(t *testing.T) {
	const e2e = "../substrate/registry/experiments/invariance/e2e/"
	cells, err := loadScoreCells(e2e+"cells_r5_r4ho_dev.yaml", e2e+"derived_settings.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var glm []*scoreCell
	for _, c := range cells {
		if strings.HasPrefix(c.ID, "r4-sgl-nightly-glm-5.2-") {
			glm = append(glm, c)
		}
	}
	if len(glm) != 9 {
		t.Fatalf("%d GLM-5.2 cells, want 9", len(glm))
	}
	entry := func(tr *translation) *score.Entry {
		for i := range tr.Diff.Entries {
			if tr.Diff.Entries[i].Key == "engine.enable_metrics" {
				return &tr.Diff.Entries[i]
			}
		}
		return nil
	}
	for _, c := range glm {
		e := entry(translateSGLang(t, c))
		if e == nil || e.Class != score.ClassIrrelevant {
			t.Fatalf("%s: engine.enable_metrics entry %+v, want irrelevant", c.ID, e)
		}
	}
	c := glm[0]
	var argv []string
	for _, a := range c.ServerArgs.Argv {
		if a != "--enable-metrics" {
			argv = append(argv, a)
		}
	}
	c.ServerArgs = &cellServerArgs{Argv: argv, Env: c.ServerArgs.Env, Source: c.ServerArgs.Source}
	if e := entry(translateSGLang(t, c)); e != nil {
		t.Errorf("flag removed: entry %+v, want none", e)
	}
	c.ServerArgs.Argv = append(c.ServerArgs.Argv, "--enable-metrics=false")
	if e := entry(translateSGLang(t, c)); e == nil || !e.Blocks() {
		t.Errorf("another value: entry %+v, want blocking", e)
	}
}

// GIVEN a server started with DeepGEMM off
// WHEN its launch is read
// THEN on Blackwell its FP8 linears are stated on FlashInfer's products unless the launch names others, and on Hopper nothing is.
func TestScore_SGLangWithoutDeepGEMMNamesItsLinears(t *testing.T) {
	for _, tc := range []struct{ hw, flag, env, want string }{
		{"b200", "", "0", "flashinfer_trtllm"}, {"gb300", "--fp8-gemm-runner-backend=auto", "0", "flashinfer_trtllm"},
		{"b200", "--fp8-gemm-runner-backend=cutlass", "0", "cutlass"}, {"b200", "", "1", ""}, {"h200", "", "0", ""},
	} {
		c := &scoreCell{Hardware: tc.hw, ServerArgs: &cellServerArgs{Argv: []string{"--tp=8"}, Env: map[string]any{"SGLANG_ENABLE_JIT_DEEPGEMM": tc.env}}}
		if tc.flag != "" {
			c.ServerArgs.Argv = append(c.ServerArgs.Argv, tc.flag)
		}
		fs, err := c.sglangServerFacts()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range fs {
			if f.Key == "fp8_gemm_runner_backend" {
				got = append(got, fmt.Sprint(f.Value))
			}
		}
		if strings.Join(got, " ") != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
}

// TestALoneCellOfATightModelIsScored: a cells file may hold one cell whose model does not fit under
// the engine's defaults (its share of memory, or a context of the model's full length); its own launch
// arguments make room, so it runs. A setting the engine does not know must not hide that.
func TestALoneCellOfATightModelIsScored(t *testing.T) {
	for _, c := range []*scoreCell{
		{ID: "tight", Model: "deepseek-r1-0528", Engine: "sglang", Hardware: "b200", GPUs: 4, TP: 4, DP: 1, PP: 1, GPUsPerNode: 8,
			ISL: 8192, OSL: 1024, Concurrency: 32, NumPrompts: 64, Settings: map[string]any{"variant": "TP4DP1"}},
		{ID: "backends", Model: "mistral-large-3-675b-instruct-2512-nvfp4", Engine: "sglang", Hardware: "b200", GPUs: 8, TP: 8, DP: 1, PP: 1, GPUsPerNode: 8,
			ISL: 8192, OSL: 512, BatchSize: 1, ServerArgs: &cellServerArgs{Argv: []string{"--moe-runner-backend=flashinfer_trtllm", "--chat-template=mistral"}}},
		{ID: "long", Model: "deepseek-v4-pro", Engine: "vllm", Hardware: "h200", GPUs: 8, TP: 1, DP: 8, PP: 1, GPUsPerNode: 8, EnableExpertParallel: true,
			ISL: 8192, OSL: 1024, Concurrency: 32, NumPrompts: 64, Settings: map[string]any{"max_model_len": 9472, "enable_flashinfer_autotune": false}},
	} {
		t.Run(c.ID, func(t *testing.T) {
			saved := fieldLists
			fieldLists = map[string]fields.FieldList{}
			defer func() { fieldLists = saved }()
			list, err := cellFieldList(c, t.TempDir())
			if err != nil {
				t.Fatalf("no field list for a lone tight cell: %v", err)
			}
			if len(list.Fields) == 0 {
				t.Error("the field list is empty")
			}
		})
	}
}
