// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 5).
// DeepSeek sparse attention over a cache that holds a key for every token, as vLLM 3b3ffc97 runs it
// (vllm/model_executor/layers/sparse_attn_indexer.py sparse_attn_indexer, layers/indexer_topk.py,
// vllm/v1/attention/ops/shardq.py). The attention over the rows chosen here is op/forward/mla token.go.

package csa

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mcsa "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/op/forward"
)

const (
	// splitTokens is the fewest prompt tokens a step's ranks split between them (attention_config.sparse_mla_shard_q_min_tokens,
	// vllm/config/attention.py:184@3b3ffc97).
	splitTokens = 1024
	// logitsBytes is the most memory one launch's prompt logits take (VLLM_SPARSE_INDEXER_MAX_LOGITS_MB, 512).
	logitsBytes = 512 << 20
	// clusterRows is the most decode rows cooperative_topk takes (indexer_topk.py:30 AUTO_COOPERATIVE_MAX_ROWS), and
	// clusterFour the most it gives four blocks each (csrc/attention/dsa/topk/cooperative_topk.cu:94-102: 8 blocks up to 8
	// rows, 4 up to 33, else 2; clusters of 16 need compute capability 10).
	clusterRows, clusterFour = 64, 33
	// clusterWide is the most rows it gives sixteen blocks each on compute capability 10.
	clusterWide = 4
)

// A pooled index (GLM-5.3-Flash: vllm/models/glm5next/nvidia/sparse_indexer.py and kpool.py) keeps a key for every pool of a
// prompt's tokens and the keys and gates of its last, unfinished pool.
const (
	poolOps, poolSFU = 12, 1 // an element of a pool: its gate's exponential, the weighted sum, the seven sums of a Hadamard product
	plannedWorks     = 16384 // MLAPlan's max_total_num_works, the length of every one of its lists
	plannedReads     = 8     // what _clamp_work_kv_end loads for a work
	listedPast       = 128   // the places of a row's list past the top-k (its unfinished pool, padded)
	poolIDBytes      = 8     // an int64 pool
)

// TokenStep is what the token-wise roles read of a step: the rows of its decodes and verifies, Requests of them, and of its
// Prompts prompts, at the entry's top-k.
type TokenStep struct {
	Decode, Prompt    Spans
	Requests, Prompts int64
}

// TokenStepOf is s's TokenStep. A request of at most the verify's width on a computed context is a decode
// (sparse_attn_indexer and build_shardq_split both split the batch at 1 + num_speculative_tokens).
func TokenStepOf(o *forward.Lowerer, s *op.Shape, k int64) TokenStep {
	var t TokenStep
	width := queryWidth + int64(max(o.Plan.Drafts.Chain, 0))
	count := func(decode bool, n int64) *Spans {
		if decode {
			t.Requests += n
			return &t.Decode
		}
		t.Prompts += n
		return &t.Prompt
	}
	count(true, int64(s.Decodes.Count)).addTotals(k, &s.Decodes, 1)
	for _, r := range s.Prefill {
		n, c := int64(r.Scheduled), int64(r.Computed)
		count(n <= width && c > 0, 1).add(k, c, n, 1)
	}
	w := int64(s.Verifies.RowWidth())
	count(w <= width, int64(s.Verifies.Count)).addTotals(k, &s.Verifies, w)
	return t
}

// Splits is whether ranks ranks split the prompts' tokens between them, so that each attends its own with every head
// (shardq.py:150-213 build_shardq_split): enough tokens, and a request longer than the top-k.
func (t *TokenStep) Splits(ranks, k int64) bool {
	return ranks > 1 && t.Prompt.Tokens >= splitTokens && t.Prompt.Longest > k
}

// Whole is whether the prompts attend every row of theirs as a dense latent attention would (sparse_mla_attention.py:661
// _prefill_route, DENSE_MHA): each fits in the top-k.
func (t *TokenStep) Whole(k int64) bool { return t.Prompt.Tokens > 0 && t.Prompt.Longest <= k }

// Share is a rank's part of n tokens split over ranks (zigzag_split evens the parts to a chunk).
func Share(n, ranks int64) int64 { return (n + ranks - 1) / ranks }

