// Original to blis-vllm.

package vllm

import (
	"errors"
	"fmt"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

// The delta capability of a data-parallel group (RFC delta-engine-contract, vLLM DP). Each rank is
// a delta engine of its own (Engine.startDeltas: its batches state steady decoders, its scheduler
// runs the event-driven path); one lockstep iteration's delta is its ranks' deltas side by side: a
// request lives on one rank, so the steady set is the union of the ranks', the count their sum,
// the joins and leaves theirs, and a result's Except the union of the ranks'. It mirrors SGLang's
// attention-DP group (engines/sglang/core/sglang/dpgroup_delta.go).
//
// Nothing of vLLM's DP coordination changes: every rank still runs its step of run_busy_loop
// (DPEngineCoreProc, vllm/v1/engine/core.py:2885-2969@3b3ffc97) through core.DP, an idle rank its
// dummy batch (execute_dummy_batch, vllm/v1/worker/gpu_worker.py:1616-1622@3b3ffc97), and the
// iteration is priced with the group's padding from the all-reduce of each rank's token count
// (sync_cudagraph_and_dp_padding, vllm/v1/worker/gpu/dp_utils.py:49-80, 181-220@3b3ffc97), the
// count now each rank's listed rows plus its steady totals (DPTotalsPricer).
//
// A rank that sits out an iteration the group runs (it schedules nothing that runs tokens, or
// nothing at all while its batch queue blocks) did not run its steady decoders in it: they leave
// the group's steady set there, and the rank lists them in its next batch (Engine.sitOut). This
// keeps the contract's rule that a steady decoder was run by the previous non-empty batch.
//
// The form is the same whoever balances: under hybrid balancing the group is still driven as one
// engine, and under external balancing each rank's endpoint view (dprankview) answers for its
// rank, the leader's view stepping the group by these methods and the host splitting each
// iteration's delta by rank (RankSteady).

// DPTotalsPricer prices a lockstep iteration of a data-parallel group whose ranks state steady
// decoders by totals: DPPricer's StepTimesAcrossDP and the class splits of the ranks' listed
// batches, rank i also running the steady decoders totals[i] states (nil for none).
type DPTotalsPricer interface {
	TotalsPricer
	StepTimesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) []engine.Duration
	StepTimesClassesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) ([]engine.Duration, []map[string]int64)
	StepClassNanosAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) []map[string]int64
}

// dpDelta is the group's side of the delta capability.
type dpDelta struct {
	on bool
}

// DeltaReady implements engine.DeltaGate: the group's pricer prices a lockstep iteration from
// totals, and every rank offers deltas. It is DeltaRefusal's "".
func (g *DPGroup) DeltaReady() bool { return g.DeltaRefusal() == "" }

// RefuseNoDPTotals is the group's own refusal (engine.DeltaRefuser).
const RefuseNoDPTotals = "vllm: data-parallel group whose pricer prices no lockstep iteration from totals (DPTotalsPricer)"

// DeltaRefusal implements engine.DeltaRefuser: the group's own reason, else its first rank's.
func (g *DPGroup) DeltaRefusal() string {
	if _, ok := g.pricer.(DPTotalsPricer); !ok {
		return RefuseNoDPTotals
	}
	for _, r := range g.ranks {
		if why := r.e.DeltaRefusal(); why != "" {
			return why
		}
	}
	return ""
}

// started reports whether the group has run an iteration, after which its form is fixed.
func (g *DPGroup) started() bool {
	return g.iterations > 0 || len(g.inflight) > 0 || g.nextID > 0
}

// SetSpeculativeDeltas implements engine.SpeculativeDeltas for every rank: a verify of all K
// drafts by a rank's steady decoder is a steady drafter of width 1+K, each rank's priced from its
// width totals and its drafter's pass (DPTotalsPricer over kernel.DecodeTotals.Width and Draft).
func (g *DPGroup) SetSpeculativeDeltas(on bool) error {
	if g.delta.on || g.started() {
		return errors.New("vllm: SetSpeculativeDeltas after the group's first iteration")
	}
	for _, r := range g.ranks {
		if err := r.e.SetSpeculativeDeltas(on); err != nil {
			return err
		}
	}
	return nil
}

// ScheduleDelta implements engine.DeltaScheduler: Schedule, each rank's batch built by its deltas.
func (g *DPGroup) ScheduleDelta(now engine.Time) (engine.Batch, error) {
	if !g.delta.on {
		if g.started() {
			return engine.Batch{}, errors.New("vllm: ScheduleDelta after Schedule: a group is driven by deltas for its whole life or not at all")
		}
		g.delta.on = true
		for _, r := range g.ranks {
			r.e.startDeltas()
		}
	}
	return g.schedulePublic(now)
}

// CompleteDelta implements engine.DeltaCompleter: Complete, each rank's result a delta, the
// group's Except the union of the ranks'.
func (g *DPGroup) CompleteDelta(id engine.BatchID, o engine.Outcome, end engine.Time) (engine.Result, error) {
	if !g.delta.on {
		return engine.Result{}, errors.New("vllm: CompleteDelta of a group not driven by deltas")
	}
	return g.completePublic(id, o, end)
}

