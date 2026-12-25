package forward

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
)

// requestsSeen is a test role recording the requests its entry is asked for.
var requestsSeen []int

func init() {
	for _, n := range []string{"test_draft_body", "test_draft_head"} {
		RegisterRole(n, Role{Counts: func(_ *Lowerer, _ *plan.LoweredLayer, c *op.Counts, dst []op.Problem) ([]op.Problem, error) {
			requestsSeen = append(requestsSeen, c.Requests)
			return dst, nil
		}})
	}
	sampledRoles["test_draft_head"] = true
}

func draftLowerer(t *testing.T, drafts plan.DraftPolicy) *Lowerer {
	t.Helper()
	k := plan.KernelImpl{Library: "l", Version: "x", Variant: "v", Arch: "sm_90a", CodeHash: "h", Toolkit: "t"}
	p := &plan.PoolPlan{Drafts: drafts,
		Graphs:      plan.GraphPolicy{Mode: plan.GraphByBatch, Buckets: []int{1, 2, 4, 8, 16, 24, 32}},
		Forward:     []plan.LoweredLayer{{Role: "test_draft_body", KernelImpl: k}, {Role: "test_draft_head", KernelImpl: k}},
		DraftLayers: []plan.LoweredLayer{{Role: "test_draft_body", KernelImpl: k}, {Role: "test_draft_head", KernelImpl: k}}}
	o, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

var chain3 = plan.DraftPolicy{Chain: 3, FirstPassRows: plan.FirstPassScheduled, PassRequests: plan.PassRequestsSampling}

// GIVEN a plan stating a drafter's forward WHEN it is lowered THEN it is refused without speculation,
// for a tree or a parallel block of fewer queries than drafts and with an entry no role lowers; draft layers
// stated by primitive alone are no drafter forward; a drafter forward handles FeatureDrafts; its passes are the
// chain's length while any request drafts, and none when the step skips drafting or nothing drafts.
func TestADrafterForwardRunsTheChainsPassesWhileARequestDrafts(t *testing.T) {
	for _, bad := range []plan.DraftPolicy{{}, {Chain: 3, TreeTopK: 2, FirstPassRows: plan.FirstPassScheduled}, {Chain: 3, BlockQueries: 2}} {
		k := plan.KernelImpl{Library: "l", Version: "x", Variant: "v", Arch: "sm_90a", CodeHash: "h", Toolkit: "t"}
		if _, err := New(&plan.PoolPlan{Drafts: bad, DraftLayers: []plan.LoweredLayer{{Role: "test_draft_body", KernelImpl: k}}}); err == nil {
			t.Fatalf("a drafter forward under %+v was lowered", bad)
		}
	}
	k := plan.KernelImpl{Library: "l", Version: "x", Variant: "v", Arch: "sm_90a", CodeHash: "h", Toolkit: "t"}
	if _, err := New(&plan.PoolPlan{Drafts: chain3, DraftLayers: []plan.LoweredLayer{{Role: "test_draft_body", KernelImpl: k}, {Primitive: plan.PrimGEMM, KernelImpl: k}}}); err == nil {
		t.Fatal("a drafter forward with an entry no role lowers was lowered")
	}
	if o, err := New(&plan.PoolPlan{Drafts: chain3, DraftLayers: []plan.LoweredLayer{{Primitive: plan.PrimGEMM}}}); err != nil || o.Handles()&op.FeatureDrafts != 0 {
		t.Fatalf("draft layers stated by primitive alone: %v, or taken for a drafter forward", err)
	}
	o := draftLowerer(t, chain3)
	if o.Handles()&op.FeatureDrafts == 0 {
		t.Fatal("a drafter forward does not handle drafts")
	}
	if p, _ := o.Passes(&op.Counts{DraftRequests: 5}); p != 3 {
		t.Fatalf("5 drafting requests: %d passes", p)
	}
	if p, _ := o.Passes(&op.Counts{DraftRequests: 5, SkipDrafts: true}); p != 0 {
		t.Fatalf("a skipped draft: %d passes", p)
	}
	o.Plan.Drafts.FirstPassRows = plan.FirstPassRows("other")
	if p, _ := o.Passes(&op.Counts{Requests: 2}); p != 0 {
		t.Fatalf("no request drafts: %d passes", p)
	}
}

// GIVEN a batch-keyed graph and a chain of 3 (verify width 4) WHEN n requests verify THEN the target
// pass and the drafter's first pass (over the scheduled rows) run width rows for each request of n's
// bucket, which is exactly width times an n-request one-row step's (metamorphic); the later passes run
// one row for each drafting request at its bucket, or the drafter's agreed width when larger; and eager
// launches run their tokens unrounded.
func TestAVerifyRunsTheBucketOfItsRequestsAtTheVerifyWidth(t *testing.T) {
	o := draftLowerer(t, chain3)
	for _, n := range []int{1, 3, 5, 9, 17, 25} {
		one := o.Padded(&op.Counts{Tokens: n, Padded: n, Requests: n, Launch: plan.LaunchGraph})
		for _, pass := range []int{0, 1} {
			v := &op.Counts{Tokens: 4 * n, Padded: 4 * n, Requests: n, DraftRequests: n, Pass: pass, Launch: plan.LaunchGraph}
			if got := o.Padded(v); got != 4*one {
				t.Fatalf("pass %d, %d verifies: %d rows, want 4 x %d", pass, n, got, one)
			}
			v.Launch = plan.LaunchEager
			if got := o.Padded(v); got != int64(4*n) {
				t.Fatalf("pass %d, %d eager verifies: %d rows", pass, n, got)
			}
		}
		for _, pass := range []int{2, 3} {
			d := &op.Counts{Tokens: 4 * n, Padded: 4 * n, Requests: n, DraftRequests: n, Pass: pass, Launch: plan.LaunchGraph}
			if got := o.Padded(d); got != one {
				t.Fatalf("pass %d, %d drafting: %d rows, want %d", pass, n, got, one)
			}
			d.DraftPaddedTokens = 40
			if got := o.Padded(d); got != 40 { // past every bucket
				t.Fatalf("pass %d, %d drafting at width 40: %d rows", pass, n, got)
			}
		}
	}
	// 20 one-row decodes (a step that does not verify) run the 24-request graph, not 4 x the 8-request one
	if got := o.Padded(&op.Counts{Tokens: 20, Padded: 20, Requests: 20, DraftRequests: 20, Launch: plan.LaunchGraph}); got != 24 {
		t.Fatalf("20 one-row decodes: %d rows, want 24", got)
	}
}

// GIVEN a verify step sampling every verified row (SampledRows) WHEN the target's entries are lowered
// THEN only the head's roles read the sampled rows as their requests, the body the step's requests; and
// in a drafter's pass every entry reads the drafting requests.
func TestOnlyTheHeadReadsTheSampledRowsAndADraftPassItsDraftingRequests(t *testing.T) {
	o := draftLowerer(t, chain3)
	c := &op.Counts{Tokens: 12, Padded: 12, Requests: 3, DraftRequests: 2, SampledRows: 12, Launch: plan.LaunchEager}
	requestsSeen = nil
	for i := range o.Plan.Forward {
		if _, err := o.Counts(&o.Plan.Forward[i], c, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(requestsSeen) != 2 || requestsSeen[0] != 3 || requestsSeen[1] != 12 {
		t.Fatalf("target body and head read %v, want [3 12]", requestsSeen)
	}
	requestsSeen = nil
	d := *c
	d.Pass = 2
	for i := range o.Plan.DraftLayers {
		if _, err := o.Counts(&o.Plan.DraftLayers[i], &d, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(requestsSeen) != 2 || requestsSeen[0] != 2 || requestsSeen[1] != 2 {
		t.Fatalf("a draft pass read %v, want [2 2]", requestsSeen)
	}
}

// GIVEN a parallel block of 4 queries drafting 3 tokens, its context, block and sequential entries, over a
// batch-keyed graph WHEN n requests verify THEN the context pass runs the target's rows, the block 4 rows for each
// request of n's bucket with its head over the 3 that sample, and the sequential head one row for each; an agreed
// width of w requests' queries runs w requests; and with nothing drafting only the context pass is left.
func TestAParallelBlockRunsItsContextItsQueriesAndItsSequentialHead(t *testing.T) {
	k := plan.KernelImpl{Library: "l", Version: "x", Variant: "v", Arch: "sm_90a", CodeHash: "h", Toolkit: "t"}
	entry := func(role string, part plan.DraftPart) plan.LoweredLayer {
		return plan.LoweredLayer{Role: role, KernelImpl: k, DraftPart: part}
	}
	p := &plan.PoolPlan{Drafts: plan.DraftPolicy{Chain: 3, BlockQueries: 4, PassRequests: plan.PassRequestsVerifying},
		Graphs:  plan.GraphPolicy{Mode: plan.GraphByBatch, Buckets: []int{1, 2, 4, 8}},
		Forward: []plan.LoweredLayer{entry("test_draft_body", "")},
		DraftLayers: []plan.LoweredLayer{entry("test_draft_body", plan.DraftContext), entry("test_draft_body", plan.DraftBlock),
			entry("test_draft_head", plan.DraftBlock), entry("test_draft_head", plan.DraftSequential)}}
	o, err := New(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{1, 3, 5, 8} {
		c := op.Counts{Tokens: 4 * n, Padded: 4 * n, Requests: n, DraftRequests: n, SampledRows: 4 * n, Launch: plan.LaunchGraph}
		target, one := o.Padded(&c), o.Padded(&op.Counts{Tokens: n, Padded: n, Requests: n, Launch: plan.LaunchGraph})
		for pass, want := range map[int]int64{op.PassContext: target, op.PassBlock: 4 * one, op.PassSequential: one} {
			c.Pass = pass
			if got := o.Padded(&c); got != want {
				t.Fatalf("%d requests, pass %d: %d rows, want %d", n, pass, got, want)
			}
		}
		for _, x := range []struct{ pass, entry, want int }{{op.PassContext, 0, n}, {op.PassBlock, 1, n}, {op.PassBlock, 2, 3 * n}, {op.PassSequential, 3, n}} {
			requestsSeen, c.Pass = nil, x.pass
			if _, err := o.Counts(&p.DraftLayers[x.entry], &c, nil); err != nil || requestsSeen[0] != x.want {
				t.Fatalf("%d requests, pass %d entry %d: %v requests (%v), want %d", n, x.pass, x.entry, requestsSeen, err, x.want)
			}
		}
	}
	wide := op.Counts{Tokens: 4, Padded: 4, Requests: 1, DraftRequests: 1, DraftPaddedTokens: 4 * 7, Pass: op.PassBlock, Launch: plan.LaunchEager}
	if got := o.Padded(&wide); got != 28 {
		t.Fatalf("an agreed width of 7 requests: %d block rows, want 28", got)
	}
	if n, _ := o.Passes(&op.Counts{DraftRequests: 2}); n != op.PassSequential {
		t.Fatalf("drafting: passes up to %d", n)
	}
	for _, c := range []op.Counts{{Requests: 2}, {DraftRequests: 2, SkipDrafts: true}} {
		if n, _ := o.Passes(&c); n != op.PassContext {
			t.Fatalf("nothing drafts %+v: passes up to %d, want the context's alone", c, n)
		}
	}
	p.Drafts.BlockQueries = 0
	if _, err := New(p); err == nil {
		t.Fatal("an autoregressive chain with a parallel block's passes was lowered")
	}
}
