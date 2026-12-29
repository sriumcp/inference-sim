// Moved from inference-sim/sim/kernelmodel/dp_lockstep.go at ca532abca209af41425c007974a5f3ef336f5981.

package kernelmodel

import (
	"fmt"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// graphResolver is the kernel's typed report of its CUDA-graph resolution
// (blis-latency-kernel CaptureTokens and GraphModes, https://github.com/inference-sim/blis-latency-kernel/issues/54): the largest step a captured
// graph covers, and the modes -- "FULL", "PIECEWISE" or "NONE" -- a uniform decode step and
// every other step run under, after the kernel's overrides.
type graphResolver interface {
	CaptureTokens() int
	GraphModes() (decode, other string)
}

// dpPadding is how a lockstep data-parallel step pads this pool's ranks (#1909), resolved once.
type dpPadding struct {
	// ceiling is the cudagraph capture ceiling in tokens; 0 when the layout runs eagerly.
	ceiling int
	// sizes are the captured graphs' sizes, ascending, in rows of per tokens: every rank runs in the graph that holds the widest.
	sizes []int
	per   int
	// decodeOnly is whether only uniform decode steps run under a graph (FULL_DECODE_ONLY:
	// every other step runs with none, so a mixed group step is not padded).
	decodeOnly bool
	// dummyWidth is the dummy batch's token count: the uniform decode query length.
	dummyWidth int
	// unrouted is whether the pool's MoE routes no padding row (lowering.MoESkipsPadding): the
	// group's experts and dispatch then run over its real tokens only.
	unrouted bool
	// alike is whether the experts' entries say which experts the padding rows pick (lowering paddingPicks).
	alike bool
}

// dpPaddingOf resolves the padding from the kernel. It fails closed: a kernel that does not
// report its graph resolution, or runs graphs with no capture ceiling, would otherwise price
// every lockstep step unpadded with nothing reporting it.
func dpPaddingOf(k kernel.Kernel, specTokens int) (dpPadding, error) {
	p := dpPadding{dummyWidth: 1 + specTokens}
	g, ok := k.(graphResolver)
	if !ok {
		return p, fmt.Errorf("kernelmodel: the kernel (%T) does not report its CUDA-graph resolution "+
			"(CaptureTokens, GraphModes); lockstep data-parallel padding cannot be priced", k)
	}
	decode, other := g.GraphModes()
	decode, other = strings.ToUpper(decode), strings.ToUpper(other)
	if decode == "NONE" && other == "NONE" {
		return p, nil
	}
	if p.ceiling = g.CaptureTokens(); p.ceiling <= 0 {
		return p, fmt.Errorf("kernelmodel: the kernel runs CUDA graphs (decode %s, other %s) but reports "+
			"capture ceiling %d; lockstep data-parallel padding cannot be priced", decode, other, p.ceiling)
	}
	p.decodeOnly = other == "NONE"
	if c, ok := k.(captureSizer); ok {
		p.sizes, p.per = c.CaptureSizes(), 1
		if n := len(p.sizes); n > 0 && p.sizes[n-1] < p.ceiling && p.sizes[n-1]*p.dummyWidth >= p.ceiling {
			p.per = p.dummyWidth // graphs captured by requests, each of the decode width
		}
	}
	return p, nil
}

// graphed is the tokens of the smallest captured graph that holds a step of n: vLLM rounds a rank's step up to its graph before
// the ranks agree on one width (gpu_model_runner.py _determine_batch_execution_and_padding, then dp_utils.py
// _post_process_dp_padding), so the rows of every rank that reach the experts are the graph's.
func (p dpPadding) graphed(n int) int {
	for _, s := range p.sizes {
		if s*p.per >= n {
			return s * p.per
		}
	}
	return n
}

// StepTimesAcrossDPOfShapes prices one lockstep step of a data-parallel group, each rank's
// forward pass priced with the group's padding, an empty rank as the dummy batch. The shapes
// are the caller's: under speculation a decode's Scheduled is already its verify width.
//
// The pinned vLLM all-reduces every rank's token count and graph mode before each forward
// (sync_cudagraph_and_dp_padding, vllm/v1/worker/gpu/dp_utils.py:49-80@3b3ffc97) and, when the
// step runs under a CUDA graph on every rank, pads each rank to the largest count (:206-220).
// The graph mode is synced as the minimum across ranks (:181-200), so one rank past the capture
// ceiling, or a mixed batch under FULL_DECODE_ONLY, runs the step eagerly everywhere and nothing
// is padded. A rank with nothing ready runs the dummy batch: a uniform decode of
// decode_query_len tokens (execute_dummy_batch, vllm/v1/worker/gpu_worker.py:1616-1622@3b3ffc97)
// with no real request behind it, so all of it is priced as pad, padded like any other rank.
//
// The experts of an attention-data-parallel group run over every rank's tokens gathered, so each
// rank's batch states the group's total (Batch.GroupTokens), not dp times its own.
//
// Pad tokens are the kernel's Batch.PadTokens: they run every GEMM, collective, MoE dispatch
// and expert at the padded count, and no attention, logits or sampling. Where the pool's MoE routes
// no padding row (dpPadding.unrouted, lowering.MoESkipsPadding), the group's total counts only the
// real tokens, so the pad reaches neither the experts nor the dispatch; it still runs the dense
// layers. The total stays at least the rank's own padded count, as the batch contract requires
// (Batch.GroupTokens): that floor binds only where the group's real tokens are fewer than one rank's
// padded ones.
//
// Padding rows that are routed all pick the same experts. Inside a graph the attention writes no output for them
// (torch.empty_like(q), minimax_m3/nvidia/model.py forward, and the backends' own output), so their hidden states are
// whatever the memory held and their scores are not numbers: "NaN gating (from degenerate hidden states in CUDA graph
// padding)", csrc/libtorch_stable/moe/topk_softmax_kernels.cu topkGating at v0.24.0. They are the group's alike rows
// (Batch.GroupAlikeTokens), and the experts' entry says which experts those pick (shapeflag.AlikeFirst, AlikeByBias).
//
// This used to have a []*sim.Request-shaped sibling, StepTimesAcrossDP, which built its
// kernel.Batch with m.batchOf directly and so never ran the decoder replay that
// StepTimesAcrossDPOfStep applies (m.replay.tail). Nothing but its own tests ever called it --
// the shipped path has always gone through StepTimesAcrossDPOfStep (vllmengine.go's
// kernelPricer.StepTimesAcrossDP) -- so once #2681 made the two paths disagree it was removed
// rather than patched to match; its tests were redirected to this path (dp_lockstep_test.go).
func (m *Model) StepTimesAcrossDPOfShapes(ranks [][]ReqShape) []int64 {
	return m.StepTimesAcrossDPOfStep(ranks, false)
}

// StepTimesAcrossDPOfStep is StepTimesAcrossDPOfShapes for a step that states whether its
// drafters propose drafts: skipDrafts is the group's agreed skip_drafts, every rank's
// (dp_utils.py:75-88@3b3ffc97), so each rank's batch carries it (StepTimeOfStep).
func (m *Model) StepTimesAcrossDPOfStep(ranks [][]ReqShape, skipDrafts bool) []int64 {
	kbs := m.lockstepBatches(ranks, nil, skipDrafts)
	out := make([]int64, len(ranks))
	for i := range kbs {
		out[i] = max(1, ticks(m.stepOf(m.price(kbs[i]))))
	}
	return out
}

// StepClassNanosAcrossDPOfStep is where each rank's time goes, by kernel class, in the lockstep step StepTimesAcrossDPOfStep prices: the same batches, each rank's estimate's PerClass.
func (m *Model) StepClassNanosAcrossDPOfStep(ranks [][]ReqShape, skipDrafts bool) []map[string]int64 {
	kbs := m.lockstepBatches(ranks, nil, skipDrafts)
	out := make([]map[string]int64, len(ranks))
	for i := range kbs {
		out[i] = ClassNanos(m.price(kbs[i]))
	}
	return out
}

// StepTimesClassesAcrossDPOfStep is StepTimesAcrossDPOfStep and StepClassNanosAcrossDPOfStep from one estimate of each rank's batch.
func (m *Model) StepTimesClassesAcrossDPOfStep(ranks [][]ReqShape, skipDrafts bool) ([]int64, []map[string]int64) {
	kbs := m.lockstepBatches(ranks, nil, skipDrafts)
	times := make([]int64, len(ranks))
	classes := make([]map[string]int64, len(ranks))
	for i := range kbs {
		e := m.price(kbs[i])
		times[i] = max(1, ticks(m.stepOf(e)))
		classes[i] = ClassNanos(e)
	}
	return times, classes
}

// lockstepBatches is each rank's batch of one lockstep step, with the group's padding and token total (StepTimesAcrossDPOfStep).
// totals, when not nil, states each rank's one-token decoders (or steady drafters) beside its rows
// (kernel.Batch.Decodes; nil entries state none): a rank's request count, tokens and uniformity
// count them as rows, and a decoder replay keeps every row of theirs (decoderReplay.tail).
func (m *Model) lockstepBatches(ranks [][]ReqShape, totals []*kernel.DecodeTotals, skipDrafts bool) []kernel.Batch {
	kbs := make([]kernel.Batch, len(ranks))
	maxTokens := 0
	allDecode := true
	for i, reqs := range ranks {
		// Each rank trims its own decoder replay tail, exactly as the single-rank path does
		// (StepTimeOfStep): under DP every rank replays if any does (deepseek_v41/nvidia/model_state.py:539-542,
		// 614-631@3b3ffc97), and m.replay.tail is nil-safe, so a pool with no replay is unchanged.
		kb := kernel.Batch{Reqs: reqs, DecodeThreshold: m.decodeThreshold, SMBudget: m.smBudget, SkipDrafts: skipDrafts}
		if i < len(totals) && totals[i] != nil {
			kb.Decodes = *totals[i] // before the tail, whose replay rows count them (decoderReplay.tail)
		}
		kbs[i] = m.replay.tail(kb)
		dummy := kbs[i].Requests() == 0
		if dummy {
			kbs[i].PadTokens = m.pad.dummyWidth
		}
		maxTokens = max(maxTokens, kbs[i].PaddedTokens())
		allDecode = allDecode && (dummy || kbs[i].UniformDecode(m.pad.dummyWidth))
	}
	m.padDrafters(kbs)
	padded := m.pad.ceiling > 0 && maxTokens <= m.pad.ceiling && (!m.pad.decodeOnly || allDecode)
	if padded {
		maxTokens = m.pad.graphed(maxTokens)
	}
	groupTokens, realTokens := 0, 0
	for i := range kbs {
		if padded {
			kbs[i].PadTokens += maxTokens - kbs[i].PaddedTokens()
		}
		groupTokens += kbs[i].PaddedTokens()
		realTokens += kbs[i].Tokens()
	}
	for i := range kbs {
		kbs[i].GroupTokens = groupTokens
		if m.pad.unrouted {
			kbs[i].GroupTokens = max(realTokens, kbs[i].PaddedTokens())
		} else if padded && m.pad.alike {
			kbs[i].GroupAlikeTokens = groupTokens - realTokens
		}
	}
	return kbs
}

// padDrafters states each rank's drafter launch width (Batch.DraftPaddedTokens), the padding
// vLLM's drafters coordinate across the data-parallel group apart from the target's, which the
// kernel prices as it is told.
//
// The drafter's batch is built from the group's largest real request count, not from the rank's
// own: _build_uniform_batch_dp_sync (vllm/v1/worker/gpu/spec_decode/speculator.py:747-765@3b3ffc97)
// gives every rank num_reqs_across_dp.max() (gpu/dp_utils.py, num_reqs) times the
// drafter's query rows per request, and states it uniform and not eager. It is independent of
// the target's pad: it holds when the target steps run eagerly or past the capture ceiling, and
// the idle rank's dummy propose (gpu/model_runner.py:1016-1055@3b3ffc97) launches it too. A parallel-block
// drafter (DSpark, DFlash) runs one pass of num_query_per_req rows per request
// (vllmsettings.BlockQueries: num_speculative_tokens for DSpark, one more for DFlash's bonus
// query; dflash/speculator.py:93-96@3b3ffc97); an autoregressive one (MTP, EAGLE) runs its
// multi-step decode at one row per request (autoregressive/speculator.py:167-195@3b3ffc97).
//
// vLLM stops at one rank: dp_sync_state is None without data parallelism, so a single rank, a
// non-speculating pool and a step whose drafters are skipped state nothing. The graph bucket the
// width rounds up to is not modelled, as for the target's pad.
func (m *Model) padDrafters(kbs []kernel.Batch) {
	if len(kbs) < 2 || m.specTokens <= 0 || m.graph == nil || m.graph.Speculator == nil {
		return
	}
	rowsPerReq := 1
	if m.graph.Speculator.Drafting == model.DraftingParallelBlock {
		rowsPerReq = max(m.blockQueries, m.specTokens)
	}
	groupReqs := 0
	for _, b := range kbs {
		if b.SkipDrafts {
			return
		}
		groupReqs = max(groupReqs, b.Requests())
	}
	for i := range kbs {
		kbs[i].DraftPaddedTokens = groupReqs * rowsPerReq
	}
}

// StepTimesAcrossDPOfTotals is StepTimesAcrossDPOfStep for ranks whose steady decoders totals
// states (RFC delta-engine-contract, vLLM DP): rank i runs ranks[i]'s rows and the decoders
// totals[i] states. Every term is the rows' arithmetic on integer totals, so a rank prices as it
// would listed.
func (m *Model) StepTimesAcrossDPOfTotals(ranks [][]ReqShape, totals []*kernel.DecodeTotals, skipDrafts bool) []int64 {
	kbs := m.lockstepBatches(ranks, totals, skipDrafts)
	out := make([]int64, len(ranks))
	for i := range kbs {
		out[i] = max(1, ticks(m.stepOf(m.price(kbs[i]))))
	}
	return out
}

// StepTimesClassesAcrossDPOfTotals is StepTimesClassesAcrossDPOfStep for ranks whose steady
// decoders totals states.
func (m *Model) StepTimesClassesAcrossDPOfTotals(ranks [][]ReqShape, totals []*kernel.DecodeTotals, skipDrafts bool) ([]int64, []map[string]int64) {
	kbs := m.lockstepBatches(ranks, totals, skipDrafts)
	times := make([]int64, len(ranks))
	classes := make([]map[string]int64, len(ranks))
	for i := range kbs {
		e := m.price(kbs[i])
		times[i] = max(1, ticks(m.stepOf(e)))
		classes[i] = ClassNanos(e)
	}
	return times, classes
}

// StepClassNanosAcrossDPOfTotals is StepClassNanosAcrossDPOfStep for ranks whose steady decoders
// totals states.
func (m *Model) StepClassNanosAcrossDPOfTotals(ranks [][]ReqShape, totals []*kernel.DecodeTotals, skipDrafts bool) []map[string]int64 {
	kbs := m.lockstepBatches(ranks, totals, skipDrafts)
	out := make([]map[string]int64, len(ranks))
	for i := range kbs {
		out[i] = ClassNanos(m.price(kbs[i]))
	}
	return out
}
