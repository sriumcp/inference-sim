// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).
// Qwen3.8's forward (Qwen4ExpForConditionalGeneration) on the layered core, by code analysis of vllm@3b3ffc97
// vllm/models/qwen4_exp (NV below is its nvidia directory). Its delta nets, router, experts and shared expert are Qwen3.5's
// (forward_qwen35.go); around every block runs a gated hyper-connection over four streams, a quarter of the layers attend the
// tokens a pooled index selects, one layer adds an n-gram embedding read from host memory, and the checkpoint's own MTP layer
// drafts.
//
//   - Hyper-connections (NV/hyperconnection.py). A block's output is added to the streams, by gates the projection down
//     made, in the launch that norms them for the next block (combine_and_mix); before the layer with the n-gram embedding
//     the addition is a launch of its own and the norm another. The projection down and the gates are one product of 320 + 4
//     rows, which applies the SiLU. The projection up and the sigmoid-weighted mean of the streams are one launch, or a cuBLAS
//     product and a Triton one. Which kernel runs a product depends on the step's rows (hcDown, hcUp).
//   - Attention (NV/qsa.py). One projection makes query, gate, key, value and the index's query and key; one launch prepares
//     all of them; the scores, the choice of pools and the attention are the pooledIndex and selectedAttention operators'
//     paged variants (substrate op/forward/csa/pages.go). They break a captured graph (eager_break_during_capture), as do
//     the delta net's core and the n-gram convolution.
//   - Speculation (NV/mtp.py, v1/worker/gpu/spec_decode/autoregressive/speculator.py). The first draft pass runs over every row
//     the target scheduled, later ones over a row a request, which keep the first one's selection
//     (index_share_for_mtp_iteration) but prepare their rows. The delta nets walk a verify's rows in one fused kernel.
//
// Stated simplifications: the sigmoids of the fused projection up and the row it writes are not counted beside its product;
// the host's work to plan FlashInfer's grouped attention is counted as one launch's.

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	"github.com/inference-sim/inference-sim/engines/vllm/core/vllmsettings"
)

// The rows Qwen3.8's forward adds.
var (
	rowTritonAttn = forwardRow{plan.PrimAttentionDecode, "vllm-csrc", "triton.attention[jit]"}
	rowTritonGEMM = forwardRow{plan.PrimGEMM, "vllm-csrc", "triton.gemm[jit]"}
	qwen4ExpRows  = []forwardRow{rowTritonAttn, rowTritonGEMM, rowCuteDSLLinear, rowTRTAttn}
)

const (
	hcGates       = 4  // the gates the projection down makes beside its low rank, one a stream (hc_count)
	hcPaddedRows  = 16 // the merged weight is padded to a multiple of this (NV/hyperconnection.py:106)
	hcApplyOps    = 2  // the gated sum of an element
	hcGateMixOps  = 2  // the sigmoid-weighted mean of an element, beside its sigmoid
	hcTokenBytes  = hcGates * bf16Bytes
	ngramIDBytes  = 8 // an int64 id
	ngramNormOps  = 2*rmsNormOps + 4
	ngramTaps     = 4   // the dilated convolution's width
	ngramHistory  = 9   // its columns of history
	ringKeyBytes  = 280 // a raw index key and its rotary positions, kept until its pool is full
	streamCopyOps = 1
)

// rowTile is one kernel of a hyper-connection's product: the padded tokens it serves, up to upTo, and its tile (RoleRowGEMM).
type rowTile struct {
	upTo                                     int
	row                                      forwardRow
	wide, rows, depth, splits, flags, stages int
	threads                                  int
}

// The projection down. CuTe DSL's kernels (NV/ops/cute_dsl/hc_down_silu.py): a dot product of each row at up to 4 tokens, whose
// programs hold one row of the weight, then products split over the depth in a cluster. They serve up to MAX_FUSED_M tokens
// on compute capability 9, and up to SM100_DOWN_MIN_M - 1 on 10.
var hcDownCute = []rowTile{
	{4, rowCuteDSLLinear, 1, 4, 10240, 1, 0, 1, 128},
	{16, rowCuteDSLLinear, 8, 16, 256, 6, shapeflag.ClusterSums, 5, 256},
	{32, rowCuteDSLLinear, 16, 16, 256, 6, shapeflag.ClusterSums, 5, 256},
	{48, rowCuteDSLLinear, 16, 16, 256, 6, shapeflag.ClusterSums, 4, 256},
}

