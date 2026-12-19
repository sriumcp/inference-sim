// Original to blis-vllm.

package blisvllm

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/ianlancetaylor/demangle"

	"github.com/inference-sim/inference-sim/substrate/contracts/spec/kernelimpls"
	"github.com/inference-sim/inference-sim/substrate/kernel/kernelfacts"
)

// kernel_impls_layered.json is the coverage table of the layered cost model: every primitive the
// pinned release launches, one row per (selection, library, variant, architecture), written by
// gen_kernel_impls.py coverage from kernels/coverage.json. No run reads it; these tests hold it to
// the document type and to the evidence of what the release runs.

const (
	layeredTable  = "kernel_impls_layered.json"
	coverageInput = "kernels/coverage.json"
	tritonNames   = "kernels/triton_names.json.gz"
	coverageBasis = "kernels/BASIS.md"
	kernrecH200   = "kernels/kernrec_h200.json.gz"
	kernelFacts   = "../../substrate/registry/kernelfacts"
)

type coverageRow struct {
	Primitive    []string   `json:"primitive"`
	Selection    string     `json:"selection"`
	Library      string     `json:"library"`
	Variant      string     `json:"variant"`
	Archs        []string   `json:"archs"`
	Basis        string     `json:"basis"`
	FactsVariant string     `json:"facts_variant"`
	FactsArch    string     `json:"facts_arch"`
	HashInputs   []string   `json:"hash_inputs"`
	Paths        []string   `json:"paths"`
	Toolkit      string     `json:"toolkit"`
	Estimated    bool       `json:"estimated"`
	SelectedBy   [][]string `json:"selected_by"`
	Kernels      []string   `json:"kernels"`
}

type coverageDoc struct {
	Archs     []string      `json:"archs"`
	Rows      []coverageRow `json:"rows"`
	Libraries []struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	} `json:"libraries"`
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

// The layered table loads through the substrate's strict loader (sorted unique rows, libraries
// and architectures it lists, code hashes that are kernelimpls.CodeHash of each row, citations at
// the release commit), names this release, and is in canonical form.
func TestTheLayeredKernelTableLoadsAndNamesThisRelease(t *testing.T) {
	tab, err := kernelimpls.Load(layeredTable)
	if err != nil {
		t.Fatal(err)
	}
	if tab.Engine.Kind != Kind || tab.Engine.Version != Upstream.Version || tab.Engine.Commit != Upstream.Commit {
		t.Errorf("%s is for %+v; this build models %s %s at %s", layeredTable, tab.Engine, Kind, Upstream.Version, Upstream.Commit)
	}
	raw, err := os.ReadFile(layeredTable)
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := tab.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, canonical) {
		t.Errorf("%s is not in canonical form; regenerate it (kernels/BASIS.md)", layeredTable)
	}
}

// Every coverage row lands in the table once per architecture and primitive it names, and no
// table row is without a coverage row or a Triton group: the generator neither drops nor invents.
func TestEveryCoverageRowIsInTheLayeredTable(t *testing.T) {
	tab, err := kernelimpls.Load(layeredTable)
	if err != nil {
		t.Fatal(err)
	}
	var cov coverageDoc
	readJSON(t, coverageInput, &cov)
	type key struct{ prim, sel, lib, variant, arch string }
	have := map[key]bool{}
	for _, r := range tab.Implementations {
		have[key{r.Primitive, r.Selection, r.Library, r.Variant, r.TargetArch}] = true
	}
	want := map[key]bool{}
	for _, r := range cov.Rows {
		archs := r.Archs
		if len(archs) == 0 {
			archs = cov.Archs
		}
		for _, a := range archs {
			for _, p := range r.Primitive {
				k := key{p, r.Selection, r.Library, r.Variant, a}
				want[k] = true
				if !have[k] {
					t.Errorf("coverage row %s %q %s for %s is not in %s", p, r.Selection, r.Variant, a, layeredTable)
				}
			}
		}
	}
	for k := range have {
		if !want[k] && !strings.HasPrefix(k.variant, "triton.") {
			t.Errorf("%s holds %v, which no coverage row names", layeredTable, k)
		}
	}
}

