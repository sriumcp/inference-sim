package fastpath

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

const testList = `
window_floor: 0.3
exemptions:
  - reason: "pp"
    ref: "RFC x"
    scenarios: [a.yaml, b.yaml]
  - reason: "` + WindowReason + `"
    ref: "RFC y"
    scenarios: [slow.yaml]
not_runnable:
  - scenario: broken.yaml
    because: "refused"
`

func mustParse(t *testing.T, s string) *List {
	t.Helper()
	l, err := Parse([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// TestCheck_Laws is the gate's rule table: each case is one law of List.Check, stated as the
// outcomes that keep it and the problem that breaks it.
func TestCheck_Laws(t *testing.T) {
	l := mustParse(t, testList)
	fast := func(s string) Outcome { return Outcome{Scenario: s, DeltaSteps: 10, WindowShare: 0.9} }
	pp := func(s string) Outcome {
		return Outcome{Scenario: s, FullSteps: 10, WindowShare: 0.9, Refusals: map[string]int64{"pp": 1}}
	}
	base := []Outcome{pp("a.yaml"), pp("b.yaml"), {Scenario: "slow.yaml", DeltaSteps: 5, WindowShare: 0.1},
		{Scenario: "broken.yaml", StartErr: "refused"}}
	if p := l.Check(base); len(p) != 0 {
		t.Fatalf("the listed outcomes pass: %v", p)
	}
	cases := []struct {
		name string
		mut  func([]Outcome) []Outcome
		want string
	}{
		{"a fast scenario passes unlisted", func(o []Outcome) []Outcome { return append(o, fast("new.yaml")) }, ""},
		{"a new reason fails", func(o []Outcome) []Outcome {
			return append(o, Outcome{Scenario: "c.yaml", FullSteps: 1, Refusals: map[string]int64{"dspark": 1}})
		}, `c.yaml: leaves the fast path for an unlisted reason: "dspark"`},
		{"a listed reason on an unlisted scenario fails", func(o []Outcome) []Outcome { return append(o, pp("c.yaml")) },
			`c.yaml: leaves the fast path for an unlisted reason: "pp"`},
		{"an exemption that no longer refuses is stale", func(o []Outcome) []Outcome { o[0] = fast("a.yaml"); return o },
			`a.yaml: stale exemption "pp"`},
		{"full steps without a reason are a silent fallback", func(o []Outcome) []Outcome {
			return append(o, Outcome{Scenario: "s.yaml", FullSteps: 3, WindowShare: 0.9})
		}, "s.yaml: silent fallback"},
		{"a listed scenario that is not run is stale", func(o []Outcome) []Outcome { return o[1:] }, "a.yaml: stale exemption: no such scenario"},
		{"windows under the floor fail", func(o []Outcome) []Outcome {
			return append(o, Outcome{Scenario: "w.yaml", DeltaSteps: 1, WindowShare: 0.29})
		}, "w.yaml: macro windows cover 0.290"},
		{"a window exemption over the floor is stale", func(o []Outcome) []Outcome { o[2].WindowShare = 0.5; return o },
			`slow.yaml: stale exemption "` + WindowReason},
		{"a scenario that does not run must be listed", func(o []Outcome) []Outcome {
			return append(o, Outcome{Scenario: "x.yaml", StartErr: "boom"})
		}, "x.yaml: does not run"},
		{"a not_runnable scenario that runs is stale", func(o []Outcome) []Outcome { o[3] = fast("broken.yaml"); return o },
			"broken.yaml: stale not_runnable"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			o := c.mut(append([]Outcome(nil), base...))
			p := l.Check(o)
			if c.want == "" {
				if len(p) != 0 {
					t.Fatalf("problems %v", p)
				}
				return
			}
			if len(p) != 1 || !strings.HasPrefix(p[0], c.want) {
				t.Fatalf("problems %v, want one starting %q", p, c.want)
			}
		})
	}
}

// TestParse_RefusesMalformedLists: a list without a reason, a reference or scenarios, a repeated
// reason, or a layered scenario exempt is refused.
func TestParse_RefusesMalformedLists(t *testing.T) {
	for name, s := range map[string]string{
		"no ref":      "window_floor: 0.3\nexemptions:\n  - reason: r\n    scenarios: [a]\n",
		"no reason":   "window_floor: 0.3\nexemptions:\n  - ref: x\n    scenarios: [a]\n",
		"no scenario": "window_floor: 0.3\nexemptions:\n  - reason: r\n    ref: x\n",
		"twice":       "window_floor: 0.3\nexemptions:\n  - {reason: r, ref: x, scenarios: [a]}\n  - {reason: r, ref: x, scenarios: [b]}\n",
		"layered":     "window_floor: 0.3\nexemptions:\n  - {reason: r, ref: x, scenarios: [a.yaml@layered]}\n",
		"no floor":    "exemptions: []\n",
		"unknown key": "window_floor: 0.3\nexemption: []\n",
	} {
		if _, err := Parse([]byte(s)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestUnlisted is the harness guard's rule: a refusal is allowed only for a listed reason.
func TestUnlisted(t *testing.T) {
	l := mustParse(t, testList)
	got := l.Unlisted(map[string]int64{"pp": 2, "dspark": 1, "z": 1})
	if strings.Join(got, ",") != "dspark,z" {
		t.Fatalf("Unlisted = %v", got)
	}
	if len(l.Unlisted(map[string]int64{"pp": 1})) != 0 || len(l.Unlisted(nil)) != 0 {
		t.Fatal("a listed reason, or none, is allowed")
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
