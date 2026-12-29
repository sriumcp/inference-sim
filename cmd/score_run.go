package cmd

// `blis score` runs its cells in-process: each cell is one `blis replay` of the cell's documents,
// executed through the replay command in this process (no process per cell), with the Result and
// the client chunk gaps handed back directly (resultSink, sim.SetExpGapsSink). The catalog and
// registry are opened once per process (runData) and every cell's engines are built over them;
// the engine field list is read once per engine kind.
//
// The CLI keeps its options in package variables, so one process runs one cell at a time: before
// each cell every option of the replay command is reset to its default. Cells run in parallel in
// worker processes, each a `blis score --sims-only` over its share of the cells (score_command.go).
// A cell's metrics depend on the cell alone, never on the worker, the share or the order
// (TestScore_InProcessRunsAreIndependentOfOrder), so the score is byte-identical at any --jobs.

import (
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"
	"github.com/spf13/pflag"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/fields"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"

	sim "github.com/inference-sim/inference-sim/sim"
	"github.com/inference-sim/inference-sim/sim/score"
)

// Pricing cores (DESIGN_R4 D4). standard is today's kernel; expstep prices every vLLM step from a
// step IR (--exp-step-ir, round 3's pure-Go step path); layered is the deployment field
// pricing: {core: layered}.
const (
	coreStandard = "standard"
	coreExpStep  = "expstep"
	coreLayered  = "layered"
)

var scoreCores = []string{coreStandard, coreExpStep, coreLayered}

// cellSim is one cell's run under one core: what `blis score --sims-only` prints, one JSON line.
type cellSim struct {
	ID   string    `json:"id"`
	Core string    `json:"core"`
	Sim  score.Sim `json:"sim"`
	// Problems are departures from the cell's request list (a request that did not complete or
	// ran other lengths than its targets). Diff is the cell's config diff (DESIGN_R4 8.5).
	Problems []string    `json:"problems,omitempty"`
	Diff     *score.Diff `json:"diff,omitempty"`
	WallS    float64     `json:"wall_s"`
	// FastPath is the cell's run's fast-path report (the Result's runtime.fast_path), and
	// Simulator the build that ran it (revisions.simulator): a harness reads both (slowerRuns).
	FastPath  *result.FastPath `json:"fast_path,omitempty"`
	Simulator string           `json:"simulator,omitempty"`
}

// scoreFatal is the panic a fatal log becomes while a cell runs in-process.
type scoreFatal struct{ msg string }

// fieldLists caches the engine field list per engine kind (the list is the engine's, the same
// for every scenario of that engine and release).
var fieldLists = map[string]fields.FieldList{}

func cellFieldList(c *scoreCell, dir string) (fields.FieldList, error) {
	if l, ok := fieldLists[c.Engine]; ok {
		return l, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fields.FieldList{}, err
	}
	data, err := runData()
	if err != nil {
		return fields.FieldList{}, err
	}
	// The engine is built from a scenario: the cell's own deployment with every setting and no
	// env (an env var the engine does not model is refused at load), else the bare deployment
	// (run_e2e.py prepare's two trials), else the bare deployment given nearly all the GPU's memory
	// and a short context, for a model the engine's own defaults leave no room for, else the backends its launch
	// names, for a checkpoint the defaults do not serve. The list is the same for every scenario of the engine.
	roomy := map[string]any{"mem_fraction_static": 0.99}
	if c.Engine == "vllm" {
		roomy = map[string]any{"gpu_memory_utilization": 0.99, "max_model_len": 4096}
	}
	var errs []error
	for _, settings := range []map[string]any{c.flatSettings(), nil, roomy, c.launchBackends()} {
		t := &translation{Engine: settings, Parallel: c.poolParallel()}
		scn, err := c.scenarioDoc(t, "", coreStandard)
		if err != nil {
			return fields.FieldList{}, err
		}
		p := filepath.Join(dir, "fields-"+c.ID+".yaml")
		if err := os.WriteFile(p, scn, 0o644); err != nil {
			return fields.FieldList{}, err
		}
		l, err := engineFieldList(p, data, 0)
		if err == nil {
			fieldLists[c.Engine] = l
			return l, nil
		}
		errs = append(errs, err)
	}
	return fields.FieldList{}, errors.Join(errs...)
}

// primeFieldLists reads each engine's field list from the first cell of the whole cells file
// that builds one, so that every worker, whatever its share, filters the same settings.
func primeFieldLists(cells []*scoreCell, dir string) {
	for _, c := range cells {
		if _, ok := fieldLists[c.Engine]; !ok {
			_, _ = cellFieldList(c, dir)
		}
	}
}

