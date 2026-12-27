package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// releaseScenario writes gpt-oss-120b on one H200 with the engine settings given, and returns its directory and file.
func releaseScenario(t *testing.T, settings string) (dir, name string) {
	t.Helper()
	const fixture = "gpt-oss-120b-h200-fp4-vllm-tp1-cfg3.yaml"
	raw, err := os.ReadFile(filepath.Join("..", "testdata", "kernel", "direct", fixture))
	if err != nil {
		t.Fatal(err)
	}
	doc := strings.Replace(string(raw), "    engine:\n", "    engine:\n"+settings, 1)
	if !strings.Contains(doc, settings) {
		t.Fatal("the fixture has no engine block")
	}
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, fixture), []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, fixture
}

// metricsText is a Result's metrics section, as text.
func metricsText(t *testing.T, stdout string) string {
	t.Helper()
	var r struct {
		Metrics yaml.Node `yaml:"metrics"`
	}
	if err := yaml.Unmarshal([]byte(stdout), &r); err != nil || r.Metrics.Kind == 0 {
		t.Fatalf("the Result has no metrics: %v", err)
	}
	b, err := yaml.Marshal(&r.Metrics)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// GIVEN a deployment that names vLLM v0.13.0 WHEN it runs THEN the run is the one whose settings and command line state that
// release's layers and defaults, not the pin's, and a replay of its trace gives the same metrics.
func TestRunOfANamedVLLMRelease(t *testing.T) {
	run := func(settings string, more ...string) string {
		dir, name := releaseScenario(t, settings)
		stdout, stderr, err := runKernelCLI(t, append([]string{"run", "--scenarios", dir, "--scenario", name, "--rate", "4", "--num-requests", "30", "--seed", "3"}, more...)...)
		if err != nil {
			t.Fatalf("%v\n%s", err, lastLines(stderr, 5))
		}
		return metricsText(t, stdout)
	}
	trace := filepath.Join(t.TempDir(), "run")
	const release = "      vllm_build: v0.13.0\n"
	named := run(release, "--trace-output", trace)
	if stated := run("      vllm_build: gpt-oss-v0.16\n      enable_extensible_kv_cache: false\n      async_scheduling: false\n", "--renderer-num-workers", "1"); named != stated {
		t.Error("the named release does not run as its settings stated one by one")
	}
	if named == run("") {
		t.Error("the named release runs as the pin")
	}
	dir, name := releaseScenario(t, release)
	stdout, stderr, err := runKernelCLI(t, "replay", "--trace-header", trace+".yaml", "--trace-data", trace+".csv", "--scenarios", dir, "--scenario", name, "--seed", "3")
	if err != nil {
		t.Fatalf("%v\n%s", err, lastLines(stderr, 5))
	}
	if metricsText(t, stdout) != named {
		t.Error("the replay's metrics are not the run's")
	}
}
