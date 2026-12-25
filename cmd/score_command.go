package cmd

// `blis score`: accuracy scoring of BLIS against measured benchmarks (the invariance
// experiment, substrate/registry/experiments/invariance; DESIGN_R4 section 8.3). The scoring
// itself is sim/score; this file reads the inputs, runs the cells and prints one JSON document.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/inference-sim/inference-sim/sim/score"
)

var (
	scoreKernel        bool
	scoreInputPath     string
	scoreCellsPath     string
	scoreMeasuredPaths []string
	scoreCoresFlag     []string
	scoreBaseline      string
	scoreCandidate     string
	scoreStepIRPath    string
	scoreJobs          int
	scoreOnly          []string
	scoreWorkDir       string
	scoreSimsOnly      bool
	scoreWriteInput    string
	scoreSplitFlag     string
	scoreFreeze        string
	scoreDerived       string
	scoreExpectCommit  string
)

var scoreCmd = &cobra.Command{
	Use:   "score",
	Short: "Score BLIS against measured benchmarks (kernel, step and end-to-end accuracy)",
	Long: "Print one JSON document scoring BLIS against measured data, with the definitions the invariance " +
		"experiment pre-registered (substrate/registry/experiments/invariance: e2e/PREREG3.md, GATES.md).\n\n" +
		"End to end: --cells names a cells file and --measured the measured data (a directory of vLLM CI perf-eval " +
		"responses, or a JSON file of rows {\"cells\": {id: [{commit, date, metrics, floor_only}]}}). Every cell is run " +
		"in-process under each core of --cores (standard: today's kernel; expstep: a step IR per cell from --step-ir; " +
		"layered: the deployment field pricing: {core: layered}), its benchmark client's metrics are computed from the " +
		"Result's request rows, and the errors, pooled statistics, noise floors and gates E1/E2 are reported per source. " +
		"--jobs runs cells in that many worker processes (default GOMAXPROCS); the output is byte-identical at any value. " +
		"--sims-only prints each cell's simulated metrics as JSON lines and scores nothing. --write-input also writes " +
		"the scoring input document, which --input scores again without running anything (its protocol, prereg2 or " +
		"prereg3, selects the definitions).\n\n" +
		"Kernel: --kernel --input names a fit's per-row predictions (breadth/kernel_score.py) and prints the per-family " +
		"table, per-group medians and K1-K3.\n\n" +
		"Like-for-like (DESIGN_R4 8.5): each cell's run manifest (the cells file, --derived, and with --server-logs the " +
		"run's vLLM server logs) is translated into the scenario by the engine's own field list, and every flag, env var, " +
		"note, client fact and selected backend is classified identical, expressed, irrelevant, unexpressible or " +
		"mismatch. A cell with an unexpressible or mismatched entry is reported with its diff and not scored; the " +
		"document's like_for_like section carries every diff and the coverage gaps.\n\n" +
		"Held-out cells are refused unless --split heldout and --freeze name the freeze record.",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runScore(cmd.OutOrStdout())
	},
}

func init() {
	scoreCmd.Flags().BoolVar(&scoreKernel, "kernel", false, "score a kernel fit's rows (with --input)")
	scoreCmd.Flags().StringVar(&scoreInputPath, "input", "", "a scoring input document to score without running (\"-\" reads standard input)")
	scoreCmd.Flags().StringVar(&scoreCellsPath, "cells", "", "the cells file to run and score")
	scoreCmd.Flags().StringArrayVar(&scoreMeasuredPaths, "measured", nil, "measured data: a vLLM CI perf-eval directory or a rows JSON file (repeatable)")
	scoreCmd.Flags().StringSliceVar(&scoreCoresFlag, "cores", []string{coreStandard}, "the pricing cores to run: standard, expstep, layered")
	scoreCmd.Flags().StringVar(&scoreBaseline, "baseline", coreStandard, "the core the gates compare against (today's BLIS)")
	scoreCmd.Flags().StringVar(&scoreCandidate, "candidate", "", "the core under test (default: the last of --cores)")
	scoreCmd.Flags().StringVar(&scoreStepIRPath, "step-ir", "", "JSON map of cell id to step IR file, for the expstep core")
	scoreCmd.Flags().IntVar(&scoreJobs, "jobs", 0, "worker processes running cells (default GOMAXPROCS)")
	scoreCmd.Flags().StringSliceVar(&scoreOnly, "only", nil, "run only these cell ids")
	scoreCmd.Flags().StringVar(&scoreWorkDir, "work-dir", "", "where each cell's documents are written (default a temporary directory, removed after)")
	scoreCmd.Flags().BoolVar(&scoreSimsOnly, "sims-only", false, "print each cell's simulated metrics as JSON lines; score nothing")
	scoreCmd.Flags().StringVar(&scoreWriteInput, "write-input", "", "also write the scoring input document to this file")
	scoreCmd.Flags().StringVar(&scoreSplitFlag, "split", "dev", "dev or heldout: the cells the gates are decided on (PREREG3 amendment 2)")
	scoreCmd.Flags().StringVar(&scoreFreeze, "freeze", "", "the held-out freeze record (required with --split heldout)")
	scoreCmd.Flags().StringVar(&scoreDerived, "derived", "", "derived settings applied to the cells (e2e/derived_settings.yaml)")
	scoreCmd.Flags().StringVar(&scoreServerLogs, "server-logs", "", "a directory of the measured runs' vLLM server logs (server_<record>.log): their engine args and selected backends enter each cell's manifest")
	scoreCmd.Flags().StringVar(&scoreExpectCommit, "expect-commit", "", "refuse to run unless this binary was built, clean, from this commit (a hex prefix of 12 or more)")
	registerDataFlags(scoreCmd)
	rootCmd.AddCommand(scoreCmd)
}

