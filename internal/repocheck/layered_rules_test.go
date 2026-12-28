// Original to blis. EXPERIMENTAL: rules on the layered core's source, kept with the repository's other
// structural checks so that the core's own tests hold only what it does (DESIGN_R4 §2.1, §2.3;
// PLAN_R4 working rules). Reworked from the provisional v2 architecture tests (743d48076).
//
//	(a) dependency direction: no layered package imports engines/, sim/, cmd/, internal/ or
//	    today's core (substrate/kernel and its internal packages); a layered package imports only
//	    the layered packages ranked below it, so Layers 2-5 never import the composer or the core.
//	(b) only Layer 4 (layered/dispatch/** and engines/*/kernels/**) constructs a KernelChoice,
//	    scanned over every Go file of the repository.
//	(c) P1, over the layered core's pricing-path packages (facts, motif, dispatch, op, compose,
//	    the core itself, theta, and engines/*/kernels), by go/types: no float constant but 0,
//	    1 and a data size (dataSize), no time constant and no duration conversion, outside the
//	    units file (theta/units.go, Layer 1's declared unit conversions and its one
//	    seconds-to-Duration conversion) and the files that hold the counts, the shared speeds and
//	    the exceptions (numberFiles); and no plan field the packages read holds a time.
//	    time.Duration may appear as a type (the Kernel contract's signatures), never as a
//	    conversion or a constant. The memo framework and the test stand-ins hold no price.
//
//	(d) no layered package imports a source of randomness, so pricing never draws.
//	(e) every delta gate states why it declines (engine.DeltaRefuser).
//
// Rules (a) to (c) are functions over parsed source, run on the repository and on violating snippets
// (TestTheRulesFindViolations, the rules' standing mutation check).

package repocheck

