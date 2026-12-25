// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// Qwen3.8's forward (Qwen4Exp) on the layered core, on compute capabilities 9 and 10, by code analysis of SGLang c4af57ff
// (python/sglang/srt/models/qwen4_exp.py, Q4E below; qwen4_exp_mtp.py; layers/hyperconnection.py, HC;
// layers/attention/qwen_sparse_attn_backend.py and layers/attention/qsa). Its delta nets, experts and head are Qwen3.5's.

package lower

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// The rows Qwen3.8's forward adds: the hyper-connections' products, the pooled index's scores and the prefill's attention.
var (
	rowHCMix           = forwardRow{plan.PrimGEMM, "sglang", "hc_mix[jit]"}
	rowPooledScores    = forwardRow{plan.PrimAttentionDecode, "sglang", "qsa.tilelang[jit]"}
	rowSelectedPrefill = forwardRow{plan.PrimAttentionPrefill, "sglang", "triton.attention[jit]"}
)

var qwen4ExpArchs = map[string]bool{"Qwen4ExpForConditionalGeneration": true}

const (
	ngramRole = "ple_ngram_embedding" // the lookup table of a layer with an n-gram embedding

	// The gated residual's kernels by the step's rows (HC:238-447).
	splitMixRows  = 24 // hc_mix_splitk on compute capability 10
	singleMixRows = 16 // fused_hc_mix on 9 (kernels/ops/gemm/hc_mix.py fused_hc_mix_supported)
	splitCombine  = 32 // hc_combine_split

	gateOps, applyOps = 4, 2 // an element of the four streams' gates, and of the gated sum
	mixOps            = 2    // an element of the sigmoid-weighted mean, beside its sigmoid

	poolHeadsPadded  = 8 // the paged scores' kernel takes heads in multiples of 8
	reusedSelection  = 1 // op/forward/csa ReusedSelection
	selectApart      = 1 // op/forward/csa SelectApart
	selectVarlen     = 2 // op/forward/csa SelectVarlen
	convStateColumns = 9 // the dilated convolution's columns of history, 3 taps of dilation 3
	qkNormRopeOps    = normOps + streamOps
)

// tile is a RoleRowGEMM entry's geometry.
type tile struct{ wide, rows, depth, splits, stages, threads int }

// The products of the mix. On compute capability 10 the weight down is split over K (hc_mix_splitk.py _get_tactic) and the one
// up, its depth padded to 384, tiles the step's rows by their number; on 9 one persistent Triton kernel runs both.
var (
	downTile  = tile{wide: 64, rows: 8, depth: 128, splits: 16, stages: 6, threads: 256}
	upTiles   = []tile{{128, 8, 128, 1, 6, 256}, {128, 16, 128, 1, 6, 256}, {128, 32, 128, 1, 6, 256}}
	mixTile   = tile{wide: 32, rows: 16, depth: 256, threads: 256}
	paddedMix = 384
)

// qwen4ExpForward is Qwen3.5's layers between gated hyper-connections, with attention over the tokens a pooled index selects.
type qwen4ExpForward struct {
	*qwen35Forward
	major    int
	hc       int        // hyper-connection streams
	index    plan.Dtype // the pooled keys' (qsa_indexer_dtype)
	draftKV  plan.Dtype // the drafter's cache (speculative_draft_kv_cache_dtype)
	hostRows bool       // the n-gram table is read from host memory (ple_offload_embedding)
	drafting bool       // the entries stated are the drafter's
}

func (x *qwen4ExpForward) wide() int { return x.hc * x.H }

// between limits an entry to steps of least to most padded tokens.
func between(l *plan.LoweredLayer, least, most int) *plan.LoweredLayer {
	l.When.MinTokens, l.When.MaxTokens = least, most
	return l
}

// norm is the streams' grouped RMSNorm, in steps of at least least rows.
func (x *qwen4ExpForward) norm(i, least int) {
	w := x.wide()
	between(x.stream(i, rowJIT, w, w*bf16Bytes, w*bf16Bytes, normOps, 0), least, 0)
}