type factsGroup struct {
	Variant    string   `json:"variant"`
	Arch       string   `json:"arch"`
	CodeHash   string   `json:"code_hash"`
	HashInputs []string `json:"hash_inputs"`
}

type factsFile struct {
	Library string       `json:"library"`
	Version string       `json:"version"`
	Groups  []factsGroup `json:"groups"`
}

func readGzipJSON(t *testing.T, path string, v any) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if err := json.NewDecoder(z).Decode(v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func loadFactsGroups(t *testing.T) map[[4]string]factsGroup {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(kernelFacts, "*.json.gz"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no kernel facts under %s: %v", kernelFacts, err)
	}
	out := map[[4]string]factsGroup{}
	for _, f := range files {
		var ff factsFile
		readGzipJSON(t, f, &ff)
		for _, g := range ff.Groups {
			out[[4]string{ff.Library, ff.Version, g.Variant, g.Arch}] = g
		}
	}
	return out
}

// A row built from a shipped cubin is identified by the kernel facts of that cubin: its hash
// inputs are the facts group's (wheel sha256 and members), or the group's own code hash when the
// group spans more members than a row lists; and a row whose variant and architecture are the
// group's has the group's code hash, since one build has one hash in every table.
func TestBinaryRowsAreIdentifiedByTheirKernelFacts(t *testing.T) {
	tab, err := kernelimpls.Load(layeredTable)
	if err != nil {
		t.Fatal(err)
	}
	var cov coverageDoc
	readJSON(t, coverageInput, &cov)
	groups := loadFactsGroups(t)
	checked := 0
	for _, c := range cov.Rows {
		if c.FactsVariant == "" {
			continue
		}
		for _, r := range tab.Implementations {
			if r.Selection != c.Selection || r.Library != c.Library || r.Variant != c.Variant {
				continue
			}
			arch := r.TargetArch
			if c.FactsArch != "" {
				arch = c.FactsArch
			}
			g, ok := groups[[4]string{r.Library, r.LibraryVersion, c.FactsVariant, arch}]
			if !ok {
				t.Errorf("%s %s %s: no kernel facts group %s for %s", r.Selection, r.Variant, r.TargetArch, c.FactsVariant, arch)
				continue
			}
			named := []string{"kernelfacts " + strings.Join([]string{r.Library, r.LibraryVersion, c.FactsVariant, arch}, " ") +
				" code_hash:" + g.CodeHash}
			if !slices.Equal(r.HashInputs, g.HashInputs) && !slices.Equal(r.HashInputs, named) {
				t.Errorf("%s %s %s: hash inputs %v are not the facts group's", r.Selection, r.Variant, r.TargetArch, r.HashInputs)
			}
			if r.Variant == c.FactsVariant && r.TargetArch == arch && slices.Equal(r.HashInputs, g.HashInputs) && r.CodeHash != g.CodeHash {
				t.Errorf("%s %s %s: code hash %s, the facts group's is %s", r.Selection, r.Variant, r.TargetArch, r.CodeHash, g.CodeHash)
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("no binary row was checked against its kernel facts")
	}
}

// resolver resolves a profiler's kernel name to a coverage row, a Triton kernel of the tree, or
// an exclusion of BASIS.md.
type resolver struct {
	rows    []*regexp.Regexp
	rowOf   []string
	triton  map[string]bool
	exclude []*regexp.Regexp
	excl    []string
}

var basisLine = regexp.MustCompile("^\\| `([^`]+)` \\| ([^|]+) \\| ([^|]+) \\|$")

func newResolver(t *testing.T) *resolver {
	t.Helper()
	var cov coverageDoc
	readJSON(t, coverageInput, &cov)
	r := &resolver{triton: map[string]bool{}}
	for _, c := range cov.Rows {
		for _, k := range c.Kernels {
			rx, err := regexp.Compile(k)
			if err != nil {
				t.Fatalf("%s: %v", c.Selection, err)
			}
			r.rows, r.rowOf = append(r.rows, rx), append(r.rowOf, c.Variant)
		}
	}
	var tn struct {
		Kernels map[string][]string `json:"kernels"`
	}
	readGzipJSON(t, tritonNames, &tn)
	for k := range tn.Kernels {
		r.triton[k] = true
	}
	f, err := os.Open(coverageBasis)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		m := basisLine.FindStringSubmatch(sc.Text())
		if m == nil || m[1] == "pattern" {
			continue
		}
		if strings.TrimSpace(m[2]) == "" || strings.TrimSpace(m[3]) == "" {
			t.Errorf("BASIS.md: %s has no reason or no issue", m[1])
		}
		rx, err := regexp.Compile(strings.ReplaceAll(m[1], `\|`, "|"))
		if err != nil {
			t.Fatalf("BASIS.md %s: %v", m[1], err)
		}
		r.exclude, r.excl = append(r.exclude, rx), append(r.excl, m[1])
	}
	if len(r.exclude) == 0 {
		t.Fatal("BASIS.md lists no exclusion table")
	}
	return r
}

// resolve returns how a name resolves: "row", "triton", the exclusion's pattern, or "".
func (r *resolver) resolve(name string) string {
	for _, rx := range r.rows {
		if rx.MatchString(name) {
			return "row"
		}
	}
	if r.triton[name] {
		return "triton"
	}
	for i, rx := range r.exclude {
		if rx.MatchString(name) {
			return r.excl[i]
		}
	}
	return ""
}

type kernrecTable struct {
	Names []string `json:"names"`
	Rows  map[string]struct {
		Kernels []int `json:"kernels"`
	} `json:"rows"`
}

// recordedNames is every kernel name of the vLLM CI kernel-recording rows at the pin whose label
// names gpu: the committed H200 list, or the cached full table for H100 and B200.
func recordedNames(t *testing.T, gpu string) []string {
	t.Helper()
	if gpu == "h200" {
		var d struct {
			Names []string `json:"names"`
		}
		readGzipJSON(t, kernrecH200, &d)
		return d.Names
	}
	home, _ := os.UserHomeDir()
	p := filepath.Join(home, ".cache/blis-invariance/r4traces/kernrec-3b3ffc97/kernel_table.json.gz")
	f, err := os.Open(p)
	if err != nil {
		t.Skipf("no cached kernel-recording table (%v)", err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var tab kernrecTable
	if err := json.NewDecoder(z).Decode(&tab); err != nil {
		t.Fatal(err)
	}
	seen := map[int]bool{}
	for label, row := range tab.Rows {
		if !strings.Contains(strings.ToLower(label), gpu) {
			continue
		}
		for _, i := range row.Kernels {
			seen[i] = true
		}
	}
	var out []string
	for i := range seen {
		out = append(out, tab.Names[i])
	}
	sort.Strings(out)
	return out
}

// Every kernel the vLLM CI recorded at the pin on H200 (committed), H100 and B200 (cached)
// resolves to a coverage row, a Triton kernel of the tree, or a BASIS.md exclusion with a reason
// and an issue.
func TestEveryRecordedKernelResolves(t *testing.T) {
	r := newResolver(t)
	for _, gpu := range []string{"h200", "h100", "b200"} {
		t.Run(gpu, func(t *testing.T) {
			names := recordedNames(t, gpu)
			if len(names) == 0 {
				t.Fatalf("no recorded names for %s", gpu)
			}
			var miss []string
			for _, n := range names {
				switch how := r.resolve(n); how {
				case "":
					miss = append(miss, n)
				}
			}
			if len(miss) > 0 {
				t.Errorf("%d of %d %s kernels resolve to no row, Triton kernel or BASIS.md line; first: %v",
					len(miss), len(names), gpu, miss[:min(len(miss), 5)])
			}
		})
	}
}

// A coverage row's kernel regexes are what make a recorded name resolve; a regex that matches
// no name of the committed H200 list or of a pinned binary is not evidence of anything, so each
// row with regexes resolves at least one name it was written for, among the recorded names and
// the Triton kernel names (the latter stand in for the closed rows' candidate sets).
func TestEveryRowRegexMatchesARecordedKernel(t *testing.T) {
	var cov coverageDoc
	readJSON(t, coverageInput, &cov)
	var names []string
	for _, g := range []string{"h200", "h100", "b200"} {
		if g == "h200" {
			names = append(names, recordedNames(t, g)...)
			continue
		}
		home, _ := os.UserHomeDir()
		if _, err := os.Stat(filepath.Join(home, ".cache/blis-invariance/r4traces/kernrec-3b3ffc97/kernel_table.json.gz")); err != nil {
			t.Skip("no cached kernel-recording table")
		}
		names = append(names, recordedNames(t, g)...)
	}
	for _, c := range cov.Rows {
		for _, k := range c.Kernels {
			rx := regexp.MustCompile(k)
			if !slices.ContainsFunc(names, rx.MatchString) {
				t.Errorf("%s (%s): regex %s matches no recorded kernel", c.Selection, c.Variant, k)
			}
		}
	}
}

const operatorX = "kernels/operatorx_8ca76632.json.gz"

// Every kernel name InferenceX OperatorX recorded under vLLM 8ca76632 (1475 commits before the
// pin, same torch and CUDA, so the same cuBLAS and NCCL) resolves like a name recorded at the
// pin, and every linear-kernel class it reports selecting is one the pin can still select: a
// candidate its model_executor/kernels/linear lists name, or a *LinearKernel class it defines
// (a model's own, such as DeepSeek V4.1's decode GEMV). The older engine selecting a class the
// pin cannot is a selection the coverage has no row for. The scheme word names the quantization
// method, not a kernel, so it is not a class.
func TestEveryOperatorXKernelAndSelectionResolvesAtThePin(t *testing.T) {
	r := newResolver(t)
	var tn struct {
		CandidateClasses []string `json:"candidate_classes"`
		LinearKernels    []string `json:"linear_kernel_classes"`
		Compare          struct {
			Commit string `json:"commit"`
		} `json:"compare"`
	}
	readGzipJSON(t, tritonNames, &tn)
	var ox struct {
		Commit string `json:"commit"`
		Rows   []struct {
			GPU      string            `json:"gpu"`
			Op       string            `json:"op"`
			Selected map[string]string `json:"selected"`
			Names    []string          `json:"names"`
		} `json:"rows"`
	}
	readGzipJSON(t, operatorX, &ox)
	if ox.Commit != tn.Compare.Commit {
		t.Fatalf("OperatorX rows are at %s but the coverage deltas are against %s", ox.Commit, tn.Compare.Commit)
	}
	if len(ox.Rows) == 0 || len(tn.CandidateClasses) == 0 {
		t.Fatal("no OperatorX rows or no candidate classes")
	}
	known := knownQualifiedNames(t, r)
	var miss []string
	classes := 0
	for _, row := range ox.Rows {
		for _, n := range row.Names {
			if strings.HasPrefix(n, "Memcpy ") || strings.HasPrefix(n, "Memset ") {
				continue // the profiler's copy and fill records: runtime operations, no kernel
			}
			if r.resolveDemangled(n, known) == "" {
				miss = append(miss, row.GPU+" "+row.Op+": "+n)
			}
		}
		for k, c := range row.Selected {
			if k == "scheme" {
				continue
			}
			classes++
			if !slices.Contains(tn.CandidateClasses, c) && !slices.Contains(tn.LinearKernels, c) {
				t.Errorf("%s %s selects %s (%s), which the pin neither lists as a candidate nor defines", row.GPU, row.Op, c, k)
			}
		}
	}
	if classes == 0 {
		t.Error("no OperatorX row reports a selected class")
	}
	slices.Sort(miss)
	miss = slices.Compact(miss)
	if len(miss) > 0 {
		t.Errorf("%d OperatorX kernels resolve to no row, Triton kernel or BASIS.md line; first: %v", len(miss), miss[:min(len(miss), 8)])
	}
}

// qualifiedName is the qualified function name of a demangled kernel signature, without its
// return type, template arguments and parameters: what demangle.NoParams|NoTemplateParams prints
// for the mangled name.
func qualifiedName(sig string) string {
	const anon = "(anonymous namespace)"
	s := strings.ReplaceAll(strings.TrimPrefix(sig, "void "), anon, "\x00")
	if i := strings.IndexAny(s, "<("); i >= 0 {
		s = s[:i]
	}
	return strings.ReplaceAll(s, "\x00", anon)
}

// knownQualifiedNames maps the qualified name of every mangled name the coverage has seen (the
// committed H200 recording and every kernel of the committed facts) to how that name resolves.
func knownQualifiedNames(t *testing.T, r *resolver) map[string]string {
	t.Helper()
	var mangled []string
	mangled = append(mangled, recordedNames(t, "h200")...)
	facts, err := kernelfacts.Load(kernelFacts)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range facts.Keys() {
		ks, err := facts.Lookup(k)
		if err != nil {
			t.Fatal(err)
		}
		for _, kn := range ks {
			mangled = append(mangled, kn.Name)
		}
	}
	known := map[string]string{}
	for _, m := range mangled {
		q, err := demangle.ToString(m, demangle.NoParams, demangle.NoTemplateParams)
		if err != nil {
			continue
		}
		if how := r.resolve(m); how != "" && known[q] == "" {
			known[q] = how
		}
	}
	return known
}

// mangledPrefix is the Itanium mangling of a qualified name up to its template arguments or
// parameters, enough for the coverage rows' anchored regexes over the mangled name.
func mangledPrefix(q string) string {
	parts := strings.Split(strings.ReplaceAll(q, "(anonymous namespace)", "_GLOBAL__N_1"), "::")
	var b strings.Builder
	if len(parts) > 1 {
		b.WriteString("_ZN")
	} else {
		b.WriteString("_Z")
	}
	for _, p := range parts {
		b.WriteString(strconv.Itoa(len(p)) + p)
	}
	return b.String()
}

// resolveDemangled resolves a profiler's demangled kernel signature: as written (nvjet, Triton and
// other unmangled names), by its qualified name among the mangled names the coverage has seen,
// or by the mangling of its qualified name against the row regexes.
func (r *resolver) resolveDemangled(sig string, known map[string]string) string {
	if how := r.resolve(sig); how != "" {
		return how
	}
	q := qualifiedName(sig)
	if how := known[q]; how != "" {
		return how
	}
	p := mangledPrefix(q)
	suffixes := []string{"I", "E", "v", ""}
	// A first template argument that is a plain type name mangles as its length and name.
	if rest, ok := strings.CutPrefix(strings.TrimPrefix(sig, "void "), q+"<"); ok {
		if i := strings.IndexAny(rest, ",<>:("); i > 0 && rest[i] == '>' || i > 0 && rest[i] == ',' {
			suffixes = append([]string{"I" + strconv.Itoa(i) + rest[:i]}, suffixes...)
		}
	}
	for _, suffix := range suffixes {
		if how := r.resolve(p + suffix); how != "" {
			return how
		}
	}
	return ""
}

// Every BASIS.md exclusion is needed by a name recorded at the pin (H200 committed; H100 and B200
// cached) or by OperatorX at 8ca76632, so none outlives the names it was written for.
func TestEveryBasisExclusionIsUsed(t *testing.T) {
	r := newResolver(t)
	home, _ := os.UserHomeDir()
	if _, err := os.Stat(filepath.Join(home, ".cache/blis-invariance/r4traces/kernrec-3b3ffc97/kernel_table.json.gz")); err != nil {
		t.Skip("no cached kernel-recording table")
	}
	var names []string
	for _, gpu := range []string{"h200", "h100", "b200"} {
		names = append(names, recordedNames(t, gpu)...)
	}
	var ox struct {
		Rows []struct {
			Names []string `json:"names"`
		} `json:"rows"`
	}
	readGzipJSON(t, operatorX, &ox)
	for _, row := range ox.Rows {
		names = append(names, row.Names...)
	}
	used := map[string]bool{}
	for _, n := range names {
		used[r.resolve(n)] = true
	}
	for _, e := range r.excl {
		if !used[e] {
			t.Errorf("BASIS.md excludes %s, which no recorded kernel needs", e)
		}
	}
}