const (
	hcDownCute10 = 8 // SM100_DOWN_MIN_M[(2560, 320)] - 1
	hcDownRows   = 324
)

// downConfig is a DownCfg of csrc/qwen4_exp/hc_down_silu.cu:891-901: the step's rows and the weight's of a tile, the depth of a
// step, the parts of the depth, the pipeline's stages and the programs that share a tile.
type downConfig struct{ rows, wide, depth, splits, stages, ctas int }

var downConfigs = []downConfig{{128, 48, 128, 16, 4, 1}, {128, 48, 128, 8, 4, 1}, {64, 112, 64, 5, 12, 2}, {64, 112, 64, 2, 12, 2},
	{64, 176, 64, 2, 8, 2}, {64, 176, 64, 1, 11, 2}, {128, 112, 64, 1, 9, 2}, {128, 176, 64, 1, 8, 2}}

// cost is estimate_cost (hc_down_silu.cu:751-782): the loads of a program, once a wave, where a split kernel must fit one
// wave, with a tenth and a half as much again for its reduction. ok is false where the kernel is not a candidate.
func (d downConfig) cost(tokens, sms int) (cost float64, ok bool) {
	up := func(a, b int) int { return (a + b - 1) / b }
	clusters, size, waves := up(tokens, d.rows*d.ctas)*up(hcDownRows, d.wide), d.ctas*d.splits, 1
	if d.splits > 1 {
		budget := sms
		if size >= 6 {
			budget = sms * 4 / 5
		}
		if clusters*size > budget {
			return 0, false
		}
	} else {
		waves = up(clusters, max(sms/d.ctas, 1))
	}
	cost = float64(waves*up(10240, d.splits)) * (float64(d.rows) + float64(d.wide)/float64(d.ctas))
	switch {
	case d.splits > 1 && d.ctas == 1:
		cost += 1.5e5
	case d.splits > 1:
		cost += 2.5e5
	}
	return cost, true
}

// hcDown is the kernels of the projection down in the order of the tokens they serve, up to most; the last serves any more.
func hcDown(blackwell bool, sms, most int) []rowTile {
	if !blackwell {
		return hcDownCute
	}
	var tiles []rowTile
	for _, t := range hcDownCute {
		if len(tiles) == 0 || tiles[len(tiles)-1].upTo < hcDownCute10 {
			t.upTo = min(t.upTo, hcDownCute10)
			tiles = append(tiles, t)
		}
	}
	chosen := -1
	for m := hcDownCute10 + 1; m <= most; m++ {
		best, at := 0., -1
		for i, d := range downConfigs {
			if c, ok := d.cost(m, sms); ok && (at < 0 || c < best) {
				best, at = c, i
			}
		}
		if at != chosen {
			d, flags := downConfigs[at], 0
			if d.splits > 1 {
				flags |= shapeflag.ClusterSums
			}
			if d.ctas == 2 {
				flags |= shapeflag.PairedCTAs
			}
			tiles, chosen = append(tiles, rowTile{0, rowLamportQK, d.wide, d.rows, d.depth, d.splits, flags, d.stages, 224}), at
		}
		tiles[len(tiles)-1].upTo = m
	}
	tiles[len(tiles)-1].upTo = 0
	return tiles
}

