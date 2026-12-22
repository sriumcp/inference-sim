package repocheck

import (
	"strings"
	"testing"
)

// shared-layer code must not ask which model it serves: model-specific behaviour is L6 lowering or
// catalog data. The shrink-only list below holds each existing violation with its reason; it is empty
// because the shared layers had none when the gate was added.
var modelNameAllowList = []ModelNameAllow{}

func scanFixture(t *testing.T, files map[string]string, allow []ModelNameAllow) ([]ModelNameFinding, []ModelNameAllow) {
	t.Helper()
	root := writeTree(t, files)
	got, stale, err := ScanModelNames(root, []string{"substrate/kernel/layered/motif"}, []string{"gptossforcausallm", "kimik25"}, allow)
	if err != nil {
		t.Fatal(err)
	}
	return got, stale
}

const sharedFile = "substrate/kernel/layered/motif/moe/m.go"

func TestScanModelNamesFindsEachFormOfModelConditional(t *testing.T) {
	cases := map[string]string{
		"architecture literal (catalog)": `package m
func f(a string) bool { return a == "GptOssForCausalLM" }`,
		"model name in a switch (catalog)": `package m
func f(a string) int { switch a { case "kimi-k2.5": return 1 }; return 0 }`,
		"family substring":    "package m\nvar x = \"deepseek_v4\"\n",
		"family, mixed case":  "package m\nvar x = \"Qwen3.5\"\n",
		"architecture field":  "package m\ntype c struct{ Architecture string }\nfunc f(x c) bool { return x.Architecture != \"\" }\n",
		"model name variable": "package m\nfunc f(modelName string) bool { return modelName == \"\" }\n",
	}
	for name, src := range cases {
		got, _ := scanFixture(t, map[string]string{sharedFile: src}, nil)
		if len(got) == 0 {
			t.Errorf("%s: not found in\n%s", name, src)
		}
	}
}

func TestScanModelNamesLeavesOrdinaryCodeAlone(t *testing.T) {
	src := `package m

import "github.com/x/deepseek/pkg"

// A DeepSeek-style router: comments are not code. GptOssForCausalLM, kimi-k2.5.
var _ = pkg.X

func f(arch string) bool { return arch == "sm_90" || arch == "mla" || arch == "gdn" }
`
	got, _ := scanFixture(t, map[string]string{
		sharedFile: src,
		"substrate/kernel/layered/motif/moe/m_test.go":        "package m\nvar x = \"GptOssForCausalLM\"\n",
		"substrate/kernel/layered/motif/moe/testdata/data.go": "package d\nvar x = \"kimi-k2.5\"\n",
		"substrate/kernel/layered/other/o.go":                 "package o\nvar x = \"kimi-k2.5\"\n", // outside the shared layers
	}, nil)
	if len(got) != 0 {
		t.Fatalf("flagged %v", got)
	}
}

func TestScanModelNamesAllowListCoversAndReportsStale(t *testing.T) {
	src := "package m\nvar a = \"kimi-k2.5\"\nvar b = \"glm-5\"\n"
	allow := []ModelNameAllow{
		{Path: sharedFile, Substring: "kimi-k2.5", Reason: "x"},
		{Path: sharedFile, Substring: "gone", Reason: "stale"},
	}
	got, stale := scanFixture(t, map[string]string{sharedFile: src}, allow)
	if len(got) != 1 || !strings.Contains(got[0].Text, "glm-5") || got[0].Line != 3 {
		t.Fatalf("got %v, want only the glm-5 line", got)
	}
	if len(stale) != 1 || stale[0].Substring != "gone" {
		t.Fatalf("stale %v, want the unused entry", stale)
	}
}

func TestCatalogModelNamesAreNotEmpty(t *testing.T) {
	names, err := CatalogModelNames(repoRoot(t))
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, n := range names {
		have[n] = true
	}
	for _, want := range []string{"gptoss120b", "gptossforcausallm"} {
		if !have[want] {
			t.Errorf("the catalog scan lacks %q (%d names): the gate would be vacuous", want, len(names))
		}
	}
}

func TestSharedLayersNameNoModelOrArchitecture(t *testing.T) {
	root := repoRoot(t)
	names, err := CatalogModelNames(root)
	if err != nil {
		t.Fatal(err)
	}
	got, stale, err := ScanModelNames(root, SharedLayerDirs, names, modelNameAllowList)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range stale {
		t.Errorf("modelNameAllowList: %s %q covers nothing; remove it", a.Path, a.Substring)
	}
	for _, f := range got {
		t.Errorf("%s\n\ta shared layer must not branch on a model or architecture name: lower it in L6 (engines/*/.../lowering) or put it in catalog data", f)
	}
}
