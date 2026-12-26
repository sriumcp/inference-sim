package cmd

// `blis diagnose` traces the error of measured runs to the kind of cost that causes it. It runs
// every cell as simulated and once more with each kind of cost of the layered core raised by one
// factor, through the same workers as `blis score`, and hands the errors and responses to
// sim/diagnose, which holds the method.

import (
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/sim/diagnose"
	"github.com/inference-sim/inference-sim/sim/score"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/coefficient"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/theta"
	"github.com/inference-sim/inference-sim/substrate/load"
)

// diagnoseMetrics are the metrics whose errors are traced, with the difference two runs of one
// setup typically show (public InferenceX runs at neighbouring loads).
var diagnoseMetrics = []struct {
	key   string
	noise float64
	rate  bool // higher is faster: the error enters with its sign reversed
}{
	{score.MedianTTFTms, 0.039, false},
	{score.MedianTPOTms, 0.015, false},
	{score.OutputTputPerGPU, 0.015, true},
}

// diagnoseStep is the factor each cost is raised by to see how the metrics respond.
const diagnoseStep = 1.1

// diagnoseKeys are the cell fields --by can group on.
var diagnoseKeys = map[string]func(*scoreCell) string{
	"model":    func(c *scoreCell) string { return c.Model },
	"engine":   func(c *scoreCell) string { return c.Engine },
	"version":  func(c *scoreCell) string { return fmt.Sprint(c.Version) },
	"hardware": func(c *scoreCell) string { return c.Hardware },
	"source":   func(c *scoreCell) string { return c.Measured.Source },
	"gpus":     func(c *scoreCell) string { return fmt.Sprint(c.GPUs) },
	"isl":      func(c *scoreCell) string { return fmt.Sprint(c.ISL) },
}

var (
	diagnoseBy   []string
	diagnoseCmdV = struct {
		cells, derived string
		measured       []string
		jobs           int
	}{}
)

var diagnoseCmd = &cobra.Command{
	Use:   "diagnose",
	Short: "Trace the error of measured runs to the kind of cost that causes it",
	Long: "Print one JSON document that says, for each group of measured runs, which kind of cost explains the " +
		"simulator's error: " + strings.Join(costNames(), ", ") + ". Each cell runs once as it is and once with each cost raised " +
		"by 10%, on the layered core. A cost that is wrong by one factor leaves errors in proportion to those responses, " +
		"so the best match names the suspect and the factor that would repair it.\n\n" +
		"The verdict of a group is traced, ambiguous (another cost explains the errors nearly as well), unexplained (no " +
		"single cost does: look for an input the record lacks or work the analysis missed), or at the noise floor. " +
		"Groups are listed with the largest error to win first. A suspect is not yet a cause: confirm it in the engine's " +
		"source, a kernel timing or a server log before changing anything, and never on held-out cells, which are refused.\n\n" +
		"--cells, --measured and --derived are those of `blis score`.",
	Args:         cobra.NoArgs,
	SilenceUsage: true,
	RunE:         func(cmd *cobra.Command, _ []string) error { return runDiagnose(cmd.OutOrStdout(), cmd.ErrOrStderr()) },
}

func init() {
	diagnoseCmd.Flags().StringVar(&diagnoseCmdV.cells, "cells", "", "the cells file of the measured runs")
	diagnoseCmd.Flags().StringArrayVar(&diagnoseCmdV.measured, "measured", nil, "measured data: a vLLM CI perf-eval directory or a rows JSON file (repeatable)")
	diagnoseCmd.Flags().StringVar(&diagnoseCmdV.derived, "derived", "", "derived settings applied to the cells (e2e/derived_settings.yaml)")
	diagnoseCmd.Flags().IntVar(&diagnoseCmdV.jobs, "jobs", 0, "worker processes running cells (default GOMAXPROCS)")
	diagnoseCmd.Flags().StringSliceVar(&diagnoseBy, "by", []string{"model", "engine", "hardware"}, "the cell fields that form a group: "+strings.Join(sortedFieldNames(), ", "))
	registerDataFlags(diagnoseCmd)
	rootCmd.AddCommand(diagnoseCmd)
}