import (
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

const blisModule = "github.com/inference-sim/inference-sim"

const corePath = blisModule + "/substrate/kernel/layered"

// rank orders the layered packages by their top directory ("" is the core): a package imports
// only packages of lower rank.
var rank = map[string]int{
	"memo": 0, "theta": 1, "facts": 2, "motif": 3, "dispatch": 4, "op": 5, "compose": 6, "": 9,
	// test support: stand-ins for Layers 2-5, importing the layers they stand in for, never the core
	"layeredtest": 8,
}

// pricingPath are the packages P1 holds (DESIGN_R4 §2.3: L2-L5, the composer, the core).
var pricingPath = map[string]bool{"facts": true, "motif": true, "dispatch": true, "op": true, "compose": true, "": true}

// pkgOf is the top layered package an import path, or a directory relative to the core, names.
func pkgOf(rel string) string {
	rel = strings.TrimPrefix(strings.TrimPrefix(rel, corePath), "/")
	top, _, _ := strings.Cut(rel, "/")
	return top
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
		case strings.HasPrefix(path, blisModule+"/engines/"), strings.HasPrefix(path, blisModule+"/sim"),
			strings.HasPrefix(path, blisModule+"/cmd"), strings.HasPrefix(path, blisModule+"/internal"):
			bad = append(bad, path+": the substrate imports no engine, simulator or command code")
		case path == blisModule+"/substrate/kernel", strings.HasPrefix(path, blisModule+"/substrate/kernel/internal"):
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
			// A layer's tests may read test support (layeredtest: stand-ins and the round-3 parity
			// fixture); test support is no layer and no production file imports it.
			if strings.HasSuffix(rel, "_test.go") && strings.Contains(b, corePath+"/layeredtest") {
				continue
			}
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

// planTimeName matches a plan field named for a time (a plan field counts micro-batches, so the
// prefix "micro" alone does not say time there).
var planTimeName = regexp.MustCompile(`(?i:second|duration|latency|delay|usec|msec|nsec)|[a-z0-9](Us|Ms|Ns)$`)

// unitsFile is the one file on the pricing path where a numeric constant may meet a price: Layer
// 1's declared unit conversions.
const unitsFile = "substrate/kernel/layered/theta/units.go"

// formFile is the waves form's declared dimensionless constants (motif/waves/form.go): numerical
// guards and per-clock rates of the form θ was fitted under, none a time.
const formFile = "substrate/kernel/layered/motif/waves/form.go"

// numberFiles are the other files on the pricing path that may hold a numeric constant, each for one kind of number: the GPU's
// shared speeds in SM clocks, the counts read from kernels' code, and what was measured for one kernel because its code may not
// be read (motif/exceptions, whose entries TestAnExceptionSaysWhy holds to their terms). A number belongs to a kind or is not
// on the path: a kernel that misses its timings is recounted, not given a number.
var numberFiles = []string{
	"substrate/kernel/layered/motif/trtform/speeds.go",
	"substrate/kernel/layered/motif/trtform/counted.go",
	"substrate/kernel/layered/motif/csa/counted.go",
	"substrate/kernel/layered/motif/moe/counted.go",
	"substrate/kernel/layered/motif/exceptions/exceptions.go",
	"substrate/kernel/layered/motif/trtform/form.go",           // open work: two kernels still fitted
	"substrate/kernel/layered/dispatch/ficutedsl/ficutedsl.go", // the library's own scores, which choose a tile and price nothing
	"substrate/kernel/layered/dispatch/slack.go",               // the rounding a comparison of bounds allows, mathematics
	"substrate/kernel/layered/motif/motifs/spread.go",          // the expected maximum of a sample, mathematics
}

func allowlisted(name string) bool {
	return strings.HasSuffix(name, unitsFile) || strings.HasSuffix(name, formFile) ||
		slices.ContainsFunc(numberFiles, func(f string) bool { return strings.HasSuffix(name, f) })
}

// checkP1 is rule (c) over one package's files and their type information. Syntactically: no use
// of package time but time.Duration as a type, no units.Seconds or FromDuration, no Duration()
// call. By type: no float constant other than 0 and 1 anywhere (a literal, a named constant, an
// integer constant in a float context: x * 1000000, Term{Price: 5e-6}, x := 8e-6), outside the
// units file; and no field of the engine's plan that the package reads holds a time (a
// time.Duration, units.Seconds or a rate per second, or a field named for a time).
func checkP1(files []*ast.File, fset *token.FileSet, info *types.Info, root string) []string {
	var bad []string
	at := func(pos token.Pos, what string) {
		p := fset.Position(pos)
		if rel, err := filepath.Rel(root, p.Filename); err == nil {
			p.Filename = filepath.ToSlash(rel)
		}
		bad = append(bad, p.String()+": "+what)
	}
	for _, file := range files {
		if allowlisted(filepath.ToSlash(fset.Position(file.Pos()).Filename)) {
			continue // the declared conversions; its float constants are exempt below too
		}
		timePkg := importName(file, "time")
		unitsPkg := importName(file, blisModule+"/substrate/contracts/units")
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
					at(x.Pos(), "uses time."+x.Sel.Name+" (a time constant or conversion)")
				}
				if unitsPkg != "" && id.Name == unitsPkg && (x.Sel.Name == "Seconds" || x.Sel.Name == "FromDuration") {
					at(x.Pos(), "converts with units."+x.Sel.Name+"; Layer 1 (theta.Duration) owns the conversion")
				}
			case *ast.CallExpr:
				if s, ok := x.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Duration" && len(x.Args) == 0 {
					at(x.Pos(), "calls a Duration() conversion")
				}
			}
			return true
		})
	}
	// A constant assigned straight to a field of motif.Work (a work vector: counts, bytes,
	// operations and structure flags, never a time; motif/BASIS.md) is a count, not a time: a
	// kernel's dependent round trips or CTAs per SM.
	workCount := map[token.Pos]bool{}
	isWork := func(e ast.Expr) bool {
		t := info.TypeOf(e)
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		n, ok := t.(*types.Named)
		return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == corePath+"/motif" && (n.Obj().Name() == "Work" || n.Obj().Name() == "RemoteTrips")
	}
	for _, file := range files {
		ast.Inspect(file, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.AssignStmt:
				if len(x.Lhs) != len(x.Rhs) {
					return true
				}
				for i, l := range x.Lhs {
					if sel, ok := l.(*ast.SelectorExpr); ok && isWork(sel.X) {
						workCount[x.Rhs[i].Pos()] = true
					}
				}
			case *ast.CompositeLit:
				if x.Type != nil && isWork(x) {
					for _, el := range x.Elts {
						if kv, ok := el.(*ast.KeyValueExpr); ok {
							workCount[kv.Value.Pos()] = true
						}
					}
				}
			}
			return true
		})
	}
	seen := map[token.Pos]bool{}
	for e, tv := range info.Types {
		if workCount[e.Pos()] {
			continue
		}
		if tv.Value == nil || !isFloat(tv.Type) || seen[e.Pos()] {
			continue
		}
		if name := filepath.ToSlash(fset.Position(e.Pos()).Filename); allowlisted(name) {
			continue
		}
		if v := constant.ToFloat(tv.Value); v.Kind() == constant.Float || v.Kind() == constant.Int {
			if f, _ := constant.Float64Val(v); f == 0 || f == 1 || dataSize(f) {
				continue
			}
		}
		seen[e.Pos()] = true
		at(e.Pos(), "a float constant "+tv.Value.ExactString()+" on the pricing path (timing comes only from θ; a unit conversion is declared in "+unitsFile+")")
	}
	for id, sel := range info.Selections {
		f, ok := sel.Obj().(*types.Var)
		if !ok || sel.Kind() != types.FieldVal || f.Pkg() == nil || f.Pkg().Path() != blisModule+"/substrate/contracts/engine/plan" {
			continue
		}
		if planTimeName.MatchString(f.Name()) || holdsTime(f.Type()) {
			at(id.Pos(), "reads plan field "+f.Name()+", which holds a time: the plan (Layer 6) holds no time")
		}
	}
	sort.Strings(bad)
	return bad
}

