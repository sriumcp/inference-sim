package cmd

// `blis score`'s SGLang cells (W5; DESIGN_R4 8.5). An SGLang static-batch cell's run manifest is
// the server launch the run used (the cells file's server_args: the test file at the run's commit,
// or the job log's `command=` line, popen_launch_server's print in python/sglang/test/test_utils.py),
// translated through the SGLang port's field list as a vLLM cell's server log is. What differs from
// a vLLM cell, each from SGLang's source at the pin (c4af57ff):
//
//   - flags: SGLang's argparse accepts a flag's declared aliases and, with allow_abbrev, a unique
//     prefix (python/sglang/srt/server_args.py:706-740); the aliases the runs use are listed below
//     from engines/sglang/fields/declarations.json.
//   - parallelism: with attention data parallelism, SGLang's --tp is the whole world and
//     --attn-dp-size the number of attention groups; the port's pool states the group's tensor
//     width and the group count (engines/sglang/lower/pool.go, runtime_context.py:142-215).
//   - acceptance: the speculative cells log the run's own accept length per case (acc_length,
//     one_batch_server's /server_info read); the scorer states it as the replay's acceptance
//     (PREREG3 4.4), realised naturally (real EAGLE verification).

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/inference-sim/inference-sim/sim/score"
)

// cellServerArgs is a cell's server launch: argv after the launcher (`sglang serve` /
// `python3 -m sglang.launch_server`), the env the test process sets, and the source of both.
type cellServerArgs struct {
	Argv   []string       `yaml:"argv"`
	Env    map[string]any `yaml:"env"`
	Source string         `yaml:"source"`
}

// sglangFlagAliases are the run flags that are not their field's name with dashes: a declared
// alias, or argparse's unique-prefix abbreviation (engines/sglang/fields/declarations.json flags).
var sglangFlagAliases = map[string]struct{ field, why string }{
	"tp":               {"tp_size", "argparse abbreviation of --tp-size (the one flag with prefix --tp; parallel.py:49@c4af57ff)"},
	"ep":               {"ep_size", "declared alias of --ep-size (parallel.py:323@c4af57ff)"},
	"model":            {"model_path", "declared alias of --model-path (model.py:50@c4af57ff)"},
	"fp4_gemm_backend": {"fp4_gemm_runner_backend", "the field's declared flag, --fp4-gemm-backend (exec_.py:339@c4af57ff)"},
}

// sglangResolvedLog ends the source of server_args that are the server's log of its resolved arguments, not a launch command.
const sglangResolvedLog = "logged server_args"

// sglangPrefillGraphDisabled is the prefill-graph setting of an SGLang launch whose prefills run
// without a CUDA graph. The releases to v0.5.15 say so in two ways that later ones do not:
//   - --disable-piecewise-cuda-graph, which v0.5.14 made a deprecated alias of
//     --cuda-graph-backend-prefill=disabled (server_args.py:6398-6405@v0.5.14);
//   - no flag, for a multimodal model: _handle_piecewise_cuda_graph's rule 8 turns the graph off
//     (server_args.py:1331@v0.5.12, :3021-3025@v0.5.14). v0.5.16 exempts Qwen3.5
//     (multimodal_breakable_cuda_graph_supported_model_archs, configs/model_config.py:1785-1788@v0.5.16);
//   - no flag, for GLM-5, which v0.5.13 took off the list of models without the graph.
func (c *scoreCell) sglangPrefillGraphDisabled(fs []runFact, src string) []runFact {
	const field = "cuda_graph_backend_prefill"
	out, stated := fs[:0:0], false
	for _, f := range fs {
		if f.Key == "disable_piecewise_cuda_graph" && f.Value == true {
			f.Key, f.Value, f.Source = field, "disabled", f.Source+" (alias --disable-piecewise-cuda-graph, server_args.py:6398-6405@v0.5.14)"
		}
		stated = stated || f.Key == field
		out = append(out, f)
	}
	var major, minor, patch int
	n, _ := fmt.Sscanf(fmt.Sprint(c.Version), "%d.%d.%d", &major, &minor, &patch)
	if early := n == 3 && major == 0 && minor == 5 && patch < 16; early && !stated {
		switch {
		case strings.HasPrefix(c.Model, "qwen3.5"):
			out = append(out, runFact{Key: field, Value: "disabled", Source: src + " (multimodal model, server_args.py:3021-3025@v0.5.14)"})
		case strings.HasPrefix(c.Model, "glm-5") && !strings.HasPrefix(c.Model, "glm-5.") && patch < 13:
			out = append(out, runFact{Key: field, Value: "disabled", Source: src + " (GlmMoeDsaForCausalLM in piecewise_cuda_graph_disabled_model_archs, configs/model_config.py:1558@v0.5.12)"})
		}
	}
	return out
}

// sglangDecodeGraphs states --cuda-graph-max-bs as the decode graphs' largest batch, the setting
// later releases split it into (cuda_graph_hook.py:79@v0.5.22). The sizes under it are the pin's.
func sglangDecodeGraphs(fs []runFact) []runFact {
	for i := range fs {
		if fs[i].Key == "cuda_graph_max_bs" {
			fs[i].Key = "cuda_graph_max_bs_decode"
		}
	}
	return fs
}