// mix is GatedResidual.mix past its norm: the streams projected down, SiLU, up, and their sigmoid-weighted mean.
func (x *qwen4ExpForward) mix(i int, down, up *model.Node) error {
	w := x.wide()
	if down == nil || up == nil || down.K != w || up.N != w || up.K != down.N {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's hyper-connection at layer %d is not a low-rank mix of %d channels", i, w)
	}
	low := down.N
	product := func(n, k int, t tile, least, most int) {
		between(x.entry(i, plan.RoleRowGEMM, rowHCMix, plan.PrimitiveShape{N: n, K: k, Heads: t.wide, KVHeads: t.rows, HeadDim: t.depth, Experts: t.splits, Window: t.stages, M: t.threads}, false), least, most)
	}
	few := singleMixRows
	if x.major == 10 {
		few = splitMixRows
		product(low, w, downTile, 0, few)
		least := 0
		for _, t := range upTiles {
			product(w, paddedMix, t, least, min(t.rows, few))
			least = t.rows + 1
		}
	} else {
		product(2*low, w, mixTile, 0, few)
	}
	many := few + 1
	for _, n := range []*model.Node{down, up} {
		l, err := x.linear(i, plan.RoleLinear, n, 1, 1)
		if err != nil {
			return err
		}
		between(l, many, 0)
		if n == down {
			between(x.stream(i, rowAt, low, low*bf16Bytes, low*bf16Bytes, 1, sigmoidPerElem), many, 0)
		} else {
			between(x.stream(i, rowAt, w, 2*w*bf16Bytes, x.H*bf16Bytes, mixOps, sigmoidPerElem), many, 0)
		}
	}
	if x.major == 10 { // a single row's gates run beside the block (HC:326-340)
		between(x.gate(i), 1, 1).Stream = 1
	}
	return nil
}

// gate is the four streams' gates of one block's output.
func (x *qwen4ExpForward) gate(i int) *plan.LoweredLayer {
	w := x.wide()
	return x.stream(i, rowJIT, w, w*bf16Bytes, x.hc*bf16Bytes, gateOps, 0)
}

// combine is the block's all-reduce and its gated sum into the streams. The norm after it is a launch of its own but for
// one row where the experts are not split over ranks (Q4E _HCNorms), and where next is false it waits for what changes the
// streams first.
func (x *qwen4ExpForward) combine(i int, next bool) {
	w := x.wide()
	if x.tp > 1 {
		x.entry(i, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: x.H}, true)
	}
	apply := func(ops int) *plan.LoweredLayer {
		return x.stream(i, rowJIT, w, (w+x.H)*bf16Bytes, w*bf16Bytes, ops, 0)
	}
	least, fused := 1, x.major == 10 && x.ep == 1 && next
	if x.major == 10 {
		least = 2
		ops := applyOps
		if fused {
			ops += normOps
		}
		between(apply(ops), 1, 1)
	}
	between(x.gate(i), least, splitCombine)
	between(apply(applyOps), least, splitCombine)
	between(x.stream(i, rowJIT, w, (2*w+x.H)*bf16Bytes, w*bf16Bytes, gateOps+applyOps, 0), splitCombine+1, 0)
	switch {
	case fused:
		x.norm(i, 2)
	case next:
		x.norm(i, 0)
	}
}

// layers are a stack's decoder layers from the streams they are handed, and the head on the streams' last mix.
func (x *qwen4ExpForward) layers(stack []string, kinds map[string]*model.LayerKind) error {
	for i, id := range stack {
		kind := kinds[id]
		if kind == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
		ple := nodeOf(kind, model.Op("Gather"), ngramRole)
		if ple != nil {
			if err := x.ngrams(i, kind, ple); err != nil {
				return err
			}
		}
		if i == 0 || ple != nil {
			x.norm(i, 0)
		}
		if err := x.mix(i, gemm("attn_hc_down"), gemm("attn_hc_up")); err != nil {
			return err
		}
		var err error
		if rec := deltaNode(kind); rec != nil {
			err = x.deltaNet(i, kind, rec)
		} else {
			err = x.attend(i, kind)
		}
		if err != nil {
			return err
		}
		x.combine(i, true)
		if err := x.mix(i, gemm("mlp_hc_down"), gemm("mlp_hc_up")); err != nil {
			return err
		}
		if err := x.experts(i, kind); err != nil {
			return err
		}
		x.combine(i, i+1 == len(stack) || nodeOf(kinds[stack[i+1]], model.Op("Gather"), ngramRole) == nil)
	}
	last := len(stack) - 1
	kind := kinds[stack[last]]
	down, up := nodeOf(kind, model.Op("GEMM"), "mlp_hc_down"), nodeOf(kind, model.Op("GEMM"), "mlp_hc_up") // the last mix has the shape of the others
	if err := x.mix(last, down, up); err != nil {
		return err
	}
	x.entry(last, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: x.V / x.tp, K: x.H, Format: bf16Format}, false)
	if x.tp > 1 {
		x.entry(last, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: x.V}, true)
	}
	return nil
}

// deltaNode is a layer's gated delta net, nil where it has none.
func deltaNode(kind *model.LayerKind) *model.Node {
	for i := range kind.Nodes {
		if n := &kind.Nodes[i]; n.Op == model.Op("RecurrentUpdate") && n.RecurrentKind == model.RecurrentGDN {
			return n
		}
	}
	return nil
}