// The projection up with the mean of the streams: CuTe DSL's kernel for few rows (NV/ops/cute_dsl/hc_up_gate_mix_small_m.py), whose
// programs hold 16 hidden columns of the four streams, then on compute capability 10 csrc/qwen4_exp/hc_up_gate_mix.cu's two
// configurations, and on 9 a cuBLAS product with a Triton mean up to 511 rows and one Triton kernel from 512
// (NV/hyperconnection.py:219-252).
var (
	hcUpCute = []rowTile{{16, rowCuteDSLLinear, 64, 8, 320, 1, 0, 1, 128}, {32, rowCuteDSLLinear, 64, 16, 320, 1, 0, 1, 128}}
	hcUp10   = []rowTile{{1599, rowLamportQK, 128, 128, 64, 1, 0, 4, 384}, {0, rowLamportQK, 256, 128, 64, 1, shapeflag.PairedCTAs, 4, 640}}
	hcUp9    = rowTile{0, rowTritonGEMM, 128, 64, 32, 1, 0, 4, 128}
)

const hcUpTriton9 = 512 // the fewest rows of the one Triton kernel on compute capability 9

// qwen4Exp is the builder of one Qwen3.8 forward.
type qwen4Exp struct {
	*qwen35
	p         *plan.PoolPlan
	hc        int // the streams
	blackwell bool
	sampled   bool // FlashInfer's top-k chooses the pools (NV/ops/qsa_indexer.py:475-492 use_gvr2_topk)
	down      []rowTile
	stack     []string
	kinds     map[string]*model.LayerKind
	drafting  bool
}

func (x *qwen4Exp) wide() int { return x.hc * x.f.H }

// stream is a streaming launch over the padded tokens.
func (x *qwen4Exp) stream(i int, r forwardRow, elems, read, write, ops, sfuTenths int) *plan.LoweredLayer {
	x.f.entry(i, plan.RoleGDNStream, r, plan.PrimitiveShape{N: elems, K: read, M: write, Heads: ops, KVHeads: sfuTenths}, false, false)
	return x.f.last()
}

const sigmoid = 10 // one SFU operation an element, in RoleGDNStream's tenths

// ngramBreaks are the graph breaks of the n-gram embedding: its lookup's start and end, and its convolution.
const ngramBreaks = 3

