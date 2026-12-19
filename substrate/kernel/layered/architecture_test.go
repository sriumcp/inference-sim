// Original to blis. EXPERIMENTAL: the layered core's architecture rules (DESIGN_R4 §2.1, §2.3;
// PLAN_R4 working rules). Reworked from the provisional v2 architecture tests (743d48076).
//
//	(a) dependency direction: no layered package imports engines/, sim/, cmd/, internal/ or
//	    today's core (substrate/kernel and its internal packages); a layered package imports only
//	    the layered packages ranked below it, so Layers 2-5 never import the composer or the core.
//	(b) only Layer 4 (layered/dispatch/** and engines/*/kernels/**) constructs a KernelChoice,
//	    scanned over every Go file of the repository.
//	(c) P1, over the layered core's pricing-path packages only (facts, motif, dispatch, op,
//	    compose, the core itself, and engines/*/kernels): no time constant and no duration
//	    conversion. Layer 1 (theta) owns θ and the one seconds-to-Duration conversion; the
//	    memo framework holds no price. time.Duration may appear as a type (the Kernel
//	    contract's signatures), never as a conversion or a constant.
//
// Each rule is a function over parsed source, run on the repository and on violating snippets
// (TestTheRulesFindViolations, the rules' standing mutation check).

package layered

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

const module = "github.com/inference-sim/inference-sim"

const corePath = module + "/substrate/kernel/layered"

// rank orders the layered packages by their top directory ("" is the core): a package imports
// only packages of lower rank.
var rank = map[string]int{
	"memo": 0, "theta": 1, "facts": 2, "motif": 3, "dispatch": 4, "op": 5, "compose": 6, "": 9,
}

// pricingPath are the packages P1 holds (DESIGN_R4 §2.3: L2-L5, the composer, the core).
var pricingPath = map[string]bool{"facts": true, "motif": true, "dispatch": true, "op": true, "compose": true, "": true}

// pkgOf is the top layered package an import path, or a directory relative to the core, names.
func pkgOf(rel string) string {
	rel = strings.TrimPrefix(strings.TrimPrefix(rel, corePath), "/")
	top, _, _ := strings.Cut(rel, "/")
	return top
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repository root %s: %v", root, err)
	}
	return root
}