// dataSize says whether f is a power of two from 16 to 65,536: a tile, a buffer or a grain, which a fitted number is not.
func dataSize(f float64) bool {
	n := int64(f)
	return float64(n) == f && 16 <= n && n <= 1<<16 && n&(n-1) == 0
}

func isFloat(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&types.IsFloat != 0
}

// holdsTime reports whether t is, or directly is a container of, a time: time.Duration,
// units.Seconds or a rate per second.
func holdsTime(t types.Type) bool {
	switch x := t.(type) {
	case *types.Named:
		o := x.Obj()
		if o.Pkg() != nil && (o.Pkg().Path() == "time" && o.Name() == "Duration" ||
			o.Pkg().Path() == blisModule+"/substrate/contracts/units" && (o.Name() == "Seconds" || strings.HasSuffix(o.Name(), "PerSecond"))) {
			return true
		}
		for i := 0; i < x.TypeArgs().Len(); i++ {
			if holdsTime(x.TypeArgs().At(i)) {
				return true
			}
		}
		return false
	case *types.Pointer:
		return holdsTime(x.Elem())
	case *types.Slice:
		return holdsTime(x.Elem())
	case *types.Array:
		return holdsTime(x.Elem())
	case *types.Map:
		return holdsTime(x.Key()) || holdsTime(x.Elem())
	}
	return false
}

// pricingPackages loads, with types, the packages P1 holds: the layered core's pricing path
// (DESIGN_R4 §2.3: L2-L5, the composer, the core, and Layer 1's θ with its units file) and every
// engine's kernels.
func pricingPackages(t *testing.T, root string) []*packages.Package {
	t.Helper()
	cfg := &packages.Config{Dir: root, Mode: packages.NeedName | packages.NeedFiles | packages.NeedSyntax |
		packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps}
	pkgs, err := packages.Load(cfg, "./substrate/kernel/layered/...", "./engines/...")
	if err != nil {
		t.Fatal(err)
	}
	var out []*packages.Package
	for _, p := range pkgs {
		rel := strings.TrimPrefix(p.PkgPath, blisModule+"/")
		inCore := strings.HasPrefix(p.PkgPath, corePath)
		top := pkgOf(p.PkgPath)
		held := pricingPath[top] || top == "theta"
		if !inCore {
			held = regexp.MustCompile(`^engines/[^/]+/kernels(/|$)`).MatchString(rel)
		}
		if !held {
			continue
		}
		if len(p.Errors) > 0 {
			t.Fatalf("%s: %v", p.PkgPath, p.Errors)
		}
		out = append(out, p)
	}
	return out
}

func TestP1NoTimeConstantOnThePricingPath(t *testing.T) {
	root := repoRoot(t)
	pkgs := pricingPackages(t, root)
	files := 0
	for _, p := range pkgs {
		for _, b := range checkP1(p.Syntax, p.Fset, p.TypesInfo, root) {
			t.Errorf("%s (timing comes only from θ, DESIGN_R4 §2.3)", b)
		}
		files += len(p.Syntax)
	}
	if files < 8 {
		t.Fatalf("only %d files checked", files)
	}
}