// newQwen4Exp reads the graph and the plan once; its layer is the layerFunc for Qwen3.8.
func newQwen4Exp(p *plan.PoolPlan, g *model.Graph, arch string, sms, tp, ep int, eng *vllmsettings.Settings) (*qwen4Exp, error) {
	if arch != "sm_90a" && arch != "sm_100a" { // the attention's tiles differ elsewhere (NV/ops/qsa.py _select_config)
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8 is lowered for compute capabilities 9.0 and 10.0, not %s", arch)
	}
	if tp < 2 || ep < 2 {
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8 is lowered under expert parallelism over a tensor-parallel group, not at tensor width %d and expert width %d", tp, ep)
	}
	if b := eng.MoEBackend; b != "" && b != "auto" {
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8's experts are lowered on the backend vLLM selects, not moe_backend %q", b)
	}
	blackwell := computeCapability10(arch)
	switch b := eng.SparseIndexerTopKBackend; {
	case b == "" || b == "auto" || b == "cooperative" || b == "flashinfer_gvr2" && blackwell:
	default:
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8's index chooses on vLLM's own selection, the cooperative kernel or, at compute capability 10, flashinfer_gvr2, not sparse_indexer_topk_backend %q at %s", b, arch)
	}
	n := len(g.Stack.Expand())
	q := &qwen35{n: n, fp8: g.Global.QuantMethod == "fp8", captures: p.Graphs.Decode != plan.LaunchEager || p.Graphs.Other != plan.LaunchEager}
	if !q.fp8 || g.Global.WeightScale == nil || g.Global.WeightScale.Elements != 128*128 {
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8 is lowered for experts of 128x128 block-FP8, not %q", g.Global.QuantMethod)
	}
	if p.Cache.ElementBytes != bf16Bytes {
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8's sparse attention is lowered over a bf16 cache, not one of %g bytes an element", p.Cache.ElementBytes)
	}
	if p.Cache.StateElementBytes != fp32Bytes {
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8's delta nets are lowered over fp32 recurrent states, not mamba_cache_dtype %q", eng.MambaCacheDType)
	}
	if !p.Engram.Host {
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8's n-gram table is lowered in pinned host memory only")
	}
	if eng.EnablePrefixCaching == nil || *eng.EnablePrefixCaching {
		q.block = int(p.PageTokens)
	}
	switch {
	case p.Graphs.Other == plan.LaunchPiecewise && p.Graphs.Ceiling > 0:
		q.eagerMin = int(p.Graphs.Ceiling) + 1
	case p.Graphs.Other == plan.LaunchGraph:
		return nil, fmt.Errorf("layer 6 (engine lowering): Qwen3.8 captures no full graph of a step that is not a uniform decode")
	}
	if p.Drafts.Enabled() {
		q.verifies = true
	}
	x := &qwen4Exp{qwen35: q, p: p, blackwell: blackwell, sampled: blackwell && eng.SparseIndexerTopKBackend != "cooperative", stack: g.Stack.Expand(), kinds: map[string]*model.LayerKind{}}
	for i := range g.LayerKinds {
		x.kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	x.down = hcDown(blackwell, sms, int(p.Batch.Tokens))
	return x, nil
}

// rows are the forward's rows beyond its entries'.
func (x *qwen4Exp) rows() []forwardRow {
	return append(append([]forwardRow{rowCustomAR, rowGather}, qwen35Rows...), qwen4ExpRows...)
}

// product is the entries of one product over the kernels that serve the step's rows.
func (x *qwen4Exp) product(i, n, k, least int, tiles []rowTile) {
	for _, t := range tiles {
		x.f.entry(i, plan.RoleRowGEMM, t.row, plan.PrimitiveShape{N: n, K: k, Heads: t.wide, KVHeads: t.rows, HeadDim: t.depth, Experts: t.splits, Window: t.stages | t.flags, M: t.threads}, false, false)
		if l := x.f.last(); l != nil {
			l.When.MinTokens, l.When.MaxTokens = least, t.upTo
		}
		least = t.upTo + 1
	}
}

// library is a product on cuBLAS and the launch of ops an element after it, for steps of least to most rows.
func (x *qwen4Exp) library(i, n, k, least, most, elems, read, write, ops int) {
	x.f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: n, K: k, Format: bf16Format}, false, false)
	when := plan.StepWhen{MinTokens: least, MaxTokens: most}
	if l := x.f.last(); l != nil {
		l.When = when
	}
	if l := x.stream(i, rowTritonEW, elems, read, write, ops, sigmoid); l != nil {
		l.When = when
	}
}

// mix is GatedResidual past the streams' norm: down with the next block's gates and the SiLU, up, and the mean of the streams.
func (x *qwen4Exp) mix(i int, down, up *model.Node, gates bool) error {
	w := x.wide()
	if down == nil || up == nil || down.K != w || up.N != w || up.K != down.N {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's hyper-connection at layer %d is not a low-rank mix of %d channels", i, w)
	}
	low := down.N
	if low+hcGates != hcDownRows || w != 10240 {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's hyper-connection is lowered at a rank of 320 over 10240 channels, not %d over %d", low, w)
	}
	switch {
	case !gates: // the last mix: a projection of its own (ReplicatedLinear)
		x.library(i, low, w, 0, 0, low, low*bf16Bytes, low*bf16Bytes, streamCopyOps)
	default:
		x.product(i, hcDownRows, w, 0, x.down)
		if most := x.down[len(x.down)-1].upTo; most > 0 {
			padded := (low + hcGates + hcPaddedRows - 1) / hcPaddedRows * hcPaddedRows
			x.library(i, padded, w, most+1, 0, low, low*bf16Bytes, low*bf16Bytes, streamCopyOps)
		}
	}
	if x.blackwell {
		x.product(i, w, low, 0, append(hcUpCute[:len(hcUpCute):len(hcUpCute)], hcUp10...))
		return nil
	}
	x.product(i, w, low, 0, hcUpCute[:1])
	x.library(i, w, low, hcUpCute[0].upTo+1, hcUpTriton9-1, w, 2*w*bf16Bytes, x.f.H*bf16Bytes, hcGateMixOps)
	x.product(i, w, low, hcUpTriton9, []rowTile{hcUp9})
	return nil
}

