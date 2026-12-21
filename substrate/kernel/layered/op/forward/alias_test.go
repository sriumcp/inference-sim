package forward_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/experts"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
)

// GIVEN a plan whose forward rows are an engine's own (no vLLM row names among them)
// WHEN a role asks for a row by the name another engine runs it on
// THEN RowFor answers the engine's aliased row and refuses a name with no alias; RowIn answers the
// role's own alias first and falls back to the plan-wide one; Stands holds for the entry's own row
// and for a name aliased to it, and not for a name aliased elsewhere. With no aliases every name
// is answered as it is (the vLLM plans' behaviour).
func TestAliasesMapForeignRowNamesToTheEnginesRows(t *testing.T) {
	a := plan.KernelImpl{Library: "eng", Variant: "jit", Version: "1", Arch: "sm_90a", CodeHash: "aa", Toolkit: "cuda"}
	b := plan.KernelImpl{Library: "eng", Variant: "sum", Version: "1", Arch: "sm_90a", CodeHash: "bb", Toolkit: "cuda"}
	l := plan.LoweredLayer{Role: plan.RoleExperts, KernelImpl: a}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{l}, ForwardRows: []plan.KernelImpl{b}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	ja, _ := o.RowFor("eng", "jit")
	jb, _ := o.RowFor("eng", "sum")
	if _, err := o.RowFor("pytorch", "aten"); err == nil {
		t.Fatal("no aliases: a foreign name was answered")
	}
	if !o.Stands(&l, "eng", "jit") || o.Stands(&l, "vllm", "marlin") {
		t.Fatal("no aliases: Stands answers other than the entry's own row")
	}
	o.Aliases = map[[2]string][2]string{{"pytorch", "aten"}: {"eng", "jit"}, {"vllm", "marlin"}: {"eng", "jit"}, {"x", "y"}: {"eng", "sum"}}
	o.RoleAliases = map[string]map[[2]string][2]string{plan.RoleExperts: {{"pytorch", "aten"}: {"eng", "sum"}}}
	if id, err := o.RowFor("pytorch", "aten"); err != nil || id != ja {
		t.Errorf("RowFor alias: %v %v, want %v", id, err, ja)
	}
	if _, err := o.RowFor("pytorch", "other"); err == nil {
		t.Error("RowFor answered a name with no alias")
	}
	if id, err := o.RowIn(&l, "pytorch", "aten"); err != nil || id != jb {
		t.Errorf("RowIn: the role's alias %v %v, want %v", id, err, jb)
	}
	other := plan.LoweredLayer{Role: plan.RoleLinear, KernelImpl: a}
	if id, err := o.RowIn(&other, "pytorch", "aten"); err != nil || id != ja {
		t.Errorf("RowIn in another role: %v %v, want the plan-wide alias %v", id, err, ja)
	}
	if !o.Stands(&l, "vllm", "marlin") || o.Stands(&l, "x", "y") {
		t.Error("Stands: an alias to the entry's row must stand, one to another row must not")
	}
}
