package latencykernel

import (
	"go/ast"
	"go/types"
	"reflect"
	"sort"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered"
	lt "github.com/inference-sim/inference-sim/substrate/kernel/layered/layeredtest"
)

const contractKernel = "github.com/inference-sim/inference-sim/substrate/contracts/kernel"

// assertedMethods is every method of every interface an engine's cost-model adapter asserts a
// kernel.Kernel to (W2 finding 1): what a kernel must answer for the engine to see a capability.
func assertedMethods(t *testing.T) map[string]*types.Func {
	t.Helper()
	cfg := &packages.Config{Dir: "../..", Mode: packages.NeedName | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo | packages.NeedImports | packages.NeedDeps}
	pkgs, err := packages.Load(cfg, "./engines/...")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*types.Func{}
	for _, p := range pkgs {
		for _, f := range p.Syntax {
			ast.Inspect(f, func(n ast.Node) bool {
				a, ok := n.(*ast.TypeAssertExpr)
				if !ok || a.Type == nil {
					return true
				}
				named, ok := p.TypesInfo.TypeOf(a.X).(*types.Named)
				if !ok || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != contractKernel || named.Obj().Name() != "Kernel" {
					return true
				}
				iface, ok := p.TypesInfo.TypeOf(a.Type).Underlying().(*types.Interface)
				if !ok {
					return true
				}
				for i := 0; i < iface.NumMethods(); i++ {
					m := iface.Method(i)
					out[m.Name()] = m
				}
				return true
			})
		}
	}
	return out
}

// GIVEN the interfaces the engines type-assert on a kernel, WHEN the layered core wraps today's,
// THEN *Layered answers every one of their methods with the same signature *Kernel answers it
// with, so no capability an engine reads disappears behind the wrapper.
func TestLayeredForwardsWhatEnginesAssert(t *testing.T) {
	asserted := assertedMethods(t)
	if len(asserted) < 10 {
		t.Fatalf("found only %d asserted methods: the scan is not reading the engines", len(asserted))
	}
	lay, today := reflect.TypeOf((*Layered)(nil)), reflect.TypeOf((*Kernel)(nil))
	var names []string
	for n := range asserted {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		km, kok := today.MethodByName(n)
		lm, lok := lay.MethodByName(n)
		switch {
		case !kok:
			continue // a capability today's core does not have either
		case !lok:
			t.Errorf("engines assert %s, which *Kernel answers and *Layered does not", n)
		case km.Type.NumIn() != lm.Type.NumIn() || !sameSignature(km.Type, lm.Type):
			t.Errorf("%s: *Layered has %v, *Kernel %v", n, lm.Type, km.Type)
		}
	}
}

// sameSignature compares two method types past their receivers.
func sameSignature(a, b reflect.Type) bool {
	if a.NumOut() != b.NumOut() || a.IsVariadic() != b.IsVariadic() {
		return false
	}
	for i := 1; i < a.NumIn(); i++ {
		if a.In(i) != b.In(i) {
			return false
		}
	}
	for i := 0; i < a.NumOut(); i++ {
		if a.Out(i) != b.Out(i) {
			return false
		}
	}
	return true
}

// standinLayered is today's core for a real scenario, with its step time priced by a stand-in
// layered core.
func standinLayered(t *testing.T) (*Kernel, *layered.Core, *Layered) {
	t.Helper()
	k, err := NewGrouped(openPricing(t, ""), strideRules{}.KVCacheGroups)
	if err != nil {
		t.Fatal(err)
	}
	p := lt.Model(4, 1)
	core, err := layered.New(layered.Inputs{Plan: p, Chip: lt.Chip(t), Theta: lt.Theta(t), Layers: layered.Layers{
		Facts: lt.Facts{}, Costs: lt.Costs{}, Prices: lt.Prices{}, Dispatch: lt.Chooser(), Ops: lt.NewOps(p, lt.All)}})
	if err != nil {
		t.Fatal(err)
	}
	return k, core, NewLayered(k, core)
}

// GIVEN a batch stating decoders as totals against the wrapper's bounds, WHEN the wrapper prices
// it, THEN the step time is the layered core's over its own bounds, the FLOPs and verified
// drafts are today's over today's bounds.
func TestLayeredSplitsTheBoundsBetweenItsCores(t *testing.T) {
	k, core, l := standinLayered(t)
	tb, _ := k.DecodeBounds()
	cb, _ := core.DecodeBounds()
	bounds, _ := l.DecodeBounds()
	if !reflect.DeepEqual(bounds, append(append([]kernel.DecodeBound(nil), tb...), cb...)) {
		t.Fatalf("bounds %v are not today's %v then the layered core's %v", bounds, tb, cb)
	}
	r := lt.Stream(t.Name())
	for i := 0; i < 50; i++ {
		b := lt.RandomBatch(r, bounds)
		b.Reqs = nil // the decoders as totals alone
		mine, theirs := b, b
		mine.Decodes.Bounded = b.Decodes.Bounded[len(tb):]
		theirs.Decodes.Bounded = b.Decodes.Bounded[:len(tb)]
		if got, want := l.StepTime(b), core.StepTime(mine); !reflect.DeepEqual(got, want) {
			t.Fatalf("step %d: wrapper %v, layered core over its bounds %v", i, got.Overlap, want.Overlap)
		}
		if got, want := l.StepFLOPs(b), k.StepFLOPs(theirs); got != want {
			t.Fatalf("step %d: wrapper FLOPs %v, today's over its bounds %v", i, got, want)
		}
	}
}

// GIVEN two clones of the wrapper, WHEN one's provenance is written to, THEN neither the other's
// nor today's changes (W2 finding 25: today's slice is shared and must not be appended into).
func TestLayeredProvenanceIsNeverShared(t *testing.T) {
	k, core, l := standinLayered(t)
	before := append([]kernel.CoefficientOrigin(nil), k.Provenance()...)
	a, b := l.Clone(), l.Clone()
	pa := a.Provenance()
	if len(pa) != len(before)+len(core.Origins()) || len(core.Origins()) == 0 {
		t.Fatalf("provenance has %d entries; today's %d and θ's %d", len(pa), len(before), len(core.Origins()))
	}
	for i := range pa {
		pa[i] = kernel.CoefficientOrigin{}
	}
	_ = append(k.Provenance(), kernel.CoefficientOrigin{})
	if !reflect.DeepEqual(k.Provenance(), before) || reflect.DeepEqual(b.Provenance(), pa) {
		t.Error("writing one clone's provenance changed another's or today's")
	}
}

// GIVEN the wrapper WHEN a drafting caller asks for the bounds it states width totals against
// (kernel.DraftTotaler) THEN it gets today's drafting bounds followed by the layered core's (the
// list own() cuts), not today's alone, which would hand the layered core a misaligned part.
func TestLayeredDraftBoundsAreBothCores(t *testing.T) {
	k, core, l := standinLayered(t)
	tb, tok := k.DraftDecodeBounds()
	cb, cok := core.DecodeBounds()
	got, ok := l.DraftDecodeBounds()
	if want := append(append([]kernel.DecodeBound(nil), tb...), cb...); !reflect.DeepEqual(got, want) || ok != (tok && cok) {
		t.Fatalf("draft bounds %v (ok %v), want today's %v then the layered core's %v (ok %v)", got, ok, tb, cb, tok && cok)
	}
	if len(cb) == 0 {
		t.Fatal("the stand-in core declares bounds, so the two lists differ")
	}
}