// reduce is the all-reduce of a block's output, and combine its gated sum into the streams: with the norm the next block reads
// where fused, else alone.
func (x *qwen4Exp) reduce(i int) {
	if x.f.tp > 1 {
		x.f.entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: x.f.H}, true, false)
	}
}

func (x *qwen4Exp) combine(i int, fused bool) {
	w := x.wide()
	read := (w+x.f.H)*bf16Bytes + hcTokenBytes
	if fused {
		x.stream(i, rowTritonEW, w, read, 2*w*bf16Bytes, hcApplyOps+rmsNormOps, 0)
		return
	}
	x.stream(i, rowTritonEW, w, read, w*bf16Bytes, hcApplyOps, 0)
}

func (x *qwen4Exp) norm(i int) {
	w := x.wide()
	x.stream(i, rowTritonEW, w, w*bf16Bytes, w*bf16Bytes, rmsNormOps, 0)
}

const ngramRole = "ple_ngram_embedding"

func (x *qwen4Exp) layer(f *forwardBuilder, i int, kind *model.LayerKind) error {
	x.f = f
	if i == 0 {
		f.base = append(append([]forwardRow(nil), x.rows()...), rowKVWrite)
		first := roleNode(kind, "attn_hc_down")
		if first == nil || f.H <= 0 || first.K%f.H != 0 || first.K/f.H != hcGates {
			return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's first layer lacks its hyper-connections of %d streams", hcGates)
		}
		x.hc = first.K / f.H
		w := x.wide()
		x.stream(0, rowAten, w, f.H*bf16Bytes, w*bf16Bytes, streamCopyOps, 0) // torch.cat of the embedding, a copy a stream
	}
	if i+1 < len(x.stack) {
		if table := roleNode(x.kinds[x.stack[i+1]], ngramRole); table != nil {
			x.lookup(i, table)
		}
	}
	return x.decoder(i, kind, i+1 < len(x.stack) && roleNode(x.kinds[x.stack[i+1]], ngramRole) != nil)
}

// decoder is Qwen4ExpDecoderLayer.forward (NV/model.py): ngramNext says that the next layer adds an n-gram embedding first.
func (x *qwen4Exp) decoder(i int, kind *model.LayerKind, ngramNext bool) error {
	f := x.f
	gemm := func(role string) *model.Node { return roleNode(kind, role) }
	table := gemm(ngramRole)
	if table != nil {
		if i == 0 {
			return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's first layer reads an n-gram table no layer before it asks for")
		}
		if err := x.ngrams(i, kind, table); err != nil {
			return err
		}
	}
	if table != nil || i == 0 && !x.drafting {
		x.norm(i)
	}
	if err := x.mix(i, gemm("attn_hc_down"), gemm("attn_hc_up"), true); err != nil {
		return err
	}
	rec := nodeOf(kind, model.Op("RecurrentUpdate"), "")
	if rec != nil && rec.RecurrentKind != model.RecurrentGDN {
		rec = nil
		for j := range kind.Nodes {
			if n := &kind.Nodes[j]; n.Op == model.Op("RecurrentUpdate") && n.RecurrentKind == model.RecurrentGDN {
				rec = n
			}
		}
	}
	x.qwen35.f, x.ep, x.moe = f, f.ep > 1, true
	var broken []plan.HostTerm
	mixer := plan.HostCount{}
	var err error
	if rec != nil {
		if mixer, err = x.gdn(i, kind, rec); err != nil {
			return err
		}
	} else {
		if err = x.attend(i, kind); err != nil {
			return err
		}
		broken, mixer = qwen4ExpBreakHost(x.blackwell), qwen4ExpAttnHost
	}
	x.reduce(i)
	x.combine(i, true)
	if err := x.mix(i, gemm("mlp_hc_down"), gemm("mlp_hc_up"), true); err != nil {
		return err
	}
	if err := x.moeFFN(i, kind); err != nil {
		return err
	}
	x.reduce(i)
	x.combine(i, !ngramNext)
	if table != nil {
		broken = append(broken, plan.HostTerm{Count: qwen4ExpNgramHost})
	}
	host := ehSum(mixer, qwen35MoEHost, qwen4ExpMixHost, qwen4ExpMixHost, ehAR, ehAR, ehMod)
	x.hostWork(i, append(broken, plan.HostTerm{Count: host, MinTokens: x.eagerMin}))
	if i == x.n-1 && !x.drafting {
		if x.block > 0 {
			f.head = func(last, _ int) { mambaAlign(f, last) }
		}
		down, up := gemm("mlp_hc_down"), gemm("mlp_hc_up") // the last mix has the shape of the others
		f.finalNorm = func(last int) {
			if err := x.mix(last, down, up, false); err != nil {
				panic(err) // the same nodes were mixed above
			}
			if x.p.Drafts.Enabled() {
				w := x.wide()
				x.stream(last, rowAten, w, w*bf16Bytes, w*bf16Bytes, 0, 0) // the drafter's copy of the streams (_mtp_hidden_buffer)
			}
		}
	}
	return nil
}

