// Original to blis-sglang.

package sglangengine

import (
	"fmt"
	"sort"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine"
	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/fields"

	"github.com/inference-sim/inference-sim/engines/sglang/core/sched"
	"github.com/inference-sim/inference-sim/engines/sglang/core/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/lower"
)

// newDPGroup builds the attention-DP group of a pool whose attn_dp_size is above one: one scheduler
// per group, each over the per-rank pool the resolution sized, behind the DP controller's balancer.
// The pricer is told how many groups share the experts and whether the MoE input is gathered across
// them (require_mlp_tp_gather), which sets the tokens each group's step hands the experts.
func newDPGroup(r resolution, cfg sched.Config, pr *pricer, list fields.FieldList) (*sglang.DPGroup, error) {
	a := r.args
	gather, err := lower.RequireMLPTPGather(&a)
	if err != nil {
		return nil, err
	}
	pr.gather = gather
	if b := a.CudaGraphConfig.Prefill.Backend; (b == "breakable" || b == "full") && len(a.CudaGraphConfig.Prefill.Bs) > 0 {
		pr.prefillBuckets = append([]int(nil), a.CudaGraphConfig.Prefill.Bs...)
		sort.Ints(pr.prefillBuckets)
	}
	g, err := sglang.NewDP(cfg, a.AttnDpSize, a.LoadBalanceMethod, pr, list)
	if err != nil {
		return nil, err
	}
	g.SetHost(lower.HostPlan(&a))
	g.SetHostFacts(hostFactsOf(&a, cfg))
	if r.sa.SpeculativeNumDraftTokens > 0 {
		g.SetDrafting(draftingOf(&a, r.pool.Graph))
	}
	return g, nil
}

// StepTimesAcrossDP prices one lock-step iteration of an attention-DP group: each rank's forward pass,
// the group's step being the slowest (sglang.DPPricer).
//
// Every rank gathers the ranks' token counts before the forward (prepare_mlp_sync_batch_raw,
// scheduler_components/dp_attn.py:593-790@c4af57ff). When every rank decodes or is idle and CUDA graphs
// are on, each rank replays the graph of the capture bucket that holds the LARGEST rank's request
// count, an idle rank included, and the MoE input is gathered at that padded size on every rank
// (DpPaddingMode MAX_LEN; decode_cuda_graph_runner.py:837-840, 944-955, forward_batch_info.py:1780-1870
// @c4af57ff). Any other step runs at the ranks' real token counts (SUM_LEN), the experts over their
// sum. A rank with no batch runs the IDLE batch, whose own time is no more than the others'.
func (p *pricer) StepTimesAcrossDP(ranks []engine.Batch) []engine.Duration {
	est, _ := p.dpEstimates(ranks)
	out := make([]engine.Duration, len(ranks))
	for i, e := range est {
		if e != nil {
			out[i] = max(engine.Duration(p.edge(*e).Microseconds()), 1)
		}
	}
	return out
}

// StepTimesAcrossDPTotals implements core/sglang.DPTotalsPricer: StepTimesAcrossDP of ranks whose
// steady decoders totals states.
func (p *pricer) StepTimesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) []engine.Duration {
	est, _ := p.dpEstimatesTotals(ranks, totals)
	out := make([]engine.Duration, len(ranks))
	for i, e := range est {
		if e != nil {
			out[i] = max(engine.Duration(p.edge(*e).Microseconds()), 1)
		}
	}
	return out
}

// StepTimesClassesAcrossDPTotals implements core/sglang.DPTotalsPricer.
func (p *pricer) StepTimesClassesAcrossDPTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) ([]engine.Duration, []map[string]int64) {
	est, _ := p.dpEstimatesTotals(ranks, totals)
	times := make([]engine.Duration, len(ranks))
	classes := make([]map[string]int64, len(ranks))
	for i, e := range est {
		if e != nil {
			times[i] = max(engine.Duration(p.edge(*e).Microseconds()), 1)
			classes[i] = classNanos(*e)
		}
	}
	return times, classes
}

// StepTimesClassesAcrossDP is StepTimesAcrossDP and each rank's time by kernel class, from one estimate
// of each rank's batch (sglang.DPClassPricer); a rank that ran nothing states no classes.
func (p *pricer) StepTimesClassesAcrossDP(ranks []engine.Batch) ([]engine.Duration, []map[string]int64) {
	est, _ := p.dpEstimates(ranks)
	times := make([]engine.Duration, len(ranks))
	classes := make([]map[string]int64, len(ranks))
	for i, e := range est {
		if e != nil {
			times[i] = max(engine.Duration(p.edge(*e).Microseconds()), 1)
			classes[i] = classNanos(*e)
		}
	}
	return times, classes
}

