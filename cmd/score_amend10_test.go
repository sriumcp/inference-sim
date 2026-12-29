package cmd

import (
	"strconv"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/sim/score"
)

const e2eDir = "../substrate/registry/experiments/invariance/e2e/"

func loadCell(t *testing.T, file, id string, deriv bool) *scoreCell {
	t.Helper()
	d := ""
	if deriv {
		d = e2eDir + "derived_settings.yaml"
	}
	cs, err := loadScoreCells(e2eDir+file, d)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cs {
		if c.ID == id {
			return c
		}
	}
	t.Fatalf("no cell %s in %s", id, file)
	return nil
}

func statsAt(run, wait int) string {
	return "INFO 01-01 00:00:02 [loggers.py:1] Engine 000: Avg prompt throughput: 1.0 tokens/s, " +
		"Running: " + strconv.Itoa(run) + " reqs, Waiting: " + strconv.Itoa(wait) + " reqs, GPU KV cache usage: 1.0%, Prefix cache hit rate: 0.0%\n"
}

// GIVEN a measured run whose own server log shows a rejected request, no startup, or an engine
// starved of work WHEN the cell is translated THEN run.valid is invalid, the cell is not scoreable
// and its reason names amendment 10; a valid log gives an identical run.valid and a scoreable cell.
// The summary lists the excluded cell with the evidence.
func TestScore_A10_InvalidRunsAreExcludedWithEvidence(t *testing.T) {
	c := a1Cell(map[string]any{"VLLM_MXFP4_USE_MARLIN": "1"}) // concurrency 8
	good := a1Log + statsAt(8, 0)
	for _, tc := range []struct {
		name, log, rule string
		raw             bool
	}{
		{"valid", good, "", false},
		{"rejected", good + "INFO:     1.2.3.4:5 - \"POST /v1/completions HTTP/1.1\" 400 Bad Request\n", "rejected", false},
		{"no start", good, "no_start", true},
		{"starved", a1Log + statsAt(2, 0), "starved", false},
	} {
		var tr *translation
		if tc.raw {
			tr = translateWithRawLog(t, c, tc.log)
		} else {
			tr = translateWithLog(t, c, tc.log)
		}
		e, ok := entryOf(tr.Diff, "run.valid")
		if !ok {
			t.Fatalf("%s: no run.valid entry", tc.name)
		}
		if tc.rule == "" {
			if e.Class != score.ClassIdentical || !tr.Diff.Scoreable() {
				t.Errorf("%s: %+v scoreable %v", tc.name, e, tr.Diff.Scoreable())
			}
			continue
		}
		if e.Class != score.ClassInvalid || tr.Diff.Scoreable() || !strings.Contains(tr.Diff.Reason(), "amendment 10") ||
			!strings.Contains(e.Reason, tc.rule) {
			t.Errorf("%s: %+v scoreable %v reason %q", tc.name, e, tr.Diff.Scoreable(), tr.Diff.Reason())
		}
		sum := score.Summarize(map[string]*score.Diff{c.ID: &tr.Diff}, []string{c.ID})
		if len(sum.Invalid) != 1 || sum.Invalid[0].Cell != c.ID || !strings.Contains(sum.Invalid[0].Evidence[0], tc.rule) {
			t.Errorf("%s: summary invalid list %+v", tc.name, sum.Invalid)
		}
	}
}

// GIVEN a cell run on a vLLM release before v0.35.0 WHEN translated THEN renderer_num_workers is
// that release's default 1, expressed through replay's flag, with the micro-batching difference
// recorded without blocking; a cell on the pin's own line states nothing and records no difference.
func TestScore_A10_RendererWorkersFollowTheRunVersion(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    bool
	}{{"0.20.2", true}, {"0.21.0", true}, {"0.25.1", true}, {"0.35.0-dev+g2ef14f90f01f", false}, {"0.35.0", false}, {"0.36.0rc0", false}} {
		c := a1Cell(nil)
		c.Version = tc.version
		tr := translateWithLog(t, c, a1Log)
		e, has := entryOf(tr.Diff, "engine.renderer_num_workers")
		flag := strings.Join(tr.Flags, " ")
		mb, hasMB := entryOf(tr.Diff, "frontend.tokenizer_microbatching")
		if has != tc.want || hasMB != tc.want || strings.Contains(flag, "--renderer-num-workers 1") != tc.want {
			t.Errorf("%s: entry %v flags %q microbatch %v, want %v", tc.version, has, flag, hasMB, tc.want)
		}
		if tc.want && (e.Class != score.ClassExpressed || mb.Blocks() || !tr.Diff.Scoreable()) {
			t.Errorf("%s: %+v / %+v scoreable %v", tc.version, e, mb, tr.Diff.Scoreable())
		}
	}
}