// hostWork is a layer's Python outside a full graph: what its breaks run in any such step, and the rest where no graph is.
func (x *qwen4Exp) hostWork(i int, terms []plan.HostTerm) {
	x.f.entry(i, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{}, false, true)
	if l := x.f.last(); l != nil {
		l.EagerHost = &terms
	}
}

// Host counts, from the calls of forward_dsv4.go's counts.
var (
	// qwen4ExpMixHost is one GatedResidual: the module, the fused sum and norm, the projection down and its SiLU, the one up and the
	// mean.
	qwen4ExpMixHost = ehSum(ehMod, ehTri, ehV(8), ehLin, ehTri, ehLin, ehTri)
	// qwen4ExpAttnHost is the attention module outside its break: the merged projection, its split and the output projection.
	qwen4ExpAttnHost = ehSum(ehMod, ehLin, ehV(10), ehLin)
	// qwen4ExpNgramHost is the three breaks of the n-gram embedding: the lookup, its reduction and the convolution.
	qwen4ExpNgramHost = ehSum(ehV(20), ehTri, ehAR, ehV(8), plan.HostCount{Ops: 1}, ehV(30), ehTri, ehTri)
)

// qwen4ExpBreakHost is _run_qsa's work: the metadata and the preparation, then the scores, the choice and the attention of the
// decoding rows and of a prompt's.
func qwen4ExpBreakHost(blackwell bool) []plan.HostTerm {
	choice := ehCop
	if blackwell {
		choice = ehTri
	}
	prompt := ehSum(ehV(20), ehTri, choice, ehV(12), ehTri)
	if blackwell {
		prompt = ehSum(prompt, ehTri, ehTri, ehTri) // the cleared tails, the routes and the gate
	}
	return []plan.HostTerm{{Count: ehSum(ehMod, ehMod, ehV(40), ehTri)}, {Count: ehSum(ehV(20), ehTri, choice, ehV(12), ehTri, ehTri), Decode: true}, {Count: prompt, Prefill: true}}
}

// mambaAlign is the model runner's prefix-cache alignment of a hybrid model's requests, once a step (forward_qwen35.go).
func mambaAlign(f *forwardBuilder, last int) {
	f.entry(last, plan.RoleGDNStream, rowTritonRecur, plan.PrimitiveShape{N: 64, K: 64 * 8, M: 64 * 8, Heads: 2, HeadDim: 1}, false, true)
}

// lookup is the n-gram embedding's start before the layer ahead of it (start_prefetch, common/ngram_embedding.py:804-847): the ids,
// and on a stream of their own the rows this rank's part of the table holds, over the host link.
func (x *qwen4Exp) lookup(i int, table *model.Node) {
	x.stream(i, rowTritonEW, table.RowsPerToken, table.RowsPerToken*ngramIDBytes, table.RowsPerToken*ngramIDBytes, 2*rmsNormOps, 0)
	shards := max(x.p.Engram.Shards, 1)
	x.f.entry(i, plan.RoleHostGather, rowTritonEW, plan.PrimitiveShape{N: (table.RowsPerToken + shards - 1) / shards, K: int(table.RowBytes)}, false, false)
	x.f.lane(dsv41EngramLane, 0)
}

