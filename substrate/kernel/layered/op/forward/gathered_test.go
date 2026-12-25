package forward_test

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/units"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/coll"
	_ "github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward/linear"
)

var gRow = plan.KernelImpl{Library: "eng", Variant: "jit", Version: "1", Arch: "sm_90a", CodeHash: "aa", Toolkit: "cuda"}

func dpEntry(role string, layer, n, m int) plan.LoweredLayer {
	return plan.LoweredLayer{Role: role, Layer: layer, KernelImpl: gRow, Shape: plan.PrimitiveShape{N: 64, M: m}, Collective: &plan.Collective{Group: n}}
}

// GIVEN plans whose attention data-parallel gathers and scatters are well formed or not
// WHEN the forward's lowerer is built
// THEN a gather inside an open region, a scatter with none open, a region running into another
// layer, a region never closed, and a gather over fewer than two ranks are refused; a well-formed
// forward is accepted and states the group's tokens as a feature it reads.
func TestAGatheredRegionIsOneLayersAndClosed(t *testing.T) {
	ex := func(layer int) plan.LoweredLayer {
		return plan.LoweredLayer{Role: plan.RoleExperts, Layer: layer, KernelImpl: gRow}
	}
	for _, tc := range []struct {
		name string
		f    []plan.LoweredLayer
		want string
	}{
		{"ok", []plan.LoweredLayer{dpEntry(plan.RoleDPGather, 0, 8, 0), ex(0), dpEntry(plan.RoleDPScatter, 0, 8, 0), ex(1)}, ""},
		{"nested", []plan.LoweredLayer{dpEntry(plan.RoleDPGather, 0, 8, 0), dpEntry(plan.RoleDPGather, 0, 8, 0), dpEntry(plan.RoleDPScatter, 0, 8, 0)}, "inside"},
		{"unopened", []plan.LoweredLayer{ex(0), dpEntry(plan.RoleDPScatter, 0, 8, 0)}, "no gather open"},
		{"spans", []plan.LoweredLayer{dpEntry(plan.RoleDPGather, 0, 8, 0), ex(1), dpEntry(plan.RoleDPScatter, 1, 8, 0)}, "not scattered before"},
		{"unclosed", []plan.LoweredLayer{dpEntry(plan.RoleDPGather, 0, 8, 0), ex(0)}, "never scattered"},
		{"one rank", []plan.LoweredLayer{dpEntry(plan.RoleDPGather, 0, 1, 0), ex(0), dpEntry(plan.RoleDPScatter, 0, 1, 0)}, "over 1 ranks"},
	} {
		o, err := forward.New(&plan.PoolPlan{Forward: tc.f})
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", tc.name, err)
		case tc.want == "" && o.Handles()&op.FeatureGroupTokens == 0:
			t.Errorf("%s: a gathered forward does not read the group's tokens", tc.name)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: %v, want an error naming %q", tc.name, err, tc.want)
		}
	}
}

// GIVEN a forward with a gathered region over 8 ranks of the step's tokens and one of the sampled rows
// WHEN an entry inside a region and one outside are counted
// THEN the entry inside runs at the group's rows (GroupTokens, n x this rank's when unstated; n x the
// requests for the sampled rows), with no pad rows and the group's requests; the entry outside runs
// at this rank's counts unchanged.
func TestAnEntryOfAGatheredRegionRunsAtTheGroupsRows(t *testing.T) {
	ex := func(layer int) plan.LoweredLayer {
		return plan.LoweredLayer{Role: plan.RoleExperts, Layer: layer, KernelImpl: gRow}
	}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{
		ex(0), dpEntry(plan.RoleDPGather, 0, 8, 0), ex(0), dpEntry(plan.RoleDPScatter, 0, 8, 0),
		dpEntry(plan.RoleDPGather, 1, 8, 1), ex(1), dpEntry(plan.RoleDPScatter, 1, 8, 1),
	}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range []int{0, 30, 200} {
		c := &op.Counts{Tokens: 20, Padded: 24, PadTokens: 4, Requests: 3, GroupTokens: group, Launch: plan.LaunchEager}
		if got := o.Gathered(&p.Forward[0], c); *got != *c {
			t.Fatalf("group %d: an entry outside the regions runs at %+v", group, got)
		}
		rows := 8 * 24
		if group > 0 {
			rows = max(group, 24)
		}
		g := o.Gathered(&p.Forward[2], c)
		if g.Tokens != rows || g.Padded != rows || g.PadTokens != 0 || g.GroupTokens != 0 || g.Requests != 24 {
			t.Fatalf("group %d: the gathered entry runs at %+v, want %d rows of 24 requests", group, g, rows)
		}
		s := o.Gathered(&p.Forward[5], c)
		if s.Tokens != 24 || s.Padded != 24 || s.Requests != 24 {
			t.Fatalf("group %d: the sampled region's entry runs at %+v, want 8 x 3 rows", group, s)
		}
	}
}

