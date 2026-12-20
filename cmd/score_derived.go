package cmd

// The derived settings of the e2e cells (e2e/derived_settings.yaml, --derived): engine settings
// the cells files leave to the engine but BLIS needs stated, each derived from the engine code at
// the version that ran, facts BLIS has no field for (named as deviations), and cells that cannot
// be scored. Applied as run_e2e.py apply_derived applied them; a rule applies to every cell whose
// model matches (when it names one) and whose id matches id_regex.

import (
	"bytes"
	"fmt"
	"github.com/inference-sim/inference-sim/sim/score"
	"os"
	"regexp"

	"gopkg.in/yaml.v3"
)

type derivedRule struct {
	Model        string         `yaml:"model"`
	IDRegex      string         `yaml:"id_regex"`
	BlockSize    int            `yaml:"block_size"`
	Backend      any            `yaml:"backend"`
	BackendCites any            `yaml:"backend_citations"`
	PinDiffers   bool           `yaml:"pin_differs"`
	PinBlockSize int            `yaml:"pin_block_size"`
	Settings     map[string]any `yaml:"settings"`
	Unexpressed  []derivedNote  `yaml:"unexpressed"`
	Reason       string         `yaml:"reason"`
	Derivation   any            `yaml:"derivation"`
	Citations    any            `yaml:"citations"`
	Facts        []resolvedFact `yaml:"facts"`
	re           *regexp.Regexp
}

type derivedSettings struct {
	BlockSize       []*derivedRule `yaml:"block_size"`
	NotScoreable    []*derivedRule `yaml:"not_scoreable"`
	Settings        []*derivedRule `yaml:"settings"`
	NamedDeviations []*derivedRule `yaml:"named_deviations"`
	// ResolvedFacts classify run facts the port has no knob for, by code analysis (score_sglang.go).
	ResolvedFacts []*derivedRule `yaml:"resolved_facts"`
}

// recipeOnlySettings are settings only the step recipe reads (BLIS has no engine field for them):
// they never enter the scenario. sampling is the client's request sampling, which the manifest
// records as client.sampling.
var recipeOnlySettings = []string{"sampling"}

// derivedNote is one named deviation of derived_settings.yaml, justified entry by entry
// (DESIGN_R4 8.5): its class in the config diff and the reason. Translated names the manifest
// keys that, when the translation carries them (expressed or identical), state the same fact,
// so the note is superseded by the translated entries.
type derivedNote struct {
	Note       string   `yaml:"note"`
	Class      string   `yaml:"class"`
	Reason     string   `yaml:"reason"`
	Gap        string   `yaml:"gap"`
	Translated []string `yaml:"translated"`
}

// UnmarshalYAML takes the mapping form; a bare string is refused, since every named deviation
// must carry its class and reason.
func (n *derivedNote) UnmarshalYAML(v *yaml.Node) error {
	type plain derivedNote
	if v.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: a named deviation is a mapping with note, class and reason", v.Line)
	}
	var p plain
	b, err := yaml.Marshal(v)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return fmt.Errorf("line %d: %w", v.Line, err)
	}
	*n = derivedNote(p)
	switch n.Class {
	case score.ClassIrrelevant, score.ClassUnexpressible:
	default:
		return fmt.Errorf("line %d: class %q: a named deviation is irrelevant or unexpressible", v.Line, n.Class)
	}
	if n.Note == "" || n.Reason == "" {
		return fmt.Errorf("line %d: a named deviation needs note and reason", v.Line)
	}
	return nil
}

func loadDerived(path string) (*derivedSettings, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var d derivedSettings
	if err := dec.Decode(&d); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, rs := range [][]*derivedRule{d.BlockSize, d.NotScoreable, d.Settings, d.NamedDeviations, d.ResolvedFacts} {
		for _, r := range rs {
			if r.re, err = regexp.Compile(r.IDRegex); err != nil {
				return nil, fmt.Errorf("%s: id_regex %q: %w", path, r.IDRegex, err)
			}
			for _, f := range r.Facts {
				if (f.Class != score.ClassIdentical && f.Class != score.ClassIrrelevant) || f.Key == "" || f.Reason == "" || len(f.Citations) == 0 {
					return nil, fmt.Errorf("%s: id_regex %q: a resolved fact needs key, class identical or irrelevant, reason and citations", path, r.IDRegex)
				}
			}
		}
	}
	return &d, nil
}

func (r *derivedRule) matches(c *scoreCell, needModel bool) bool {
	if (needModel || r.Model != "") && r.Model != c.Model {
		return false
	}
	return r.re.MatchString(c.ID)
}

// apply states the derived settings on the cell (run_e2e.py apply_derived).
func (d *derivedSettings) apply(c *scoreCell) {
	if c.Settings == nil {
		c.Settings = map[string]any{}
	}
	if c.derivedKeys == nil {
		c.derivedKeys = map[string]string{}
	}
	for _, r := range d.BlockSize {
		if _, set := c.Settings["block_size"]; r.matches(c, true) && !set {
			c.Settings["block_size"] = r.BlockSize
			c.derivedKeys["block_size"] = r.IDRegex
			if r.PinDiffers {
				c.Unexpressed = append(c.Unexpressed, fmt.Sprintf("block_size %d is the run's; the pin would resolve %d", r.BlockSize, r.PinBlockSize))
			}
		}
	}
	for _, r := range d.Settings {
		if !r.matches(c, false) {
			continue
		}
		for k, v := range r.Settings {
			if _, set := c.Settings[k]; !set {
				c.Settings[k] = v
				c.derivedKeys[k] = r.IDRegex
			}
		}
	}
	for _, r := range d.NamedDeviations {
		if r.matches(c, false) {
			c.derivedNotes = append(c.derivedNotes, r.Unexpressed...)
		}
	}
	for _, r := range d.ResolvedFacts {
		if r.matches(c, false) {
			c.resolvedFacts = append(c.resolvedFacts, r.Facts...)
		}
	}
	for _, r := range d.NotScoreable {
		if r.matches(c, false) {
			c.notScoreable = r.Reason
		}
	}
	for _, k := range recipeOnlySettings {
		if v, ok := c.Settings[k]; ok && k == "sampling" {
			c.sampling = v
		}
		delete(c.Settings, k)
	}
}