// ngrams is Qwen4ExpPLELayer.forward (NV/ple_layer.py): the looked-up rows reduced over the ranks, copied and dequantized, their
// projection to a key a stream and a value, the gate with its norms, and the dilated convolution with its history, which
// adds the result to the streams.
func (x *qwen4Exp) ngrams(i int, kind *model.LayerKind, table *model.Node) error {
	f, w := x.f, x.wide()
	kv := roleNode(kind, "ple_kv_proj")
	if kv == nil || kv.N != w+f.H || table.RowsPerToken <= 0 || table.RowBytes <= 0 {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8 layer kind %q lacks its n-gram embedding's projection", kind.ID)
	}
	rows, streams, value := table.RowsPerToken*int(table.RowBytes), w*bf16Bytes, f.H*bf16Bytes
	if x.p.Engram.Shards > 1 {
		f.entry(i, plan.RoleAllReduce, rowCustomAR, plan.PrimitiveShape{N: rows / bf16Bytes}, true, false)
		f.join()
	}
	x.stream(i, rowAten, rows, rows, rows, 0, 0)
	if x.p.Engram.Shards <= 1 {
		f.join()
	}
	x.stream(i, rowAten, rows, rows, kv.K*bf16Bytes, streamCopyOps, 0)
	f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: kv.N, K: kv.K, Format: bf16Format}, false, false)
	x.stream(i, rowTritonEW, w, 2*streams+value, 2*streams, ngramNormOps, 0)
	x.stream(i, rowTritonEW, w, 3*streams, streams, 2*ngramTaps, sigmoid)
	history := ngramHistory * w
	f.entry(i, plan.RoleGDNStream, rowTritonEW, plan.PrimitiveShape{N: history, K: 2 * history * bf16Bytes, M: history * bf16Bytes, Heads: streamCopyOps, HeadDim: 1}, false, false)
	return nil
}

// attend is Qwen4ExpQSAAttention.forward (NV/qsa.py:1106-1170).
func (x *qwen4Exp) attend(i int, kind *model.LayerKind) error {
	f := x.f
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
	qkv, project, o := roleNode(kind, "qkv_proj"), roleNode(kind, "indexer_qk_proj"), roleNode(kind, "o_proj")
	if scores == nil || att == nil || qkv == nil || project == nil || o == nil || att.IndexTopK <= 0 || scores.CompressRatio <= 0 || att.IndexTopK%scores.CompressRatio != 0 ||
		att.NumQHeads%f.tp != 0 || qkv.N != 2*(att.NumQHeads+att.NumKVHeads)*att.HeadDim || project.N != (scores.NumQHeads+1)*scores.HeadDim || project.K != f.H {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8 layer kind %q is not gated attention over a pooled index on %d ranks", kind.ID, f.tp)
	}
	d, hq, hkv, pool := att.HeadDim, att.NumQHeads/f.tp, max(att.NumKVHeads/f.tp, 1), scores.CompressRatio
	if hq%hkv != 0 {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8 layer kind %q: %d query heads over %d key heads on a rank", kind.ID, hq, hkv)
	}
	whole := 2*(hq+hkv)*d + project.N // the key and value heads are replicated where there are fewer than ranks
	f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: whole, K: f.H, Format: bf16Format}, false, false)
	index := plan.PrimitiveShape{Heads: scores.NumQHeads, HeadDim: scores.HeadDim, N: int(x.p.MaxContext), KVHeads: pool, M: att.IndexTopK / pool, Dtype: plan.DtypeBF16,
		K: whole*bf16Bytes + ringKeyBytes, Experts: (whole+scores.HeadDim/pool)*bf16Bytes + ringKeyBytes, Window: shapeflag.ScoresPages}
	attention := plan.PrimitiveShape{Heads: hq, KVHeads: hkv, HeadDim: d, M: att.IndexTopK + pool - 1, N: pool, Dtype: plan.DtypeBF16, Window: shapeflag.SelectPages}
	if x.sampled {
		index.Window |= shapeflag.SampledTopK
	}
	if x.blackwell {
		attention.Window = shapeflag.SelectPagesGrouped
	}
	if x.drafting {
		index.Window |= shapeflag.ReusedSelection
	}
	f.entry(i, plan.RolePooledIndex, rowTritonAttn, index, false, false)
	f.entry(i, plan.RoleSelectedAttention, rowTritonAttn, attention, false, false)
	f.entry(i, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: f.H, K: o.K / f.tp, Format: bf16Format}, false, false)
	return nil
}