// sglangLaunchValues turns the two arguments that SGLang rescales under attention data parallelism back into the values it was
// launched with, where the cell holds the server's log of its arguments. SGLang writes that log after it has divided the prefill
// chunk by the ranks and multiplied the schedule conservativeness by 0.3 (_handle_data_parallelism, server_args.py:2933-2936@v0.5.11,
// :5605-5609@v0.5.16), and the engine does both again to a launch.
func (c *scoreCell) sglangLaunchValues(fs []runFact) []runFact {
	attentionDP := func(f runFact) bool { return f.Key == "enable_dp_attention" && f.Value == true }
	if c.DP < 2 || !strings.HasSuffix(c.ServerArgs.Source, sglangResolvedLog) || !slices.ContainsFunc(fs, attentionDP) {
		return fs
	}
	for i := range fs {
		switch chunk, whole := asIntAny(fs[i].Value); {
		case fs[i].Key == "chunked_prefill_size" && whole && chunk > 0:
			fs[i].Value = chunk * c.DP
		case fs[i].Key == "schedule_conservativeness":
			if v, err := strconv.ParseFloat(fmt.Sprint(fs[i].Value), 64); err == nil {
				fs[i].Value = math.Round(v/0.3*1e6) / 1e6
			}
		default:
			continue
		}
		fs[i].Source += " (as launched; the log holds the value a rank uses)"
	}
	return fs
}

// sglangWithoutDeepGEMM states the block-FP8 linears' backend of a server run with SGLANG_ENABLE_JIT_DEEPGEMM off on Blackwell:
// auto falls to FlashInfer's TRT-LLM products there (layers/quantization/fp8_utils.py _dispatch_auto_backend@c4af57ff).
func (c *scoreCell) sglangWithoutDeepGEMM(fs []runFact, src string) []runFact {
	const variable, field = "SGLANG_ENABLE_JIT_DEEPGEMM", "fp8_gemm_runner_backend"
	on, set := c.ServerArgs.Env[variable]
	stated := func(f runFact) bool { return f.Key == field && f.Value != "auto" }
	if hw := strings.ToLower(c.Hardware); !set || score.Text(on) != "0" && score.Text(on) != "false" ||
		!strings.HasPrefix(strings.TrimPrefix(hw, "g"), "b") || slices.ContainsFunc(fs, stated) {
		return fs
	}
	fs = slices.DeleteFunc(fs, func(f runFact) bool { return f.Key == field })
	return append(fs, runFact{Key: field, Value: "flashinfer_trtllm", Source: src + " (" + variable + "=0, fp8_utils.py _dispatch_auto_backend@c4af57ff)"})
}

// sglangServerFacts are the cell's server launch as facts, by the field names of the port.
func (c *scoreCell) sglangServerFacts() ([]runFact, error) {
	if c.ServerArgs == nil {
		return nil, nil
	}
	src := "server_args " + c.ServerArgs.Source
	fs, err := sglangArgvFacts(c.ServerArgs.Argv, src)
	if err != nil {
		return nil, fmt.Errorf("cell %s: server_args: %w", c.ID, err)
	}
	fs = c.sglangWithoutDeepGEMM(c.sglangLaunchValues(sglangDecodeGraphs(c.sglangPrefillGraphDisabled(fs, src))), src)
	for _, k := range scoreSortedKeys(c.ServerArgs.Env) {
		fs = append(fs, runFact{Key: k, Env: true, Value: c.ServerArgs.Env[k], Source: src})
	}
	return fs, nil
}

// launchBackends are the kernels' backends the cell's SGLang launch names.
func (c *scoreCell) launchBackends() map[string]any {
	fs, err := c.sglangServerFacts()
	if err != nil {
		return nil
	}
	out := map[string]any{}
	for _, f := range fs {
		if !f.Env && strings.HasSuffix(f.Key, "_backend") {
			out[f.Key] = f.Value
		}
	}
	return out
}

// sglangArgvFacts reads an SGLang launch's flags as argparse does at the pin: --name value,
// --name=value, and a bare store_true flag; a value is kept as the text the flag receives (a JSON
// flag such as --model-loader-extra-config is one string field, not a mapping); a number or a
// boolean literal is read as one. Aliases are mapped to their field (sglangFlagAliases).
func sglangArgvFacts(argv []string, source string) ([]runFact, error) {
	var out []runFact
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		if !strings.HasPrefix(a, "--") {
			return nil, fmt.Errorf("unexpected argument %q", a)
		}
		name, val, hasVal := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		if !hasVal && i+1 < len(argv) && !strings.HasPrefix(argv[i+1], "--") {
			val, hasVal = argv[i+1], true
			i++
		}
		key, src := strings.ReplaceAll(name, "-", "_"), source
		if al, ok := sglangFlagAliases[key]; ok {
			key, src = al.field, source+" ("+al.why+")"
		}
		var v any = true
		if hasVal {
			v = val
			if n, err := strconv.Atoi(val); err == nil {
				v = n
			} else if f, err := strconv.ParseFloat(val, 64); err == nil {
				v = f
			} else if val == "true" || val == "false" {
				v = val == "true"
			}
		}
		out = append(out, runFact{Key: key, Value: v, Source: src})
	}
	return out, nil
}

