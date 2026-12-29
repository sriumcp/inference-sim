// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 6). LongCat-Flash's
// forward on the layered core, on compute capability 9, by code analysis of SGLang c4af57ff (python/sglang/srt/models/
// longcat_flash.py, LCF below; layers/n_gram_embedding.py, NGE; layers/moe/topk.py; kernels/ops/moe/ep_moe_kernels.py, EPK).

package lower

import (
	"fmt"
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan/shapeflag"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/hardware"
	"github.com/inference-sim/inference-sim/substrate/contracts/spec/model"

	blissglang "github.com/inference-sim/inference-sim/engines/sglang"
	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

const longcatNgram = "LongcatFlashNgramForCausalLM"

// rowHPCOps is HPC-Ops's bf16 by fp32 product, which the release image builds for compute capability 9 (docker/Dockerfile:258-276).
var rowHPCOps = forwardRow{plan.PrimGEMM, "hpc-ops", "gemm_bf16xfp32"}

// longcatRouterTokens is the least tokens at which a router of a width and its scored experts runs on HPC-Ops
// (_LONGCAT_FLASH_ROUTER_HPC_GEMM_MIN_M, LCF:147-152); fewer run fp32 on cuBLAS (kernels/ops/gemm/bf16_fp32.py linear_bf16_fp32).
var longcatRouterTokens = map[[2]int]int{{6144, 768}: 64, {3072, 384}: 128}

// blocks is the attentions and dense MLPs of a layer.
const blocks = 2

// The bytes of an index and of a mask's element, and the width of one block of the zero experts' kernel (EPK
// zero_experts_compute_triton).
const (
	int64Bytes, int32Bytes, maskBytes = 8, 4, 1
	zeroExpertBlock                   = 256
)

// lowerLongcat states the forward of a tensor- and expert-parallel pool on FlashAttention 3 and the Triton experts, the decode in
// a full graph and the prefill in captured pieces, where the latent attention runs absorbed (attention_backend_handler.py).
func lowerLongcat(p *plan.PoolPlan, a *config.ServerArgs, g *model.Graph, chip *hardware.Chip, rel config.Release) error {
	arch, tp, par := g.Global.Architecture, a.TpSize, ParallelOf(a)
	refuse := func(format string, args ...any) error {
		return &NotLowered{Name: "the layered forward of " + arch + " " + fmt.Sprintf(format, args...), Issue: issueLower}
	}
	major, _ := chip.CapabilityMajor()
	switch {
	case rel.Name != "":
		return refuse("on release %s (only the pin's is read)", rel.Name)
	case major != 9:
		return refuse("on compute capability %d", major)
	case a.PpSize > 1 || a.AttnCpSize > 1 || par.AttnDPEnabled || par.AttnTPSize != tp || tp > 1 && a.EpSize != tp:
		return refuse("beyond tensor parallelism with the experts split over the same ranks (tp %d, pp %d, cp %d, ep %d, attention dp %t)", tp, a.PpSize, a.AttnCpSize, a.EpSize, par.AttnDPEnabled)
	case a.SpeculativeAlgorithm != nil:
		return refuse("under speculative decoding %s", *a.SpeculativeAlgorithm)
	case a.AttentionBackend == nil || *a.AttentionBackend != "fa3" || kvFP8[a.KvCacheDtype]:
		return refuse("on an attention backend other than fa3 over a bf16 cache")
	case a.MoeRunnerBackend != "auto" && a.MoeRunnerBackend != "triton" || a2aBackend(a) != "none":
		return refuse("with moe_runner_backend %s, a2a %s", a.MoeRunnerBackend, a2aBackend(a))
	case a.Fp8GemmRunnerBackend != "auto":
		return refuse("with fp8_gemm_runner_backend %s", a.Fp8GemmRunnerBackend)
	case fusesAllReduce(a):
		return refuse("with FlashInfer's fused all-reduce")
	case p.Graphs.Decode != plan.LaunchGraph || p.Graphs.Other != plan.LaunchPiecewise || p.Batch.Tokens > p.Graphs.Ceiling:
		return refuse("with decode graphs %s, prefill graphs %s and %d-token steps over captures of %d (multi-head prefills)", p.Graphs.Decode, p.Graphs.Other, p.Batch.Tokens, p.Graphs.Ceiling)
	}
	const sm = "sm_90a"
	f := longcatForward{deepseekForward: deepseekForward{into: &p.Forward, expertsRow: rowTritonMoE, attentionRow: rowFA3, p: p, tp: tp, attnTP: tp, ep: max(a.EpSize, 1),
		fp8Row: rowDeepGEMM, stored: g.Global.WeightDType, H: g.Global.HiddenSize, arRow: rowJITAR, cache: plan.DtypeBF16, rel: rel, headTP: tp, aligned: shapeflag.AlwaysAlignedUntuned}}
	if n := len(p.Graphs.Buckets); n > 0 {
		f.decodeMax = p.Graphs.Buckets[n-1]
	}
	f.row = func(r forwardRow) plan.KernelImpl {
		k, err := blissglang.LayeredImplementation(string(r.prim), r.lib, r.variant, sm)
		if err != nil && f.err == nil {
			f.err = err
		}
		return k
	}
	kinds := map[string]*model.LayerKind{}
	for i := range g.LayerKinds {
		kinds[g.LayerKinds[i].ID] = &g.LayerKinds[i]
	}
	if err := f.embedding(g.Embedding); err != nil {
		return err
	}
	stack := g.Stack.Expand()
	for i, id := range stack {
		if kinds[id] == nil {
			return fmt.Errorf("layer 6 (engine lowering): layer %d's kind %q is not in the graph", i, id)
		}
		if err := f.decoder(i, kinds[id]); err != nil {
			return err
		}
	}
	last := len(stack) - 1
	f.head(last, g.Global.VocabSize)
	f.entry(last, plan.RoleGreedySampler, rowJIT, plan.PrimitiveShape{N: g.Global.VocabSize}, false).Eager = true
	f.stream(last, rowJIT, 1, int32Bytes+int64Bytes, int32Bytes, 1).Eager = true // the sampled tokens enter the n-gram table (ngram_embedding_manager.py update_after_decode)
	f.entry(last, plan.RolePrepareInputs, rowTritonEW, plan.PrimitiveShape{}, false).Eager = true
	p.Forward = append(p.Forward, plan.LoweredLayer{Layer: last, Role: plan.RoleHost, Eager: true,
		KernelImpl: plan.KernelImpl{Library: "sglang", Version: blissglang.Upstream.Version, Variant: "engine-host", Arch: sm,
			CodeHash: blissglang.Upstream.Commit, Toolkit: "cpython"}})
	seen := map[plan.KernelImpl]bool{}
	for _, r := range append([]forwardRow{rowDeepGEMM}, auxRows...) {
		if k := f.row(r); f.err == nil && !seen[k] {
			seen[k] = true
			p.ForwardRows = append(p.ForwardRows, k)
		}
	}
	p.HostActions = hostActions(a, blocks*len(stack)) // a captured prefill breaks at every attention
	p.Launches = nil
	return f.err
}

// longcatForward is DeepSeek's latent attention and block-FP8 linears in LongCat's layer: two attentions and two dense MLPs in a
// row, and one routed MoE beside the middle three.
type longcatForward struct{ deepseekForward }

// stream is one streaming launch over n elements a token.
func (f *longcatForward) stream(i int, r forwardRow, n, rd, wr, ops int) *plan.LoweredLayer {
	return f.entry(i, plan.RoleTokenStream, r, plan.PrimitiveShape{N: n, K: rd, M: wr, Heads: ops}, false)
}

// embedding is NgramEmbedding.forward (NGE:203-262): the running lengths and each token's n-gram ids, the word embedding, the ids
// turned to one row a table and gathered, both with their all-reduce, each table's projection to the hidden width, and the mean.
func (f *longcatForward) embedding(nodes []model.Node) error {
	var tables, proj *model.Node
	for i := range nodes {
		switch nodes[i].Role {
		case "ngram_embedders":
			tables = &nodes[i]
		case "ngram_post_projs":
			proj = &nodes[i]
		}
	}
	if tables == nil || proj == nil || tables.RowsPerToken <= 0 || proj.WeightDType != model.DTypeBF16 ||
		proj.N != tables.RowsPerToken*f.H || tables.RowBytes != proj.K*bf16Bytes || tables.RowsPerToken*proj.K != f.H {
		return fmt.Errorf("layer 6 (engine lowering): the graph lacks LongCat's n-gram tables or their projections")
	}
	k := tables.RowsPerToken
	f.stream(0, rowAt, 1, int32Bytes, int32Bytes, 1)
	f.stream(0, rowJIT, k, int32Bytes, k*int32Bytes, ngramIDOps)
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: f.H}, true)
	f.stream(0, rowAt, f.H, f.H*bf16Bytes, f.H*bf16Bytes, 0) // into the stack of embeddings
	f.stream(0, rowAt, k, k*int32Bytes, k*int32Bytes, 0)
	f.entry(0, plan.RoleEmbedding, rowTritonGat, plan.PrimitiveShape{N: k * proj.K}, true)
	f.entry(0, plan.RoleBatchedLinear, rowCublas, plan.PrimitiveShape{N: f.H, K: proj.K, Heads: k, Format: bf16Format}, false)
	f.stream(0, rowAt, f.H, (k+1)*f.H*bf16Bytes, f.H*bf16Bytes, k+1)
	return nil
}

