package llmd

import (
	"slices"
	"strings"

	sigsyaml "sigs.k8s.io/yaml"
)

// choosingPlugins are the plugins of an EndpointPickerConfig that only choose between endpoints:
// they score the candidates, count what the scores need, and pick the best. None filters a
// candidate out, holds a request or refuses one, so with one candidate each leaves it chosen.
var choosingPlugins = []string{"active-request-scorer", "inflight-load-producer", "max-score-picker", "single-profile-handler"}

// onlyChoosesBetweenEndpoints reports whether the router these flags configure does nothing but
// choose between the pool's endpoints: the default configuration, or the default pool with a
// config text that names only choosingPlugins, each at its default parameters, and sets nothing
// else. A pool of one endpoint leaves such a router one answer.
func onlyChoosesBetweenEndpoints(flags []string) bool {
	defaults := DefaultEPPFlags()
	if len(flags) == 0 || slices.Equal(flags, defaults) {
		return true
	}
	if len(flags) != len(defaults)+1 || !slices.Equal(flags[:len(defaults)], defaults) {
		return false
	}
	text, ok := strings.CutPrefix(flags[len(defaults)], "--config-text=")
	if !ok {
		return false
	}
	var cfg struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Plugins    []struct {
			Type string `json:"type"`
		} `json:"plugins"`
		SchedulingProfiles []struct {
			Name    string `json:"name"`
			Plugins []struct {
				PluginRef string  `json:"pluginRef"`
				Weight    float64 `json:"weight"`
			} `json:"plugins"`
		} `json:"schedulingProfiles"`
	}
	// Strict: a field not listed above (parameters, a feature gate, flow control) may do more.
	if err := sigsyaml.UnmarshalStrict([]byte(text), &cfg); err != nil {
		return false
	}
	if cfg.Kind != "EndpointPickerConfig" || len(cfg.Plugins) == 0 || len(cfg.SchedulingProfiles) != 1 {
		return false
	}
	for _, p := range cfg.Plugins {
		if !slices.Contains(choosingPlugins, p.Type) {
			return false
		}
	}
	return true
}