// qwen4ExpDraftContext states the drafter's passes, or refuses a drafter that is not the checkpoint's own MTP layer.
func qwen4ExpDraftContext(f *forwardBuilder, p *plan.PoolPlan, g *model.Graph) error {
	s := f.eng.Speculative
	if s == nil || s.Method != "mtp" || g.Speculator == nil || g.Speculator.Method != "mtp" || p.Drafts.Chain <= 0 || p.Drafts.Adaptive || len(g.Speculator.Stack.Expand()) != 1 {
		return fmt.Errorf("layer 6 (engine lowering): under speculative decoding Qwen3.8's layered forward is lowered for a chain of the checkpoint's own draft layer (method mtp)")
	}
	p.Drafts.FirstPassRows, p.Drafts.PassRequests = plan.FirstPassScheduled, plan.PassRequestsAll // vllmsettings.DraftPasses
	p.Drafts.LaterPassesCaptured = p.Graphs.Decode == plan.LaunchGraph                            // autoregressive/speculator.py:36-52
	return nil
}

// drafter is one pass of Qwen4ExpMTPModel.forward (NV/mtp.py) with its head and token: the token's embedding and the target's
// streams normed in one launch, each projected (every stream by one weight) and gathered over the ranks, the layer, whose first
// sum adds the embedding to the streams with the norm, and the last mix.
func (x *qwen4Exp) drafter(g *model.Graph) error {
	f, kind := x.f, kindOf(g, g.Speculator.Stack.Expand()[0])
	if kind == nil {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's draft layer's kind is not in the graph")
	}
	fc, hidden := roleNode(kind, "mtp_fc_embedding"), roleNode(kind, "mtp_fc_hidden")
	if fc == nil || hidden == nil || hidden.K != f.H || fc.N != f.H || hidden.N != f.H {
		return fmt.Errorf("layer 6 (engine lowering): Qwen3.8's draft layer lacks the projections of its inputs")
	}
	x.drafting = true
	defer func() { x.drafting = false }()
	w, V := x.wide(), g.Global.VocabSize
	gather := func(elems int) {
		if f.tp > 1 {
			f.entry(0, plan.RoleAllGather, rowGather, plan.PrimitiveShape{N: elems}, true, false)
		}
	}
	x.stream(0, rowAten, w, w*bf16Bytes, w*bf16Bytes, 0, 0) // the speculator's copy of the hidden states
	f.entry(0, plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: f.H}, true, false)
	x.stream(0, rowTritonEW, w+f.H, (w+f.H)*bf16Bytes, (w+f.H)*bf16Bytes, rmsNormOps, 0) // fused_pre_fc_norms_split
	f.entry(0, plan.RoleLinear, rowCublas, plan.PrimitiveShape{N: fc.N / f.tp, K: fc.K, Format: bf16Format}, false, false)
	gather(fc.N)
	f.entry(0, plan.RoleLinear, rowCublas, plan.PrimitiveShape{M: x.hc, N: hidden.N / f.tp, K: hidden.K, Format: bf16Format}, false, false)
	gather(x.hc * hidden.N)
	x.combine(0, true)
	if err := x.decoder(0, kind, false); err != nil {
		return err
	}
	if err := x.mix(0, roleNode(kind, "mlp_hc_down"), roleNode(kind, "mlp_hc_up"), false); err != nil {
		return err
	}
	f.entry(0, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / f.tp, K: f.H, Format: bf16Format}, false, false)
	if f.tp > 1 {
		f.entry(0, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true, false)
	}
	f.entry(0, plan.RoleGreedySampler, rowAten, plan.PrimitiveShape{N: V}, false, false)
	return nil
}