// tokenIndex (plan.RoleTokenIndex). Shape: Heads and HeadDim the indexer's, M the top-k, N the ranks that split a long
// prompt's tokens (at most 1: none), K shapeflag's Token bits, KVHeads the tokens a key pools (at most 1: one key a token);
// row DeepGEMM's. A pooled index scores the pools and turns the chosen ones into their tokens; that its rows also take the
// tokens of the unfinished pool, at most three beside the top-k, is not counted.
func tokenIndex(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	nh, hd, k, ranks := int64(l.Shape.Heads), int64(l.Shape.HeadDim), int64(l.Shape.M), int64(l.Shape.N)
	if nh <= 0 || hd <= 0 || k <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): token index entry (layer %d): heads %d, head dim %d, top-k %d", l.Layer, nh, hd, k)
	}
	if l.Shape.K&shapeflag.TokenFirstPass != 0 && s.Pass > 1 {
		return dst, nil
	}
	t := TokenStepOf(o, s, k)
	if l.Shape.K&shapeflag.TokenSkipsWhole != 0 && t.Decode.Tokens == 0 && t.Whole(k) {
		return dst, nil
	}
	at, err := row(o, Aten)
	if err != nil {
		return dst, err
	}
	st, err := row(o, Stable)
	if err != nil {
		return dst, err
	}
	dg, g := o.Row(l), attnGraph(l, s.Launch)
	pool := max(int64(l.Shape.KVHeads), 1)
	pooled := pool > 1
	tr := st
	if pooled {
		if tr, err = row(o, Triton); err != nil {
			return dst, err
		}
		dst = append(dst, ew(at, (t.Decode.Tokens+t.Prompt.Tokens)*(k+listedPast), 0, (t.Decode.Tokens+t.Prompt.Tokens)*(k+listedPast)*indexBytes, 0, 0, g))
	}
	chosen := k / pool
	// keep is the launch that turns n tokens, with those of reqs unfinished pools, into keys, and leaves the last pools' tokens
	keep := func(n, reqs int64) {
		read, tails := n*hd*2*bf16, reqs*(pool-1)*hd*2*bf16
		dst = append(dst, ew(tr, n*hd, read+tails, n/pool*(hd+fp32)+tails, poolOps, poolSFU, g))
	}
	// expand is expand_pools_and_append_tail, into the rows' lists or a buffer copied to them
	expand := func(n int64, buffered bool) {
		dst = append(dst, ew(tr, n*k, n*chosen*poolIDBytes, n*k*indexBytes, 1, 0, g))
		if buffered {
			dst = append(dst, ew(at, n*k, n*k*indexBytes, n*k*indexBytes, 0, 0, g))
		}
	}
	if p := &t.Prompt; pooled && p.Tokens > 0 {
		for range 2 { // the keys and the gates of the whole pools, gathered
			dst = append(dst, ew(at, p.Tokens*hd, p.Tokens*hd*bf16, p.Tokens*hd*bf16, 0, 0, g))
		}
		keep(p.Tokens, t.Prompts)
	}
	if p := &t.Prompt; pooled && t.Whole(k) {
		dst = append(dst, ew(at, p.Tokens*k, 0, p.Tokens*k*indexBytes, 1, 0, g)) // each token's own past
	} else if p.Tokens > 0 {
		rows := p.Tokens
		if t.Splits(ranks, k) { // the queries and head weights of the rank's own tokens (shardq_gather_indices)
			rows = Share(p.Tokens, ranks)
			dst = append(dst, ew(at, rows*nh*hd, rows*nh*hd, rows*nh*hd, 0, 0, g), ew(at, rows*nh, rows*nh*fp32, rows*nh*fp32, 0, 0, g))
		}
		held := max(p.Rows/pool, 1)
		keys := held * (hd + fp32)
		dst = append(dst, ew(st, keys, keys, keys, 1, 0, g)) // the prompts' cached keys, gathered from their pages
		width := meanOf(p.Pairs, p.Tokens*pool)
		windows := max((rows*(p.Longest/pool)*fp32+logitsBytes-1)/logitsBytes, 1)
		for i := range windows {
			n := rows*(i+1)/windows - rows*i/windows
			if n == 0 {
				continue
			}
			dst = append(dst,
				tagged(dg, dispatch.ProblemAttention, mcsa.KernelMQARagged, motif.Shape{M: n, N: nh, K: hd, Batch: width, Groups: mcsa.Bits(float64(held)), Flags: g}),
				ew(at, n, 0, n*fp32, 0, 0, g), // the rows' starts, all 0
				tagged(st, dispatch.ProblemReduction, mcsa.KernelTopKPerRow, motif.Shape{M: n, N: chosen, Batch: width, Flags: g}))
			if pooled {
				expand(n, true)
			}
		}
	}
	if d := &t.Decode; d.Tokens > 0 {
		if pooled {
			keep(d.Tokens, t.Requests)
			if max(d.Longest, t.Prompt.Longest) <= k {
				return append(dst, ew(at, d.Tokens*k, 0, d.Tokens*k*indexBytes, 1, 0, g)), nil
			}
		}
		length := max(mean(d.Pairs, d.Tokens*pool), 1)
		paged := motif.Shape{M: d.Tokens, N: nh, K: hd, Batch: length, Flags: g}
		if t.Requests < d.Tokens {
			paged.Groups = t.Requests
			if l.Shape.K&shapeflag.TokenPairedRows != 0 {
				paged.Flags |= mcsa.FlagPairedRows
			}
		}
		if l.Shape.K&shapeflag.TokenSplitKeys != 0 {
			paged.Flags |= mcsa.FlagSplitKeys
		}
		dst = append(dst, tagged(dg, dispatch.ProblemAttention, mcsa.KernelMQAPaged, paged))
		if d.Tokens > clusterRows {
			dst = append(dst, tagged(st, dispatch.ProblemReduction, mcsa.KernelTopKPerRow, motif.Shape{M: d.Tokens, N: chosen, Batch: mcsa.Bits(float64(length)), Flags: g}))
		} else {
			blocks := int64(2)
			switch {
			case d.Tokens <= clusterWide && l.Shape.K&shapeflag.TokenWide != 0:
				blocks = 2 * coopWide
			case d.Tokens <= coopWide:
				blocks = coopWide
			case d.Tokens <= clusterFour:
				blocks = 4
			}
			dst = append(dst, tagged(st, dispatch.ProblemReduction, mcsa.KernelTopKCoop, motif.Shape{M: d.Tokens, N: chosen, K: length, Batch: blocks, Flags: g}))
		}
		if pooled {
			expand(d.Tokens, false)
		}
	}
	return dst, nil
}