func sortedFieldNames() []string {
	var ks []string
	for k := range diagnoseKeys {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func costNames() []string {
	var ns []string
	for _, c := range theta.Costs() {
		ns = append(ns, c.String())
	}
	return ns
}

// diagnoseReport is the command's document.
type diagnoseReport struct {
	Metrics []string           `json:"metrics"`
	Noise   []float64          `json:"noise"`
	Groups  []diagnose.Group   `json:"groups"`
	Left    []diagnoseLeftCell `json:"left_out,omitempty"`
}

// diagnoseLeftCell is a cell that could not be used, and why.
type diagnoseLeftCell struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

func runDiagnose(w, human io.Writer) error {
	if diagnoseCmdV.cells == "" || len(diagnoseCmdV.measured) == 0 {
		return fmt.Errorf("diagnose: --cells and --measured name the measured runs")
	}
	for _, k := range diagnoseBy {
		if diagnoseKeys[k] == nil {
			return fmt.Errorf("--by: %q is not one of %s", k, strings.Join(sortedFieldNames(), ", "))
		}
	}
	cells, err := loadScoreCells(diagnoseCmdV.cells, diagnoseCmdV.derived)
	if err != nil {
		return err
	}
	for _, c := range cells {
		if c.Split.Role == "heldout" {
			return fmt.Errorf("cell %s is held out: tracing its error would use its measured speeds to change the simulator", c.ID)
		}
	}
	rows, err := loadMeasured(diagnoseCmdV.measured, cells)
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp("", "blis-diagnose-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(work) }()
	arms, err := simulateRaisedCosts(cells, work)
	if err != nil {
		return err
	}
	rep := diagnoseReport{}
	for _, m := range diagnoseMetrics {
		rep.Metrics, rep.Noise = append(rep.Metrics, m.key), append(rep.Noise, m.noise)
	}
	var runs []diagnose.Run
	for i, c := range cells {
		r, reason := diagnoseRun(c, rows[c.ID], i, arms)
		if reason != "" {
			rep.Left = append(rep.Left, diagnoseLeftCell{c.ID, reason})
			continue
		}
		runs = append(runs, r)
	}
	if rep.Groups, err = diagnose.Diagnose(runs, diagnose.Options{Costs: costNames(), Noise: rep.Noise}); err != nil {
		return err
	}
	if _, err := io.WriteString(human, diagnosisTable(rep)); err != nil {
		return err
	}
	return scoreWriteJSON(w, rep)
}

// simulateRaisedCosts runs the cells as they are (key "") and with each cost raised. Each arm is a
// registry overlay that holds that cost's coefficients only, so an arm differs from the base run in
// that cost and in nothing else.
func simulateRaisedCosts(cells []*scoreCell, work string) (map[string][]cellSim, error) {
	data, err := load.Open(dataOptions())
	if err != nil {
		return nil, err
	}
	// The workers are `blis score` processes: they read the command's options from these variables.
	scoreCellsPath, scoreMeasuredPaths, scoreDerived = diagnoseCmdV.cells, diagnoseCmdV.measured, diagnoseCmdV.derived
	scoreSplitFlag, scoreBaseline = "dev", coreLayered
	overlays := registryOverlays
	defer func() { registryOverlays = overlays }()
	jobs := diagnoseCmdV.jobs
	if jobs <= 0 {
		jobs = runtime.GOMAXPROCS(0)
	}
	jobs = min(jobs, len(cells))
	arms := map[string][]cellSim{}
	for _, arm := range append([]string{""}, costNames()...) {
		registryOverlays = overlays
		if arm != "" {
			dir := filepath.Join(work, "raise-"+arm)
			if err := writeRaisedCost(data, arm, dir); err != nil {
				return nil, err
			}
			registryOverlays = append(append([]string(nil), overlays...), dir)
		}
		if arms[arm], err = runScoreWorkers(cells, []string{coreLayered}, jobs, filepath.Join(work, "run-"+arm)); err != nil {
			return nil, fmt.Errorf("diagnose: cost %q: %w", arm, err)
		}
	}
	return arms, nil
}

// writeRaisedCost writes a registry overlay in which the named cost is higher by diagnoseStep. The
// host's work is priced partly by the θ sets and partly by the host-overhead set both cores share.
func writeRaisedCost(data *load.Data, name, dir string) error {
	for _, c := range theta.Costs() {
		if c.String() != name {
			continue
		}
		for _, s := range data.LayeredSets() {
			if err := writeOverlaySet(theta.Raise(s, c, diagnoseStep), filepath.Join(dir, "coefficients", "layered")); err != nil {
				return err
			}
		}
		if c != theta.CostHost {
			return nil
		}
		shared, err := data.CoefficientSet(hostOverheadSet)
		if err != nil {
			return err
		}
		up := &coefficient.Set{Kind: shared.Kind, Name: shared.Name}
		for _, e := range shared.Coefficients {
			if strings.HasPrefix(e.Name, "host_") {
				up.Coefficients = append(up.Coefficients, e.Scaled(diagnoseStep))
			}
		}
		return writeOverlaySet(up, filepath.Join(dir, "coefficients"))
	}
	return fmt.Errorf("diagnose: no cost %q", name)
}

// hostOverheadSet is the registry's set of host times that both cores read.
const hostOverheadSet = "cost-model-host-overheads"

func writeOverlaySet(s *coefficient.Set, dir string) error {
	if s == nil {
		return nil
	}
	b, err := yaml.Marshal(s)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, s.Name+".yaml"), b, 0o644)
}

// diagnoseRun is cell i's errors and responses, or the reason it has none.
func diagnoseRun(c *scoreCell, rows []score.Row, i int, arms map[string][]cellSim) (diagnose.Run, string) {
	var ms []score.Metric
	for _, m := range diagnoseMetrics {
		ms = append(ms, score.Metric{Key: m.key})
	}
	measured := score.Cell{ID: c.ID, Source: c.Measured.Source, Rows: rows}.Measured(ms)
	var group []string
	for _, k := range diagnoseBy {
		group = append(group, diagnoseKeys[k](c))
	}
	r := diagnose.Run{ID: c.ID, Group: strings.Join(group, "/"), Response: map[string][]float64{}}
	for _, arm := range append([]string{""}, costNames()...) {
		s := arms[arm][i]
		if s.Sim.Metrics == nil {
			return r, "not simulated: " + s.Sim.Error + s.Sim.Skipped
		}
		if s.Diff != nil && !s.Diff.Scoreable() {
			return r, "not like for like: " + s.Diff.Reason()
		}
		for _, m := range diagnoseMetrics {
			from, scale := measured[m.key], 1.0
			if arm != "" {
				from, scale = arms[""][i].Sim.Metrics.Values[m.key], 1/math.Log(diagnoseStep)
			}
			to := s.Sim.Metrics.Values[m.key]
			if from == nil || to == nil || !(*from > 0) || !(*to > 0) {
				return r, "no " + m.key
			}
			d := scale * math.Log(*to / *from)
			if m.rate {
				d = -d
			}
			if arm == "" {
				r.Error = append(r.Error, d)
			} else {
				r.Response[arm] = append(r.Response[arm], d)
			}
		}
	}
	return r, ""
}

// diagnosisTable is the groups as a table for a reader.
func diagnosisTable(rep diagnoseReport) string {
	w := &strings.Builder{}
	pct := func(xs []float64) string {
		var s []string
		for _, x := range xs {
			s = append(s, fmt.Sprintf("%.1f", 100*x))
		}
		return strings.Join(s, "/")
	}
	fmt.Fprintf(w, "Median error in percent: %s\n", strings.Join(rep.Metrics, "/"))
	for _, g := range rep.Groups {
		s := g.Suspects[0]
		fmt.Fprintf(w, "%-44s %4d runs  %-16s %s", g.Name, g.Runs, pct(g.Before), g.Verdict)
		if g.Verdict == diagnose.Traced || g.Verdict == diagnose.Ambiguous {
			fmt.Fprintf(w, ": %s x%.2f leaves %s", s.Cost, s.Factor, pct(g.After))
		}
		if g.Verdict == diagnose.Ambiguous && len(g.Suspects) > 1 {
			fmt.Fprintf(w, "; or %s x%.2f", g.Suspects[1].Cost, g.Suspects[1].Factor)
		}
		fmt.Fprintln(w)
	}
	if len(rep.Left) > 0 {
		fmt.Fprintf(w, "%d cells left out (see left_out)\n", len(rep.Left))
	}
	return w.String()
}