// goFiles calls f for every Go file below dir (relative to root), skipping testdata, vendor and
// hidden directories.
func goFiles(t *testing.T, root, dir string, f func(rel string, file *ast.File, fset *token.FileSet)) {
	t.Helper()
	fset := token.NewFileSet()
	err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return filepath.SkipDir
			}
			return err
		}
		if d.IsDir() {
			n := d.Name()
			if p != filepath.Join(root, dir) && (n == "testdata" || n == "vendor" || n == "node_modules" || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "_")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		f(filepath.ToSlash(rel), file, fset)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// checkImports is rule (a) for one file of layered package pkg.
func checkImports(pkg string, file *ast.File) []string {
	var bad []string
	for _, im := range file.Imports {
		path, _ := strconv.Unquote(im.Path.Value)
		switch {
		case strings.HasPrefix(path, module+"/engines/"), strings.HasPrefix(path, module+"/sim"),
			strings.HasPrefix(path, module+"/cmd"), strings.HasPrefix(path, module+"/internal"):
			bad = append(bad, path+": the substrate imports no engine, simulator or command code")
		case path == module+"/substrate/kernel", strings.HasPrefix(path, module+"/substrate/kernel/internal"):
			bad = append(bad, path+": the layered core reaches today's core only through the Kernel contract")
		case path == corePath || strings.HasPrefix(path, corePath+"/"):
			dep := pkgOf(path)
			if dep != pkg && rank[dep] >= rank[pkg] {
				bad = append(bad, path+": a layer imports only the layers below it")
			}
		}
	}
	return bad
}

func TestDependencyDirection(t *testing.T) {
	root := repoRoot(t)
	n := 0
	goFiles(t, root, "substrate/kernel/layered", func(rel string, file *ast.File, _ *token.FileSet) {
		pkg := pkgOf(strings.TrimPrefix(filepath.ToSlash(filepath.Dir(rel)), "substrate/kernel/layered"))
		if _, ok := rank[pkg]; !ok {
			t.Errorf("%s: package %q has no rank in the layer order; add it", rel, pkg)
		}
		for _, b := range checkImports(pkg, file) {
			t.Errorf("%s imports %s", rel, b)
		}
		n++
	})
	if n == 0 {
		t.Fatal("no files checked")
	}
}

// importName is the local name file gives path, "" if it does not import it.
func importName(file *ast.File, path string) string {
	for _, im := range file.Imports {
		if p, _ := strconv.Unquote(im.Path.Value); p == path {
			if im.Name != nil {
				return im.Name.Name
			}
			return filepath.Base(path)
		}
	}
	return ""
}

// checkChoice is rule (b) for one file outside Layer 4: every construction of a KernelChoice.
func checkChoice(file *ast.File, fset *token.FileSet) []string {
	name := importName(file, corePath+"/dispatch")
	if name == "" || name == "_" {
		return nil
	}
	var bad []string
	ast.Inspect(file, func(n ast.Node) bool {
		var sel *ast.SelectorExpr
		switch x := n.(type) {
		case *ast.CallExpr:
			sel, _ = x.Fun.(*ast.SelectorExpr)
			if sel == nil || sel.Sel.Name != "NewKernelChoice" {
				return true
			}
		case *ast.CompositeLit:
			sel, _ = x.Type.(*ast.SelectorExpr)
			if sel == nil || sel.Sel.Name != "KernelChoice" {
				return true
			}
		default:
			return true
		}
		if id, ok := sel.X.(*ast.Ident); ok && id.Name == name {
			bad = append(bad, fset.Position(n.Pos()).String())
		}
		return true
	})
	return bad
}

var layer4 = regexp.MustCompile(`^(substrate/kernel/layered/dispatch(/|$)|engines/[^/]+/kernels(/|$))`)

func TestOnlyLayer4ConstructsAKernelChoice(t *testing.T) {
	root := repoRoot(t)
	for _, dir := range []string{"substrate", "engines", "sim", "cmd", "internal", "tools"} {
		goFiles(t, root, dir, func(rel string, file *ast.File, fset *token.FileSet) {
			if layer4.MatchString(filepath.ToSlash(filepath.Dir(rel))) {
				return
			}
			for _, at := range checkChoice(file, fset) {
				t.Errorf("%s constructs a KernelChoice: only Layer 4 (layered/dispatch, engines/*/kernels) chooses kernels", at)
			}
		})
	}
}

// timeName matches a name that says it holds a time.
var timeName = regexp.MustCompile(`(?i:second|duration|latency|delay|micro|milli|nano|usec|msec|nsec)|[a-z0-9](Us|Ms|Ns|S)$|_(us|ms|ns|s)$`)

// unitLiterals are the literals of a duration conversion.
var unitLiterals = map[float64]bool{1e-9: true, 1e-6: true, 1e-3: true, 1e3: true, 1e6: true, 1e9: true}

// checkP1 is rule (c) for one non-test file of a pricing-path package.
func checkP1(file *ast.File, fset *token.FileSet) []string {
	var bad []string
	at := func(n ast.Node, what string) { bad = append(bad, fset.Position(n.Pos()).String()+": "+what) }
	timePkg := importName(file, "time")
	unitsPkg := importName(file, module+"/substrate/contracts/units")
	isType := map[ast.Node]bool{} // time.Duration selectors in type position
	ast.Inspect(file, func(n ast.Node) bool {
		mark := func(e ast.Expr) {
			if s, ok := e.(*ast.SelectorExpr); ok {
				isType[s] = true
			}
		}
		switch x := n.(type) {
		case *ast.Field:
			mark(x.Type)
		case *ast.MapType:
			mark(x.Key)
			mark(x.Value)
		case *ast.ArrayType:
			mark(x.Elt)
		case *ast.ValueSpec:
			mark(x.Type)
		}
		return true
	})
	ast.Inspect(file, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			id, ok := x.X.(*ast.Ident)
			if !ok {
				return true
			}
			if timePkg != "" && id.Name == timePkg && (x.Sel.Name != "Duration" || !isType[x]) {
				at(x, "uses time."+x.Sel.Name+" (a time constant or conversion)")
			}
			if unitsPkg != "" && id.Name == unitsPkg && (x.Sel.Name == "Seconds" || x.Sel.Name == "FromDuration") {
				at(x, "converts with units."+x.Sel.Name+"; Layer 1 (theta.Duration) owns the conversion")
			}
		case *ast.CallExpr:
			if s, ok := x.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Duration" && len(x.Args) == 0 {
				at(x, "calls a Duration() conversion")
			}
		case *ast.ValueSpec:
			for i, name := range x.Names {
				if timeName.MatchString(name.Name) && i < len(x.Values) {
					if _, lit := x.Values[i].(*ast.BasicLit); lit {
						at(name, "a time constant: "+name.Name)
					}
				}
			}
		case *ast.BasicLit:
			if x.Kind == token.FLOAT || x.Kind == token.INT {
				if v, err := strconv.ParseFloat(strings.ReplaceAll(x.Value, "_", ""), 64); err == nil && unitLiterals[v] {
					at(x, "a unit-conversion literal "+x.Value)
				}
			}
		}
		return true
	})
	return bad
}