// dpEstimates is each rank's estimate of the lock-step step (nil for a rank that ran no request) and the
// batches priced.
func (p *pricer) dpEstimates(ranks []engine.Batch) ([]*kernel.StepEstimate, []kernel.Batch) {
	return p.dpEstimatesTotals(ranks, nil)
}

// dpEstimatesTotals is dpEstimates for ranks of which rank i also runs the one-token decodes
// totals[i] states (totals nil, or its entry nil, for none): each rank's request count is its
// listed requests and its steady decoders, which are decodes.
func (p *pricer) dpEstimatesTotals(ranks []engine.Batch, totals []*kernel.DecodeTotals) ([]*kernel.StepEstimate, []kernel.Batch) {
	width := max(p.width, 1)
	steady := func(i int) *kernel.DecodeTotals {
		if totals == nil {
			return nil
		}
		return totals[i]
	}
	size := func(i int) int {
		n := len(ranks[i].Reqs)
		if d := steady(i); d != nil {
			n += d.Count
		}
		return n
	}
	allDecode, largest := true, 0
	for i, b := range ranks {
		largest = max(largest, size(i))
		for _, r := range b.Reqs {
			allDecode = allDecode && r.Tokens == width && r.Drafts == width-1
		}
	}
	bucket, graph := 0, false
	if allDecode && len(p.buckets) > 0 {
		bucket, graph = lower.PadToBucket(largest, p.buckets)
	}
	// A step that extends on any rank replays the prefill graph when every rank's tokens fit its
	// captures: the ranks then pad to one common bucket, the smallest capture holding the largest
	// rank's tokens, idle ranks included as dummy extends, and gather and combine at that size
	// (DpPaddingMode MAX_LEN, issue #3180; forward_batch_info.py:1810-1838, 1896-1938; an idle rank votes for
	// the graph, managers/scheduler_components/dp_attn.py:421-422@c4af57ff).
	prefillGraph := false
	if !allDecode && len(p.prefillBuckets) > 0 {
		tokens := 0
		for i, b := range ranks {
			n := 0
			for _, r := range b.Reqs {
				n += r.Tokens
			}
			if d := steady(i); d != nil {
				n += d.Count * width // a steady decoder's rows, as the rank's batch states them
			}
			tokens = max(tokens, n)
		}
		if tokens > 0 {
			bucket, prefillGraph = lower.PadToBucket(tokens, p.prefillBuckets)
		}
	}
	kbs := make([]kernelBatch, len(ranks))
	// idle is the rows of the ranks that run no request: their dummy batches, padded to the
	// group's launch size from one fabricated input, route alike (kernel.Batch.GroupAlikeTokens;
	// a tensor-parallel MoE on CUDA masks no padded row, forward_batch_info.py:1443-1445@c4af57ff).
	group, idle := 0, 0
	for i, b := range ranks {
		kbs[i].run = size(i) > 0
		if !kbs[i].run && !graph && !prefillGraph {
			continue
		}
		kbs[i].b = p.shapeOf(b)
		if d := steady(i); d != nil {
			kbs[i].b.Decodes = *d
		}
		switch {
		case graph:
			kbs[i].b.PadTokens = (bucket - size(i)) * width
		case prefillGraph:
			kbs[i].b.PadTokens = bucket - kbs[i].b.Tokens()
		default:
			kbs[i].b.PadTokens = 0
		}
		group += kbs[i].b.PaddedTokens()
		if !kbs[i].run {
			idle += kbs[i].b.PaddedTokens()
		}
	}
	est := make([]*kernel.StepEstimate, len(ranks))
	priced := make([]kernel.Batch, len(ranks))
	for i := range kbs {
		if !kbs[i].run {
			continue
		}
		if p.gather {
			kbs[i].b.GroupTokens = group
			kbs[i].b.GroupAlikeTokens = idle
		}
		if err := kbs[i].b.Validate(); err != nil {
			panic(fmt.Sprintf("sglangengine: the attention-DP step's batch on rank %d: %v", i, err))
		}
		e := p.k.StepTime(kbs[i].b)
		est[i], priced[i] = &e, kbs[i].b
	}
	return est, priced
}