// resetReplayOptions sets every option of the replay command back to its default, as a fresh
// process has it.
func resetReplayOptions() error {
	var err error
	reset := func(f *pflag.Flag) {
		if err != nil {
			return
		}
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			def := strings.TrimSuffix(strings.TrimPrefix(f.DefValue, "["), "]")
			var vals []string
			if def != "" {
				vals = strings.Split(def, ",")
			}
			err = sv.Replace(vals)
		} else if e := f.Value.Set(f.DefValue); e != nil {
			err = fmt.Errorf("option --%s: resetting to %q: %w", f.Name, f.DefValue, e)
		}
		f.Changed = false
	}
	replayCmd.Flags().VisitAll(reset)
	replayCmd.InheritedFlags().VisitAll(reset)
	return err
}

// runCellOnce runs one cell under one core in this process.
func runCellOnce(c *scoreCell, core, workDir, stepIR string) (out cellSim) {
	t0 := time.Now()
	out = cellSim{ID: c.ID, Core: core}
	defer func() { out.WallS = math.Round(time.Since(t0).Seconds()*1000) / 1000 }()
	fail := func(err error) cellSim { // the work directory is named alike in every worker
		out.Sim = score.Sim{Error: strings.ReplaceAll(err.Error(), workDir, "<work>")}
		return out
	}
	if c.notScoreable != "" {
		out.Sim = score.Sim{Skipped: c.notScoreable}
		return out
	}
	if core == coreExpStep && c.Engine != "vllm" {
		out.Sim = score.Sim{Skipped: "the expstep core prices vLLM steps only"}
		return out
	}
	if core == coreExpStep && stepIR == "" {
		out.Sim = score.Sim{Skipped: "no step IR for this cell (--step-ir)"}
		return out
	}
	list, ok := fieldLists[c.Engine]
	if !ok {
		var err error
		if list, err = cellFieldList(c, workDir); err != nil {
			return fail(err)
		}
	}
	dir := filepath.Join(workDir, core, c.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(err)
	}
	t, scnName, logs, err := c.translateCell(list, dir, core)
	if err != nil {
		return fail(err)
	}
	out.Diff = &t.Diff
	args, scored, err := c.writeDocs(dir, scnName, t, core, stepIR)
	if err != nil {
		return fail(err)
	}
	res, gaps, err := executeReplay(append(args, scoreDataArgs...))
	for try := 0; err != nil && try < 8; try++ {
		// The port refuses a written setting by name: take it back, classify it with the
		// port's message, and run again. Any other refusal fails the cell.
		if !t.rejectRefused(err.Error()) {
			break
		}
		if _, werr := c.writeScenario(dir, t, core); werr != nil {
			return fail(werr)
		}
		res, gaps, err = executeReplay(append(args, scoreDataArgs...))
	}
	if err != nil {
		for i := range t.Diff.Entries {
			t.Diff.Entries[i].Reason = strings.ReplaceAll(t.Diff.Entries[i].Reason, workDir, "<work>")
		}
		return fail(err)
	}
	if res.Runtime != nil {
		out.FastPath = res.Runtime.FastPath
	}
	out.Simulator = res.Revisions.Simulator
	t.Diff.Add(c.resultEntries(res, logs)...)
	t.Diff.Sort()
	for i := range t.Diff.Entries { // the work directory is named alike in every worker
		e := &t.Diff.Entries[i]
		e.Reason, e.BLIS = strings.ReplaceAll(e.Reason, workDir, "<work>"), strings.ReplaceAll(e.BLIS, workDir, "<work>")
	}
	sm, problems := c.metricsOf(res, scored, gaps)
	out.Problems = problems
	out.Sim = score.Sim{Metrics: sm}
	return out
}

// executeReplay runs `blis replay <args>` in this process and returns its Result and the
// client chunk gaps of every completed request.
func executeReplay(args []string) (res *result.Result, gaps map[string][]int64, err error) {
	if err := resetReplayOptions(); err != nil {
		return nil, nil, err
	}
	gaps = map[string][]int64{}
	std := logrus.StandardLogger()
	exit, level, out := std.ExitFunc, std.GetLevel(), std.Out
	var fatalMsg string
	hook := &fatalHook{msg: &fatalMsg}
	std.AddHook(hook)
	std.ExitFunc = func(int) { panic(scoreFatal{fatalMsg}) }
	resultSink = func(r *result.Result) { res = r }
	sim.SetExpGapsSink(func(id string, _ sim.Phase, g []int64) { gaps[id] = g })
	defer func() {
		std.ExitFunc, resultSink = exit, nil
		std.SetLevel(level)
		std.SetOutput(out)
		removeHook(std, hook)
		sim.SetExpGapsSink(nil)
		if p := recover(); p != nil {
			if f, ok := p.(scoreFatal); ok {
				err = fmt.Errorf("blis replay refused the cell: %s", f.msg)
			} else {
				err = fmt.Errorf("blis replay panicked: %v", p)
			}
			res = nil
		}
	}()
	rootCmd.SetArgs(args)
	if e := rootCmd.Execute(); e != nil {
		return nil, nil, e
	}
	if res == nil {
		return nil, nil, fmt.Errorf("blis replay produced no Result")
	}
	return res, gaps, nil
}