func TestP1NoTimeConstantOnThePricingPath(t *testing.T) {
	root := repoRoot(t)
	n := 0
	check := func(rel string, file *ast.File, fset *token.FileSet) {
		if strings.HasSuffix(rel, "_test.go") {
			return
		}
		pkg := pkgOf(strings.TrimPrefix(filepath.ToSlash(filepath.Dir(rel)), "substrate/kernel/layered"))
		if strings.HasPrefix(rel, "substrate/kernel/layered") && !pricingPath[pkg] {
			return
		}
		for _, b := range checkP1(file, fset) {
			t.Errorf("%s (timing comes only from θ, DESIGN_R4 §2.3)", b)
		}
		n++
	}
	goFiles(t, root, "substrate/kernel/layered", check)
	entries, err := os.ReadDir(filepath.Join(root, "engines"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			goFiles(t, root, "engines/"+e.Name()+"/kernels", check)
		}
	}
	if n < 6 {
		t.Fatalf("only %d files checked", n)
	}
}

// The rules on violating source: each must be found, and allowed source must pass.
func TestTheRulesFindViolations(t *testing.T) {
	parse := func(src string) (*ast.File, *token.FileSet) {
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, "x.go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f, fset
	}
	for _, c := range []struct{ name, pkg, src string }{
		{"engine import", "op", `package op; import _ "` + module + "/engi" + `nes/vllm/core"`},
		{"sim import", "compose", `package compose; import _ "` + module + `/sim"`},
		{"today's core", "motif", `package motif; import _ "` + module + `/substrate/kernel"`},
		{"upward import", "motif", `package motif; import _ "` + corePath + `/dispatch"`},
		{"layer imports the composer", "op", `package op; import _ "` + corePath + `/compose"`},
		{"layer imports the core", "dispatch", `package dispatch; import _ "` + corePath + `"`},
	} {
		f, _ := parse(c.src)
		if len(checkImports(c.pkg, f)) == 0 {
			t.Errorf("rule (a) misses %s", c.name)
		}
	}
	for _, src := range []string{
		`package motif; import _ "` + corePath + `/theta"`,
		`package dispatch; import _ "` + corePath + `/dispatch/dispatchtest"`,
		`package x; import _ "` + module + `/substrate/contracts/kernel"`,
	} {
		f, _ := parse(src)
		pkg := f.Name.Name
		if pkg == "x" {
			pkg = ""
		}
		if b := checkImports(pkg, f); len(b) != 0 {
			t.Errorf("rule (a) refuses %q: %v", src, b)
		}
	}

	for _, src := range []string{
		`package x; import "` + corePath + `/dispatch"; var c = dispatch.NewKernelChoice(facts.Instance{})`,
		`package x; import d "` + corePath + `/dispatch"; var c = d.KernelChoice{}`,
	} {
		f, fset := parse(src)
		if len(checkChoice(f, fset)) == 0 {
			t.Errorf("rule (b) misses a construction in %q", src)
		}
	}
	f, fset := parse(`package x; import "` + corePath + `/dispatch"; func g(c dispatch.KernelChoice) int { return int(c.Instance().Kernel) }`)
	if b := checkChoice(f, fset); len(b) != 0 {
		t.Errorf("rule (b) refuses a use of a choice: %v", b)
	}

	for _, src := range []string{
		`package op; import "time"; var d = time.Second`,
		`package op; import "time"; func f(x float64) time.Duration { return time.Duration(x) }`,
		`package op; const stepDelay = 8.0`,
		`package op; const launchUs = 5`,
		`package op; func f(x float64) float64 { return x * 1e-6 }`,
		`package op; func f(x float64) float64 { return x * 1000000 }`,
		`package op; import "` + module + `/substrate/contracts/units"; var d = units.Seconds(1)`,
		`package op; func f(s interface{ Duration() int }) int { return s.Duration() }`,
	} {
		f, fset := parse(src)
		if len(checkP1(f, fset)) == 0 {
			t.Errorf("rule (c) misses %q", src)
		}
	}
	for _, src := range []string{
		`package op; const maxStreams = 8; func f(t, b int64) int64 { return t*4096 + b }`,
		`package op; import "time"; type K interface{ T() time.Duration }; var m map[string]time.Duration`,
		`package op; import "time"; func f(x time.Duration) time.Duration { return x }`,
	} {
		f, fset := parse(src)
		if b := checkP1(f, fset); len(b) != 0 {
			t.Errorf("rule (c) refuses %q: %v", src, b)
		}
	}
}
