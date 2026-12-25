// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// SGLang c4af57ff's Mamba2 kernels on the Triton recurrent row (kernels/coverage.json: the mamba
// Triton tree), and FlashAttention 3's GQA attention on the sgl-flash-attn3 row.
//
// The Mamba2 kernels' launch parameters (python/sglang/kernels/ops/mamba/triton_ops/):
//   - selective_state_update: BLOCK_SIZE_M 8, one warp, for a state size of at most 128
//     (mamba_ssm.py:463-478; fixed, not tuned);
//   - the chunked scan's kernels are autotuned (ssd_chunk_state.py, ssd_state_passing.py, ssd_bmm.py,
//     ssd_chunk_scan.py, each over its listed triton.Config set after prune_oversized_tiles), keyed on
//     the head dims only, so the config a process keeps is the fastest at the first shape it runs: the
//     server's warm-up request, one short sequence in one chunk. Which config that is cannot be read
//     from the source; the rule takes the one that spreads the warm-up's single chunk over the most
//     programs (the smallest tile of each set, its first listed on a tie), an assumption listed in
//     kernels/BASIS.md: chunk state (32, 32, 32) 4 warps, bmm (64, 32, 32) 2 warps, chunk scan
//     (32, 32, 32) 4 warps, state passing BLOCK_SIZE 64, cumsum BLOCK_SIZE_H 2 (Triton's default of 4
//     warps where a config names none).
//
// FA3 on GQA (FlashAttentionBackend, layers/attention/flashattention_backend.py): SGLang passes
// num_splits 0, so the heuristic alone bounds the splits, graphed or not (:374-378); the KV cache is
// paged by page_size tokens, 1 by default (server_args overrides.py:1654-1677), which the lowering
// requires; and no scheduler metadata is passed (no ahead-of-time scheduling). sgl-flash-attn3 v1 names
// no commit, so that it shares vllm-flash-attn 8bfb5666's Hopper decision (fa3hopper) is assumed, as
// for the latent path (mla.go).
package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/fa3hopper"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gdn"
	mm2 "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/mamba2"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// RowRecurrent is the Triton recurrent row SGLang's Mamba2 kernels run on.
var RowRecurrent = rules.RowKey{Library: "sglang", Variant: "triton.recurrent[jit]"}

// fa3Page is the KV page FA3 reads SGLang's cache by: page_size 1.
const fa3Page = 1

// fa3GQA is FA3's choice for an attention problem not marked latent.
func fa3GQA(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	return fa3hopper.Choose(q, fa3hopper.Config{PagedBlock: fa3Page})
}

// flashInferAttention is FlashInfer's paged attention on compute capability 9: fa3GQA's choice for the bf16 query, with an
// fp8 cache converted as it loads. A verify under a full custom mask, which FlashAttention 3 does not take, runs the
// FlashAttention 2 kernel's masked form.
func flashInferAttention(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Shape.Flags&motifs.FlagMaskedVerify != 0 {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelMaskedVerify}), nil
	}
	bf := *q
	bf.Desc.Shape.In = plan.DtypeBF16
	c, err := fa3GQA(&bf, env)
	if err != nil || q.Desc.Shape.In.Bits() != 8 {
		return c, err
	}
	i := c.Instance()
	i.Algo |= motifs.FA3Dequant
	return dispatch.NewKernelChoice(i), nil
}

// mamba2Instances are the launch parameters by kernel (the package comment).
var mamba2Instances = map[facts.KernelID]facts.Instance{
	mm2.KernelSSU:         {Kernel: mm2.KernelSSU, Tile: [3]uint16{8}, Warps: 1},
	mm2.KernelChunkState:  {Kernel: mm2.KernelChunkState, Tile: [3]uint16{32, 32, 32}, Stages: 3, Warps: 4},
	mm2.KernelStateVarlen: {Kernel: mm2.KernelStateVarlen, Tile: [3]uint16{32, 32, 32}, Stages: 3, Warps: 4},
	mm2.KernelBmm:         {Kernel: mm2.KernelBmm, Tile: [3]uint16{64, 32, 32}, Stages: 5, Warps: 2},
	mm2.KernelChunkScan:   {Kernel: mm2.KernelChunkScan, Tile: [3]uint16{32, 32, 32}, Stages: 3, Warps: 4},
	mm2.KernelStatePass:   {Kernel: mm2.KernelStatePass, Tile: [3]uint16{64}, Warps: 4},
	mm2.KernelCumsum:      {Kernel: mm2.KernelCumsum, Tile: [3]uint16{2}, Warps: 4},
	mm2.KernelConvFwd:     {Kernel: mm2.KernelConvFwd},
	mm2.KernelConvUpdate:  {Kernel: mm2.KernelConvUpdate},
	mm2.KernelGatedNorm:   {Kernel: mm2.KernelGatedNorm},
	// the verify commit's scatters (mamba_state_scatter_triton.py:391-411,727-786: BLOCK_SIZE 1024,
	// Triton's default of 4 warps)
	mm2.KernelStateScatter: {Kernel: mm2.KernelStateScatter, Warps: 4},
	mm2.KernelConvScatter:  {Kernel: mm2.KernelConvScatter, Warps: 4},
}

// mamba2 answers a problem tagged with one of the Mamba2 or gated-delta-net kernels.
func mamba2(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	k, ok := mm2.KernelOf(q.Desc.Shape.Flags)
	if gk, gated := gdn.KernelOf(q.Desc.Shape.Flags); !ok && gated {
		return dispatch.NewKernelChoice(facts.Instance{Kernel: gk}), nil
	}
	if !ok {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang %s): problem names no Mamba2 kernel (flags %#x)", q.Row, q.Desc.Shape.Flags)
	}
	return dispatch.NewKernelChoice(mamba2Instances[k]), nil
}
