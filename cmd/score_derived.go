package cmd

// The derived settings of the e2e cells (e2e/derived_settings.yaml, --derived): engine settings
// the cells files leave to the engine but BLIS needs stated, each derived from the engine code at
// the version that ran, facts BLIS has no field for (named as deviations), and cells that cannot
// be scored. Applied as run_e2e.py apply_derived applied them; a rule applies to every cell whose
// model matches (when it names one) and whose id matches id_regex.

import (
	"bytes"
	"fmt"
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
	Unexpressed  []string       `yaml:"unexpressed"`
	Reason       string         `yaml:"reason"`
	Derivation   any            `yaml:"derivation"`
	Citations    any            `yaml:"citations"`
	re           *regexp.Regexp
}

type derivedSettings struct {
	BlockSize       []*derivedRule `yaml:"block_size"`
	NotScoreable    []*derivedRule `yaml:"not_scoreable"`
	Settings        []*derivedRule `yaml:"settings"`
	NamedDeviations []*derivedRule `yaml:"named_deviations"`
}

// recipeOnlySettings are settings only the step recipe reads (BLIS has no engine field for them):
// they never enter the scenario.
var recipeOnlySettings = []string{"sampling"}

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
	for _, rs := range [][]*derivedRule{d.BlockSize, d.NotScoreable, d.Settings, d.NamedDeviations} {
		for _, r := range rs {
			if r.re, err = regexp.Compile(r.IDRegex); err != nil {
				return nil, fmt.Errorf("%s: id_regex %q: %w", path, r.IDRegex, err)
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
	for _, r := range d.BlockSize {
		if _, set := c.Settings["block_size"]; r.matches(c, true) && !set {
			c.Settings["block_size"] = r.BlockSize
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
			}
		}
	}
	for _, r := range d.NamedDeviations {
		if r.matches(c, false) {
			for _, u := range r.Unexpressed {
				c.Unexpressed = append(c.Unexpressed, "derived_settings.yaml: "+u)
			}
		}
	}
	for _, r := range d.NotScoreable {
		if r.matches(c, false) {
			c.notScoreable = r.Reason
		}
	}
	for _, k := range recipeOnlySettings {
		delete(c.Settings, k)
	}
}
