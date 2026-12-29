package csa_test

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const pageTable = 262144

// paged is a plan that drafts chain tokens and holds the index and the attention of one layer that reads the cache's pages,
// on compute capability 10 where grouped.
func paged(t *testing.T, grouped bool, chain, hq int) (o *forward.Lowerer, index, attention *plan.LoweredLayer) {
	t.Helper()
	own := impl("vllm-csrc", "triton.attention[jit]")
	choice, attend := shapeflag.ScoresPages|shapeflag.ReusedSelection, shapeflag.SelectPages
	if grouped {
		choice, attend = choice|shapeflag.SampledTopK, shapeflag.SelectPagesGrouped
	}
	p := &plan.PoolPlan{
		ForwardRows: append([]plan.KernelImpl{own, impl("flashinfer", "BatchPrefillWithPagedKVCacheWrapper[fa2]")}, rows...),
		Drafts:      plan.DraftPolicy{Chain: chain},
		Forward: []plan.LoweredLayer{
			{Role: plan.RolePooledIndex, KernelImpl: own, Shape: plan.PrimitiveShape{Heads: 4, HeadDim: 128, N: pageTable, KVHeads: poolTokens, M: poolsChosen,
				K: 5000, Experts: 5000, Window: choice, Dtype: plan.DtypeBF16}},
			{Role: plan.RoleSelectedAttention, KernelImpl: own, Shape: plan.PrimitiveShape{Heads: hq, KVHeads: 1, HeadDim: 256, M: selected, N: poolTokens, Window: attend, Dtype: plan.DtypeBF16}},
		}}
	o, err := forward.New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o, &p.Forward[0], &p.Forward[1]
}

// kernels are the tagged kernels of ps, in launch order.
func kernels(ps []op.Problem) []facts.KernelID {
	var ks []facts.KernelID
	for _, p := range ps {
		k, _ := mcsa.KernelOf(p.Desc.Shape.Flags)
		ks = append(ks, k)
	}
	return ks
}

// moved is the bytes the tile loops of ps move to and from memory.
func moved(ps []op.Problem) (bytes int64) {
	for _, p := range ps {
		if k, _ := mcsa.KernelOf(p.Desc.Shape.Flags); k == mcsa.KernelTileLoop && p.Desc.Kind == dispatch.ProblemAttention {
			bytes += p.Desc.Shape.Batch
		}
	}
	return bytes
}

// GIVEN an index scored from the cache's pages, whose selection a drafter's later passes keep
// WHEN a verify and a drafter's passes are lowered on both GPU families
// THEN one launch prepares the rows whatever the pass, a first pass also scores and chooses, a later one does neither; the choice
// is FlashInfer's on compute capability 10, and on 9 the cooperative kernel up to 64 rows and the histogram one above.
func TestPagedIndexPreparesAlwaysAndChoosesOnce(t *testing.T) {
	for _, c := range []struct {
		grouped bool
		reqs    int
		want    facts.KernelID
	}{{false, 16, mcsa.KernelTopKCoop}, {false, 64, mcsa.KernelTopKPerRow}, {true, 16, mcsa.KernelTopKSampled}, {true, 64, mcsa.KernelTopKSampled}} {
		o, index, _ := paged(t, c.grouped, 2, 3)
		for pass, launches := range []int{3, 3, 1, 1} {
			s := listed(c.reqs, 3, 9000)
			s.Pass, s.DraftRequests, s.DraftPaddedTokens = pass, c.reqs, 3*c.reqs
			ks := kernels(problems(t, o, index, s))
			if len(ks) != launches || launches == 3 && (ks[1] != mcsa.KernelTileLoop || ks[2] != c.want) {
				t.Errorf("grouped %t, %d requests, pass %d: kernels %v, want %d with the choice %d", c.grouped, c.reqs, pass, ks, launches, c.want)
			}
		}
	}
}

