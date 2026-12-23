package cmd

// run --anchor and replay --anchor: predict a setup from a measurement of another one. The
// anchor document names a Result, the simulation of the setup that was measured, and states the
// measured figures. Each prediction is the measured value times the change BLIS simulates between
// the two setups, so a cost both simulations misjudge by the same factor cancels.

import (
	"fmt"
	"math"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/result"
)

// anchorPath is --anchor: an anchor document, or "".
var anchorPath string

// anchorKind is the kind an anchor document states.
const anchorKind = "Anchor"

// anchorDocument is the file --anchor names.
type anchorDocument struct {
	Kind string `yaml:"kind"`
	// Result is the BLIS Result of the measured setup; a relative path is relative to this file.
	Result string `yaml:"result"`
	// Source says where the measurement comes from.
	Source string `yaml:"source"`
	// Measured holds the measured figures by metric identifier, in the metric's unit.
	Measured map[string]float64 `yaml:"measured"`
}

func registerAnchorFlag(cmd *cobra.Command) {
	cmd.Flags().StringVar(&anchorPath, "anchor", "",
		"Predict this setup from a measurement of another setup of the same model: a YAML file with kind: Anchor, result: (the Result "+
			"BLIS wrote for the measured setup), source: and measured: {metric: value}. The Result's anchored section holds measured value "+
			"x simulated change for each metric; its metrics section is unchanged")
}

// readAnchor reads the anchor document at path and the Result it names; "" reads nothing.
func readAnchor(path string) (*anchorDocument, *result.Anchored, error) {
	if path == "" {
		return nil, nil, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	var doc anchorDocument
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&doc); err != nil {
		return nil, nil, err
	}
	if doc.Kind != anchorKind || doc.Result == "" || doc.Source == "" || len(doc.Measured) == 0 {
		return nil, nil, fmt.Errorf("an anchor document states kind: %s, result, source and at least one measured metric", anchorKind)
	}
	if !filepath.IsAbs(doc.Result) {
		doc.Result = filepath.Join(filepath.Dir(path), doc.Result)
	}
	return &doc, &result.Anchored{Source: doc.Source}, nil
}

// applyAnchor fills r.Anchored from the anchor document at path; without one it does nothing.
func applyAnchor(r *result.Result, path string) error {
	doc, a, err := readAnchor(path)
	if err != nil || doc == nil {
		return err
	}
	raw, err := os.ReadFile(doc.Result)
	if err != nil {
		return err
	}
	var from result.Result
	if err := result.Unmarshal(raw, &from); err != nil {
		return fmt.Errorf("%s is not a Result this build reads: %w", doc.Result, err)
	}
	// Another model or engine changes what the simulation gets wrong, so nothing cancels.
	if x, y := from.Input.Scenario.Model, r.Input.Scenario.Model; x != y {
		return fmt.Errorf("the measured setup serves %s and this run %s: an anchor must be of the same model", x, y)
	}
	if from.Engine.Kind != r.Engine.Kind {
		return fmt.Errorf("the measured setup runs %s and this run %s: an anchor must be of the same engine", from.Engine.Kind, r.Engine.Kind)
	}
	// Both simulations must come from one simulator, or the ratio mixes a code change into the setup's change.
	if from.Revisions.Simulator != r.Revisions.Simulator || from.Engine.Commit != r.Engine.Commit {
		return fmt.Errorf("%s was written by another build of BLIS: simulate the measured setup again with this one", doc.Result)
	}
	a.Anchor = result.Reference{Name: from.Name, SHA256: bytesDigest(raw)}
	a.Figures = make(map[string]result.AnchoredFigure, len(doc.Measured))
	for _, id := range sortedMapKeys(doc.Measured) {
		was, ok1 := from.Metrics[id]
		now, ok2 := r.Metrics[id]
		if !ok1 || !ok2 {
			return fmt.Errorf("measured metric %q is not reported by both runs", id)
		}
		m, ratio := doc.Measured[id], now.Value/was.Value
		if !(m > 0) || math.IsInf(m, 0) || !(ratio > 0) || math.IsInf(ratio, 0) {
			return fmt.Errorf("metric %q: measured %v, simulated %v then %v: each must be positive", id, m, was.Value, now.Value)
		}
		a.Figures[id] = result.AnchoredFigure{Measured: m, Ratio: ratio, Value: m * ratio}
	}
	r.Anchored = a
	return nil
}
