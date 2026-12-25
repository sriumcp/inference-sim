// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The launches of attention_backend triton for head widths of 256 or less (python/sglang/kernels/ops/attention @c4af57ff):
// extend_attention.py:_get_block_sizes_for_extend_attention on compute capability 10, and decode_attention.py:
// _decode_grouped_att_m_fwd at --triton-attention-num-kv-splits' default, which Layer 6 requires.
var (
	tritonExtend = facts.Instance{Kernel: motifs.KernelTritonExtend, Tile: [3]uint16{64, 64}, Warps: 4, Stages: 1}
	tritonDecode = facts.Instance{Kernel: motifs.KernelTritonDecode, Tile: [3]uint16{16, 32}, Warps: 4, Stages: 2, Split: TritonKVSplits}
)

// TritonKVSplits is the most splits a request's keys take: --triton-attention-num-kv-splits' default.
const TritonKVSplits = 8

// tritonAttention is the split-KV kernels for a decode's one query a request (forward_decode), the extend for more
// (forward_extend).
func tritonAttention(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	switch {
	case q.Desc.Kind != dispatch.ProblemAttention || s.Flags&motifs.FlagMaskedVerify != 0:
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang triton attention): problem kind %d, flags %#x", q.Desc.Kind, s.Flags)
	case s.M == 1:
		return dispatch.NewKernelChoice(tritonDecode), nil
	}
	return dispatch.NewKernelChoice(tritonExtend), nil
}
