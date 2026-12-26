package cmd

// `blis score`'s cells: the cells file (e2e/cells_*.yaml of the invariance experiment), and the
// documents a cell is run from: its scenario, its workload (a TraceV2 whose rows are the
// benchmark client's requests) and its frame document. The client each cell reproduces is pinned
// to its benchmark's code:
//
//   - closed (InferenceX benchmark_serving.py; `vllm bench serve` closed loop): num_prompts
//     requests at a fixed concurrency, all ready at t0, lengths either constant or the client's
//     numpy-legacy draw (np.random.seed(seed); randint(int(L*r), L+1, n), inputs then outputs);
//     InferenceX utils/bench_serving/benchmark_serving.py sample_random_requests at
//     https://github.com/SemiAnalysisAI/InferenceX/tree/f64d8a1c40e7fedfe9fb18b009fea724ca787a86
//     (its warm-ups run with prefix caching off and leave no state BLIS models).
//   - repetitions (vLLM CI perf-eval lib/run_vllm_bench.sh at
//     https://github.com/vllm-project/perf-eval/tree/a685abb587da83c01640e06256ac1c67a8054cc7,
//     e.g. 8192/1024 at concurrency 128): R repetitions on one server, each 128 warm-ups of
//     request 0's lengths with a unique cache_salt (no hit, but they occupy and evict blocks),
//     then the num_prompts main requests; repetitions 2..R resend repetition 1's prompts
//     (prefix-cache hits). The cell's value is each metric's median over the R main phases.
//   - static-batch (SGLang one_batch_server at
//     https://github.com/sgl-project/sglang/blob/c4af57ff93f301846fa1da4c31f8523c08c7510d/python/sglang/benchmark/one_batch_server.py,
//     L1617-1650 warm-up, L790-850 cache flush, L1050-1140 the timed batch): an untimed warm-up
//     batch of bs requests at input 1024 / output 16, then the bs requests of the case, all sent
//     at once with exactly isl and osl tokens (ignore_eos). Every case starts with /flush_cache;
//     the prompts are random tokens, so the warm-up leaves no prefix hit in BLIS either.
//
// The seed and the stop rule are the frame document's (SIM-19): each cell's frame states its
// seed and stop rule workload_end. The benchmarks' warm-up requests are workload (they load the
// server and its cache), so they are trace phases, and the scored requests are those of the
// main phases; the frame states no measurement warm-up.

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/tools/harness/dplb"

	"github.com/inference-sim/inference-sim/sim"
	"github.com/inference-sim/inference-sim/sim/score"
)