// ngrams is Qwen4ExpPLELayer.forward (Q4E:1526-1645): the n-gram rows of the step's tokens projected to a key a stream and one
// value, the streams' agreement with the keys gating the value into each, a dilated depthwise convolution over the result,
// and the sum into the streams. The rows of a table in host memory were asked for when the layer before began (start_prefetch).
func (x *qwen4ExpForward) ngrams(i int, kind *model.LayerKind, table *model.Node) error {
	kv, conv := nodeOf(kind, model.Op("GEMM"), "ple_kv_proj"), nodeOf(kind, model.Op("RecurrentUpdate"), "ple_conv")
	w := x.wide()
	if kv == nil || conv == nil || kv.N != w+x.H || conv.IntermediateSize != w || table.OutBytesPerToken <= 0 {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8 layer kind %q lacks its n-gram embedding's projections", kind.ID)
	}
	if !x.hostRows {
		x.entry(i, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: int(table.OutBytesPerToken) / bf16Bytes}, true)
	}
	for _, n := range [2]int{w, x.H} { // key_proj, value_proj: whole on every rank
		part := *kv
		part.N = n
		if _, err := x.linear(i, plan.RoleLinear, &part, 1, 1); err != nil {
			return err
		}
	}
	streams, value := w*bf16Bytes, x.H*bf16Bytes
	x.stream(i, rowJIT, w, streams, streams, normOps, 0) // the key's norm
	x.stream(i, rowJIT, w, streams, streams, normOps, 0) // the streams'
	x.stream(i, rowTritonEW, w, 2*streams+value, streams, gateOps, 0)
	x.stream(i, rowJIT, w, streams, streams, normOps, 0)
	history := convStateColumns * streams
	ops := conv.ConvKernel * applyOps
	joined := x.stream(i, rowTritonEW, w, 2*streams+history, streams+history, ops+1, sigmoidPerElem) // one kernel over a request's few rows
	joined.When.NoPrompt = true
	x.stream(i, rowTritonEW, w, streams, streams, ops, 0).When.Prompt = true
	x.stream(i, rowAt, w, streams, streams, 1, sigmoidPerElem).When.Prompt = true
	x.stream(i, rowAt, w, 2*streams, streams, 1, 0).When.Prompt = true
	x.stream(i, rowAt, w, 2*streams, streams, 1, 0)
	return nil
}

// attend is Qwen4ExpAttentionDecoderLayer.self_attention (Q4E:2165-2228): the projection of query, gate, key and value beside
// the pooled index, the norms and rotary embedding, the attention over the selected tokens, the sigmoid output gate and the
// output projection. A draft pass after the first keeps the first one's selection (should_reuse_mtp_sparse_indices).
func (x *qwen4ExpForward) attend(i int, kind *model.LayerKind) error {
	var scores, att *model.Node
	for j := range kind.Nodes {
		if n := &kind.Nodes[j]; n.Op == model.Op("Attention") {
			if n.Role == "block_index_scores" {
				scores = n
			} else {
				att = n
			}
		}
	}
	gemm := func(role string) *model.Node { return nodeOf(kind, model.Op("GEMM"), role) }
	qkv, project, o := gemm("qkv_proj"), gemm("indexer_qk_proj"), gemm("o_proj")
	if scores == nil || att == nil || qkv == nil || project == nil || o == nil || att.IndexTopK <= 0 || scores.CompressRatio <= 0 || att.IndexTopK%scores.CompressRatio != 0 ||
		att.NumQHeads%x.tp != 0 || qkv.N != 2*(att.NumQHeads+att.NumKVHeads)*att.HeadDim || project.N != (scores.NumQHeads+1)*scores.HeadDim || project.K != x.H {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8 layer kind %q is not gated attention over a pooled index on %d ranks", kind.ID, x.tp)
	}
	d, hq, hkv, pool := att.HeadDim, att.NumQHeads/x.tp, max(att.NumKVHeads/x.tp, 1), scores.CompressRatio
	index := x.entry(i, plan.RolePooledIndex, rowPooledScores, plan.PrimitiveShape{Heads: scores.NumQHeads, HeadDim: scores.HeadDim, N: poolHeadsPadded,
		KVHeads: pool, M: att.IndexTopK / pool, K: x.H, Dtype: x.index}, false)
	index.Join = true
	attention := plan.PrimitiveShape{Heads: hq, KVHeads: hkv, HeadDim: d, M: att.IndexTopK + pool - 1, Dtype: x.cache}
	if x.drafting {
		index.Shape.Window = reusedSelection
		attention.Window, attention.Dtype = selectApart, x.draftKV
	}
	if x.major == 9 {
		attention.Window = selectVarlen
	}
	whole := *qkv
	whole.N = 2 * (hq + hkv) * d // the key and value heads are replicated where there are fewer than ranks
	if _, err := x.linear(i, plan.RoleLinear, &whole, 1, 1); err != nil {
		return err
	}
	n := (2*hq + hkv) * d // the gate's half passes through
	x.stream(i, rowTritonEW, n, n*bf16Bytes+d*fp32Bytes, n*bf16Bytes, qkNormRopeOps, 0)
	x.entry(i, plan.RoleSelectedAttention, x.attentionRow, attention, false).Join = true
	x.stream(i, rowTritonEW, hq*d, hq*d*2*bf16Bytes, hq*d*bf16Bytes, streamOps, sigmoidPerElem)
	_, err := x.linear(i, plan.RoleLinear, o, 1, x.tp)
	return err
}