// GIVEN the same rows, as verifies of three rows each and as decodes of requests of their own
// WHEN their index is scored and their selections attended
// THEN a request's keys and pages are read once for its three rows: the verifies move less, and never under a third as much.
func TestRowsOfARequestShareItsPages(t *testing.T) {
	o, index, attention := paged(t, false, 2, 3)
	for _, l := range []*plan.LoweredLayer{index, attention} {
		together, apart := moved(problems(t, o, l, listed(40, 3, 9000))), moved(problems(t, o, l, listed(120, 1, 9000)))
		if together >= apart || 3*together < apart {
			t.Errorf("%s: 40 verifies of 3 rows move %d bytes, 120 decodes %d", l.Role, together, apart)
		}
	}
}

// GIVEN rows of a verify and a prompt's
// WHEN the attention is lowered
// THEN a few rows are split over their tokens and merged, many are not; a prompt runs the same split kernel on compute
// capability 9, while on 10 FlashInfer attends it in groups of eight rows, which load fewer tiles than its rows would alone,
// between the launches that prepare and gate it.
func TestPagedAttentionSplitsFewRowsAndGroupsAPrompt(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		o, _, attention := paged(t, grouped, 2, 6)
		if few, many := problems(t, o, attention, listed(4, 3, 9000)), problems(t, o, attention, listed(1000, 3, 9000)); len(few) != 2 || len(many) != 1 {
			t.Errorf("grouped %t: 12 rows take %d launches, 3000 %d", grouped, len(few), len(many))
		}
		prompt := listed(1, 6000, 0)
		prompt.Prefill[0].PromptLen = 6000
		ps := problems(t, o, attention, prompt)
		if want := map[bool]int{false: 1, true: 4}[grouped]; len(ps) != want {
			t.Errorf("grouped %t: a prompt takes %d launches, want %d", grouped, len(ps), want)
		}
	}
	steps := func(grouped bool) (n int64) {
		o, _, attention := paged(t, grouped, 2, 6)
		prompt := listed(1, 6000, 0)
		prompt.Prefill[0].PromptLen = 6000
		for _, p := range problems(t, o, attention, prompt) {
			if p.Desc.Kind == dispatch.ProblemAttention {
				n += p.Desc.Shape.K * p.Desc.Shape.Wide[1] // a loop's steps and the bytes each loads
			}
		}
		return n
	}
	if a, b := steps(true), steps(false); a*2 > b {
		t.Errorf("groups of eight rows load %d bytes, rows alone %d", a, b)
	}
}

// GIVEN the paged operators WHEN random steps share a key THEN they lower alike.
func TestPagedStepsOfOneKeyLowerAlike(t *testing.T) {
	for _, grouped := range []bool{false, true} {
		o, index, attention := paged(t, grouped, 3, 6)
		oneKey(t, o, index, attention)
	}
}

// GIVEN a product of few rows whose depth is split in sixteen
// WHEN its programs are one cluster, and when they are not
// THEN the cluster takes one launch and no partial sum reaches memory; the others need a second launch to add them.
func TestAClusterAddsItsOwnPartialSums(t *testing.T) {
	run := func(window int) []op.Problem {
		own := impl("vllm-csrc", "_C_stable_libtorch[other]")
		p := &plan.PoolPlan{ForwardRows: rows, Forward: []plan.LoweredLayer{{Role: plan.RoleRowGEMM, KernelImpl: own,
			Shape: plan.PrimitiveShape{N: 324, K: 10240, Heads: 48, KVHeads: 128, HeadDim: 128, Experts: 16, Window: 4 | window, M: 224}}}}
		o, err := forward.New(p)
		if err != nil {
			t.Fatal(err)
		}
		ps, err := o.Counts(&p.Forward[0], &op.Counts{Tokens: 96, Padded: 96, Requests: 32}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return ps
	}
	one, two := run(shapeflag.ClusterSums), run(0)
	if len(one) != 1 || len(two) != 2 || one[0].Desc.Shape.Batch >= two[0].Desc.Shape.Batch {
		t.Errorf("a cluster takes %d launches, programs apart %d", len(one), len(two))
	}
}