// ngramIDOps is the operations of one n-gram id: up to five terms, each a load, a 64-bit product and remainder, and the last
// remainder (kernels/jit/csrc/speculative/ngram_embedding.cuh ComputeNGramIdsKernel), a 64-bit remainder at some 40.
const ngramIDOps = 5*(2+4+40) + 40

// block is sub-block j of a LongCat layer, its nodes under the names DeepSeek's layer reads.
func (f *longcatForward) block(kind *model.LayerKind, j int) *model.LayerKind {
	out := &model.LayerKind{ID: fmt.Sprintf("%s block %d", kind.ID, j)}
	suffix, attention := fmt.Sprintf("_%d", j), 0
	for _, n := range kind.Nodes {
		if n.Op == model.OpAttention {
			if attention++; attention != j+1 {
				continue
			}
		} else if !strings.HasSuffix(n.Role, suffix) {
			continue
		}
		n.Role = strings.TrimSuffix(n.Role, suffix)
		out.Nodes = append(out.Nodes, n)
	}
	return out
}

// decoder is LongcatFlashDecoderLayer.forward (LCF:478-575): attention 0, then the MoE on a copy of the normed sum, MLP 0 on the
// same normed sum, attention 1, MLP 1, and the MoE's output added to the last, one after another on one stream. Each output is
// summed over the ranks before the next norm, the MoE's with none after it.
func (f *longcatForward) decoder(i int, kind *model.LayerKind) error {
	var err error
	for j := range blocks {
		f.boundary = func(i int, second bool) {
			f.entry(i, plan.RoleAllReduceNorm, f.arRow, plan.PrimitiveShape{N: f.H}, i > 0 || j > 0 || second)
			if second && j == 0 {
				err = f.moe(i, kind)
			}
		}
		if e := f.layer(i, f.block(kind, j)); e != nil {
			return e
		} else if err != nil {
			return err
		}
	}
	f.stream(i, rowAt, f.H, 2*f.H*bf16Bytes, f.H*bf16Bytes, 1) // merge_branch
	return nil
}

