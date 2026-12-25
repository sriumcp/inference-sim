// EXPERIMENTAL (DESIGN_R4 §2): where the layered core takes SGLang's host times from.

package cmd

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// hostTimesTimes is a registry overlay whose SGLang host times of the standard core (a request's fixed admission and an
// uncaptured kernel's issue) are factor times the registry's.
func hostTimesTimes(t *testing.T, factor float64) string {
	t.Helper()
	const file = "coefficients/cost-model-host-overheads.yaml"
	b, err := os.ReadFile(filepath.Join("../substrate/registry", file))
	if err != nil {
		t.Fatal(err)
	}
	entry := regexp.MustCompile(`(- (?:host_admission_per_request|host_issue_eager_per_kernel|host_issue_eager_decode_per_kernel):\n\s+value: )([\d.]+)`)
	scaled := entry.ReplaceAllFunc(b, func(m []byte) []byte {
		p := entry.FindSubmatch(m)
		v, err := strconv.ParseFloat(string(p[2]), 64)
		if err != nil {
			t.Fatal(err)
		}
		return strconv.AppendFloat(p[1], factor*v, 'f', -1, 64)
	})
	scaled = regexp.MustCompile(`(?m)^\s+ci95: .*\n`).ReplaceAll(scaled, nil)
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "coefficients"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), scaled, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// GIVEN GLM-5 on SGLang and H200, and a registry whose host times of the standard core are ten times as long
// WHEN a step finishes a prompt outside a captured graph
// THEN the standard core's price rises and the layered core's does not move: it reads its own constants alone.
func TestLayeredSGLangReadsNoHostTimeOfTheStandardCore(t *testing.T) {
	const file = "glm-5-fp8-h200-tp8-sglang.yaml"
	prices := func() (standard, layered time.Duration) {
		_, k, l := sglangLayeredOf(t, file)
		return k.StepTime(prefillBatch(1024)).Overlap, l.StepTime(prefillBatch(1024)).Overlap
	}
	standard, layered := prices()
	registryOverlays = []string{hostTimesTimes(t, 10)}
	t.Cleanup(func() { registryOverlays = nil })
	slowStandard, slowLayered := prices()
	if slowStandard <= standard {
		t.Errorf("standard core: %v with the longer host times, %v without", slowStandard, standard)
	}
	if slowLayered != layered {
		t.Errorf("layered core: %v with the standard core's host times tenfold, %v without", slowLayered, layered)
	}
}
