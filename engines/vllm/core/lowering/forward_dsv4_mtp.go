// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6).

package lowering

import (
	"fmt"

	"github.com/inference-sim/inference-sim/engines/vllm/core/engineconfig"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"
)

// DeepSeek-V4's built-in draft layer (model_executor/models/deepseek_v4_mtp.py at v0.20.0 to v0.21.0,
// models/deepseek_v4/nvidia/mtp.py at v0.25.0), read from each release:
//
//   - The proposer (v1/spec_decode/llm_base_proposer.py propose) runs the one layer once a drafted token. The first pass runs
//     over every token the target scheduled, prompt tokens and all rows of a verify included, because the layer keeps a cache
//     of its own; each later pass runs one token a request. The head runs over one row a request, greedily.
//   - The layer is a DeepSeek-V4 decoder layer over the four hyper-connection streams, entered through two norms and two
//     projections. Its attention reads a sliding window alone.
//   - Its graphs are piecewise where the deployment's mixed steps have graphs and absent otherwise, whatever the target's
//     decode step runs (initialize_cudagraph_keys): the attention op is always launched eagerly.
//
// Stated simplifications: a pass is padded to the capture size of the target's step; the proposer's own Python, outside the
// layer and its head, is not counted.

// dsv4Draft places the draft layer's launches: in a graph, or eager where the layer has none or inside its attention op.
// A nil dsv4Draft is the target.
type dsv4Draft struct {
	f       *forwardBuilder
	graphs  bool
	in      bool // inside the attention op
	ceiling int  // the largest padded token count with a graph
}

func (d *dsv4Draft) entry(i int, role string, r forwardRow, s plan.PrimitiveShape, coll, eager bool) {
	d.f.entry(i, role, r, s, coll, eager || !d.graphs || d.in)
}

// attention opens and closes the attention op.
func (d *dsv4Draft) attention(in bool) {
	if d != nil {
		d.in = in
	}
}

// dsv4DraftContext states the drafter's passes, or refuses a drafter that is not the checkpoint's own layer.
func dsv4DraftContext(f *forwardBuilder, p *plan.PoolPlan, g *model.Graph) error {
	s := f.eng.Speculative
	if s == nil || s.Method != "mtp" || g.Speculator == nil || g.Speculator.Method != "mtp" || p.Drafts.Chain <= 0 || p.Drafts.Adaptive ||
		len(g.Speculator.Stack.Expand()) != 1 {
		return fmt.Errorf("layer 6 (engine lowering): under speculative decoding DeepSeek-V4's layered forward is lowered for a chain of the checkpoint's own draft layer (method mtp)")
	}
	p.Drafts.FirstPassRows, p.Drafts.PassRequests = plan.FirstPassScheduled, plan.PassRequestsAll // vllmsettings.DraftPasses
	return nil
}

// Operations per element of the draft layer's streaming kernels.
const (
	dsv4NormOps = 5 // an RMSNorm (draftNormOps)
	dsv4AddOps  = 1 // the sum of the two projections
)

// dsv4Drafter is one pass of the draft layer, with its head and the drafted token.
func dsv4Drafter(f *forwardBuilder, p *plan.PoolPlan, g *model.Graph) error {
	kind := kindOf(g, g.Speculator.Stack.Expand()[0])
	if kind == nil {
		return fmt.Errorf("layer 6 (engine lowering): the draft layer's kind is not in the graph")
	}
	ep, hp, hcFn, att := roleNode(kind, "mtp_e_proj"), roleNode(kind, "mtp_h_proj"), roleNode(kind, "hc_attn_fn"), attentionNode(kind)
	if ep == nil || hp == nil || hcFn == nil || att == nil || hcFn.K%f.H != 0 {
		return fmt.Errorf("layer 6 (engine lowering): DeepSeek-V4's draft layer kind %q lacks its input projections, its streams or its attention", kind.ID)
	}
	H, V, tp, hc := f.H, g.Global.VocabSize, f.tp, hcFn.K/f.H
	old := f.eng.VLLMBuild == engineconfig.BuildDeepSeekV4v020 || f.eng.VLLMBuild == engineconfig.BuildDeepSeekV4v021
	d := &dsv4Draft{f: f, graphs: p.Graphs.Other != plan.LaunchEager, ceiling: int(p.Graphs.Ceiling)}
	stream := func(r forwardRow, elems, read, write, ops int, eager bool) {
		d.entry(0, plan.RoleTokenStream, r, plan.PrimitiveShape{N: elems, K: read, M: write, Heads: ops}, false, eager)
	}
	// The proposer copies the hidden streams to its input buffer, and builds the window's metadata.
	stream(rowAten, hc*H, 2*hc*H, 2*hc*H, 0, true)
	d.entry(0, plan.RoleSparseMetadata, rowTritonEW, plan.PrimitiveShape{Window: att.Window, M: 1, Heads: 1}, false, true)
	d.entry(0, plan.RoleEmbedding, rowEmbedding, plan.PrimitiveShape{N: H}, true, false)
	// The input norms: the embedding's (masked at position 0) and each stream's, one fused kernel from v0.22.
	if old {
		stream(rowAten, H, 2*H, 2*H, 1, false)
		stream(rowTritonEW, H, 2*H, 2*H, dsv4NormOps, false)
		stream(rowTritonEW, hc*H, 2*hc*H, 2*hc*H, dsv4NormOps, false)
	} else {
		stream(rowTritonEW, (hc+1)*H, 2*(hc+1)*H, 2*(hc+1)*H, dsv4NormOps, false)
	}
	d.entry(0, plan.RoleLinear, rowFP8Linear, plan.PrimitiveShape{M: hc, N: hp.N, K: hp.K, Format: fp8BlockFormat}, false, false)
	d.entry(0, plan.RoleLinear, rowFP8Linear, plan.PrimitiveShape{N: ep.N, K: ep.K, Format: fp8BlockFormat}, false, false)
	stream(rowAten, hc*H, 2*(hc+1)*H, 2*hc*H, dsv4AddOps, false)
	if err := dsv4Block(f, 0, kind, d); err != nil {
		return err
	}
	d.entry(0, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: H, K: hc, M: csaHeadFinalPost}, false, false)
	f.join()
	d.entry(0, plan.RoleEagerHost, rowTritonEW, plan.PrimitiveShape{Window: csaOwnLaunches}, false, true)
	if l := f.last(); l != nil {
		l.EagerHost = new(d.host(f.eng.VLLMBuild == engineconfig.BuildDeepSeekV4v020, f.eng.VLLMBuild == engineconfig.BuildDeepSeekV4v021, tp))
	}
	// compute_logits and the greedy token: outside the graphs, over the sampled rows.
	d.entry(0, plan.RoleHyperHead, rowTileLang, plan.PrimitiveShape{N: H, K: hc, M: csaHeadSampled}, false, true)
	d.entry(0, plan.RoleLMHead, rowCublas, plan.PrimitiveShape{N: V / tp, K: H, Format: bf16Format}, false, true)
	if tp > 1 {
		f.addBase(rowGather)
		d.entry(0, plan.RoleLogitsGather, rowGather, plan.PrimitiveShape{N: V}, true, true)
	}
	d.entry(0, plan.RoleGreedySampler, rowAten, plan.PrimitiveShape{N: V}, false, true)
	return nil
}