// target is Qwen4ExpModel.forward (Q4E:2317-2440) after its embedding: one copy of it a stream, then the layers.
func (x *qwen4ExpForward) target(stack []string, kinds map[string]*model.LayerKind) error {
	for i, id := range stack {
		if kinds[id] == nil {
			break
		}
		if n := nodeOf(kinds[id], model.Op("Gather"), ngramRole); n != nil && x.hostRows {
			if i == 0 {
				return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's first layer reads an n-gram table no layer before it prefetches")
			}
			x.entry(i-1, plan.RoleHostGather, rowTritonEW, plan.PrimitiveShape{N: n.RowsPerToken, K: int(n.RowBytes)}, false).Stream = 1
		}
	}
	x.stream(0, rowAt, x.wide(), x.H*bf16Bytes, x.wide()*bf16Bytes, 1, 0)
	return x.layers(stack, kinds)
}

// drafter is one pass of Qwen4ExpForCausalLMMTP.forward (qwen4_exp_mtp.py:97-222): the token's embedding and the target's
// streams, each normed and projected (every stream by one weight), their sum, the speculator's layer and the shared head.
func (x *qwen4ExpForward) drafter(stack []string, kinds map[string]*model.LayerKind) error {
	if len(stack) == 0 || kinds[stack[0]] == nil {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's speculator states no layers")
	}
	fc, hidden := nodeOf(kinds[stack[0]], model.Op("GEMM"), "mtp_fc_embedding"), nodeOf(kinds[stack[0]], model.Op("GEMM"), "mtp_fc_hidden")
	if fc == nil || hidden == nil || hidden.K != x.H {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's speculator lacks the projections of its inputs")
	}
	x.drafting = true
	w := x.wide()
	x.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: x.H}, true)
	x.stream(0, rowJIT, x.H, x.H*bf16Bytes, x.H*bf16Bytes, normOps, 0)
	if _, err := x.linear(0, plan.RoleLinear, fc, 1, 1); err != nil {
		return err
	}
	x.stream(0, rowJIT, w, w*bf16Bytes, w*bf16Bytes, normOps, 0)
	l, err := x.linear(0, plan.RoleLinear, hidden, 1, 1)
	if err != nil {
		return err
	}
	l.Shape.M = x.hc
	x.stream(0, rowAt, w, (w+x.H)*bf16Bytes, w*bf16Bytes, 1, 0)
	if err := x.layers(stack, kinds); err != nil {
		return err
	}
	x.entry(len(stack)-1, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: x.V}, false)
	return nil
}

// newQwen4Exp is q's layers as Qwen3.8 runs them; first is the kind of its first layer.
func newQwen4Exp(q *qwen35Forward, a *config.ServerArgs, major int, first *model.LayerKind) (*qwen4ExpForward, error) {
	x := &qwen4ExpForward{qwen35Forward: q, major: major, index: plan.DtypeBF16, draftKV: q.cache}
	var down *model.Node
	if first != nil {
		down = nodeOf(first, model.Op("GEMM"), "attn_hc_down")
	}
	if down == nil || q.H <= 0 || down.K%q.H != 0 {
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8's first layer lacks its hyper-connections")
	}
	x.hc = down.K / q.H
	if major == 9 {
		q.attentionRow = rowFA3
	}
	if kvFP8[a.QsaIndexerDtype] {
		x.index = plan.DtypeFP8
	}
	if t := a.SpeculativeDraftKvCacheDtype; t != nil && *t != "auto" {
		x.draftKV = plan.DtypeBF16
		if kvFP8[*t] {
			x.draftKV = plan.DtypeFP8
		}
	}
	x.hostRows = a.PleOffloadEmbedding != nil && *a.PleOffloadEmbedding
	return x, nil
}