func readInput(path string) ([]byte, error) {
	if path == "-" {
		return io.ReadAll(os.Stdin)
	}
	return os.ReadFile(path)
}

func scoreWriteJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

func runScore(w io.Writer) error {
	if scoreKernel {
		if scoreInputPath == "" {
			return fmt.Errorf("score --kernel: --input names the fit's rows")
		}
		b, err := readInput(scoreInputPath)
		if err != nil {
			return err
		}
		var in score.KernelInput
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&in); err != nil {
			return fmt.Errorf("score --kernel: %w", err)
		}
		rep, err := score.ScoreKernel(&in)
		if err != nil {
			return err
		}
		return scoreWriteJSON(w, rep)
	}
	if scoreInputPath != "" {
		b, err := readInput(scoreInputPath)
		if err != nil {
			return err
		}
		var in score.Input
		if err := json.Unmarshal(b, &in); err != nil {
			return fmt.Errorf("score --input: %w", err)
		}
		return scoreDocument(w, &in, nil)
	}
	if scoreCellsPath == "" {
		return fmt.Errorf("score: name --cells (to run and score), --input (to score a document) or --kernel --input")
	}
	if err := checkBuildCommit(scoreExpectCommit, resultRevisions().Simulator); err != nil {
		return err
	}
	return runScoreCells(w)
}

// scoreOptions resolves the cores, the baseline and the candidate.
func scoreOptions() (score.Options, error) {
	cores := append([]string{}, scoreCoresFlag...)
	for _, c := range cores {
		if !scoreHas(scoreCores, c) {
			return score.Options{}, fmt.Errorf("--cores: %q is not one of %v", c, scoreCores)
		}
	}
	o := score.Options{Cores: cores, Baseline: scoreBaseline, Candidate: scoreCandidate}
	if o.Candidate == "" {
		o.Candidate = cores[len(cores)-1]
	}
	for _, c := range []string{o.Baseline, o.Candidate} {
		if !scoreHas(cores, c) {
			return score.Options{}, fmt.Errorf("--baseline/--candidate %q is not among --cores %v", c, cores)
		}
	}
	return o, nil
}