// sglangDPAttention: the cell runs SGLang's attention data parallelism (--attn-dp-size > 1 within
// --tp): its GPUs are --tp, not tp x dp.
func (c *scoreCell) sglangDPAttention() bool {
	return c.Engine == "sglang" && c.EnableDPAttention && c.DP > 1
}

// poolParallel is the pool's parallel block for the cell: for SGLang attention data parallelism the
// group's tensor width (tp / attn_dp_size) and the group count.
func (c *scoreCell) poolParallel() map[string]any {
	tp := c.TP
	if c.sglangDPAttention() {
		tp = c.TP / c.DP
	}
	return map[string]any{"tp": tp, "pp": c.PP, "dp": c.DP, "enable_expert_parallel": c.EnableExpertParallel}
}

// sglangDerived compares a fact the SGLang port derives from the pool with the derivation
// (engines/sglang/lower/pool.go): tp_size = tp x dp, ep_size = tp_size under expert parallelism.
// ok is false for a field this does not know.
func sglangDerived(field string, t *translation, f runFact) (score.Entry, bool) {
	e := score.Entry{Key: f.entryKey(), Run: score.Text(f.Value), Source: f.Source}
	n, isInt := asIntAny(f.Value)
	tp, _ := asIntAny(t.Parallel["tp"])
	dp, _ := asIntAny(t.Parallel["dp"])
	ep, _ := t.Parallel["enable_expert_parallel"].(bool)
	var want int
	switch field {
	case "tp_size":
		want = tp * dp
	case "ep_size":
		if !ep {
			want = 1
		} else {
			want = tp * dp
		}
	default:
		return e, false
	}
	e.BLIS, e.Knob = strconv.Itoa(want), "scenario pool.parallel (engines/sglang/lower/pool.go: tp_size = tp x dp; ep_size = tp_size when enable_expert_parallel)"
	if isInt && n == want {
		e.Class = score.ClassIdentical
	} else {
		e.Class, e.Reason = score.ClassMismatch, "the pool's derived "+field+" differs from the run's"
	}
	return e, true
}

func asIntAny(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if x == float64(int(x)) {
			return int(x), true
		}
	case string:
		n, err := strconv.Atoi(x)
		return n, err == nil
	}
	return 0, false
}

// resolvedFact is a reviewed code-analysis classification of a run fact the port has no knob for
// (derived_settings.yaml resolved_facts): the value the run states is what the pin resolves when it
// is unstated, or it does not change a step for this model.
type resolvedFact struct {
	Key       string   `yaml:"key"`
	Value     any      `yaml:"value"`
	Class     string   `yaml:"class"`
	Reason    string   `yaml:"reason"`
	Citations []string `yaml:"citations"`
}

// classifyResolved replaces a blocking entry of a fact a resolved_facts rule names (same key and
// value) with the rule's class and reason.
func (c *scoreCell) classifyResolved(d *score.Diff) {
	for i := range d.Entries {
		e := &d.Entries[i]
		if !e.Blocks() {
			continue
		}
		for _, r := range c.resolvedFacts {
			if r.Key == e.Key && score.Text(r.Value) == e.Run {
				e.Class, e.Reason, e.Gap = r.Class, r.Reason+" ("+strings.Join(r.Citations, "; ")+")", ""
				break
			}
		}
	}
}

// staticBatchVariant is the static-batch case label (the test's variant, one_batch_server
// --run-name): it selects the measured row and states no setting of the server.
func (c *scoreCell) staticBatchVariant() (score.Entry, bool) {
	v, ok := c.Settings["variant"]
	if !ok || c.protocol() != protoStaticBatch {
		return score.Entry{}, false
	}
	return score.Entry{Key: "client.variant", Run: score.Text(v), Class: score.ClassIrrelevant, Source: "cells",
		Reason: "the test case's label (ModelLaunchSettings.variant, one_batch_server --run-name): it names the measured row; the server is configured by server_args"}, true
}

// acceptanceOf is the cell's measured accept length (tokens per verification, the bonus token
// included): the median of its rows' positive acc_length, 0 when none states one.
func acceptanceOf(rows []score.Row) float64 {
	var xs []float64
	for _, r := range rows {
		if v := r.Metrics["acc_length"]; v != nil && *v > 0 && !r.FloorOnly {
			xs = append(xs, *v)
		}
	}
	if len(xs) == 0 {
		return 0
	}
	sort.Float64s(xs)
	if len(xs)%2 == 1 {
		return xs[len(xs)/2]
	}
	return (xs[len(xs)/2-1] + xs[len(xs)/2]) / 2
}

// speculativeServer: the server launch states a speculative algorithm.
func (c *scoreCell) speculativeServer() bool {
	if c.ServerArgs == nil {
		return false
	}
	for _, a := range c.ServerArgs.Argv {
		if strings.HasPrefix(a, "--speculative-algorithm") {
			return true
		}
	}
	return false
}