// scoreCell is one cell of a cells file. Every key the files carry is declared, and an unknown
// key is refused (strict parsing, R10).
type scoreCell struct {
	ID                   string   `yaml:"id"`
	Model                string   `yaml:"model"`
	Engine               string   `yaml:"engine"`
	Version              any      `yaml:"version"`
	Hardware             string   `yaml:"hardware"`
	GPUsPerNode          int      `yaml:"gpus_per_node"`
	TP                   int      `yaml:"tp"`
	DP                   int      `yaml:"dp"`
	PP                   int      `yaml:"pp"`
	EnableExpertParallel bool     `yaml:"enable_expert_parallel"`
	EnableDPAttention    bool     `yaml:"enable_dp_attention"`
	Pattern              string   `yaml:"workload"` // the cells file's workload key: static-batch or empty
	BatchSize            int      `yaml:"batch_size"`
	Arrivals             string   `yaml:"arrivals"`
	ISL                  int      `yaml:"isl"`
	OSL                  int      `yaml:"osl"`
	Concurrency          int      `yaml:"concurrency"`
	Rate                 float64  `yaml:"rate"`
	NumPrompts           int      `yaml:"num_prompts"`
	RangeRatio           *float64 `yaml:"range_ratio"`
	// PromptTokenScale is how many tokens the server's tokenizer made of each token the client drew, read
	// from the server log (a client that sends text built from token ids does not control it); 0 is 1.
	PromptTokenScale float64 `yaml:"prompt_token_scale"`
	Seed             int64   `yaml:"seed"`
	Lengths          string  `yaml:"lengths"`
	Warmup           string  `yaml:"warmup"`
	NumWarmups       int     `yaml:"num_warmups"`
	Repetitions      int     `yaml:"repetitions"`
	GPUs             int     `yaml:"gpus"`
	// DurationS and RampUpS are the client's stop time and staggered start (GuideLLM's concurrent
	// profile: max_duration and rampup_duration). A cell that states a duration is measured over
	// the requests that completed by then.
	DurationS float64 `yaml:"duration_s"`
	RampUpS   float64 `yaml:"ramp_up_s"`
	// ISLStdev and OSLStdev are the spread of a timed client's lengths: normal, rounded and held to
	// five standard deviations and at least one token (GuideLLM utils/random.py IntegerRangeSampler).
	ISLStdev    float64        `yaml:"isl_stdev"`
	OSLStdev    float64        `yaml:"osl_stdev"`
	Settings    map[string]any `yaml:"settings"`
	Env         map[string]any `yaml:"env"`
	Unexpressed []string       `yaml:"unexpressed"`
	Measured    scoreMeasured  `yaml:"measured"`
	Split       scoreSplit     `yaml:"split"`
	// Routing is the scenario's routing block (substrate/contracts/spec/routing Pin), passed through:
	// a cell of a model whose per-rank expert load was measured names that profile set here.
	Routing map[string]any `yaml:"routing"`
	// ServerArgs is the server launch of an SGLang cell (score_sglang.go).
	ServerArgs *cellServerArgs `yaml:"server_args"`

	// AcceptLength is a speculative cell's own accept length, read from its server log (a setup fact of
	// the cells whose measured speeds are sealed); 0 when the cell states none.
	AcceptLength float64 `yaml:"accept_length"`
	// AcceptSpread is how much acceptance differs between the cell's requests (--speculative-acceptance-spread);
	// nil takes its model's (acceptSpreadOf).
	AcceptSpread *float64 `yaml:"accept_spread"`

	// resolvedFacts are derived_settings.yaml's code-analysis classifications of run facts the
	// port has no knob for (score_sglang.go).
	resolvedFacts []resolvedFact
	// acceptLength is the run's own logged accept length (acc_length), read from the measured rows
	// of a speculative cell; 0 when unknown.
	acceptLength float64

	// notScoreable is derived_settings.yaml's reason the cell cannot be scored.
	notScoreable string
	// derivedKeys are the settings derived_settings.yaml stated, by the id_regex of the rule.
	derivedKeys map[string]string
	// derivedNotes are derived_settings.yaml's named deviations of the cell.
	derivedNotes []derivedNote
	// sampling is the client's request sampling (derived_settings.yaml), recorded as
	// client.sampling.
	sampling any
}

type scoreMeasured struct {
	Source              string           `yaml:"source"`
	HFModel             string           `yaml:"hf_model"`
	VLLMCommit          string           `yaml:"vllm_commit"`
	RepetitionsPerRow   int              `yaml:"repetitions_per_row"`
	Rows                []map[string]any `yaml:"rows"`
	RowDates            []string         `yaml:"row_dates"`
	Records             []any            `yaml:"records"`
	Runs                []string         `yaml:"runs"`
	Recipes             any              `yaml:"recipes"`
	Client              any              `yaml:"client"`
	Commits             any              `yaml:"commits"`
	CommitDistanceToPin any              `yaml:"commit_distance_to_pin"`
	Dates               any              `yaml:"dates"`
	EngineArgsSha10     any              `yaml:"engine_args_sha10"`
	HeadShas            any              `yaml:"head_shas"`
	Image               any              `yaml:"image"`
	LedgerRole          any              `yaml:"ledger_role"`
	LedgerRoleKey12     any              `yaml:"ledger_role_key12"`
	LedgerUnits         any              `yaml:"ledger_units"`
	Repeats             any              `yaml:"repeats"`
	SameCommitRepeats   map[string]int   `yaml:"same_commit_repeats"`
	SplitRule           any              `yaml:"split_rule"`
	Test                string           `yaml:"test"`
}

