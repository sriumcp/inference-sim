package repocheck

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// SharedLayerDirs are the layered core's shared layers, relative to the repository root: the motif
// library, the library dispatch rules and the op IR. They price a motif from its shapes and facts;
// they never ask which model they serve. A model's own behaviour is L6 lowering (engines/*/.../lowering)
// or catalog data.
var SharedLayerDirs = []string{
	"substrate/kernel/layered/motif",
	"substrate/kernel/layered/dispatch",
	"substrate/kernel/layered/op",
}

// ModelFamilyNames are model families the catalog serves, matched inside a string literal after the
// literal is lower-cased and stripped of "-", "_", "." and spaces. The catalog's own model names and HF
// architecture names are added at scan time (CatalogModelNames), so a new catalog entry is covered
// without editing this list.
var ModelFamilyNames = []string{
	"gptoss", "deepseek", "dsv3", "dsv4", "kimi", "glm", "minimax", "qwen", "llama", "codellama",
	"nemotron", "longcat", "gemma", "mixtral", "mistral", "granite", "laguna", "inkling", "mimo",
	"sarvam", "hunyuan", "musespark",
}

// modelIdent matches an identifier that carries a model or architecture name: a field or variable
// such as cfg.Architecture or spec.ModelName that a shared layer would compare.
var modelIdent = regexp.MustCompile(`(?i)^(architectures?|archname|hfarch\w*|modelname|modelid|modeltype|hfmodel\w*)$`)

var archLine = regexp.MustCompile(`(?m)^\s*architecture:\s*([A-Za-z0-9_]+)\s*$`)

// ModelNameAllow is one allow-list entry: a model- or architecture-named conditional in Path (a
// substring of the finding's text), kept for Reason. The list in the test only shrinks.
type ModelNameAllow struct {
	Path, Substring, Reason string
}

// ModelNameFinding is a string literal or identifier in a shared layer that names a model or an
// architecture.
type ModelNameFinding struct {
	Path string
	Line int
	Text string
}

func (f ModelNameFinding) String() string { return fmt.Sprintf("%s:%d: %s", f.Path, f.Line, f.Text) }

func normName(s string) string {
	return strings.NewReplacer("-", "", "_", "", ".", "", " ", "").Replace(strings.ToLower(s))
}

// CatalogModelNames are the catalog's model directory names and HF architecture names under root's
// substrate/catalog/models, normalised for matching (normName), sorted and unique.
func CatalogModelNames(root string) ([]string, error) {
	dir := filepath.Join(root, "substrate", "catalog", "models")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		seen[normName(e.Name())] = true
		if b, err := os.ReadFile(filepath.Join(dir, e.Name(), "graph.yaml")); err == nil {
			for _, m := range archLine.FindAllStringSubmatch(string(b), -1) {
				seen[normName(m[1])] = true
			}
		}
	}
	var out []string
	for n := range seen {
		if len(n) >= 4 { // a shorter name ("opt", "yi") would match unrelated words
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ScanModelNames parses every non-test Go file under root/dirs and returns each string literal
// (import paths excepted) that contains a name in names or ModelFamilyNames, and each identifier that
// modelIdent matches, that no allow entry covers; stale are the allow entries that cover nothing.
// Comments are not code and are not read.
func ScanModelNames(root string, dirs, names []string, allow []ModelNameAllow) (found []ModelNameFinding, stale []ModelNameAllow, err error) {
	needles := append(append([]string{}, ModelFamilyNames...), names...)
	used := make([]bool, len(allow))
	fset := token.NewFileSet()
	for _, d := range dirs {
		walkErr := filepath.WalkDir(filepath.Join(root, d), func(p string, e fs.DirEntry, werr error) error {
			if werr != nil {
				return werr
			}
			if e.IsDir() && e.Name() == "testdata" {
				return filepath.SkipDir
			}
			if e.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			f, perr := parser.ParseFile(fset, p, nil, 0)
			if perr != nil {
				return perr
			}
			rel, _ := filepath.Rel(root, p)
			rel = filepath.ToSlash(rel)
			report := func(pos token.Pos, text string) {
				for i, a := range allow {
					if a.Path == rel && strings.Contains(text, a.Substring) {
						used[i] = true
						return
					}
				}
				found = append(found, ModelNameFinding{Path: rel, Line: fset.Position(pos).Line, Text: text})
			}
			ast.Inspect(f, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.ImportSpec:
					return false
				case *ast.BasicLit:
					if x.Kind != token.STRING {
						return true
					}
					v, uerr := strconv.Unquote(x.Value)
					if uerr != nil {
						v = x.Value
					}
					nv := normName(v)
					for _, nd := range needles {
						if strings.Contains(nv, nd) {
							report(x.Pos(), x.Value)
							break
						}
					}
				case *ast.Ident:
					if modelIdent.MatchString(x.Name) {
						report(x.Pos(), x.Name)
					}
				}
				return true
			})
			return nil
		})
		if walkErr != nil {
			return nil, nil, walkErr
		}
	}
	for i, a := range allow {
		if !used[i] {
			stale = append(stale, a)
		}
	}
	return found, stale, nil
}