// GIVEN a linear entry inside a gathered region and the same entry outside it
// WHEN their problems are lowered
// THEN the GEMM inside runs over the group's rows and the one outside over this rank's.
func TestCountsRunAGatheredEntryAtTheGroupsRows(t *testing.T) {
	lin := func(layer int) plan.LoweredLayer {
		return plan.LoweredLayer{Role: plan.RoleLinear, Layer: layer, KernelImpl: gRow, Primitive: plan.PrimGEMM,
			Shape: plan.PrimitiveShape{N: 256, K: 128, Format: units.QuantFormat{PayloadBits: 16}}}
	}
	p := &plan.PoolPlan{Forward: []plan.LoweredLayer{lin(0), dpEntry(plan.RoleDPGather, 0, 8, 0), lin(0), dpEntry(plan.RoleDPScatter, 0, 8, 0)}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	c := &op.Counts{Tokens: 20, Padded: 20, Requests: 3, GroupTokens: 100, Launch: plan.LaunchEager}
	out, err := o.Counts(&p.Forward[0], c, nil)
	if err != nil || len(out) == 0 {
		t.Fatal(err)
	}
	in, err := o.Counts(&p.Forward[2], c, nil)
	if err != nil || len(in) == 0 {
		t.Fatal(err)
	}
	if out[0].Desc.Shape.M != 20 || in[0].Desc.Shape.M != 100 {
		t.Fatalf("outside %d rows, inside %d rows; want 20 and 100", out[0].Desc.Shape.M, in[0].Desc.Shape.M)
	}
}

// GIVEN a target and a drafter of a three-draft chain that each share linears over 8 data-parallel ranks, one over the
// step's tokens and one over the sampled rows
// WHEN a verify step of 3 requests is counted, the group's ranks alike and with the group's tokens stated, and a prompt's
// chunk that no request samples
// THEN the target's run over every row the group verifies; the drafter's first pass over the tokens the group schedules and
// each later pass over one row for each request the group drafts for; every head over the group's sampled rows; and where
// no request samples, the drafter's head gathers nothing.
func TestADraftersPassRunsAtTheRowsTheGroupDrafts(t *testing.T) {
	lin := func(layer int) plan.LoweredLayer {
		return plan.LoweredLayer{Role: plan.RoleLinear, Layer: layer, KernelImpl: gRow, Primitive: plan.PrimGEMM,
			Shape: plan.PrimitiveShape{N: 256, K: 128, Format: units.QuantFormat{PayloadBits: 16}}}
	}
	head := lin(1)
	head.Role = plan.RoleLMHead
	shared := []plan.LoweredLayer{dpEntry(plan.RoleDPGather, 0, 8, 0), lin(0), dpEntry(plan.RoleDPScatter, 0, 8, 0),
		dpEntry(plan.RoleDPGather, 1, 8, 1), head, dpEntry(plan.RoleDPScatter, 1, 8, 1)}
	p := &plan.PoolPlan{Forward: shared, DraftLayers: append([]plan.LoweredLayer(nil), shared...),
		Drafts:      plan.DraftPolicy{Chain: 3, FirstPassRows: plan.FirstPassScheduled, PassRequests: plan.PassRequestsSampling},
		ForwardRows: []plan.KernelImpl{{Library: "pytorch", Variant: "aten", Version: "1", Arch: "sm_90a", CodeHash: "aa", Toolkit: "cuda"}}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	rows := func(l *plan.LoweredLayer, c op.Counts) int64 {
		ps, err := o.Counts(l, &c, nil)
		if err != nil || len(ps) == 0 {
			t.Fatalf("%s: %d problems, %v", l.Role, len(ps), err)
		}
		return int64(ps[0].Desc.Shape.M)
	}
	for _, c := range []struct{ group, drafting int }{{0, 24}, {4 * 10, 10}, {4 * 200, 200}} {
		v := op.Counts{Tokens: 12, Padded: 12, Requests: 3, DraftRequests: 3, SampledRows: 12, GroupTokens: c.group, Launch: plan.LaunchEager}
		if got := rows(&p.Forward[1], v); got != int64(4*c.drafting) {
			t.Errorf("group %d: the target shares %d rows, want %d", c.group, got, 4*c.drafting)
		}
		if got := rows(&p.Forward[4], v); got != 8*12 {
			t.Errorf("group %d: the target's head samples %d rows, want every row 8 ranks verify", c.group, got)
		}
		for pass, want := range map[int]int{1: 4 * c.drafting, 2: c.drafting, 3: c.drafting} {
			d := v
			d.Pass = pass
			if got := rows(&p.DraftLayers[1], d); got != int64(want) {
				t.Errorf("group %d: the drafter's pass %d shares %d rows, want %d", c.group, pass, got, want)
			}
			if got := rows(&p.DraftLayers[4], d); got != 8*3 {
				t.Errorf("group %d: the drafter's head in pass %d samples %d rows, want one for each of 8 ranks' 3 requests", c.group, pass, got)
			}
		}
	}
	chunk := op.Counts{Tokens: 4096, Padded: 4096, Requests: 1, Pass: 1, Launch: plan.LaunchEager}
	for _, i := range []int{3, 5} {
		if ps, err := o.Counts(&p.DraftLayers[i], &chunk, nil); err != nil || len(ps) != 0 {
			t.Errorf("%s of a chunk no request samples: %d problems, %v", p.DraftLayers[i].Role, len(ps), err)
		}
	}
}