type scoreSplit struct {
	Role         string `yaml:"role"`
	Gated        *bool  `yaml:"gated"`
	Architecture string `yaml:"architecture"`
	Rule         string `yaml:"rule"`
	Note         string `yaml:"note"`
	ScoredWhen   string `yaml:"scored_when"`
	// Family is the model family the split holds out or keeps together (PREREG3 section 3 rule 1);
	// Stratum names a cell's reporting stratum (for example mtp-unknown-acceptance). Both are
	// amendment 3's hardware cells' split fields (make_cells_r4.py --hw); the scorer reads neither.
	Family  string `yaml:"family"`
	Stratum string `yaml:"stratum"`
}

// Client protocols.
const (
	protoClosed      = "closed"
	protoRepetitions = "repetitions"
	protoStaticBatch = "static-batch"
)

// vllmCIWarmups is perf-eval run_vllm_bench.sh --num-warmups (PREREG2 section 2).
const vllmCIWarmups = 128

// sglangWarmupISL and sglangWarmupOSL are one_batch_server's warm-up case (L1617-1650).
const sglangWarmupISL, sglangWarmupOSL = 1024, 16

// loadScoreCells reads a cells file, applies its defaults (run_e2e.py load_cells) and, when
// derived names a derived-settings file, its rules.
func loadScoreCells(path, derived string) ([]*scoreCell, error) {
	var rules *derivedSettings
	if derived != "" {
		var err error
		if rules, err = loadDerived(derived); err != nil {
			return nil, err
		}
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var cells []*scoreCell
	if err := dec.Decode(&cells); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	seen := map[string]bool{}
	for _, c := range cells {
		if c.ID == "" || seen[c.ID] {
			return nil, fmt.Errorf("%s: a cell has an empty or duplicate id %q", path, c.ID)
		}
		seen[c.ID] = true
		if c.Engine == "" || c.TP == 0 || c.ISL == 0 || c.OSL == 0 {
			return nil, fmt.Errorf("cell %s: engine, tp, isl and osl are required", c.ID)
		}
		for _, d := range []*int{&c.DP, &c.PP} {
			if *d == 0 {
				*d = 1
			}
		}
		if c.GPUsPerNode == 0 {
			c.GPUsPerNode = 8
		}
		if c.RangeRatio == nil {
			r := 0.8
			c.RangeRatio = &r
		}
		if c.Lengths == "" {
			c.Lengths = "numpy-legacy"
		}
		if c.GPUs == 0 {
			c.GPUs = c.TP * c.DP * c.PP
			if c.sglangDPAttention() { // --tp is the world; the groups are within it
				c.GPUs = c.TP * c.PP
			}
		}
		if rules != nil {
			rules.apply(c)
		}
		switch c.protocol() {
		case protoStaticBatch:
			if c.BatchSize <= 0 {
				return nil, fmt.Errorf("cell %s: a static-batch cell needs batch_size", c.ID)
			}
		default:
			if c.Concurrency <= 0 {
				return nil, fmt.Errorf("cell %s: a serving cell needs concurrency (open-loop rate cells are not supported by blis score)", c.ID)
			}
			if c.NumPrompts == 0 {
				c.NumPrompts = 10 * c.Concurrency
			}
			if c.Lengths != "constant" && c.Lengths != "numpy-legacy" {
				return nil, fmt.Errorf("cell %s: lengths %q: blis score reproduces constant or numpy-legacy client lengths", c.ID, c.Lengths)
			}
		}
	}
	return cells, nil
}

func (c *scoreCell) protocol() string {
	switch {
	case c.Pattern == protoStaticBatch:
		return protoStaticBatch
	case score.BaseSource(c.Measured.Source) == score.SourceVLLMCI:
		return protoRepetitions
	}
	return protoClosed
}

func (c *scoreCell) repetitions() int {
	if c.Repetitions > 0 {
		return c.Repetitions
	}
	if c.Measured.RepetitionsPerRow > 0 {
		return c.Measured.RepetitionsPerRow
	}
	return 3
}

func (c *scoreCell) gated() bool { return c.Split.Gated == nil || *c.Split.Gated }

// mtp: the cell states speculative decoding.
func (c *scoreCell) mtp() bool {
	_, a := c.Settings["speculative"]
	_, b := c.Settings["speculative_config"]
	return a || b || c.speculativeServer()
}

// clientLengths are the client's per-request (input, output) targets in request order.
func (c *scoreCell) clientLengths() ([]int, []int) {
	n := c.NumPrompts
	ins, outs := make([]int, n), make([]int, n)
	if c.Lengths == "constant" {
		for i := range ins {
			ins[i], outs[i] = c.ISL, c.OSL
		}
		return ins, outs
	}
	r := *c.RangeRatio
	mt := score.NewNumpyLegacy(uint32(c.Seed))
	for i := range ins {
		ins[i] = int(mt.Randint(int64(float64(c.ISL)*r), int64(c.ISL)+1))
	}
	for i := range outs {
		outs[i] = int(mt.Randint(int64(float64(c.OSL)*r), int64(c.OSL)+1))
	}
	if c.PromptTokenScale > 0 {
		for i := range ins {
			ins[i] = int(math.Round(float64(ins[i]) * c.PromptTokenScale))
		}
	}
	return ins, outs
}

// scoredReq is a request the score reads: its phase, index within the phase and targets.
type scoredReq struct {
	Phase         string
	Index         int
	Input, Output int
}

var traceColumns = strings.Split("request_id,client_id,tenant_id,slo_class,session_id,round_index,prefix_group,prefix_length,"+
	"streaming,input_tokens,output_tokens,text_tokens,image_tokens,audio_tokens,video_tokens,"+
	"reason_ratio,model,deadline_us,arrival_time_us,first_chunk_time_us,last_chunk_time_us,status", ",")

func traceRow(rid int, session string, in, out int, group string, plen int, phase *string) []string {
	row := []string{strconv.Itoa(rid), "client", "t", "batch", session, "0", group, strconv.Itoa(plen), "true",
		strconv.Itoa(in), strconv.Itoa(out), "0", "0", "0", "0", "0", "", "0", "0", "0", "0", "ok"}
	if phase != nil {
		row = append(row, *phase)
	}
	return row
}

// timedTrace is the trace of a client that stops at a time: one session per stream, whose first
// request is sent at ramp_up * i / streams and each later one when the stream's previous one
// completes (GuideLLM 0.8.1, scheduler/strategies.py ConcurrentStrategy.next_request_time). Each
// session holds more rounds than the duration can complete; the horizon ends the run.
func (c *scoreCell) timedTrace(scored map[int]scoredReq) ([][]string, []string) {
	const fastestTokenS = 0.0015 // no modelled server streams one request faster
	rounds := int(c.DurationS/(float64(c.OSL)*fastestTokenS)) + 2
	draw := sim.NewStream(c.Seed, sim.StreamName{Component: "score", Purpose: "timed-lengths"})
	length := func(mean int, stdev float64) int {
		if stdev <= 0 {
			return mean
		}
		m := float64(mean)
		return int(math.Round(max(1, m-5*stdev, min(m+5*stdev, m+stdev*draw.NormFloat64()))))
	}
	var rows [][]string
	for k := 0; k < c.Concurrency; k++ {
		at := int64(c.RampUpS * 1e6 * float64(k) / float64(c.Concurrency))
		for r := 0; r < rounds; r++ {
			rid := len(rows)
			in, out := length(c.ISL, c.ISLStdev), length(c.OSL, c.OSLStdev)
			row := traceRow(rid, fmt.Sprintf("stream-%d", k), in, out, "", 0, nil)
			row[5], row[18] = strconv.Itoa(r), strconv.FormatInt(at, 10)
			rows = append(rows, row)
			scored[rid] = scoredReq{"main", rid, in, out}
		}
	}
	return rows, []string{"--session-mode", "closed-loop"}
}

type tracePhase struct {
	Name        string `yaml:"name"`
	Start       string `yaml:"start"`
	Concurrency int    `yaml:"concurrency"`
}

// writeTrace writes the cell's TraceV2 (header, data) and returns the scored requests by request
// id, and the replay flags the protocol needs.
func (c *scoreCell) writeTrace(header, data string) (map[int]scoredReq, []string, error) {
	scored := map[int]scoredReq{}
	var rows [][]string
	hdr := "trace_version: 4\ntime_unit: microseconds\nmode: generated\n"
	cols := traceColumns
	var flags []string
	switch c.protocol() {
	case protoClosed:
		if c.DurationS > 0 {
			rows, flags = c.timedTrace(scored)
			break
		}
		ins, outs := c.clientLengths()
		w := c.clientWarmups()
		if w == 0 {
			for i := range ins {
				rows = append(rows, traceRow(i, fmt.Sprintf("main-%d", i), ins[i], outs[i], "", 0, nil))
				scored[i] = scoredReq{"main", i, ins[i], outs[i]}
			}
			flags = []string{"--session-mode", "closed-loop", "--concurrent-sessions", strconv.Itoa(c.Concurrency),
				"--total-sessions", strconv.Itoa(c.NumPrompts)}
			break
		}
		// InferenceX's client sends w copies of request 0 (the same prompt, test_input) through
		// the concurrency semaphore and gathers them before benchmark_start_time
		// (utils/bench_serving/benchmark_serving.py:508-574@29a0b957; w = 2*max_concurrency,
		// benchmarks/benchmark_lib.sh:360). Request 0's prompt is prefix group p0 in both phases,
		// so a prefix cache sees the warm-ups' copy of it.
		wp, mp := "warmup", "main"
		phases := []tracePhase{{wp, "after_drain", c.Concurrency}, {mp, "after_drain", c.Concurrency}}
		rid := 0
		for j := 0; j < w; j++ {
			rows = append(rows, traceRow(rid, fmt.Sprintf("w-%d", j), 0, outs[0], "p0", ins[0], &wp))
			rid++
		}
		for i := range ins {
			if i == 0 {
				rows = append(rows, traceRow(rid, "main-0", 0, outs[0], "p0", ins[0], &mp))
			} else {
				rows = append(rows, traceRow(rid, fmt.Sprintf("main-%d", i), ins[i], outs[i], "", 0, &mp))
			}
			scored[rid] = scoredReq{mp, i, ins[i], outs[i]}
			rid++
		}
		b, err := yaml.Marshal(map[string]any{"phases": phases})
		if err != nil {
			return nil, nil, err
		}
		hdr += string(b)
		cols = append(append([]string{}, traceColumns...), "phase")
		flags = []string{"--session-mode", "fixed"}
	case protoRepetitions:
		ins, outs := c.clientLengths()
		w := c.NumWarmups
		if w == 0 {
			w = vllmCIWarmups
		}
		var phases []tracePhase
		rid := 0
		for k := 1; k <= c.repetitions(); k++ {
			wp, mp := fmt.Sprintf("warmup%d", k), fmt.Sprintf("main%d", k)
			phases = append(phases, tracePhase{wp, "after_drain", c.Concurrency}, tracePhase{mp, "after_drain", c.Concurrency})
			for j := 0; j < w; j++ { // request 0 with a unique cache_salt: a fresh prompt
				rows = append(rows, traceRow(rid, fmt.Sprintf("w%d-%d", k, j), ins[0], outs[0], "", 0, &wp))
				rid++
			}
			for i := range ins { // the whole prompt is prefix group i: repetition k resends repetition 1's
				rows = append(rows, traceRow(rid, fmt.Sprintf("m%d-%d", k, i), 0, outs[i], fmt.Sprintf("prompt-%d", i), ins[i], &mp))
				scored[rid] = scoredReq{mp, i, ins[i], outs[i]}
				rid++
			}
		}
		b, err := yaml.Marshal(map[string]any{"phases": phases})
		if err != nil {
			return nil, nil, err
		}
		hdr += string(b)
		cols = append(append([]string{}, traceColumns...), "phase")
		flags = []string{"--session-mode", "fixed"}
	case protoStaticBatch:
		bs := c.BatchSize
		wp, mp := "warmup", "main"
		phases := []tracePhase{{wp, "after_drain", bs}, {mp, "after_drain", bs}}
		rid := 0
		for j := 0; j < bs; j++ {
			rows = append(rows, traceRow(rid, fmt.Sprintf("w-%d", j), sglangWarmupISL, sglangWarmupOSL, "", 0, &wp))
			rid++
		}
		for i := 0; i < bs; i++ {
			rows = append(rows, traceRow(rid, fmt.Sprintf("m-%d", i), c.ISL, c.OSL, "", 0, &mp))
			scored[rid] = scoredReq{mp, i, c.ISL, c.OSL}
			rid++
		}
		b, err := yaml.Marshal(map[string]any{"phases": phases})
		if err != nil {
			return nil, nil, err
		}
		hdr += string(b)
		cols = append(append([]string{}, traceColumns...), "phase")
		flags = []string{"--session-mode", "fixed"}
	}
	if err := os.WriteFile(header, []byte(hdr), 0o644); err != nil {
		return nil, nil, err
	}
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	if err := w.Write(cols); err != nil {
		return nil, nil, err
	}
	if err := w.WriteAll(rows); err != nil {
		return nil, nil, err
	}
	return scored, flags, os.WriteFile(data, buf.Bytes(), 0o644)
}

// settingAliases are the cells files' shorthand for engine-block paths.
var settingAliases = map[string]string{"cudagraph_mode": "compilation_config.cudagraph_mode"}

// flatSettings are the cell's settings as dotted engine-block paths (run_e2e.py
// normalize_settings).
func (c *scoreCell) flatSettings() map[string]any {
	flat := map[string]any{}
	for k, v := range c.Settings {
		if k == "speculative" {
			if m, ok := v.(map[string]any); ok {
				for sk, sv := range m {
					if sk == "num_spec_tokens" {
						sk = "num_speculative_tokens"
					}
					flat["speculative_config."+sk] = sv
				}
				continue
			}
		}
		if m, ok := v.(map[string]any); ok {
			for sk, sv := range m {
				flat[k+"."+sk] = sv
			}
			continue
		}
		if a, ok := settingAliases[k]; ok {
			k = a
		}
		flat[k] = v
	}
	return flat
}

func scoreSortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func nestPaths(flat map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range scoreSortedKeys(flat) {
		d := out
		parts := strings.Split(k, ".")
		for _, p := range parts[:len(parts)-1] {
			next, ok := d[p].(map[string]any)
			if !ok {
				next = map[string]any{}
				d[p] = next
			}
			d = next
		}
		d[parts[len(parts)-1]] = flat[k]
	}
	return out
}

// scoreCoefficients are the coefficient sets the cells' scenarios name (today's cost model).
var scoreCoefficients = []string{"cost-model-primitives", "cost-model-collectives", "cost-model-host-overheads",
	"cost-model-attention", "cost-model-recurrent", "cost-model-memory"}

// dpRouterFile is the llm-d router configuration a DP cell's ranks are placed by, as vLLM's
// internal DP balancer places them (tools/harness/dplb).
const dpRouterFile = dplb.File

// scenarioDoc is the cell's scenario and deployment (run_e2e.py scenario_doc). core "layered"
// states the deployment's pricing core (DESIGN_R4 D4); standard is the documented default and
// is left unstated so today's scenarios are unchanged.
func (c *scoreCell) scenarioDoc(t *translation, router string, core string) ([]byte, error) {
	engine, env := t.Engine, t.Env
	scn := map[string]any{"kind": "Scenario", "name": c.ID, "engine": map[string]any{"kind": c.Engine}, "model": c.Model,
		"coefficients": scoreCoefficients,
		"cluster":      map[string]any{"hardware": c.Hardware, "nodes": 1, "gpus_per_node": c.GPUsPerNode}}
	eng := nestPaths(engine)
	if len(env) > 0 {
		e := map[string]string{}
		for k, v := range env {
			e[k] = fmt.Sprint(v)
		}
		eng["env"] = e
	}
	pool := map[string]any{"role": "colocated", "nodes": 1,
		"parallel": t.Parallel,
		"engine":   eng}
	if len(c.Routing) > 0 {
		scn["routing"] = c.Routing
	}
	dep := map[string]any{"kind": "Deployment", "name": c.ID, "pools": []any{pool}}
	if router != "" {
		dep["router"] = map[string]any{"endpoint_picker_config": router}
	}
	if core == coreLayered {
		dep["pricing"] = map[string]any{"core": coreLayered}
	}
	a, err := yaml.Marshal(scn)
	if err != nil {
		return nil, err
	}
	b, err := yaml.Marshal(dep)
	if err != nil {
		return nil, err
	}
	return []byte("# GENERATED by blis score from the cells file; experiment-only.\n" + string(a) + "---\n" + string(b)), nil
}

// frameDoc is the cell's frame document: its seed and the stop rule (SIM-19).
func (c *scoreCell) frameDoc() []byte {
	if c.DurationS > 0 {
		return []byte(fmt.Sprintf("kind: Frame\nschema_version: 1\nseed: %d\nstop:\n  rule: horizon\n  horizon_s: %g\n", c.Seed, c.DurationS))
	}
	return []byte(fmt.Sprintf("kind: Frame\nschema_version: 1\nseed: %d\nstop:\n  rule: workload_end\n", c.Seed))
}

// writeScenario writes the cell's scenario from its translation and returns its file name.
func (c *scoreCell) writeScenario(dir string, t *translation, core string) (string, error) {
	router := ""
	if c.DP > 1 && c.Engine == "vllm" {
		router = dpRouterFile
		if err := os.WriteFile(filepath.Join(dir, router), dplb.Config(), 0o644); err != nil {
			return "", err
		}
	}
	scn, err := c.scenarioDoc(t, router, core)
	if err != nil {
		return "", err
	}
	name := c.ID + ".yaml"
	return name, os.WriteFile(filepath.Join(dir, name), scn, 0o644)
}

// writeDocs writes the cell's documents under dir and returns the replay arguments and the
// scored requests. The scenario is the translation's (writeScenario), already written.
func (c *scoreCell) writeDocs(dir, scnName string, t *translation, core, stepIR string) ([]string, map[int]scoredReq, error) {
	frame := filepath.Join(dir, "frame.yaml")
	if err := os.WriteFile(frame, c.frameDoc(), 0o644); err != nil {
		return nil, nil, err
	}
	h, d := filepath.Join(dir, "trace.yaml"), filepath.Join(dir, "trace.csv")
	scored, flags, err := c.writeTrace(h, d)
	if err != nil {
		return nil, nil, err
	}
	args := append([]string{"replay", "--trace-header", h, "--trace-data", d}, flags...)
	args = append(args, "--scenario", scnName, "--scenarios", dir, "--frame", frame, "--timeout", "-1", "--log", "error")
	args = append(args, t.Flags...)
	if c.mtp() && c.acceptLength > 0 {
		// The run's own accept length (PREREG3 4.4): real verification, so realised naturally.
		al := strconv.FormatFloat(c.acceptLength, 'g', 6, 64)
		args = append(args, "--speculative-acceptance-length", al, "--speculative-acceptance-realisation", "natural")
		if spread := c.acceptSpread(); spread > 0 {
			sp := strconv.FormatFloat(spread, 'g', 6, 64)
			args = append(args, "--"+acceptanceSpreadFlag, sp)
			t.Diff.Add(score.Entry{Key: "engine.speculative_acceptance_spread", Run: sp, BLIS: sp, Knob: "replay --" + acceptanceSpreadFlag,
				Class: score.ClassExpressed, Source: "accept statistics in the logs of servers of the model (substrate/registry/experiments/invariance/e2e/accept_spread)"})
		}
		t.Diff.Add(score.Entry{Key: "engine.speculative_acceptance", Run: al + " (the run's own)", BLIS: al,
			Knob: "replay --speculative-acceptance-length, realisation natural", Class: score.ClassExpressed, Source: "server log or measured rows"})
	} else if c.mtp() {
		// BLIS's existing acceptance default (PREREG3 section 4.4): the registry's coding profile,
		// thinking off (the clients send raw completions); never fit to these rows.
		args = append(args, "--speculative-category", "coding", "--speculative-thinking", "off")
		t.Diff.Add(score.Entry{Key: "engine.speculative_acceptance", Run: "the run's own (random-token prompts)", BLIS: "registry coding profile, thinking off",
			Class: score.ClassUnexpressible, Source: "cells", Reason: "the run's acceptance is unknown; the driver states the registry's profile (PREREG3 4.4)",
			Gap: "the run's measured acceptance as a replay input"})
	}
	if core == coreExpStep {
		if stepIR == "" {
			return nil, nil, fmt.Errorf("cell %s: core expstep needs a step IR (--step-ir)", c.ID)
		}
		args = append(args, "--exp-step-ir", stepIR)
	}
	return args, scored, nil
}