// rankDelta records rank i's batch rb of iteration it: its steady marks and totals (taken from the
// rank's delta state, as an engine keeps them with its pending batch), and its delta in the
// group's.
func (it *dpIter) rankDelta(i, ranks int, e *Engine, rb engine.Batch, steady *engine.SteadyDelta) {
	if it.steady == nil {
		it.steady = make([][]bool, ranks)
		it.totals = make([]*kernel.DecodeTotals, ranks)
	}
	it.steady[i], it.totals[i] = e.delta.take()
	if d := rb.Steady; d != nil {
		if it.counts == nil {
			it.counts = make([]int, ranks)
		}
		it.counts[i] = d.Count
		steady.Count += d.Count
		steady.Joined = append(steady.Joined, d.Joined...)
		steady.Left = append(steady.Left, d.Left...)
		if d.Width > 1 {
			steady.Width = d.Width // every rank verifies the same drafts
		}
	}
}

// RankSteady is, for the iteration id in flight, each rank's steady decoders (SteadyDelta.Count):
// a host that keeps one report per rank (external balancing's endpoint views) splits the group's
// delta by rank with it. Nil for an iteration not in flight or one that states none.
func (g *DPGroup) RankSteady(id engine.BatchID) []int {
	for _, it := range g.inflight {
		if it.id == id && it.counts != nil {
			return slices.Clone(it.counts)
		}
	}
	return nil
}

// steadyOf is rank i's steady marks of the iteration, nil when it states none.
func (it *dpIter) steadyOf(i int) []bool {
	if it.steady == nil {
		return nil
	}
	return it.steady[i]
}

// finishDelta states the iteration's Steady from the ranks' deltas: a rank that ran no batch of
// an iteration the group issues sits out (Engine.sitOut).
func (g *DPGroup) finishDelta(it *dpIter, steady *engine.SteadyDelta) {
	it.batch.Steady = steady
	if it.batch.Empty() {
		// Not issued: it states nothing, and the next iteration is a delta against the last
		// issued one still, on every rank.
		it.batch.Steady = &engine.SteadyDelta{}
		return
	}
	for i, r := range g.ranks {
		if _, ran := it.rank[i]; !ran && len(r.e.delta.prev) > 0 {
			steady.Left = append(steady.Left, r.e.sitOut()...)
		}
	}
	slices.Sort(steady.Left)
}

// dpTotals is each rank's listed batch and steady totals of the iteration b states, when b is a
// delta with steady decoders; ok false otherwise, and the group prices b's listed requests as ever.
func (g *DPGroup) dpTotals(b engine.Batch) (per []engine.Batch, totals []*kernel.DecodeTotals, ok bool) {
	if !g.delta.on || b.Steady == nil || b.Steady.Count == 0 {
		return nil, nil, false
	}
	var it *dpIter
	for _, f := range g.inflight {
		if f.id == b.ID {
			it = f
		}
	}
	if it == nil || it.totals == nil {
		panic(fmt.Sprintf("vllm: DP iteration %d states %d steady decoders and is not in flight", b.ID, b.Steady.Count))
	}
	return g.rankBatches(b), it.totals, true
}

// dpTotalsPricer is the group's pricer as a DPTotalsPricer; a delta iteration with steady
// decoders priced by another is a misuse.
func (g *DPGroup) dpTotalsPricer() DPTotalsPricer {
	p, ok := g.pricer.(DPTotalsPricer)
	if !ok {
		panic(fmt.Sprintf("vllm: a DP iteration states steady decoders and the pricer (%T) prices none from totals", g.pricer))
	}
	return p
}

// mergedTotals is the totals of every rank's steady decoders together: integer sums, so the
// group's work is the ranks' as the merged listed batch's is (StepFLOPs).
func mergedTotals(per []*kernel.DecodeTotals) *kernel.DecodeTotals {
	var out *kernel.DecodeTotals
	for _, t := range per {
		if t == nil || t.Count == 0 {
			continue
		}
		if out == nil {
			out = new(kernel.DecodeTotals)
		}
		addTotals(out, t)
	}
	return out
}

// addTotals adds t to dst, both of the same bounds and width.
func addTotals(dst, t *kernel.DecodeTotals) {
	dst.Count += t.Count
	dst.Context += t.Context
	dst.Longest = max(dst.Longest, t.Longest)
	dst.Width = t.Width
	dst.Bounded = addTerms(dst.Bounded, t.Bounded)
	dst.Rows = addTerms(dst.Rows, t.Rows)
	if t.Draft != nil {
		if dst.Draft == nil {
			dst.Draft = new(kernel.DecodeTotals)
		}
		addTotals(dst.Draft, t.Draft)
	}
}

func addTerms(dst, src []int64) []int64 {
	if src == nil {
		return dst
	}
	if dst == nil {
		dst = make([]int64, len(src))
	}
	for i, v := range src {
		dst[i] += v
	}
	return dst
}

// recycleDelta keeps a completed iteration's rank marks and totals for later batches.
func (g *DPGroup) recycleDelta(it *dpIter) {
	if it.steady == nil {
		return
	}
	for i, r := range g.ranks {
		r.e.delta.recycle(pendingBatch{steady: it.steady[i], totals: it.totals[i]})
	}
}

var (
	_ engine.DeltaScheduler    = (*DPGroup)(nil)
	_ engine.DeltaCompleter    = (*DPGroup)(nil)
	_ engine.DeltaGate         = (*DPGroup)(nil)
	_ engine.DeltaRefuser      = (*DPGroup)(nil)
	_ engine.SpeculativeDeltas = (*DPGroup)(nil)
)