func scoreHas(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// scoreDocument scores an input document under its protocol.
func scoreDocument(w io.Writer, in *score.Input, notGated map[string]bool) error {
	switch in.Protocol {
	case "prereg2":
		return scoreWriteJSON(w, score.ScorePrereg2(in))
	case "prereg3":
		o, err := scoreOptions()
		if err != nil {
			return err
		}
		if scoreInputPath != "" && len(in.Sims) > 0 { // a stored document names its own cores
			o.Cores = nil
			for _, c := range scoreCores {
				if _, ok := in.Sims[c]; ok {
					o.Cores = append(o.Cores, c)
				}
			}
			if !scoreHas(o.Cores, o.Candidate) {
				o.Candidate = o.Cores[len(o.Cores)-1]
			}
		}
		o.NotGated = notGated
		rep, err := score.ScorePrereg3(in, o)
		if err != nil {
			return err
		}
		return scoreWriteJSON(w, rep)
	}
	return fmt.Errorf("score: input protocol %q is not prereg2 or prereg3", in.Protocol)
}

// runScoreCells runs the cells (in worker processes when --jobs > 1) and scores them.
func runScoreCells(w io.Writer) error {
	cells, err := loadScoreCells(scoreCellsPath, scoreDerived)
	if err != nil {
		return err
	}
	all := cells
	if len(scoreOnly) > 0 {
		var keep []*scoreCell
		for _, c := range cells {
			if scoreHas(scoreOnly, c.ID) {
				keep = append(keep, c)
			}
		}
		if len(keep) != len(scoreOnly) {
			return fmt.Errorf("--only: %d of the %d ids are cells of %s", len(keep), len(scoreOnly), scoreCellsPath)
		}
		cells = keep
	}
	switch scoreSplitFlag {
	case "dev":
		for _, c := range cells {
			if c.Split.Role == "heldout" {
				return fmt.Errorf("cell %s is held out: held-out cells are scored once, with --split heldout --freeze (PREREG3 section 8)", c.ID)
			}
		}
	case "heldout":
		if scoreFreeze == "" {
			return fmt.Errorf("--split heldout needs --freeze: the record of the commit, theta and driver frozen before scoring")
		}
	default:
		return fmt.Errorf("--split %q: dev or heldout", scoreSplitFlag)
	}
	o, err := scoreOptions()
	if err != nil {
		return err
	}
	// The data options are shared with the replay command, whose options are reset before each
	// cell: each cell's replay states them again.
	scoreDataArgs = dataArgs()
	stepIR := map[string]string{}
	if scoreStepIRPath != "" {
		b, err := os.ReadFile(scoreStepIRPath)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &stepIR); err != nil {
			return fmt.Errorf("--step-ir: %w", err)
		}
	}
	for _, c := range cells {
		c.acceptLength = c.AcceptLength
	}
	var rows map[string][]score.Row
	if !scoreSimsOnly && len(scoreMeasuredPaths) == 0 {
		return fmt.Errorf("score: --measured names the measured data (or use --sims-only)")
	}
	if len(scoreMeasuredPaths) > 0 {
		if rows, err = loadMeasured(scoreMeasuredPaths, cells); err != nil {
			return err
		}
		// A speculative cell's run states its own accept length (PREREG3 4.4): a replay input.
		for _, c := range cells {
			if c.mtp() && c.AcceptLength == 0 {
				c.acceptLength = acceptanceOf(rows[c.ID])
			}
		}
	}
	work := scoreWorkDir
	if work == "" {
		if work, err = os.MkdirTemp("", "blis-score-"); err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(work) }()
	}
	jobs := scoreJobs
	if jobs <= 0 {
		jobs = runtime.GOMAXPROCS(0)
	}
	if jobs > len(cells) {
		jobs = len(cells)
	}
	t0 := time.Now()
	var sims []cellSim
	if jobs <= 1 {
		primeFieldLists(all, filepath.Join(work, "fields"))
		for _, c := range cells {
			for _, core := range o.Cores {
				s := runCellOnce(c, core, work, stepIR[c.ID])
				if scoreSimsOnly {
					if err := json.NewEncoder(w).Encode(s); err != nil {
						return err
					}
				}
				sims = append(sims, s)
			}
		}
		if err := warnSlowerRuns(sims); err != nil {
			return err
		}
		if scoreSimsOnly {
			return nil
		}
	} else if sims, err = runScoreWorkers(cells, o.Cores, jobs, work); err != nil {
		return err
	} else if err := warnSlowerRuns(sims); err != nil {
		return err
	}
	if scoreSimsOnly {
		for _, s := range sims {
			if err := json.NewEncoder(w).Encode(s); err != nil {
				return err
			}
		}
		return nil
	}
	fmt.Fprintf(os.Stderr, "blis score: %d cells x %d cores in %.1fs (%d workers)\n", len(cells), len(o.Cores), time.Since(t0).Seconds(), jobs)
	in := buildScoreInput(cells, rows, sims)
	if scoreWriteInput != "" {
		b, err := json.MarshalIndent(in, "", " ")
		if err != nil {
			return err
		}
		if err := os.WriteFile(scoreWriteInput, append(b, '\n'), 0o644); err != nil {
			return err
		}
	}
	notGated := map[string]bool{}
	for _, c := range cells {
		if !c.gated() {
			notGated[c.ID] = true
		}
	}
	return scoreDocument(w, in, notGated)
}

// buildScoreInput assembles the scoring input document, cells and cores in a fixed order.
func buildScoreInput(cells []*scoreCell, rows map[string][]score.Row, sims []cellSim) *score.Input {
	in := &score.Input{Protocol: "prereg3", Split: scoreSplitFlag, Sims: map[string]map[string]score.Sim{}}
	if scoreFreeze != "" {
		if b, err := os.ReadFile(scoreFreeze); err == nil {
			in.Freeze = b
		}
	}
	in.LikeForLike = map[string]*score.Diff{}
	for _, s := range sims { // the diff of the first core that has one (standard first)
		if _, ok := in.LikeForLike[s.ID]; !ok && s.Diff != nil {
			in.LikeForLike[s.ID] = s.Diff
		}
	}
	for _, s := range sims {
		if in.Sims[s.Core] == nil {
			in.Sims[s.Core] = map[string]score.Sim{}
		}
		in.Sims[s.Core][s.ID] = s.Sim
	}
	for _, c := range cells {
		v, _ := json.Marshal(c.Version)
		in.Cells = append(in.Cells, score.Cell{ID: c.ID, Source: c.Measured.Source, Model: c.Model, Version: v,
			TP: c.TP, DP: c.DP, EP: c.EnableExpertParallel, MTP: c.mtp(), BatchSize: c.BatchSize, Rows: rows[c.ID]})
	}
	return in
}