type fatalHook struct{ msg *string }

func (h *fatalHook) Levels() []logrus.Level {
	return []logrus.Level{logrus.FatalLevel, logrus.PanicLevel}
}
func (h *fatalHook) Fire(e *logrus.Entry) error {
	*h.msg = e.Message
	return nil
}

func removeHook(l *logrus.Logger, h logrus.Hook) {
	hooks := logrus.LevelHooks{}
	for lvl, hs := range l.Hooks {
		for _, x := range hs {
			if x != h {
				hooks[lvl] = append(hooks[lvl], x)
			}
		}
	}
	l.ReplaceHooks(hooks)
}

// metricsOf turns the Result's request rows into the benchmark client's metrics (run_e2e.py
// metrics_of): a serving cell's metrics per phase and their median over phases, or a static
// batch's.
func (c *scoreCell) metricsOf(res *result.Result, scored map[int]scoredReq, gaps map[string][]int64) (*score.SimMetrics, []string) {
	var problems []string
	done := map[string]result.RequestRow{}
	for _, r := range res.RequestRows {
		if r.Fate == result.FateCompleted {
			done[r.ID] = r
		}
	}
	if c.DurationS > 0 {
		return c.timedMetrics(res), problems
	}
	ids := make([]int, 0, len(scored))
	for rid := range scored {
		ids = append(ids, rid)
	}
	sort.Ints(ids)
	byPhase := map[string][]score.Request{}
	for _, rid := range ids {
		s := scored[rid]
		id := "request_" + strconv.Itoa(rid)
		r, ok := done[id]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s (%s #%d) did not complete", id, s.Phase, s.Index))
			continue
		}
		if r.PromptTokens != s.Input || r.OutputTokens != s.Output {
			problems = append(problems, fmt.Sprintf("%s ran %d/%d, targets %d/%d", id, r.PromptTokens, r.OutputTokens, s.Input, s.Output))
		}
		var e2e int64
		if r.E2EUs != nil {
			e2e = *r.E2EUs
		}
		byPhase[s.Phase] = append(byPhase[s.Phase], score.Request{ID: id, Phase: s.Phase, ArrivalUs: r.ArrivalUs,
			TTFTUs: r.TTFTUs, TPOTUs: r.TPOTUs, E2EUs: e2e, PromptTokens: r.PromptTokens, OutputTokens: r.OutputTokens,
			CachedTokens: r.CachedLocalTokens, GapsUs: gaps[id]})
	}
	if c.protocol() == protoStaticBatch {
		rows := byPhase["main"]
		if len(rows) == 0 {
			return nil, append(problems, "no request of the batch completed")
		}
		start := rows[0].ArrivalUs
		for _, r := range rows {
			if r.ArrivalUs < start {
				start = r.ArrivalUs
			}
		}
		return &score.SimMetrics{Values: score.StaticBatch(rows, start, c.ISL, c.OSL)}, problems
	}
	phases := map[string]score.PhaseServing{}
	sm := &score.SimMetrics{Phases: map[string]score.Values{}}
	for ph, rows := range byPhase {
		p := score.Serving(rows, c.GPUs)
		if score.BaseSource(c.Measured.Source) == score.SourceConfigIQ {
			p = score.GuideLLMServing(rows, c.GPUs) // the dataset's client is GuideLLM, not vllm bench
		}
		phases[ph] = p
		sm.Phases[ph] = p.Values
	}
	sm.Values = score.OverPhases(phases, score.ServingMetrics)
	if c.protocol() == protoClosed {
		sm.Phases = nil
	}
	return sm, problems
}

// timedMetrics are GuideLLM's metrics of a run that stops at a time: every request that completed
// by then counts, whichever stream sent it, and the throughput is their tokens over the whole run.
// A request in flight at the stop is cancelled and does not count.
func (c *scoreCell) timedMetrics(res *result.Result) *score.SimMetrics {
	var rows []score.Request
	for _, r := range res.RequestRows {
		if r.Fate != result.FateCompleted || r.E2EUs == nil {
			continue
		}
		rows = append(rows, score.Request{ID: r.ID, Phase: "main", ArrivalUs: r.ArrivalUs, TTFTUs: r.TTFTUs, TPOTUs: r.TPOTUs,
			E2EUs: *r.E2EUs, PromptTokens: r.PromptTokens, OutputTokens: r.OutputTokens, CachedTokens: r.CachedLocalTokens})
	}
	p := score.GuideLLMServing(rows, c.GPUs)
	p.DurationS = c.DurationS
	tput := float64(p.OutputTokens) / c.DurationS / float64(c.GPUs)
	p.Values[score.OutputTputPerGPU] = &tput
	return &score.SimMetrics{Values: p.Values}
}
