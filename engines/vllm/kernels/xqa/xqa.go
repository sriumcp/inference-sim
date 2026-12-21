// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// The FlashInfer backend's decode on SM90 at vLLM 3b3ffc97: XQA (FlashInferDecodeKernel.XQA,
// vllm/v1/attention/backends/flashinfer.py:1197-1248,1568-1574), called as
// flashinfer_xqa_batch_decode_with_kv_cache over the decode rows with the block table of the decodes and
// max_seq_len (:3178-3240). FlashInfer 0.7.6.post1 launches mha_sm90 for an fp8 cache
// (flashinfer/xqa.py:361-392@f0f9df2b; max_seq_len = the block table's columns x page size, :361-363), with
// nbSubSeqPerSeq = min(max(1, round(SMs·3 / (batch·Hkv) · 0.25)), ceil(max_seq_len / 64)) sub-sequences
// (csrc/xqa/mha_sm90.cu:2960-2972; the quotient is integer, then scaled and rounded).

// Package xqa is vLLM's FlashInfer SM90 decode kernel choice as a Layer 4 rule.
package xqa

import (
	"fmt"

	"github.com/inference-sim/inference-sim/engines/vllm/kernels/fa4"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The kernel_impls row XQA runs as (engines/vllm/kernel_impls_layered.json).
const (
	Library = "flashinfer"
	Variant = "xqa_batch_decode_with_kv_cache"
)

// OptionTilesShift is where dispatch.Ctx.Options carries ceil(max_seq_len / 64), the block table's KV
// tiles (bits 32-55; the engine's options set them, core/kernelmodel); TilesMask masks them.
const (
	OptionTilesShift        = 32
	OptionTilesMask  uint64 = 1<<24 - 1
)

// Tile is mha_sm90's KV tile in tokens (gemm0CtaTileNbTokens, mha_sm90.cu:91-93).
const Tile = 64

// Set is the rule set of the XQA row.
func Set() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{{Library: Library, Variant: Variant}: Rule}}
}

// SubSeqs is the launcher's nbSubSeqPerSeq for batch requests at hkv KV heads on sms SMs, capped at the
// block table's tiles.
func SubSeqs(sms, batch, hkv, tiles int64) int64 {
	x := sms * 3 / (batch * hkv)
	return min(max(1, (x+2)/4), tiles) // round(x·0.25), half away from zero, for x >= 0
}

// Rule chooses the decode group's sub-sequences (motifs.XQA). The prefill rows of the same call run
// FlashInfer's native paged prefill with an fp8 query (get_q_data_type, flashinfer.py:1404-1430), whose
// SM90 kernel is not ported: they are priced as FA4's native-fp8 SM90 tile loop (fa4.Rule), a stand-in
// stated here and in the lowering.
func Rule(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemAttention {
		return dispatch.KernelChoice{}, fmt.Errorf("xqa: problem kind %d", q.Desc.Kind)
	}
	if s.M > 1 {
		return fa4.Rule(q, env)
	}
	_, hkv := motifs.Heads(s)
	tiles := int64(q.Ctx.Options >> OptionTilesShift & OptionTilesMask)
	if s.Batch <= 0 || hkv <= 0 || q.Ctx.SMs <= 0 || tiles <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("xqa: %d requests, %d KV heads, %d SMs, %d block-table tiles", s.Batch, hkv, q.Ctx.SMs, tiles)
	}
	sub := SubSeqs(int64(q.Ctx.SMs), s.Batch, hkv, tiles)
	return dispatch.NewKernelChoice(facts.Instance{Kernel: motifs.KernelXQA, Tile: [3]uint16{Tile}, Split: uint16(min(sub, 1<<16-1))}), nil
}
