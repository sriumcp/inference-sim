package cmd

// The run manifest of a measured cell (DESIGN_R4 8.5.1) and its classification against BLIS
// (8.5.2-8.5.4): the facts of the cells file, derived_settings.yaml and, where given, the run's
// vLLM server logs; the client's facts and the knob of the workload or frame that carries each;
// and the run facts the logs show (engine starts, requests in flight).

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/inference-sim/inference-sim/sim/score"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/fields"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"
)

// serverLog is one measured record's parsed vLLM server log.
type serverLog struct {
	Record string
	Log    *score.VLLMLog
}

// serverLogs reads the server log of each of the cell's measured records from dir, named as
// diagnostic/fetch_logs.py names them (server_<record>.log). A record with no log is reported by
// the caller as unverified; an empty dir reads none.
func (c *scoreCell) serverLogs(dir string) ([]serverLog, []string, error) {
	if dir == "" || c.Engine != "vllm" {
		return nil, nil, nil
	}
	var logs []serverLog
	var missing []string
	for _, r := range c.Measured.Records {
		rec := score.Text(r)
		b, err := os.ReadFile(filepath.Join(dir, "server_"+rec+".log"))
		if os.IsNotExist(err) {
			missing = append(missing, rec)
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		l, err := score.ParseVLLMLog(string(b))
		if err != nil {
			return nil, nil, fmt.Errorf("cell %s record %s: %w", c.ID, rec, err)
		}
		logs = append(logs, serverLog{Record: rec, Log: l})
	}
	return logs, missing, nil
}

// runFacts are the engine arguments and env of the run: the cells file's settings and env,
// the settings derived_settings.yaml states, key=value notes, and each server log's
// non-default args. One fact per (key, value): a value several sources state is kept once,
// with the first source.
func (c *scoreCell) runFacts(logs []serverLog, notes []runFact) []runFact {
	var out []runFact
	seen := map[string]bool{}
	add := func(f runFact) {
		k := f.entryKey() + "\x00" + score.Text(f.Value)
		if !seen[k] {
			seen[k] = true
			out = append(out, f)
		}
	}
	flat := c.flatSettings()
	if _, ok := c.staticBatchVariant(); ok {
		delete(flat, "variant") // the case label (client.variant), not a server setting
	}
	for _, k := range scoreSortedKeys(flat) {
		src := "cells"
		if rx, ok := c.derivedKeys[strings.SplitN(k, ".", 2)[0]]; ok {
			src = "derived_settings.yaml " + rx
		}
		add(runFact{Key: k, Value: flat[k], Source: src})
	}
	for _, k := range scoreSortedKeys(c.Env) {
		add(runFact{Key: k, Env: true, Value: c.Env[k], Source: "cells"})
	}
	for _, f := range notes {
		add(f)
	}
	if f, ok := c.rendererWorkersFact(); ok {
		add(f)
	}
	// An env var the engine says it set itself is a fact of the run like one the launch set.
	for _, l := range logs {
		for _, k := range scoreSortedKeys(toAnyMapS(l.Log.AutoEnv)) {
			add(runFact{Key: k, Env: true, Value: l.Log.AutoEnv[k], Source: "server.log " + l.Record + " [" + l.Log.AutoEnvAt[k] + "]"})
		}
	}
	// A server log's non-default args are the run's stated flags. A mapping among them is printed as
	// the whole resolved object, defaults included, so only the keys of it the launch command states
	// are facts (and are compared with it); the rest are the run version's defaults, which the port
	// resolves at the pin (DESIGN_R4 8.5).
	stated := map[string]bool{}
	for _, f := range out {
		stated[f.entryKey()] = true
	}
	for _, l := range logs {
		src := "server.log " + l.Record + " [" + l.Log.NonDefaultAt + "]"
		for _, k := range scoreSortedKeys(l.Log.NonDefault) {
			v := l.Log.NonDefault[k]
			m, isMap := v.(map[string]any)
			if !isMap {
				add(runFact{Key: k, Value: v, Source: src})
				continue
			}
			nested := score.Flatten(map[string]any{k: m})
			for _, nk := range scoreSortedKeys(nested) {
				if stated["engine."+nk] {
					add(runFact{Key: nk, Value: nested[nk], Source: src})
				}
			}
		}
	}
	return out
}

// rendererWorkersUntil is the first vLLM release whose renderer_num_workers default is 4
// (93bb688f48, #69041, first in v0.35.0); every release before it defaults to 1 (vllm/config/model.py:
// `renderer_num_workers: int = 1` at v0.20.2:304, v0.21.0:309, v0.22.0:332, v0.25.1:333).
const rendererWorkersUntil = 35

// rendererWorkersFact states the run version's renderer_num_workers default (PREREG3 amendment 10,
// rule 2) for a vLLM cell run on a release before v0.35.0. A cell on a development build near the
// pin (0.35.0-dev) has the pin's 4, which the engine resolves unstated. InferenceX's custom
// minimax-m3 image (0.1.dev17492, between v0.22.1 and v0.25.0) lies between releases that both
// default to 1, and the default changed only at 93bb688f48 in v0.35.0.
func (c *scoreCell) rendererWorkersFact() (runFact, bool) {
	if c.Engine != "vllm" {
		return runFact{}, false
	}
	v := score.Text(c.Version)
	var maj, min int
	if n, _ := fmt.Sscanf(v, "%d.%d.", &maj, &min); n == 2 {
		if maj > 0 || min >= rendererWorkersUntil {
			return runFact{}, false
		}
	} else if c.Measured.Source != "inferencex" {
		return runFact{}, false
	}
	return runFact{Key: "renderer_num_workers", Value: 1,
		Source: "vLLM " + v + " default (vllm/config/model.py renderer_num_workers: int = 1 before 93bb688f48, v0.35.0)"}, true
}

// miniMaxM2BuildEntry states the MiniMax-M2 layer of a run's own release, where the pin's kernels differ: the fp32 gate
// up to v0.25.0, and the q/k norm up to v0.22.1 (engineconfig.BuildMiniMaxM2v022, BuildMiniMaxM2v025).
func (c *scoreCell) miniMaxM2BuildEntry(t *translation) (score.Entry, bool) {
	const key = "vllm_build"
	v := score.Text(c.Version)
	var maj, min int
	if n, _ := fmt.Sscanf(v, "%d.%d.", &maj, &min); c.Engine != "vllm" || !strings.HasPrefix(c.Model, "minimax-m2") || n != 2 || maj > 0 || min > 25 {
		return score.Entry{}, false
	}
	build := "minimax-m2-v0.25"
	_, qk := t.Engine[key]
	switch {
	case min <= 16:
		build = "minimax-m2-v0.16"
	case min <= 22 && qk:
		return score.Entry{}, false // the cell states the q/k norm its launch turned on
	case min <= 20:
		build = "minimax-m2-v0.20"
	case min <= 22:
		build = "minimax-m2-v0.22"
	}
	t.Engine[key] = build
	return score.Entry{Key: "engine.minimax_m2_layer", Run: "v" + v, BLIS: build, Knob: "scenario engine." + key, Class: score.ClassExpressed,
		Source: "vLLM source by release: minimax_m2.py (v0.22.1), minimax_rms_norm/rms_norm_tp.py (v0.23.0), fused_moe/router/gate_linear.py (v0.25.0, v0.26.0)"}, true
}

// miniMaxM3BuildEntry states MiniMax-M3's layer where the run's release is older than the pin's (engineconfig.BuildMiniMaxM3v024):
// v0.24.0 and the nightly of 2026-06-30 InferenceX ran.
func (c *scoreCell) miniMaxM3BuildEntry(t *translation) (score.Entry, bool) {
	const key, build = "vllm_build", "minimax-m3-v0.24"
	v := score.Text(c.Version)
	if c.Engine != "vllm" || !strings.HasPrefix(c.Model, "minimax-m3") || !strings.HasPrefix(v, "0.24.") && v != "nightly-93d8f83" {
		return score.Entry{}, false
	}
	if _, stated := t.Engine[key]; stated { // a preview image's own layer (engineconfig.BuildMiniMaxM3June11)
		return score.Entry{}, false
	}
	t.Engine[key] = build
	if _, stated := t.Engine["enable_extensible_kv_cache"]; !stated && (c.Hardware == "h100" || c.Hardware == "h200") {
		// The release sizes the KV cache from its profile (build.PredatesExtensibleKVCache). Stated where the layer's
		// kernels are compute capability 9.0's; the Blackwell cells' frozen predictions were made without it.
		t.Engine["enable_extensible_kv_cache"] = false
	}
	return score.Entry{Key: "engine.minimax_m3_layer", Run: v, BLIS: build, Knob: "scenario engine." + key, Class: score.ClassExpressed,
		Source: "vLLM source at 93d8f834dd and 4080263bb2: vllm/models/minimax_m3/nvidia/indexer_msa.py, model.py"}, true
}

// kimiK2BuildEntry states Kimi-K2's layer, or Llama's, up to v0.16.0, whose all-reduce is apart from the normalization
// (engineconfig.BuildKimiK2v016, BuildLlamaV016).
func (c *scoreCell) kimiK2BuildEntry(t *translation) (score.Entry, bool) {
	const key = "vllm_build"
	build := "kimi-k2-v0.16"
	llama := strings.HasPrefix(c.Model, "llama-3")
	if llama {
		build = "llama-v0.16"
	}
	v := score.Text(c.Version)
	var maj, min int
	if n, _ := fmt.Sscanf(v, "%d.%d.", &maj, &min); c.Engine != "vllm" || !llama && !strings.HasPrefix(c.Model, "kimi-k2") || n != 2 || maj > 0 || min > 16 {
		return score.Entry{}, false
	}
	t.Engine[key] = build
	return score.Entry{Key: "engine.allreduce_norm_fusion", Run: "v" + v, BLIS: build, Knob: "scenario engine." + key, Class: score.ClassExpressed,
		Source: "vLLM source by release: vllm/config/vllm.py OPTIMIZATION_LEVEL_02 fuse_allreduce_rms (False at v0.16.0, enable_allreduce_rms_fusion at v0.17.0)"}, true
}

// sglangBuildEntry states the layers of a run's own SGLang release, where they differ from the pin's (sglangBuildKey).
func (c *scoreCell) sglangBuildEntry(t *translation) (score.Entry, bool) {
	var major, minor, patch int
	v := strings.TrimPrefix(score.Text(c.Version), "v")
	if n, _ := fmt.Sscanf(v, "%d.%d.%d", &major, &minor, &patch); c.Engine != "sglang" || n != 3 {
		return score.Entry{}, false
	}
	build := fmt.Sprintf("v%d.%d.%d", major, minor, patch)
	if _, stated := t.Engine[sglangBuildKey]; stated || !namedSGLangBuild(build) {
		return score.Entry{}, false
	}
	t.Engine[sglangBuildKey] = build
	return score.Entry{Key: "engine.release_layers", Run: build, BLIS: build, Knob: "scenario engine." + sglangBuildKey, Class: score.ClassExpressed,
		Source: "SGLang source by release: models/qwen3_5.py, layers/layernorm.py (v0.5.9, v0.5.10); python/pyproject.toml flashinfer_python (v0.5.9 to v0.5.18); layers/quantization/fp4_utils.py (v0.5.11, v0.5.12)"}, true
}

// deepSeekV4BuildEntry states DeepSeek-V4's layer by release up to v0.26 (engineconfig.BuildDeepSeekV4v020, BuildDeepSeekV4v021,
// BuildDeepSeekV4v026) and in the nightly between them that InferenceX ran.
func (c *scoreCell) deepSeekV4BuildEntry(t *translation) (score.Entry, bool) {
	const key = "vllm_build"
	v := score.Text(c.Version)
	var maj, min int
	n, _ := fmt.Sscanf(v, "%d.%d.", &maj, &min)
	if v == "nightly-3f0a91b" {
		n, min = 2, 26
	}
	if c.Engine != "vllm" || !strings.HasPrefix(c.Model, "deepseek-v4") || n != 2 || maj > 0 || min > 26 {
		return score.Entry{}, false
	}
	build := "deepseek-v4-v0.26"
	switch {
	case min < 21:
		build = "deepseek-v4-v0.20"
	case min == 21:
		build = "deepseek-v4-v0.21"
	}
	t.Engine[key] = build
	return score.Entry{Key: "engine.deepseek_v4_layer", Run: "v" + v, BLIS: build, Knob: "scenario engine." + key, Class: score.ClassExpressed,
		Source: "vLLM source by release: model_executor/models/deepseek_v4.py, layers/mhc.py, layers/deepseek_v4_attention.py, layers/fused_moe/utils.py (v0.20.0, v0.21.0, v0.22.0); envs.py VLLM_MOE_SKIP_PADDING (v0.22.0, v0.25.0, v0.26.0, v0.27.0)"}, true
}

// int4ExpertsEntry states the backend of gated-SiLU int4 experts by release. On compute capability 10 the class named for Marlin
// ran FlashInfer's TRT-LLM kernel from v0.16 to v0.22; the v0.23 oracle's FlashInfer entry refused SiLU, leaving Marlin, until v0.25
// accepted it. Elsewhere Marlin runs in all of them, and Humming comes ahead of Marlin only in releases after v0.25.
func (c *scoreCell) int4ExpertsEntry(t *translation) (score.Entry, bool) {
	const key = "moe_backend"
	v := score.Text(c.Version)
	var maj, min int
	if n, _ := fmt.Sscanf(v, "%d.%d.", &maj, &min); c.Engine != "vllm" || c.Model != "kimi-k2.5" || n != 2 || maj > 0 || min > 25 {
		return score.Entry{}, false
	}
	if _, stated := t.Engine[key]; stated {
		return score.Entry{}, false
	}
	backend, h := "marlin", score.Text(c.Hardware)
	if min > 15 && min != 23 && min != 24 && (strings.HasPrefix(h, "b200") || strings.HasPrefix(h, "b300") || strings.HasPrefix(h, "gb")) {
		backend = "flashinfer_trtllm"
	}
	t.Engine[key] = backend
	return score.Entry{Key: "engine.int4_experts", Run: "v" + v, BLIS: backend, Knob: "scenario engine." + key, Class: score.ClassExpressed,
		Source: "vLLM source by release: vllm/model_executor/layers/quantization/compressed_tensors/compressed_tensors_moe/compressed_tensors_moe_wna16_marlin.py use_flashinfer_mxint4_moe (v0.21.0, v0.22.0), vllm/model_executor/layers/fused_moe/experts/trtllm_mxint4_moe.py _supports_activation (v0.23.0, v0.24.0, v0.25.0)"}, true
}

// releaseExpertsEntry states the experts' backend where the run's release selected another than the pin does:
// DeepSeek-V4's MXFP4 experts ran Marlin on Hopper until Humming came ahead of it after v0.25, and v0.17.0 ran
// MiniMax-M2's block-FP8 experts on Triton on Blackwell. Both are what the servers' logs name. Up to v0.11.2 a build held no
// triton_kernels (setup.py packs it from v0.12.0), so gpt-oss's MXFP4 experts ran Marlin on Hopper with no setting
// (quantization/mxfp4.py get_mxfp4_backend: "or not has_triton_kernels()").
func (c *scoreCell) releaseExpertsEntry(t *translation) (score.Entry, bool) {
	const key = "moe_backend"
	v, h := score.Text(c.Version), score.Text(c.Hardware)
	var maj, min int
	if n, _ := fmt.Sscanf(v, "%d.%d.", &maj, &min); c.Engine != "vllm" || n != 2 || maj > 0 {
		return score.Entry{}, false
	}
	if _, stated := t.Engine[key]; stated {
		return score.Entry{}, false
	}
	hopper, backend := strings.HasPrefix(h, "h100") || strings.HasPrefix(h, "h200"), ""
	switch {
	case strings.HasPrefix(c.Model, "gpt-oss") && hopper && min <= 11:
		t.Engine[key] = "marlin"
		return score.Entry{Key: "engine.release_experts", Run: "v" + v, BLIS: "marlin", Knob: "scenario engine." + key, Class: score.ClassExpressed,
			Source: "vLLM source by release: vllm/model_executor/layers/quantization/mxfp4.py get_mxfp4_backend and setup.py, which packs triton_kernels from v0.12.0 (read at v0.11.0, v0.11.2, v0.12.0)"}, true
	case c.Model == "deepseek-v4-pro" && hopper && min <= 25:
		backend = "marlin"
	case c.Model == "minimax-m2.5" && !hopper && min == 17:
		backend = "triton"
	default:
		return score.Entry{}, false
	}
	t.Engine[key] = backend
	return score.Entry{Key: "engine.release_experts", Run: "v" + v, BLIS: backend, Knob: "scenario engine." + key, Class: score.ClassExpressed,
		Source: "InferenceX server logs: [mxfp4.py] \"Using 'MARLIN' Mxfp4 MoE backend\" (v0.21.0, v0.25.1), [fp8.py] \"Using TRITON Fp8 MoE backend\" (v0.17.0)"}, true
}

// tritonKernelsEntry states the triton_kernels version of gpt-oss's experts where the run's release built another than the
// pin's and launches it: compute capability 9 without Marlin (engineconfig.BuildTritonKernels36).
func (c *scoreCell) tritonKernelsEntry(t *translation) (score.Entry, bool) {
	const key = "vllm_build"
	build := "triton-kernels-v3.6.0"
	v := score.Text(c.Version)
	var maj, min int
	if n, _ := fmt.Sscanf(v, "%d.%d.", &maj, &min); c.Engine != "vllm" || !strings.HasPrefix(c.Model, "gpt-oss") || n != 2 || maj > 0 || min > 21 {
		return score.Entry{}, false
	}
	h := score.Text(c.Hardware)
	if min <= 16 {
		t.Engine[key] = "gpt-oss-v0.16"
		return score.Entry{Key: "engine.allreduce_norm_fusion", Run: "v" + v, BLIS: "gpt-oss-v0.16", Knob: "scenario engine." + key, Class: score.ClassExpressed,
			Source: "vLLM source by release: vllm/config/vllm.py OPTIMIZATION_LEVEL_02 fuse_allreduce_rms (False at v0.16.0, enable_allreduce_rms_fusion at v0.17.0)"}, true
	}
	if min == 21 && (strings.HasPrefix(h, "b200") || strings.HasPrefix(h, "b300") || strings.HasPrefix(h, "gb")) {
		t.Engine[key] = "flashinfer-0.6.8"
		return score.Entry{Key: "engine.flashinfer_experts", Run: "v" + v, BLIS: "flashinfer-0.6.8", Knob: "scenario engine." + key, Class: score.ClassExpressed,
			Source: "InferenceX server logs: v0.21.0 \"Skipping FlashInfer autotune because it is disabled\"; v0.15.1, v0.20.2 and v0.22.0 run it"}, true
	}
	if min < 18 || !strings.HasPrefix(h, "h100") && !strings.HasPrefix(h, "h200") || score.Text(c.Env["VLLM_MXFP4_USE_MARLIN"]) == "1" {
		return score.Entry{}, false
	}
	if min >= 20 {
		build = "triton-kernels-v3.6.0-rebuild"
	}
	t.Engine[key] = build
	return score.Entry{Key: "engine.triton_kernels", Run: "v3.6.0", BLIS: build, Knob: "scenario engine." + key, Class: score.ClassExpressed,
		Source: "vLLM source by release: cmake/external_projects/triton_kernels.cmake DEFAULT_TRITON_KERNELS_TAG, v3.6.0 from v0.18.0 to v0.21.0, v3.5.1 before and after"}, true
}

// captureDefaultEntry states the largest recorded graph of a run that states none, where its release resolves another than the
// pin: on Blackwell, min(max_num_seqs * decode width * 2, 512) tokens up to v0.27 and 1,024 up to v0.33, in place of the
// pin's 8,192-token prefill grid. A pass above it replays no graph.
func (c *scoreCell) captureDefaultEntry(t *translation) (score.Entry, bool) {
	const key = "max_cudagraph_capture_size"
	v, h := score.Text(c.Version), score.Text(c.Hardware)
	var major, minor int
	n, _ := fmt.Sscanf(v, "%d.%d.", &major, &minor)
	if c.Engine != "vllm" || n != 2 || major > 0 || minor > 33 || strings.HasPrefix(h, "h100") || strings.HasPrefix(h, "h200") {
		return score.Entry{}, false
	}
	if t.Engine[key] != nil || t.Engine["cudagraph_capture_sizes"] != nil {
		return score.Entry{}, false
	}
	flat, size := c.flatSettings(), 512
	if minor > 27 {
		size = 1024
	}
	count := func(key string) (k int) {
		_, _ = fmt.Sscan(score.Text(flat[key]), &k)
		return k
	}
	if seqs := count("max_num_seqs"); seqs > 0 {
		size = min(size, 2*seqs*(1+count("speculative_config.num_speculative_tokens")))
	}
	if budget := count("max_num_batched_tokens"); budget > 0 {
		size = min(size, budget)
	}
	t.Engine[key] = size
	return score.Entry{Key: "engine.default_capture", Run: "v" + v, BLIS: strconv.Itoa(size), Knob: "scenario engine." + key, Class: score.ClassExpressed,
		Source: "vLLM source by release: vllm/config/vllm.py _set_cudagraph_sizes (v0.16.0, v0.27.0, v0.28.0, v0.29.0); InferenceX server logs name the size"}, true
}

// rendererMicrobatchEntry records the one part of the one-worker renderer BLIS does not model.
func (c *scoreCell) rendererMicrobatchEntry() (score.Entry, bool) {
	f, ok := c.rendererWorkersFact()
	if !ok {
		return score.Entry{}, false
	}
	return score.Entry{Key: "frontend.tokenizer_microbatching", Run: "AsyncMicrobatchTokenizer on one worker", Source: f.Source,
		Class: score.ClassUnverified, Reason: "known version difference: before v0.35.0 the renderer micro-batches tokenization " +
			"(vllm/renderers/base.py:88-152@v0.22.0); BLIS's frontend queue models single-prompt workers, so the cell is scored with the worker count only",
		Gap: "a micro-batching tokenizer in the frontend queue"}, true
}

// noteKnobs map the cells files' descriptive unexpressed notes to the knob that carries each.
var noteKnobs = []struct {
	re           *regexp.Regexp
	class, knob  string
	reason, gap  string
	needsWarmups bool
}{
	{re: regexp.MustCompile(`^client warm-up: \d+\*conc concurrent copies of request 0 before t0`), class: score.ClassExpressed,
		knob:         "workload phase warmup: 2*conc copies of request 0 at the cell's concurrency, drained before the main phase (InferenceX@29a0b957 benchmarks/benchmark_lib.sh:360, utils/bench_serving/benchmark_serving.py:508-574)",
		needsWarmups: true},
	{re: regexp.MustCompile(`^\d+ repetitions on one server`), class: score.ClassExpressed,
		knob: "workload phases main1..N on one server, each resending repetition 1's prompts as prefix groups (perf-eval@a685abb587da lib/run_vllm_bench.sh)"},
	{re: regexp.MustCompile(`^\d+ warm-ups per rep`), class: score.ClassExpressed,
		knob: "workload phases warmupK: fresh prompts (a unique cache_salt each) at the cell's concurrency"},
	{re: regexp.MustCompile(`^prompt = \d+ - num_special_tokens random tokens`), class: score.ClassExpressed,
		knob: "trace input_tokens: the client's prompt length in tokens"},
	{re: regexp.MustCompile(`^static batch \(sglang\.benchmark\.one_batch_server`), class: score.ClassExpressed,
		knob: "workload: static-batch phases (sglang@c4af57ff python/sglang/bench_one_batch_server.py warm-up L1617-1650, timed batch L1050-1140)"},
	{re: regexp.MustCompile(`^serve args and env from perf-eval a685abb workloads/`), class: score.ClassExpressed,
		knob: "the cell's settings and env, stated from the recipe's serve_args and env (perf-eval@a685abb587da workloads/*_b200.yaml)"},
	{re: regexp.MustCompile(`^same workflow run \(\d+\) as the exposed`), class: score.ClassIrrelevant,
		reason: "provenance of the measured values (a dev-only cell sharing a workflow run with an exposed row), not a setting of the run"},
	{re: regexp.MustCompile(`^guidellm client: `), class: score.ClassUnverified,
		reason: "the dataset records the GuideLLM version but not the run's duration, warm-up or ramp-up (README: run identifiers, timestamps and raw runtime arguments are excluded); the cell sends num_prompts requests closed-loop at the concurrency with no warm-up",
		gap:    "the GuideLLM profile's duration, warm-up and ramp-up per row"},
	{re: regexp.MustCompile(`^client lengths: `), class: score.ClassUnverified,
		reason: "the cell sends the nominal isl/osl as constant lengths; the run's prompt lengths include the chat template's tokens and its output lengths vary (the dataset's token-count mean and p99 columns, which a cell does not carry)",
		gap:    "the run's sampled length distribution"},
	{re: regexp.MustCompile(`^engine defaults of vLLM `), class: score.ClassUnverified,
		reason: "knobs the run did not state resolve as the pin's, not the run version's; the differences between the two releases are not enumerated",
		gap:    "the run version's defaults of every unstated knob"},
	{re: regexp.MustCompile(`^block_size \d+ is the run's`), class: score.ClassExpressed, knob: "scenario engine.block_size"},
	{re: noteServerArgs, class: score.ClassUnexpressible,
		reason: "the run's server args are not yet translated", gap: "translate the SGLang test file's server args at the run's commit (W5)"},
	{re: regexp.MustCompile(`^values only in job logs`), class: score.ClassIrrelevant,
		reason: "provenance of the measured values (PREREG3), not a setting of the run"},
	{re: regexp.MustCompile(`is on release/v\d`), class: score.ClassIrrelevant,
		reason: "the run's engine commit; unstated defaults are the port's at the pin (DESIGN_R4 8.5)"},
	{re: noteEAGLE, class: score.ClassUnexpressible,
		reason: "the driver states the registry's coding acceptance profile, not the run's logged acceptance",
		gap:    "speculative acceptance from the run's logged acc_length (PREREG3 4.4) as a replay input"},
}

var (
	noteServerArgs = regexp.MustCompile(`^server args from the test file`)
	noteEAGLE      = regexp.MustCompile(`^(EAGLE steps|EAGLE/MTP draft settings from the test file; acceptance from the cell's own logged acc_length)`)
)

var noteSetting = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_.]*)=(.+)$`)

// notes classifies the cells file's unexpressed notes: a key=value note is a fact for the
// translator; a descriptive note is mapped to its knob, or is unexpressible.
func (c *scoreCell) notes() ([]runFact, []score.Entry) {
	var facts []runFact
	var entries []score.Entry
	for i, n := range c.Unexpressed {
		if m := noteSetting.FindStringSubmatch(n); m != nil {
			v := m[2]
			if j := strings.Index(v, " ("); j > 0 {
				v = v[:j]
			}
			fs, err := argvFacts([]string{"--" + m[1], v}, "cells.unexpressed")
			if err == nil {
				facts = append(facts, fs...)
				continue
			}
		}
		e := score.Entry{Key: fmt.Sprintf("note[%d]", i), Run: n, Source: "cells.unexpressed"}
		matched := false
		for _, k := range noteKnobs {
			if k.re.MatchString(n) {
				e.Class, e.Knob, e.Reason, e.Gap = k.class, k.knob, k.reason, k.gap
				switch {
				case k.needsWarmups && c.clientWarmups() == 0:
					e.Class, e.Knob, e.Reason = score.ClassUnexpressible, "", "the driver models no client warm-up for this cell"
				case k.re == noteServerArgs && c.ServerArgs != nil:
					e.Class, e.Knob, e.Reason, e.Gap = score.ClassExpressed, "the cell's server_args, translated fact by fact ("+c.ServerArgs.Source+")", "", ""
				case k.re == noteEAGLE && c.acceptLength > 0:
					e.Class, e.Knob, e.Reason, e.Gap = score.ClassExpressed, "replay --speculative-acceptance-length from the rows' acc_length", "", ""
				}
				matched = true
				break
			}
		}
		if !matched {
			e.Class, e.Reason = score.ClassUnexpressible, "a note the scorer maps to no knob"
		}
		entries = append(entries, e)
	}
	return facts, entries
}

// derivedNoteEntries are derived_settings.yaml's named deviations of the cell, each with its
// declared class, except those the translation supersedes (every key it names is carried).
func (c *scoreCell) derivedNoteEntries(d *score.Diff) []score.Entry {
	carried := map[string]bool{}
	for _, e := range d.Entries {
		if e.Class == score.ClassExpressed || e.Class == score.ClassIdentical {
			carried[e.Key] = true
		}
	}
	var out []score.Entry
	for i, n := range c.derivedNotes {
		all := len(n.Translated) > 0
		for _, k := range n.Translated {
			all = all && carried[k]
		}
		if all {
			continue
		}
		out = append(out, score.Entry{Key: fmt.Sprintf("derived_note[%d]", i), Run: n.Note, Class: n.Class, Reason: n.Reason,
			Gap: n.Gap, Source: "derived_settings.yaml"})
	}
	return out
}

// clientWarmups is the number of warm-up requests the cell's client sends before its timed run:
// InferenceX's 2*max_concurrency (benchmark_lib.sh:360@29a0b957); 0 for the others, whose
// warm-ups are their protocols' own phases.
func (c *scoreCell) clientWarmups() int {
	if c.protocol() == protoClosed && c.Measured.Source == "inferencex" {
		return 2 * c.Concurrency
	}
	return 0
}

// clientEntries are the client's facts and the workload or frame knob that carries each.
func (c *scoreCell) clientEntries() []score.Entry {
	e := func(k, v, knob string) score.Entry {
		return score.Entry{Key: "client." + k, Run: v, Knob: knob, Class: score.ClassExpressed, BLIS: v, Source: "cells"}
	}
	var out []score.Entry
	switch c.protocol() {
	case protoStaticBatch:
		out = append(out, e("batch_size", strconv.Itoa(c.BatchSize), "workload phase main: batch_size requests at t0"),
			e("lengths", fmt.Sprintf("%d/%d fixed", c.ISL, c.OSL), "trace input/output tokens"))
	default:
		lengths := fmt.Sprintf("%s isl %d osl %d", c.Lengths, c.ISL, c.OSL)
		knob := "trace input/output tokens, constant"
		if c.Lengths == "numpy-legacy" {
			lengths += fmt.Sprintf(" range_ratio %v", *c.RangeRatio)
			if c.PromptTokenScale > 0 {
				lengths += fmt.Sprintf(" prompt_token_scale %v", c.PromptTokenScale)
			}
			knob = "trace input/output tokens: numpy legacy MT19937 randint(len*range_ratio, len+1) seeded by the client seed, inputs then outputs (InferenceX utils/bench_serving/benchmark_serving.py:168-197, :771)"
		}
		out = append(out, e("lengths", lengths, knob), e("seed", strconv.FormatInt(c.Seed, 10), "the length generator's seed"),
			e("concurrency", strconv.Itoa(c.Concurrency), "workload phase concurrency (closed loop)"),
			e("num_prompts", strconv.Itoa(c.NumPrompts), "trace rows of the main phase"))
		if w := c.clientWarmups(); w > 0 {
			out = append(out, e("warmups", strconv.Itoa(w), "workload phase warmup"))
		}
		if c.protocol() == protoRepetitions {
			out = append(out, e("repetitions", strconv.Itoa(c.repetitions()), "workload phases main1..N on one server"))
		}
	}
	if c.sampling != nil {
		out = append(out, c.samplingEntry())
	}
	return out
}

// samplingDefaults is the fact that states the server's default sampling parameters, for a cell
// whose client sends none (a mapping in derived_settings.yaml): the server applies its
// generation_config defaults (vllm/config/model.py get_diff_sampling_param 2130-2175@3b3ffc97),
// which override_generation_config states with the same effect. A greedy client sends its own
// temperature 0, and states no default.
func (c *scoreCell) samplingDefaults() (runFact, bool) {
	m, ok := c.sampling.(map[string]any)
	if !ok || c.Engine != "vllm" {
		return runFact{}, false
	}
	return runFact{Key: "override_generation_config", Value: m,
		Source: "derived_settings.yaml sampling (the server's generation_config defaults)"}, true
}

// samplingEntry is client.sampling: the request's sampling as the server resolved it, and the
// knob that carries it. The sampler's passes depend on it (the lowering's request_sampler note,
// v1/worker/gpu/sample/sampler.py:277-330, states.py:108-155@3b3ffc97).
func (c *scoreCell) samplingEntry() score.Entry {
	e := score.Entry{Key: "client.sampling", Run: score.Text(c.sampling), Source: "derived_settings.yaml"}
	switch {
	case score.Text(c.sampling) == "greedy" && c.Engine == "vllm":
		e.Class, e.BLIS = score.ClassExpressed, "greedy"
		e.Knob = "the port's sampler for a request that sets its own temperature 0: no pass beyond the argmax (no request_sampler note)"
		e.Reason = "vLLM resets a greedy request's top_p, top_k and min_p and skips the temperature kernel (vllm/sampling_params.py:654-659, v1/worker/gpu/sample/states.py:108-119@3b3ffc97)"
	case c.Engine == "vllm":
		if _, ok := c.sampling.(map[string]any); ok {
			e.Class, e.BLIS, e.Knob = score.ClassExpressed, score.Text(c.sampling), "scenario engine.override_generation_config"
			e.Reason = "the client sends no sampling field; the server's generation_config defaults are stated as override_generation_config, which vLLM applies alike"
			break
		}
		fallthrough
	default:
		e.Class = score.ClassUnexpressible
		e.Reason = "no knob states this sampling for the " + c.Engine + " port"
		e.Gap = "the " + c.Engine + " port's default sampling parameters"
	}
	return e
}

// runEntries are the facts of the run its server logs show: how many times the engine started,
// the requests it held against the client's concurrency (attribution A6), and its version
// against the port's.
func (c *scoreCell) runEntries(logs []serverLog, missing []string, pin string) []score.Entry {
	var out []score.Entry
	for _, rec := range missing {
		out = append(out, score.Entry{Key: "run.server_log", Run: rec, Class: score.ClassUnverified, Source: "cells",
			Reason: "no server log for the record", Gap: "the record's server.log"})
	}
	for _, l := range logs {
		src := "server.log " + l.Record
		st := score.Entry{Key: "run.engine_starts", Run: strconv.Itoa(l.Log.EngineStarts), BLIS: "1", Source: src,
			Class: score.ClassIdentical, Knob: "one engine per cell"}
		switch {
		case l.Log.EngineStarts == 0:
			st.Class, st.Knob = score.ClassUnverified, ""
			st.Reason, st.Gap = "the log shows no engine start (truncated log)", "the record's whole server.log"
		case l.Log.EngineStarts > 1:
			st.Class, st.Knob = score.ClassUnexpressible, ""
			st.Reason = "the log shows the engine starting more than once; the driver runs one engine for the whole cell"
		}
		out = append(out, st)
		out = append(out, c.validRunEntries(l, src)...)
		if c.protocol() != protoStaticBatch && l.Log.Samples > 0 {
			in := score.Entry{Key: "run.in_flight", Run: fmt.Sprintf("max %d (KV %.1f%%)", l.Log.MaxInFlight, l.Log.KVAtMax),
				BLIS: fmt.Sprintf("<= %d", c.Concurrency), Source: src, Class: score.ClassIdentical,
				Knob: "workload phase concurrency"}
			if l.Log.MaxInFlight > c.Concurrency {
				in.Class, in.Knob = score.ClassUnexpressible, ""
				in.Reason = "the server held more requests than the client's concurrency allows: warm-up overlap or another client (attribution A6)"
			}
			out = append(out, in)
		}
		if e, ok := moeConfigEntry(l); ok {
			out = append(out, e)
		}
		if l.Log.Version != "" {
			v := score.Entry{Key: "engine.version", Run: l.Log.Version, BLIS: pin, Source: src, Class: score.ClassIdentical}
			if !strings.Contains(pin, l.Log.Version) {
				v.Class, v.Reason = score.ClassIrrelevant, "unstated defaults are the port's at the pin (DESIGN_R4 8.5)"
			}
			out = append(out, v)
		}
	}
	return out
}

// validRunEntries judge the measured run by its own log (PREREG3 amendment 10): one entry per way
// the run is invalid, or one identical entry when it is valid.
func (c *scoreCell) validRunEntries(l serverLog, src string) []score.Entry {
	vs := l.Log.Violations(c.Concurrency)
	if len(vs) == 0 {
		return []score.Entry{{Key: "run.valid", Run: "valid", BLIS: "valid", Source: src, Class: score.ClassIdentical,
			Knob: "amendment 10: no rejected request, a start, and no starvation"}}
	}
	var out []score.Entry
	for _, v := range vs {
		out = append(out, score.Entry{Key: "run.valid", Run: v.Rule, Source: src, Class: score.ClassInvalid,
			Reason: v.Rule + ": " + v.Evidence})
	}
	return out
}

func toAnyMapS(m map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// fp8LinearEntries compare the block-FP8 linear kernel each server log names ("Selected <K> for
// Fp8LinearMethod") with the port's: the first supported kernel of vLLM's list at the pin, given the
// cell's VLLM_USE_DEEP_GEMM and VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER (both default on). The list's
// order is the same at the run's version (the layered lowering's fp8BlockLinearRow cites it); the
// kernel the lowering prices for DeepSeek-V4 is FlashInfer's alone (forward_dsv4.go), so any other
// selection there is a mismatch rather than a mispriced match.
func (c *scoreCell) fp8LinearEntries(logs []serverLog) []score.Entry {
	var out []score.Entry
	seen := map[string]bool{}
	for _, l := range logs {
		name := l.Log.FP8Linear
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		e := score.Entry{Key: "backend.fp8_linear", Run: name, Source: "server.log " + l.Record + " [" + l.Log.FP8LinearAt + "]"}
		env := func(k string) string {
			if v, ok := c.Env[k]; ok {
				return score.Text(v)
			}
			return ""
		}
		got, err := vllmFP8LinearKernel(env("VLLM_USE_DEEP_GEMM"), env("VLLM_BLOCKSCALE_FP8_GEMM_FLASHINFER"))
		switch {
		case err != nil:
			e.Class, e.Reason = score.ClassMismatch, err.Error()
		case got != name:
			e.Class, e.BLIS = score.ClassMismatch, got
			e.Reason = "the port's kernel list, with the cell's env, selects another block-FP8 linear kernel than the run logged"
		case strings.HasPrefix(c.Model, "deepseek-v4") && name != "FlashInferFp8DeepGEMMDynamicBlockScaledKernel":
			e.Class, e.BLIS = score.ClassMismatch, got
			e.Reason = "the DeepSeek-V4 lowering prices FlashInfer's block-FP8 linear only"
		default:
			e.Class, e.BLIS = score.ClassIdentical, got
			e.Knob = "the port's own selection (engines/vllm/core/lowering FP8BlockLinearKernel: first supported kernel of kernels/linear/__init__.py:528-540@3b3ffc97), no knob"
		}
		out = append(out, e)
	}
	return out
}

// moeConfigEntry compares the tuned fused-MoE config file a run looked for and did not find with the
// pin's set: the port selects get_default_config exactly when the pin ships no file of that name
// (engines/vllm/kernels/moe SelectTritonConfig, fused_moe.py:1594-1659@3b3ffc97).
func moeConfigEntry(l serverLog) (score.Entry, bool) {
	name := l.Log.MoEDefaultConfig
	if name == "" {
		return score.Entry{}, false
	}
	e := score.Entry{Key: "backend.moe_config", Run: "default (no " + name + ")", Source: "server.log " + l.Record + " [" + l.Log.MoEDefaultConfigAt + "]"}
	switch {
	case !strings.Contains(name, "device_name=NVIDIA_H200,dtype=fp8_w8a8,block_shape=[128,128]"):
		e.Class, e.Reason = score.ClassUnverified, "the port's tuned-file set covers H200 fp8_w8a8 128x128 files only"
		e.Gap = "the pin's tuned fused-MoE files for this part and format"
	case vllmTunedMoEConfigs()[name]:
		e.Class, e.BLIS = score.ClassMismatch, name
		e.Reason = "the pin ships this tuned file, so the port selects its tiles where the run used get_default_config"
	default:
		e.Class, e.BLIS = score.ClassIdentical, "default"
		e.Knob = "the pin's fused-MoE config set: no " + name + " at 3b3ffc97, so the port selects get_default_config (engines/vllm/kernels/moe/triton.go SelectTritonConfig)"
	}
	return e, true
}

// logBackends are the backends the cell's logs name by role: one name a role, or "" with the
// names when the logs disagree.
func logBackends(logs []serverLog) (map[string]string, map[string]string, map[string][]string) {
	names, tags := map[string]map[string]bool{}, map[string]string{}
	for _, l := range logs {
		for role, ns := range l.Log.Backends {
			if names[role] == nil {
				names[role] = map[string]bool{}
				tags[role] = "server.log " + l.Record + " [" + l.Log.BackendsAt[role] + "]"
			}
			for _, n := range ns {
				names[role][n] = true
			}
		}
	}
	one, many := map[string]string{}, map[string][]string{}
	for role, s := range names {
		var all []string
		for n := range s {
			all = append(all, n)
		}
		if len(all) == 1 {
			one[role] = all[0]
		} else {
			many[role] = scoreSortedKeys(toAnyMap(all))
		}
	}
	return one, tags, many
}

func toAnyMap(xs []string) map[string]any {
	m := map[string]any{}
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// backendKnobs are the engine fields that select a role's backend, and how a log name is
// spelled as the field's value: the attention backend by its enum name, the MoE backend in
// lower case (vLLM's --moe-backend choices).
var backendKnobs = map[string]struct {
	field string
	value func(string) string
}{
	"attention": {"attention_backend", func(s string) string { return s }},
	"moe":       {"moe_backend", strings.ToLower},
}

// planChoice is the plan's selection for a role, as the log spells it.
func planChoice(p scorePlan, role string) string {
	switch role {
	case "attention":
		return strings.Join(p.Attention, ",")
	case "moe":
		return p.MoE
	}
	return ""
}

// scoreServerLogs is --server-logs: the directory of the measured runs' vLLM server logs.
var scoreServerLogs string

// computeCapability is the cell's part's compute capability, from the catalog in use.
func (c *scoreCell) computeCapability() string {
	d, err := runData()
	if err != nil {
		return ""
	}
	chip, err := d.Chip(c.Hardware)
	if err != nil {
		return ""
	}
	return chip.ComputeCapability
}

// translateCell builds the cell's manifest, translates it into the scenario (written under dir)
// and classifies every entry: the cell -> scenario step of DESIGN_R4 8.5.
func (c *scoreCell) translateCell(list fields.FieldList, dir, core string) (*translation, string, []serverLog, error) {
	logs, missing, err := c.serverLogs(scoreServerLogs)
	if err != nil {
		return nil, "", nil, err
	}
	noteFacts, noteEntries := c.notes()
	sf := newSurface(list, c.computeCapability(), func(n string) bool { return replayCmd.Flags().Lookup(n) != nil })
	served, err := c.sglangServerFacts()
	if err != nil {
		return nil, "", nil, err
	}
	facts := c.runFacts(logs, append(noteFacts, served...))
	if f, ok := c.samplingDefaults(); ok {
		facts = append(facts, f)
	}
	t := sf.translate(c, facts)
	c.classifyResolved(&t.Diff)
	if e, ok := c.staticBatchVariant(); ok {
		t.Diff.Add(e)
	}
	c.classifyStartupFacts(&t.Diff)
	if e, ok := c.rendererMicrobatchEntry(); ok {
		t.Diff.Add(e)
	}
	if e, ok := c.miniMaxM2BuildEntry(t); ok {
		t.Diff.Add(e)
	}
	if e, ok := c.kimiK2BuildEntry(t); ok {
		t.Diff.Add(e)
	}
	if e, ok := c.deepSeekV4BuildEntry(t); ok {
		t.Diff.Add(e)
	}
	if e, ok := c.miniMaxM3BuildEntry(t); ok {
		t.Diff.Add(e)
	}
	if e, ok := c.sglangBuildEntry(t); ok {
		t.Diff.Add(e)
	}
	if e, ok := c.releaseExpertsEntry(t); ok {
		t.Diff.Add(e)
	}
	if e, ok := c.int4ExpertsEntry(t); ok {
		t.Diff.Add(e)
	}
	if e, ok := c.tritonKernelsEntry(t); ok {
		t.Diff.Add(e)
	}
	if e, ok := c.captureDefaultEntry(t); ok {
		t.Diff.Add(e)
	}
	t.Diff.Add(noteEntries...)
	t.Diff.Add(c.clientEntries()...)
	t.Diff.Add(c.runEntries(logs, missing, list.Engine.Version)...)
	t.Diff.Add(c.fp8LinearEntries(logs)...)
	name, err := c.writeScenario(dir, t, core)
	if err != nil {
		return nil, "", nil, err
	}
	if c.Engine == "vllm" {
		if name, err = c.crossCheckBackends(sf, t, logs, dir, name, core); err != nil {
			return nil, "", nil, err
		}
		c.roundTrip(t)
	}
	t.Diff.Add(c.derivedNoteEntries(&t.Diff)...)
	t.Diff.Sort()
	return t, name, logs, nil
}

// crossCheckBackends compares each backend the server logs name with the plan's selection
// (DESIGN_R4 8.5.4). Where they differ, the backend is stated through its knob and the plan
// opened again; a selection that still differs is a mismatch, not a residual.
func (c *scoreCell) crossCheckBackends(sf *surface, t *translation, logs []serverLog, dir, scn, core string) (string, error) {
	one, tags, many := logBackends(logs)
	var roles []string
	for r := range one {
		roles = append(roles, r)
	}
	for r := range many {
		roles = append(roles, r)
	}
	for _, role := range scoreSortedKeys(toAnyMap(roles)) {
		k, priced := backendKnobs[role]
		if !priced {
			continue // all_reduce: checked against the Result's resolution
		}
		if ns, ok := many[role]; ok {
			t.Diff.Add(score.Entry{Key: "backend." + role, Run: strings.Join(ns, "|"), Source: tags[role], Class: score.ClassUnverified,
				Reason: "the logs name more than one backend", Gap: "a per-record or per-layer backend in the manifest"})
			continue
		}
		name := one[role]
		e := score.Entry{Key: "backend." + role, Run: name, Source: tags[role]}
		p, err := scorePlanOf(scn, dir)
		// A plan that does not open unstated (the layered core refuses the pin's own MXFP4 selection,
		// Humming, which it does not price) is not a stop: the log names the backend, so it is stated
		// like for like and the plan opened again; a refusal then is the port's, reported below.
		openErr := err
		got := ""
		if err == nil {
			got = planChoice(p, role)
		}
		if err == nil && score.SameValue(got, name) {
			e.Class, e.BLIS, e.Knob = score.ClassIdentical, got, "the plan's selection"
			t.Diff.Add(e)
			continue
		}
		sub := sf.one(t, runFact{Key: k.field, Value: k.value(name), Source: tags[role]}, 0)
		t.Diff.Add(sub)
		if sub.Blocks() {
			e.Class, e.BLIS, e.Reason, e.Gap = sub.Class, got, k.field+": "+sub.Reason, sub.Gap
			t.Diff.Add(e)
			continue
		}
		if scn, err = c.writeScenario(dir, t, core); err != nil {
			return "", err
		}
		p, err = scorePlanOf(scn, dir)
		got2 := planChoice(p, role)
		if err != nil { // the port refuses the stated backend: take it back so the cell still runs
			delete(t.Engine, k.field)
			delete(t.set, "engine:"+k.field)
			t.Diff.Entries[len(t.Diff.Entries)-1].Class = score.ClassUnexpressible
			t.Diff.Entries[len(t.Diff.Entries)-1].Reason = "the port refuses it: " + err.Error()
			if scn, err2 := c.writeScenario(dir, t, core); err2 != nil {
				return scn, err2
			}
		}
		switch {
		case err != nil:
			e.Class, e.BLIS, e.Reason = score.ClassUnexpressible, got, "the port refuses "+k.field+"="+k.value(name)+": "+err.Error()
			e.Gap = "the port's " + k.field + " " + k.value(name)
		case got2 == "":
			e.Class, e.Knob = score.ClassUnverified, sub.Knob
			e.Reason = k.field + " is stated; the plan names no " + role + " selection to compare"
			e.Gap = "the plan's " + role + " selection for this weight format and part"
		case score.SameValue(got2, name):
			e.Class, e.BLIS, e.Knob = score.ClassExpressed, got2, sub.Knob
			e.Reason = fmt.Sprintf("the plan selected %q unstated", got)
			if openErr != nil {
				e.Reason = "the plan did not open unstated: " + openErr.Error()
			}
		default:
			e.Class, e.BLIS = score.ClassMismatch, got2
			e.Reason = fmt.Sprintf("with %s=%s stated the plan selects %q: same setting, different selection (a port fidelity question)", k.field, k.value(name), got2)
		}
		t.Diff.Add(e)
	}
	return scn, nil
}

// roundTrip passes the translated engine block through the vLLM port's decoder and encoder and
// checks that every setting written comes back with its value (the maintainer's round-trip rule,
// DESIGN_R4 8.5). A setting the port drops or changes is a mismatch; a zero value the encoder
// omits is the port's unset form.
func (c *scoreCell) roundTrip(t *translation) {
	block := nestPaths(t.Engine)
	if len(t.Env) > 0 {
		env := map[string]any{}
		for k, v := range t.Env {
			env[k] = score.Text(v)
		}
		block["env"] = env
	}
	back, err := vllmEngineRoundTrip(block)
	if err != nil {
		t.Diff.Add(score.Entry{Key: "engine.round_trip", Run: "the translated engine block", Class: score.ClassMismatch, Source: "translator",
			Reason: "the vLLM port's decoder refuses it: " + err.Error()})
		return
	}
	flat := score.Flatten(back)
	check := func(key, path string, want any) {
		got, ok := flat[path]
		if ok && score.SameValue(got, want) || !ok && score.IsZero(want) {
			return
		}
		t.Diff.Add(score.Entry{Key: "round_trip." + key, Run: score.Text(want), BLIS: score.Text(got), Class: score.ClassMismatch,
			Source: "translator", Reason: "the vLLM port's decoder does not report back the written value"})
	}
	written := score.Flatten(block) // a written mapping is checked leaf by leaf
	delete(written, "env")
	for _, k := range scoreSortedKeys(written) {
		if strings.HasPrefix(k, "env.") {
			continue
		}
		check("engine."+k, k, written[k])
	}
	for _, k := range scoreSortedKeys(t.Env) {
		check("env."+k, "env."+k, score.Text(t.Env[k]))
	}
}

// resultEntries compare what the run's Result resolved with the cell and the logs: the parallel
// widths, and the all-reduce backend the logs name.
func (c *scoreCell) resultEntries(res *result.Result, logs []serverLog) []score.Entry {
	resolved := map[string]string{}
	for _, r := range res.Resolutions {
		if _, ok := resolved[r.Setting]; !ok {
			resolved[r.Setting] = r.Engine
		}
	}
	var out []score.Entry
	for _, w := range []struct {
		key, setting string
		want         int
	}{{"parallel.tp", "tensor_parallel_width", c.poolParallel()["tp"].(int)}, {"parallel.dp", "data_parallel_width", c.DP}} {
		got, ok := resolved[w.setting]
		e := score.Entry{Key: w.key, Run: strconv.Itoa(w.want), BLIS: got, Source: "cells", Knob: "scenario pool.parallel", Class: score.ClassIdentical}
		switch {
		case !ok:
			e.Class, e.Reason = score.ClassUnverified, "the Result records no "+w.setting
		case got != strconv.Itoa(w.want):
			e.Class, e.Reason = score.ClassMismatch, "the Result resolved another width"
		}
		out = append(out, e)
	}
	one, tags, _ := logBackends(logs)
	if name, ok := one["all_reduce"]; ok {
		want := strings.ToLower(name)
		if want == "pynccl" {
			want = "nccl"
		}
		got, have := resolved["all_reduce_backend"]
		e := score.Entry{Key: "backend.all_reduce", Run: name, BLIS: got, Source: tags["all_reduce"], Class: score.ClassIdentical,
			Knob: "the Result's all_reduce_backend resolution"}
		switch {
		case !have:
			e.Class, e.Reason = score.ClassUnverified, "the Result records no all-reduce backend"
		case got != want:
			e.Class, e.Reason = score.ClassMismatch, "the run's first all-reduce backend (dispatch order) is not the one BLIS resolved"
		}
		out = append(out, e)
	}
	return out
}