// typed is src parsed and type-checked as one package (imports from the standard library only;
// other imports are left unresolved, which the syntactic checks do not need).
func typed(t *testing.T, src string) ([]*ast.File, *token.FileSet, *types.Info) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "x.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{Types: map[ast.Expr]types.TypeAndValue{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
	conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil), Error: func(error) {}}
	_, _ = conf.Check("x", fset, []*ast.File{f}, info)
	return []*ast.File{f}, fset, info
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
		{"engine import", "op", `package op; import _ "` + blisModule + "/engi" + `nes/vllm/core"`},
		{"sim import", "compose", `package compose; import _ "` + blisModule + `/sim"`},
		{"today's core", "motif", `package motif; import _ "` + blisModule + `/substrate/kernel"`},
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
		`package x; import _ "` + blisModule + `/substrate/contracts/kernel"`,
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
		`package op; const stepDelay = 8.0; func f(x float64) float64 { return x + stepDelay }`,
		`package op; func f(x float64) float64 { return x * 1e-6 }`,
		`package op; func f(x float64) float64 { return x * 1000000 }`,
		`package op; func f() float64 { x := 8e-6; return x }`,
		`package op; type Term struct{ Price float64 }; var t = Term{Price: 5e-6}`,
		`package op; func f(n int) float64 { return float64(n) * 2 }`,
		`package op; import "` + blisModule + `/substrate/contracts/units"; var d = units.Seconds(1)`,
		`package op; func f(s interface{ Duration() int }) int { return s.Duration() }`,
	} {
		f, fset, info := typed(t, src)
		if len(checkP1(f, fset, info, "/")) == 0 {
			t.Errorf("rule (c) misses %q", src)
		}
	}
	for _, src := range []string{
		`package op; const maxStreams = 8; func f(t, b int64) int64 { return t*4096 + b }`,
		`package op; import "time"; type K interface{ T() time.Duration }; var m map[string]time.Duration`,
		`package op; import "time"; func f(x time.Duration) time.Duration { return x }`,
		`package op; func f(x float64) float64 { return max(x, 1) + 0 }`,
		`package op; func f(n int64) float64 { return float64(2 * n) }`,
		`package op; func f(x float64) float64 { return x * 128 }`,
	} {
		f, fset, info := typed(t, src)
		if b := checkP1(f, fset, info, "/"); len(b) != 0 {
			t.Errorf("rule (c) refuses %q: %v", src, b)
		}
	}
	if !holdsTime(types.NewSlice(durationType(t))) || holdsTime(types.Typ[types.Int]) {
		t.Error("rule (c) does not tell a plan field holding a time")
	}
}

// durationType is time.Duration's type.
func durationType(t *testing.T) types.Type {
	t.Helper()
	p, err := importer.ForCompiler(token.NewFileSet(), "source", nil).Import("time")
	if err != nil {
		t.Fatal(err)
	}
	return p.Scope().Lookup("Duration").Type()
}

// GIVEN the layered packages that run at step time WHEN their imports are read THEN none draws
// randomness or reaches the simulator's streams: pricing never draws, so a batch priced twice
// prices the same (finding 11; the draw is an input, kernel.Batch.ExpertRankTokens).
func TestPricingNeverDraws(t *testing.T) {
	root := repoRoot(t)
	n := 0
	goFiles(t, root, "substrate/kernel/layered", func(rel string, file *ast.File, _ *token.FileSet) {
		if strings.HasSuffix(rel, "_test.go") || strings.Contains(rel, "layeredtest") {
			return
		}
		n++
		for _, im := range file.Imports {
			p, _ := strconv.Unquote(im.Path.Value)
			if p == "math/rand" || p == "math/rand/v2" || p == "crypto/rand" || strings.HasPrefix(p, blisModule+"/sim") {
				t.Errorf("%s imports %s: the layered core never draws", rel, p)
			}
		}
	})
	if n < 8 {
		t.Fatalf("only %d files read", n)
	}
}

// TestEveryDeltaGateStatesItsRefusals: every type in the repository with a DeltaReady method
// (an engine.DeltaGate) has a DeltaRefusal method too (engine.DeltaRefuser), so no gate in the
// repository declines without a reason. The interface is optional for engines outside it.
func TestEveryDeltaGateStatesItsRefusals(t *testing.T) {
	root := repoRoot(t)
	gates, refusers := map[string]string{}, map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); n == "testdata" || n == ".git" || n == ".claude" || n == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv == nil || len(fn.Recv.List) != 1 {
				continue
			}
			typ := fn.Recv.List[0].Type
			if s, ok := typ.(*ast.StarExpr); ok {
				typ = s.X
			}
			id, ok := typ.(*ast.Ident)
			if !ok {
				continue
			}
			key := filepath.Dir(p) + "." + id.Name
			switch fn.Name.Name {
			case "DeltaReady":
				rel, _ := filepath.Rel(root, p)
				gates[key] = rel
			case "DeltaRefusal":
				refusers[key] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(gates) < 5 {
		t.Fatalf("found %d delta gates; the repository has the vLLM and SGLang engines and groups", len(gates))
	}
	for k, file := range gates {
		if !refusers[k] {
			t.Errorf("%s (%s) implements engine.DeltaGate but not engine.DeltaRefuser: state why it declines", k[strings.LastIndex(k, ".")+1:], file)
		}
	}
}
