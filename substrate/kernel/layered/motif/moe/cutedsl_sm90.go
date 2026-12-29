// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). FlashInfer's CuTe DSL fused MoE over unquantized bf16 weights on
// Hopper, cute_dsl_fused_moe_bf16, at FlashInfer 0.7.6.post1. CD is flashinfer/fused_moe/cute_dsl, RC
// csrc/fused_moe/trtllm_backend/trtllm_fused_moe_routing_common.cu.
//
// One call runs (CD/sm90_fused_moe.py:102-273):
//
//   - moe_sort: the selected experts' ids to index maps, no row moved (csrc/moe_utils_binding.cu:357, RC
//     runPostTopKPipeline): one block up to 256 tokens and one cluster of blocks up to 4,096, above it a reset of the
//     counts and a cooperative launch over the SMs;
//   - the first product: a persistent grouped GEMM that gathers the token rows of its experts by those maps, with the
//     activation in its epilogue (CD/hopper/contiguous_gather_grouped_gemm_act_fusion.py);
//   - the second product, a persistent grouped GEMM (CD/hopper/contiguous_grouped_gemm_finalize_fusion.py). With
//     use_fused_finalize False, which vLLM passes, it writes one unscaled row per token and chosen expert;
//   - moe_unpermute, one block a token, the scaled sum (KernelFIFinalize's work).
//
// Both products pad each expert's rows to the tile (64 or 128), which lies along the kernel's M. Counts only, no θ, no time.

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

const (
	// KernelCDSort is moe_sort. Shape: M tokens, Batch top_k, Groups the experts, EPFlags; FlagGraph.
	KernelCDSort facts.KernelID = 31
	// KernelCDGroupedBF16 is one contiguous grouped GEMM: the first product with FlagNonGated, or with FlagClampedGLU where the
	// activation takes the two halves of its N features (up and gate interleaved by 32), the second with FlagDown.
	// Shape as KernelFIGroupedBF16's. Instance: Tile (token tile, feature tile, 64).
	KernelCDGroupedBF16 facts.KernelID = 32
)

const (
	cdClusterTokens = 4096 // RC:44 MaxNumTokensSingleClusterWithCoop
	cdBlockTokens   = 256  // RC:48 MaxNumTokensBlockPermutation
	cdSortThreads   = 1024 // routingCustom's tier for 512 experts with top-k above 8 (RC:92-100)
	cdSortOps       = 4    // per routed id: load, the count's atomic, the position, the store
	cdSortMaps      = 3    // per routed id: the id read, the two maps written
	cdConsumerRows  = 64   // rows of one wgmma of the products
	sigmoidSFU      = 2    // an exponential and a reciprocal per activated element
)

// CDSort is KernelCDSort.
func CDSort(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil {
		return dst, err
	}
	g, ids := motifs.Graph(&s), f64(c.t*c.k)
	hbm := times(ids, cdSortMaps*idx) + f64(c.l*expertRowMeta)
	blocks, trips := int64(1), int64(fiSortDep)
	switch {
	case c.t > cdClusterTokens:
		blocks, trips = max(int64(env.SMs)-trtClusterBlocks, 1), trtSortTrips
		dst = append(dst, smallF(1, cdSortThreads, f64(c.e), f64(2*c.e*idx), f64(2*c.e*idx), 1, g))
	case c.t > cdBlockTokens:
		blocks = trtClusterBlocks
	}
	return append(dst, smallF(f64(blocks), cdSortThreads, times(ids, cdSortOps), hbm, hbm, trips, g)), nil
}

// CDGroupedBF16 is KernelCDGroupedBF16: one CTA per SM looping over the padded token tiles of the rank's experts and their
// feature tiles. The first product reads the routed rows out of the t token rows; the second writes a row per routed pair.
func CDGroupedBF16(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	c, err := fiRouting(&s)
	if err != nil {
		return dst, err
	}
	bm, bn := int64(inst.Tile[0]), int64(inst.Tile[1])
	gated := s.Flags&FlagClampedGLU != 0
	gather := gated || s.Flags&FlagNonGated != 0
	if bm <= 0 || bn <= 0 || s.N <= 0 || s.K <= 0 || s.In.Bits() != 16 || gather == (s.Flags&FlagDown != 0) {
		return dst, fmt.Errorf("flashinfer cute dsl moe gemm: instance %+v, shape %+v", inst, s)
	}
	tiles, nTiles := c.r.Tiles(bm), f64(motifs.Cdiv(s.N, bn))
	work := max(tiles*nTiles, 1)
	n, k := f64(s.N), f64(s.K)
	rows := c.pairs // the distinct input rows
	if gather {
		rows = min(rows, f64(c.t))
	}
	out, ops := s.N, int64(reluSqOps)
	if gated {
		out, ops = s.N/2, clampedGLUOps
	}
	hbm := times(c.nAct*n*k, bf16) + times(rows, s.K*bf16) + times(c.pairs, out*bf16)
	l2 := nTiles*times(c.pairs, s.K*bf16) + times(tiles*nTiles*f64(bn)*k, bf16) + times(c.pairs, out*bf16)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ = min(work, f64(int64(max(env.SMs, 1)))), work, 1
	w.TCBF16 = tiles * f64(bm) * nTiles * f64(bn*fiOpsPerMAC) * k / work
	if gather {
		w.CC = times(c.pairs*f64(out), ops) / work
	}
	if gated {
		w.SFU = times(c.pairs*f64(out), sigmoidSFU) / work
	}
	w.HBM, w.L2 = hbm, max(l2, hbm)
	w.Dep = 2
	w.UChain, w.UMchain, w.UGdep = fiTileSteps, f64(motifs.Cdiv(s.K, fiTileKBF16)), 1
	w.Smem = f64(fiTileKBF16 * (bm + bn) * bf16 * motifs.Cdiv(bm, cdConsumerRows))
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

func init() {
	motifs.Register(KernelCDSort, CDSort)
	motifs.Register(KernelCDGroupedBF16, CDGroupedBF16)
}