func tokenIndexKey(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape) (op.ContextKey, bool) {
	t := TokenStepOf(o, s, int64(l.Shape.M))
	return op.ContextKey{t.Decode.Tokens, t.Decode.Pairs, t.Requests, t.Prompt.Tokens, t.Prompt.Pairs, t.Prompt.Rows, t.Prompt.Longest, int64(s.Pass)}, true
}

// tokenSchedule (plan.RoleTokenSchedule), once a pass, before the layers: each token's request, DeepGEMM's schedule of the
// paged rows, the prompts' row bounds, and FlashMLA's plan of each attention call where that runs (one of the whole step,
// or, where the ranks split the prompts, one of the decode rows and one of the rank's own). Shape: M the top-k, N the ranks,
// K shapeflag's Schedules bits; row Triton's. FlashInfer's plan is the host's: its copies to the GPU and the launch that cuts
// each work to the rows its token has (flashinfer_mla_sparse_sm90.py _plan, _clamp_kv_end).
func tokenSchedule(o *forward.Lowerer, l *plan.LoweredLayer, s *op.Shape, dst []op.Problem) ([]op.Problem, error) {
	k, ranks := int64(l.Shape.M), int64(l.Shape.N)
	if k <= 0 {
		return dst, fmt.Errorf("layer 5 (operators): token schedule entry: top-k %d", k)
	}
	t := TokenStepOf(o, s, k)
	all := t.Decode.Tokens + t.Prompt.Tokens
	dst = append(dst, ew(o.Row(l), all, 0, all*fp32, 1, 0, 0))
	if t.Decode.Tokens > 0 {
		dg, err := row(o, DeepGEMM)
		if err != nil {
			return dst, err
		}
		dst = append(dst, tagged(dg, dispatch.ProblemScan, mcsa.KernelPagedMQASched, motif.Shape{M: t.Decode.Tokens}))
	}
	if t.Prompts > 0 {
		dst = append(dst, tagged(o.Row(l), dispatch.ProblemScan, mcsa.KernelPrefillMeta, motif.Shape{M: t.Prompts}))
	}
	if l.Shape.K == 0 {
		return dst, nil
	}
	planned := l.Shape.K == shapeflag.SchedulesFlashInfer
	r := FlashMLA
	if planned {
		r = Aten
	}
	fm, err := row(o, r)
	if err != nil {
		return dst, err
	}
	plans := func(rows int64) {
		switch {
		case rows <= 0:
		case planned:
			dst = append(dst, ew(fm, plannedWorks, plannedWorks*indexBytes, plannedWorks*indexBytes, 0, 0, 0),
				ew(o.Row(l), plannedWorks, plannedWorks*plannedReads*indexBytes, plannedWorks*indexBytes, 1, 0, 0))
		default:
			dst = append(dst, tagged(fm, dispatch.ProblemScan, mcsa.KernelFMLAPlanner, motif.Shape{M: rows, Flags: attnGraph(&plan.LoweredLayer{}, s.Launch)}))
		}
	}
	switch {
	case t.Splits(ranks, k):
		plans(t.Decode.Tokens)
		plans(Share(t.Prompt.Tokens, ranks))
	case t.Whole(k):
		plans(t.Decode.Tokens)
	default:
		plans(all)
	}
	return dst, nil
}

// ClassOf is the class of l's shape (classOf), for a role that another package registers.
func ClassOf(l *plan.LoweredLayer) int { return classOf(l) }

func init() {
	forward.RegisterRole(plan.RoleTokenIndex, forward.Role{Context: tokenIndex, Class: classOf, Key: tokenIndexKey})
	forward.RegisterRole(plan.RoleTokenSchedule, forward.Role{Context: tokenSchedule, Class: classOf, Key: tokenIndexKey})
}