// op/forward/csa HeadFinalPost, HeadSampled and OwnLaunches.
const (
	csaHeadFinalPost = 1
	csaHeadSampled   = 2
	csaOwnLaunches   = 1
)

// host is the draft layer's Python host work a pass, from the same per-call counts as dsv4EagerHost, less what a
// window-only layer does not call (the compressor, the indexer, the auxiliary streams, the compressed gather of a prefill
// chunk). Where the layer has graphs, only its attention op runs Python up to the capture ceiling.
func (d *dsv4Draft) host(v20, v21 bool, tp int) []plan.HostTerm {
	mhc := ehSum(ehCop, ehV(19), plan.HostCount{Frames: 3}, ehTL)
	gemm, qkNorm := ehSum(ehV(8), ehLin, ehV(2)), ehSum(ehV(9), ehTri)
	gemms := gemm.Add(qkNorm) // the input GEMM and the q/kv norm; where the attention op starts: dsv4EagerHost
	attention := ehSum(ehV(3), ehLin, ehV(15), ehMod, ehV(2))
	norms, inputs := plan.HostCount{}, ehSum(ehTri, ehLin, ehLin, plan.HostCount{Ops: 1}, ehV(3)) // the fused norm, two projections, the sum
	switch {
	case v21:
		attention, gemms = attention.Add(gemms), plan.HostCount{}
	case v20:
		attention, gemms = attention.Add(qkNorm), gemm
	}
	if v20 || v21 {
		norms = ehSum(ehNorm, ehNorm)
		inputs = ehSum(ehNorm, ehNorm, ehLin, ehLin, plan.HostCount{Ops: 3}, ehV(5)) // the mask, two norms, two projections, the sum
	}
	rest := ehSum(ehMod, ehMod, ehMod, inputs, // the model, the layer and the block
		mhc, ehDG, mhc, ehMod, ehV(2), ehCop, gemms, norms,
		ehV(6), ehTri, ehV(1), ehCop, ehDG, ehV(1), ehLin, // o_proj
		ehMod, ehV(1), ehMod, ehV(2), ehMoE, ehMod, ehLin, ehLin, ehMod, ehV(7), // MoE
		ehCop, ehTL) // the final post-mix
	if tp > 1 {
		rest = ehSum(rest, ehAR, ehAR, ehAR) // the embedding's, the attention's and the experts'
	}
	split := ehSum(ehTL, ehTL, ehDG) // the second mix as two launches and its GEMM
	head := ehSum(ehMod, ehTL, ehNorm, plan.HostCount{Ops: 2}, ehV(4))
	perChunk := ehSum(ehV(9), ehTri, ehV(4), ehV(6), ehTri, ehV(8))
	t := []plan.HostTerm{
		{Count: ehSum(attention, head)},
		{Count: ehV(12), Prefill: true},
		{Count: perChunk, Prefill: true, PerChunk: dsv4ChunkReqs},
		{Count: ehV(12), Decode: true},
	}
	switch {
	case d.graphs:
		return append(t, plan.HostTerm{Count: ehSum(rest, split), MinTokens: d.ceiling + 1})
	case v20:
		return append(t, plan.HostTerm{Count: ehSum(rest, split)}, plan.HostTerm{Count: ehV(8), MaxTokens: dsv4SharedStreamMax})
	}
	return append(t, plan.HostTerm{Count: rest},
		plan.HostTerm{Count: ehTL, MaxTokens: dsv4MHCMaxFused},
		plan.HostTerm{Count: split, MinTokens: dsv4MHCMaxFused + 1},
		plan.HostTerm{Count: ehV(8), MaxTokens: dsv4SharedStreamMax})
}