// GIVEN a log naming the block-FP8 linear kernel WHEN compared with the port's selection (its own
// rule, from the cell's two env switches) THEN the default-on cell matches FlashInfer's kernel, a
// run with DeepGEMM off matches CUTLASS's, and a log naming the other kernel is a mismatch that
// blocks. A derived note superseded by backend.fp8_linear blocks without it.
func TestScore_A10_Fp8LinearKernelIsComparedWithThePort(t *testing.T) {
	line := func(k string) string { return "INFO 01-01 [__init__.py:600] Selected " + k + " for Fp8LinearMethod\n" }
	const fi, cut = "FlashInferFp8DeepGEMMDynamicBlockScaledKernel", "CutlassFp8BlockScaledMMKernel"
	for _, tc := range []struct {
		env    map[string]any
		kernel string
		class  string
	}{
		{map[string]any{"VLLM_MXFP4_USE_MARLIN": "1"}, fi, score.ClassIdentical},
		{map[string]any{"VLLM_MXFP4_USE_MARLIN": "1"}, cut, score.ClassMismatch},
		{map[string]any{"VLLM_MXFP4_USE_MARLIN": "1", "VLLM_USE_DEEP_GEMM": "0"}, cut, score.ClassIdentical},
		{map[string]any{"VLLM_MXFP4_USE_MARLIN": "1", "VLLM_USE_DEEP_GEMM": "0"}, fi, score.ClassMismatch},
	} {
		tr := translateWithLog(t, a1Cell(tc.env), a1Log+line(tc.kernel))
		e, ok := entryOf(tr.Diff, "backend.fp8_linear")
		if !ok || e.Class != score.ClassIdentical && e.Class != score.ClassMismatch || e.Class != tc.class {
			t.Errorf("env %v kernel %s: %+v (found %v), want %s", tc.env, tc.kernel, e, ok, tc.class)
		}
	}
	c := a1Cell(map[string]any{"VLLM_MXFP4_USE_MARLIN": "1"})
	c.derivedNotes = []derivedNote{{Note: "FlashInfer FP8 linears", Class: score.ClassUnexpressible, Reason: "r", Translated: []string{"backend.fp8_linear"}}}
	with := translateWithLog(t, c, a1Log+line(fi))
	if !with.Diff.Scoreable() {
		t.Errorf("a run whose log names the kernel the port selects must be scoreable: %v", with.Diff.Blocking())
	}
	without := translateWithLog(t, c, a1Log)
	if without.Diff.Scoreable() {
		t.Errorf("without the log's kernel the derived note must still block")
	}
}