// moe is LongcatFlashMoE.forward (LCF:317-355) with its copy and its all-reduce. The router scores the experts and
// zero_expert_num more that compute nothing: a pick of one keeps its weight for the identity's sum, and its row is sent to expert 0
// with a zero weight (EPK zero_experts_compute_triton), so the rank that holds it runs them all.
func (f *longcatForward) moe(i int, kind *model.LayerKind) error {
	router, ex := nodeOf(kind, model.Op("GEMM"), "router"), nodeOf(kind, model.Op("GroupedGEMM"), "experts")
	if router == nil || ex == nil || router.WeightDType != model.DTypeFP32 || ex.TopK <= 0 || ex.Experts%f.ep != 0 || router.N <= ex.Experts || ex.WeightDType != "" && ex.WeightDType != model.DTypeFP8 {
		return fmt.Errorf("layer 6 (engine lowering): layer kind %q lacks its fp32 router over routed and zero experts, or does not shard over %d ranks", kind.ID, f.ep)
	}
	least, ok := longcatRouterTokens[[2]int{f.H, router.N}]
	if !ok || f.H%zeroExpertBlock != 0 {
		return &NotLowered{Name: fmt.Sprintf("LongCat's router of %d by %d", f.H, router.N), Issue: issueLower}
	}
	H, k := f.H, ex.TopK
	f.stream(i, rowAt, H, H*bf16Bytes, H*bf16Bytes, 0)
	f.entry(i, plan.RoleGateFP32, rowCublas, plan.PrimitiveShape{N: router.N, K: H, Heads: shapeflag.AboveLinearTF32, Format: fp32Format}, false).When.MaxTokens = least - 1
	f.entry(i, plan.RoleGateFP32, rowHPCOps, plan.PrimitiveShape{N: router.N, K: H, M: hpcMostTokens, Format: fp32Format}, false).When.MinTokens = least
	f.entry(i, plan.RoleTopK, rowAt, plan.PrimitiveShape{N: router.N, K: k}, false)
	// The masks and fills of the picks, the identity's output and its sum over a token's picks.
	f.stream(i, rowAt, k, k*int64Bytes, k*maskBytes, 1)
	f.stream(i, rowAt, k, k*fp32Bytes, k*fp32Bytes, 0)
	f.stream(i, rowAt, k, k*(maskBytes+fp32Bytes), k*fp32Bytes, 1)
	f.stream(i, rowAt, k, k*int64Bytes, k*maskBytes, 1)
	f.stream(i, rowAt, k, k*(maskBytes+int64Bytes), k*int64Bytes, 1)
	f.stream(i, rowAt, k, k*(maskBytes+fp32Bytes), k*fp32Bytes, 1)
	f.stream(i, rowAt, H, 0, H*bf16Bytes, 0)
	f.stream(i, rowTritonEW, H, H*bf16Bytes+k*fp32Bytes, H*bf16Bytes, 2*k)
	if f.ep > 1 { // each rank's own ids (token_dispatcher/standard.py _map_topk_ids_to_local_experts)
		f.stream(i, rowAt, k, k*int64Bytes, k*maskBytes, 1)
		f.stream(i, rowAt, k, k*int64Bytes, k*int64Bytes, 1)
		f.stream(i, rowAt, k, k*(int64Bytes+int32Bytes), k*int32Bytes, 1)
		f.stream(i, rowAt, k, k*(maskBytes+int32Bytes), k*int32Bytes, 1)
	}
	f.entry(i, plan.RoleExperts, f.expertsRow, plan.PrimitiveShape{M: k, N: ex.N, K: H, HeadDim: f.aligned, KVHeads: f.ep, Window: router.N - ex.Experts,
		Experts: ex.Experts, Spread: ex.SpreadMilli(), SpreadGrowth: ex.GrowthMilli(), Format: fp8Block128}, false)
	f.stream(i, rowAt, H, H*bf16Bytes, H*bf16Bytes, 1)
	f.stream(i, rowAt, H, 2*H*bf16Bytes, H*bf16Bytes, 1)
	if f.tp > 1 {
		f.entry(i, plan.RoleAllReduce, rowJITAR, plan.PrimitiveShape{N: H}, true)
	}
	return nil
}

// hpcMostTokens is the tokens the split's flags are kept for (hpc/gemm.py get_gemm_bf16xfp32_workspace), above every step's.
const hpcMostTokens = 131072