// cellCost estimates a cell's simulated work, to give each worker a similar share.
func cellCost(c *scoreCell) float64 {
	n := float64(c.NumPrompts)
	switch c.protocol() {
	case protoRepetitions:
		n = float64(c.repetitions()) * (n + vllmCIWarmups)
	case protoStaticBatch:
		n = 2 * float64(c.BatchSize)
	}
	return n * float64(c.ISL+c.OSL) / float64(c.DP)
}

// runScoreWorkers shares the cells over jobs worker processes (longest first, each to the least
// loaded worker), each running `blis score --sims-only` over its share in-process, and returns
// every cell's result in cell and core order.
func runScoreWorkers(cells []*scoreCell, cores []string, jobs int, work string) ([]cellSim, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	order := make([]*scoreCell, len(cells))
	copy(order, cells)
	sort.SliceStable(order, func(i, j int) bool { return cellCost(order[i]) > cellCost(order[j]) })
	shares := make([][]string, jobs)
	load := make([]float64, jobs)
	for _, c := range order {
		k := 0
		for i := range load {
			if load[i] < load[k] {
				k = i
			}
		}
		shares[k] = append(shares[k], c.ID)
		load[k] += cellCost(c)
	}
	results := make([][]cellSim, jobs)
	errs := make([]error, jobs)
	var wg sync.WaitGroup
	for k := range shares {
		if len(shares[k]) == 0 {
			continue
		}
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			args := []string{"score", "--sims-only", "--jobs", "1", "--cells", scoreCellsPath,
				"--only", strings.Join(shares[k], ","), "--cores", strings.Join(cores, ","),
				"--work-dir", filepath.Join(work, "w"+strconv.Itoa(k)), "--split", scoreSplitFlag,
				"--baseline", scoreBaseline}
			if scoreCandidate != "" {
				args = append(args, "--candidate", scoreCandidate)
			}
			if scoreStepIRPath != "" {
				args = append(args, "--step-ir", scoreStepIRPath)
			}
			if scoreFreeze != "" {
				args = append(args, "--freeze", scoreFreeze)
			}
			for _, m := range scoreMeasuredPaths { // the rows carry the speculative cells' acceptance
				args = append(args, "--measured", m)
			}
			if scoreDerived != "" {
				args = append(args, "--derived", scoreDerived)
			}
			if scoreServerLogs != "" {
				args = append(args, "--server-logs", scoreServerLogs)
			}
			args = append(args, dataArgs()...)
			cmd := exec.Command(self, args...)
			cmd.Env = append(os.Environ(), "GOMAXPROCS=1")
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Run(); err != nil {
				errs[k] = fmt.Errorf("worker %d (%v): %v: %s", k, shares[k], err, scoreTail(stderr.String(), 10))
				return
			}
			sc := bufio.NewScanner(&stdout)
			sc.Buffer(make([]byte, 1<<20), 1<<26)
			for sc.Scan() {
				var s cellSim
				if err := json.Unmarshal(sc.Bytes(), &s); err != nil {
					errs[k] = fmt.Errorf("worker %d: %w", k, err)
					return
				}
				results[k] = append(results[k], s)
			}
		}(k)
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return nil, e
		}
	}
	byKey := map[string]cellSim{}
	for _, rs := range results {
		for _, s := range rs {
			byKey[s.ID+"\x00"+s.Core] = s
		}
	}
	var out []cellSim
	for _, c := range cells {
		for _, core := range cores {
			s, ok := byKey[c.ID+"\x00"+core]
			if !ok {
				return nil, fmt.Errorf("cell %s core %s: no worker reported it", c.ID, core)
			}
			out = append(out, s)
		}
	}
	return out, nil
}

// scoreDataArgs are this command's data options, stated on every cell's replay.
var scoreDataArgs []string

// dataArgs forwards this command's catalog and registry options to a worker.
func dataArgs() []string {
	var a []string
	if catalogPath != "" {
		a = append(a, "--catalog", catalogPath)
	}
	if registryPath != "" {
		a = append(a, "--registry", registryPath)
	}
	for _, o := range catalogOverlays {
		a = append(a, "--catalog-overlay", o)
	}
	for _, o := range registryOverlays {
		a = append(a, "--registry-overlay", o)
	}
	return a
}

// scoreTail are the last n lines of s.
func scoreTail(s string, n int) string {
	ls := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(ls) > n {
		ls = ls[len(ls)-n:]
	}
	return strings.Join(ls, "\n")
}