// GIVEN a MiniMax-M2.5 cell whose run states the QK-norm fusion pass and SAFETENSORS_FAST_GPU WHEN
// derived_settings.yaml's resolved facts apply THEN neither blocks (identical to the pin's own
// fusion; irrelevant to steps) and the entries cite their sources; GIVEN the same cell with the
// resolved facts removed THEN the cell is refused naming both. Removing a classification
// re-refuses the cell.
func TestScore_A10_ResolvedVLLMFactsClassifyAndRefuseWithout(t *testing.T) {
	const id = "ix-minimax-m2.5-v0.21.0-tp4-8192x1024-c4"
	pass, env := "engine.compilation_config.pass_config.fuse_minimax_qk_norm", "env.SAFETENSORS_FAST_GPU"
	c := loadCell(t, "cells_dev.yaml", id, true)
	tr := translateWithLog(t, c, "")
	for key, class := range map[string]string{pass: score.ClassIdentical, env: score.ClassIrrelevant} {
		e, ok := entryOf(tr.Diff, key)
		if !ok || e.Class != class || !strings.Contains(e.Reason, "vllm-project/vllm@") {
			t.Errorf("%s: %+v (found %v), want %s with a cited source", key, e, ok, class)
		}
	}
	d, err := loadDerived(e2eDir + "derived_settings.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d.ResolvedFacts = nil
	c2 := loadCell(t, "cells_dev.yaml", id, false)
	d.apply(c2)
	blocked := translateWithLog(t, c2, "").Diff.Blocking()
	if !strings.Contains(strings.Join(blocked, " "), "fuse_minimax_qk_norm") || !strings.Contains(strings.Join(blocked, " "), "SAFETENSORS_FAST_GPU") {
		t.Errorf("without the resolved facts the cell must be refused for both, got %v", blocked)
	}
}

// GIVEN the amendment-3 hardware cells file WHEN loaded THEN it parses under strict decoding (family
// and stratum are declared split fields), and its sources map to their measurement protocols.
func TestScore_A10_HardwareCellsParseAndSourcesMapToProtocols(t *testing.T) {
	cs, err := loadScoreCells(e2eDir+"cells_r4_hw_dev.yaml", "")
	if err != nil || len(cs) == 0 {
		t.Fatalf("hw cells: %d cells, %v", len(cs), err)
	}
	for _, c := range cs {
		base := score.BaseSource(c.Measured.Source)
		if base == c.Measured.Source || (base != "vllm-ci-perf" && base != "sglang-nightly" && base != "sglang-weekly") {
			t.Errorf("%s: source %q maps to %q", c.ID, c.Measured.Source, base)
		}
		if _, err := score.MetricsOf(c.Measured.Source); err != nil {
			t.Errorf("%s: %v", c.ID, err)
		}
		if (base == "vllm-ci-perf") != (c.protocol() == protoRepetitions) {
			t.Errorf("%s: protocol %s for source %s", c.ID, c.protocol(), c.Measured.Source)
		}
	}
}

// GIVEN a run that states TRITON_PTXAS_PATH WHEN translated THEN the cell stays unscorable with the
// recorded reason (the ptxas version can change SASS and the run's is in no log); the knob is not
// silently called irrelevant.
func TestScore_A10_TritonPtxasPathStaysUnscorableWithItsReason(t *testing.T) {
	tr := translateWithLog(t, a1Cell(map[string]any{"VLLM_MXFP4_USE_MARLIN": "1", "TRITON_PTXAS_PATH": "/usr/local/cuda/bin/ptxas"}), a1Log)
	e, ok := entryOf(tr.Diff, "env.TRITON_PTXAS_PATH")
	if !ok || !e.Blocks() || tr.Diff.Scoreable() || !strings.Contains(e.Reason, "12.8.93") || !strings.Contains(e.Reason, "SASS") {
		t.Fatalf("TRITON_PTXAS_PATH: %+v (found %v), scoreable %v", e, ok, tr.Diff.Scoreable())
	}
}

// GIVEN a gpt-oss cell WHEN its release built triton_kernels v3.6.0 and runs it (Hopper, no Marlin), or tunes FlashInfer's experts otherwise than the pin (Blackwell), THEN the scenario names
// that build, and otherwise it states none.
func TestScore_TritonKernelsFollowTheRunRelease(t *testing.T) {
	for _, tc := range []struct {
		version, hardware, marlin string
		want                      string
	}{
		{"0.16.0", "h200", "", "gpt-oss-v0.16"}, {"0.15.1", "h100", "1", "gpt-oss-v0.16"}, {"0.15.1", "b200", "", "gpt-oss-v0.16"}, {"0.20.2", "b200", "", "flashinfer-tunes-powers"}, {"0.17.0", "h200", "", ""}, {"0.18.0", "h200", "", "triton-kernels-v3.6.0"}, {"0.21.0", "h100", "", "triton-kernels-v3.6.0-rebuild"}, {"0.22.0", "h200", "", ""},
		{"0.20.2", "h200", "1", ""}, {"0.21.0", "b200", "", "flashinfer-0.6.8"}, {"0.21.0", "b300", "", "flashinfer-0.6.8"}, {"0.22.0", "b200", "", "flashinfer-tunes-to-capture"},
	} {
		c := a1Cell(nil)
		c.Model, c.Version, c.Hardware, c.Env = "gpt-oss-120b", tc.version, tc.hardware, map[string]any{}
		if tc.marlin != "" {
			c.Env["VLLM_MXFP4_USE_MARLIN"] = tc.marlin
		}
		tr := &translation{Engine: map[string]any{}}
		c.releaseEntries(tr)
		if got, _ := tr.Engine["vllm_build"].(string); got != tc.want {
			t.Errorf("%+v: build %q", tc, got)
		}
	}
}

// GIVEN a gpt-oss cell that names no expert kernel WHEN its release holds no triton_kernels (up to v0.11) and it runs on Hopper THEN its
// experts run Marlin's; on a later release, or on Blackwell, or where the cell states one, the choice is left as it is.
func TestScore_GptOssRunsMarlinWhereItsReleaseHoldsNoTritonKernels(t *testing.T) {
	for _, tc := range []struct{ version, hardware, stated, want string }{
		{"0.10.2", "h100", "", "marlin"}, {"0.11.0", "h200", "", "marlin"}, {"0.11.2", "h100", "", "marlin"},
		{"0.12.0", "h200", "", ""}, {"0.18.0", "h100", "", ""}, {"0.11.2", "b200", "", ""}, {"0.11.2", "h200", "triton", "triton"},
	} {
		c, tr := a1Cell(nil), &translation{Engine: map[string]any{}}
		c.Model, c.Version, c.Hardware, c.Env = "gpt-oss-120b", tc.version, tc.hardware, map[string]any{}
		if tc.stated != "" {
			tr.Engine["moe_backend"] = tc.stated
		}
		c.releaseEntries(tr)
		if got, _ := tr.Engine["moe_backend"].(string); got != tc.want {
			t.Errorf("v%s on %s: experts %q, want %q", tc.version, tc.hardware, got, tc.want)
		}
	}
}

// GIVEN a MiniMax-M2 cell WHEN its vLLM release is up to v0.22 or up to v0.25 THEN the scenario names the build with that
// release's layer, and for a later release it states no build.
func TestScore_MiniMaxLayerFollowsTheRunRelease(t *testing.T) {
	for _, tc := range []struct{ model, version, want string }{
		{"minimax-m2.5", "0.16.0", "minimax-m2-v0.16"}, {"minimax-m2.5", "0.19.0", "minimax-m2-v0.20"}, {"minimax-m2.5", "0.21.0", "minimax-m2-v0.21"}, {"minimax-m2.5", "0.22.1", "minimax-m2-v0.22"},
		{"minimax-m2.5", "0.23.0", "minimax-m2-v0.23"}, {"minimax-m2.5", "0.25.0", "minimax-m2-v0.25"},
		{"minimax-m2.5", "0.26.0", ""}, {"minimax-m2.5", "0.35.0", ""},
	} {
		c := a1Cell(nil)
		c.Model, c.Version = tc.model, tc.version
		tr := &translation{Engine: map[string]any{}}
		c.releaseEntries(tr)
		if got, _ := tr.Engine["vllm_build"].(string); got != tc.want {
			t.Errorf("%s %s: build %q; want %q", tc.model, tc.version, got, tc.want)
		}
	}
}

// GIVEN a MiniMax-M3 cell WHEN its release is v0.24 or the nightly before the pin's THEN the scenario names that build, and on H100 and
// H200 sizes the KV cache from the engine's profile, as the release does, unless the run says otherwise. A build the cell states stays.
func TestScore_MiniMaxM3FollowsTheRunRelease(t *testing.T) {
	for _, tc := range []struct {
		version, hardware, build string
		stated, extensible       any
	}{
		{"nightly-93d8f83", "h100", "minimax-m3-v0.24", nil, false}, {"0.24.0", "h200", "minimax-m3-v0.24", nil, false},
		{"0.24.0", "h200", "minimax-m3-v0.24", true, true}, {"0.24.0", "b200", "minimax-m3-v0.24", nil, nil}, {"0.35.0", "h200", "", nil, nil},
	} {
		c := a1Cell(nil)
		c.Model, c.Version, c.Hardware = "minimax-m3-mxfp8", tc.version, tc.hardware
		tr := &translation{Engine: map[string]any{}}
		if tc.stated != nil {
			tr.Engine["enable_extensible_kv_cache"] = tc.stated
		}
		c.releaseEntries(tr)
		if build, _ := tr.Engine["vllm_build"].(string); build != tc.build || tr.Engine["enable_extensible_kv_cache"] != tc.extensible {
			t.Errorf("%s on %s: %v, want build %q, extensible KV cache %v", tc.version, tc.hardware, tr.Engine, tc.build, tc.extensible)
		}
	}
	c, tr := a1Cell(nil), &translation{Engine: map[string]any{"vllm_build": "minimax-m3-0611"}}
	c.Model, c.Version, c.Hardware = "minimax-m3-mxfp8", "0.24.0", "b200"
	if c.releaseEntries(tr); tr.Engine["vllm_build"] != "minimax-m3-0611" {
		t.Errorf("a cell that states its build runs %v", tr.Engine["vllm_build"])
	}
}

// GIVEN a run on a SGLang release this build models WHEN its cell is translated THEN the scenario names that release, whatever the
// model; one the cell states itself is left as it is.
func TestScore_SGLangRunsNameTheirRelease(t *testing.T) {
	for _, model := range []string{"qwen3.5-397b-a17b", "glm-5", "deepseek-r1-0528", "deepseek-v4-pro", "gpt-oss-120b"} {
		for version, want := range map[string]any{"0.5.5": "v0.5.5", "0.5.7": "v0.5.7", "0.5.11": "v0.5.11", "0.5.14.post1": "v0.5.14", "0.5.23": "v0.5.23", "1.0.0": "v1.0.0"} {
			c, tr := a1Cell(nil), &translation{Engine: map[string]any{}}
			c.Engine, c.Model, c.Version = "sglang", model, version
			c.sglangBuildEntry(tr)
			if got := tr.Engine[sglangBuildKey]; got != want {
				t.Errorf("%s on %s runs release %v, want %v", model, version, got, want)
			}
		}
	}
	// One it does not model is scored as the pin, and the manifest says that it is.
	for _, version := range []string{"0.4.0", "1.0.1", "main"} {
		c, tr := a1Cell(nil), &translation{Engine: map[string]any{}}
		c.Engine, c.Model, c.Version = "sglang", "glm-5", version
		e, ok := c.sglangBuildEntry(tr)
		if tr.Engine[sglangBuildKey] != nil || !ok || e.Class != score.ClassUnverified || e.Run != version || e.Blocks() {
			t.Errorf("%s: engine %v, entry %+v; want the pin, disclosed", version, tr.Engine, e)
		}
	}
	c, tr := a1Cell(nil), &translation{Engine: map[string]any{sglangBuildKey: "v0.5.9"}}
	c.Engine, c.Model, c.Version = "sglang", "deepseek-v4-pro", "0.5.11"
	if _, ok := c.sglangBuildEntry(tr); ok || tr.Engine[sglangBuildKey] != "v0.5.9" {
		t.Errorf("a cell that states its release runs %v", tr.Engine[sglangBuildKey])
	}
}

// GIVEN a Kimi-K2.5 cell WHEN its release is v0.16.0 or before THEN the scenario names the layer whose all-reduce is apart from the
// normalization, and v0.15 runs the INT4 experts on Marlin on Blackwell, where v0.16 to v0.22 run FlashInfer's.
func TestScore_KimiLayerFollowsTheRunRelease(t *testing.T) {
	for _, tc := range []struct{ version, hardware, build, backend string }{
		{"0.15.1", "b200", "kimi-k2-v0.16", "marlin"}, {"0.16.0", "b200", "kimi-k2-v0.16", "flashinfer_trtllm"}, {"0.16.0", "h200", "kimi-k2-v0.16", "marlin"},
		{"0.17.0", "b200", "kimi-k2-v0.19", "flashinfer_trtllm"}, {"0.23.0", "b300", "cutlass-linears", "marlin"}, {"0.26.0", "b300", "linears-flashinfer-0.6.14", ""},
	} {
		c := a1Cell(nil)
		c.Model, c.Version, c.Hardware = "kimi-k2.5", tc.version, tc.hardware
		tr := &translation{Engine: map[string]any{}}
		c.releaseEntries(tr)
		build, _ := tr.Engine["vllm_build"].(string)
		if backend, _ := tr.Engine["moe_backend"].(string); build != tc.build || backend != tc.backend {
			t.Errorf("v%s on %s: build %q, experts %q; want %q, %q", tc.version, tc.hardware, build, backend, tc.build, tc.backend)
		}
	}
}

// GIVEN a vLLM cell that states no capture size WHEN its release resolves another default than the pin THEN the scenario states
// the size that release's servers log, and a stated size stays.
func TestScore_DefaultCaptureFollowsTheRunRelease(t *testing.T) {
	for _, tc := range []struct {
		version, hardware string
		settings          map[string]any
		want              any
	}{
		{"0.17.0", "b200", map[string]any{"max_num_seqs": 4}, 8}, {"0.17.0", "b200", nil, 512}, {"0.22.0", "b300", map[string]any{"max_num_seqs": 512}, 512},
		{"0.27.0", "b200", map[string]any{"max_num_seqs": 16, "speculative": map[string]any{"num_spec_tokens": 3}}, 128},
		{"0.28.0", "b200", nil, 1024}, {"0.29.0", "b200", map[string]any{"max_num_batched_tokens": 256}, 256}, {"0.35.0", "b200", nil, nil}, {"0.17.0", "h200", nil, nil},
	} {
		c := a1Cell(nil)
		c.Version, c.Hardware, c.Settings = tc.version, tc.hardware, tc.settings
		tr := &translation{Engine: map[string]any{}}
		c.releaseEntries(tr)
		if got := tr.Engine["max_cudagraph_capture_size"]; got != tc.want {
			t.Errorf("v%s on %s with %v captures up to %v, want %v", tc.version, tc.hardware, tc.settings, got, tc.want)
		}
	}
	c, tr := a1Cell(nil), &translation{Engine: map[string]any{"max_cudagraph_capture_size": 2048}}
	c.Version, c.Hardware = "0.17.0", "b200"
	if c.releaseEntries(tr); tr.Engine["max_cudagraph_capture_size"] != 2048 {
		t.Errorf("a cell that states its size captures up to %v", tr.Engine["max_cudagraph_capture_size"])
	}
}

// GIVEN a Llama 3 cell WHEN its release is v0.16.0 or before THEN the scenario names the layer whose all-reduce is apart from
// the normalization, and a later release names none.
func TestScore_LlamaLayerFollowsTheRunRelease(t *testing.T) {
	for version, want := range map[string]string{"0.10.2": "llama-v0.16", "0.16.0": "llama-v0.16", "0.17.0": ""} {
		c := a1Cell(nil)
		c.Model, c.Version, c.Hardware = "llama-3.3-70b-instruct-fp8", version, "h200"
		tr := &translation{Engine: map[string]any{}}
		c.releaseEntries(tr)
		if build, _ := tr.Engine["vllm_build"].(string); build != want {
			t.Errorf("v%s: build %q, want %q", version, build, want)
		}
	}
}

// GIVEN a vLLM run WHEN this build has not read its release for its model THEN the manifest says that the pin's layers stand in, and
// where it has, or the run is the pin's, it does not.
func TestScore_VLLMRunsSayWhenThePinStandsIn(t *testing.T) {
	for _, tc := range []struct {
		model, version string
		disclosed      bool
	}{
		{"glm-5", "0.22.0", true}, {"gpt-oss-120b", "0.36.0", true}, {"gpt-oss-120b", "nightly-0000000", true},
		{"gpt-oss-120b", "0.22.0", false}, {"glm-5", "0.35.0", false}, {"minimax-m3-mxfp8", "nightly-4080263", false},
	} {
		c, tr := a1Cell(nil), &translation{Engine: map[string]any{}}
		c.Model, c.Version = tc.model, tc.version
		disclosed := false
		for _, e := range c.releaseEntries(tr) {
			disclosed = disclosed || e.Class == score.ClassUnverified && e.Run == tc.version
		}
		if disclosed != tc.disclosed {
			t.Errorf("%s on %s: disclosed %v, want %v", tc.model, tc.version, disclosed, tc.disclosed)
		}
	}
}
