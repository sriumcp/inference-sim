// Original to blis-sglang.

package blissglang

import (
	"compress/gzip"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/kernelimpls"
)

// kernel_impls_layered.json is the coverage table of the layered cost model for SGLang c4af57ff:
// every primitive the pinned release launches on H200 (sm_90a) and B200 (sm_100a), one row per
// (selection, library, variant, architecture), written by engines/vllm/kernels/gen_kernel_impls.py
// coverage from kernels/coverage.json (kernels/BASIS.md says how). No run reads it. SGLang records
// no kernel names at the pin, so the selections are held to the server arguments SGLang resolves
// (the oracle's server-args cases) and to the backends its logs name.

const (
	sglLayeredTable = "kernel_impls_layered.json"
	sglCoverage     = "kernels/coverage.json"
	sglFacts        = "../../substrate/registry/kernelfacts"
)

var sglArchs = map[[2]int]string{{9, 0}: "sm_90a", {10, 0}: "sm_100a"}

type sglCoverageRow struct {
	Primitive    []string `json:"primitive"`
	Selection    string   `json:"selection"`
	Library      string   `json:"library"`
	Variant      string   `json:"variant"`
	Archs        []string `json:"archs"`
	FactsVariant string   `json:"facts_variant"`
}

type sglCoverageDoc struct {
	Engine struct {
		Commit string `json:"commit"`
	} `json:"engine"`
	Archs     []string         `json:"archs"`
	Rows      []sglCoverageRow `json:"rows"`
	Libraries []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"libraries"`
}

func loadSglCoverage(t *testing.T) (*kernelimpls.Table, sglCoverageDoc) {
	t.Helper()
	tab, err := kernelimpls.Load(sglLayeredTable)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(sglCoverage)
	if err != nil {
		t.Fatal(err)
	}
	var cov sglCoverageDoc
	if err := json.Unmarshal(b, &cov); err != nil {
		t.Fatal(err)
	}
	return tab, cov
}

// The table is a KernelImplTable of this release, and every input row is in it on each of its
// architectures; every lowered primitive has a row on both.
func TestTheSGLangLayeredTableHoldsEveryCoverageRow(t *testing.T) {
	tab, cov := loadSglCoverage(t)
	if tab.Engine.Kind != "sglang" || tab.Engine.Commit != cov.Engine.Commit {
		t.Fatalf("table engine %s %s, coverage input %s", tab.Engine.Kind, tab.Engine.Commit, cov.Engine.Commit)
	}
	have := map[[3]string]bool{}
	prims := map[[2]string]bool{}
	for _, r := range tab.Implementations {
		have[[3]string{r.Selection, r.Variant, r.TargetArch}] = true
		prims[[2]string{r.Primitive, r.TargetArch}] = true
	}
	for _, c := range cov.Rows {
		archs := c.Archs
		if len(archs) == 0 {
			archs = cov.Archs
		}
		for _, a := range archs {
			if !have[[3]string{c.Selection, c.Variant, a}] {
				t.Errorf("%s (%s) on %s is not in the table", c.Selection, c.Variant, a)
			}
		}
	}
	for _, p := range []string{"attention.prefill", "attention.decode", "gemm", "moe.grouped_gemm", "recurrent.update",
		"elementwise", "gather", "all_reduce", "all_gather", "reduce_scatter", "all2all"} {
		for _, a := range sglArchs {
			if !prims[[2]string{p, a}] {
				t.Errorf("no row prices %s on %s", p, a)
			}
		}
	}
}

// A binary row cited to kernel facts names a facts group that exists for its library version.
func TestSGLangBinaryRowsHaveTheirKernelFacts(t *testing.T) {
	_, cov := loadSglCoverage(t)
	// The facts files (substrate/registry/kernelfacts): (library, version, variant, arch) of each group.
	have := map[[4]string]bool{}
	files, _ := filepath.Glob(filepath.Join(sglFacts, "*.json.gz"))
	for _, f := range files {
		raw, err := os.Open(f)
		if err != nil {
			t.Fatal(err)
		}
		z, err := gzip.NewReader(raw)
		if err != nil {
			t.Fatal(err)
		}
		var ff struct {
			Library string `json:"library"`
			Version string `json:"version"`
			Groups  []struct {
				Variant string `json:"variant"`
				Arch    string `json:"arch"`
			} `json:"groups"`
		}
		err = json.NewDecoder(z).Decode(&ff)
		_ = raw.Close() // read only
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range ff.Groups {
			have[[4]string{ff.Library, ff.Version, g.Variant, g.Arch}] = true
		}
	}
	version := map[string]string{}
	for _, l := range cov.Libraries {
		version[l.Name] = l.Version
	}
	n := 0
	for _, c := range cov.Rows {
		if c.FactsVariant == "" {
			continue
		}
		archs := c.Archs
		if len(archs) == 0 {
			archs = cov.Archs
		}
		for _, a := range archs {
			n++
			if !have[[4]string{c.Library, version[c.Library], c.FactsVariant, a}] {
				t.Errorf("%s: no kernel facts for %s %s %s on %s", c.Selection, c.Library, version[c.Library], c.FactsVariant, a)
			}
		}
	}
	if n == 0 {
		t.Fatal("no row is cited to kernel facts")
	}
}

// selects reports whether a row's selection names the server argument and its value.
func selects(selection, arg, value string) bool {
	return strings.Contains(selection, arg) && regexp.MustCompile(`(^|[\s,(])`+regexp.QuoteMeta(value)+`([\s,):]|$)`).MatchString(selection)
}

func rowSelects(rows []*kernelimpls.Implementation, arch, arg, value string) bool {
	return slices.ContainsFunc(rows, func(r *kernelimpls.Implementation) bool {
		return r.TargetArch == arch && selects(r.Selection, arg, value)
	})
}

var sglSelectionArgs = []string{"attention_backend", "moe_runner_backend", "fp8_gemm_runner_backend",
	"linear_attn_backend", "sampling_backend", "moe_a2a_backend"}

// Every value SGLang resolves for a kernel-selecting server argument, over the oracle's cases on
// SM90 and SM100, has a row on that architecture that names it, unless SGLang's ModelRunner refuses
// to build that attention backend (config.CheckAttentionBackendBuild, #3168): then no kernel runs.
func TestEveryBackendSGLangResolvesHasARow(t *testing.T) {
	tab, _ := loadSglCoverage(t)
	rows := make([]*kernelimpls.Implementation, len(tab.Implementations))
	for i := range tab.Implementations {
		rows[i] = &tab.Implementations[i]
	}
	raw, err := os.Open("config/testdata/serverargs.json.gz")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	z, err := gzip.NewReader(raw)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(z)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct {
			Name     string            `json:"name"`
			Chip     config.Chip       `json:"chip"`
			Model    config.ModelFacts `json:"model_facts"`
			Resolved map[string]any    `json:"resolved"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, c := range doc.Cases {
		arch, ok := sglArchs[c.Chip.Capability]
		if !ok || c.Resolved == nil {
			continue
		}
		backend, _ := c.Resolved["attention_backend"].(string)
		if config.CheckAttentionBackendBuild(backend, backend, c.Chip, c.Model) != nil {
			continue
		}
		for _, arg := range sglSelectionArgs {
			v, _ := c.Resolved[arg].(string)
			if v == "" {
				continue
			}
			checked++
			// SGLang resolves the TRT-LLM runner for MXFP8 experts on SM90, where FlashInfer builds no kernel for it;
			// the lowering refuses the server (lower/pool.go expertsKernel).
			if arch == "sm_90a" && arg == "moe_runner_backend" && v == "flashinfer_trtllm" && c.Resolved["quantization"] == "mxfp8" {
				continue
			}
			if !rowSelects(rows, arch, arg, v) {
				t.Errorf("%s: SGLang resolves %s=%s on %s; no row selects it", c.Name, arg, v, arch)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no oracle case resolves a backend on SM90 or SM100")
	}
}

// The backends SGLang's own logs report near the pin have rows: InferenceX server logs of SGLang
// v1.0.0 on H200 (log sha256 19c9da7bd28961b26d877703ec2b4ba77c54a8b953480a7154b04ae26738bc28) and
// SGLang's nightly CI on 8-gpu-h200 at 0ebfaa35 (job 139262304367). Selection words only.
func TestEveryBackendSGLangLogsAtThePinHasARow(t *testing.T) {
	tab, _ := loadSglCoverage(t)
	rows := make([]*kernelimpls.Implementation, len(tab.Implementations))
	for i := range tab.Implementations {
		rows[i] = &tab.Implementations[i]
	}
	for _, e := range []struct{ arg, value string }{
		{"attention_backend", "flashinfer"}, {"linear_attn_backend", "triton"}, {"linear_attn_backend", "flashinfer"},
		{"moe_runner_backend", "auto"}, {"fp8_gemm_runner_backend", "auto"}, {"all-reduce fusion, backend", "trtllm"},
		{"attention_backend", "fa3"}, {"attention_backend", "dsa"}, {"moe_runner_backend", "deep_gemm"},
		{"moe_runner_backend", "flashinfer_cutlass"}, {"moe_a2a_backend", "deepep"},
	} {
		if !rowSelects(rows, "sm_90a", e.arg, e.value) {
			t.Errorf("SGLang's H200 logs name %s %s; no sm_90a row selects it", e.arg, e.value)
		}
	}
}
