// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// RowMarlinLinear is the dense marlin_gemm.
var RowMarlinLinear = rules.RowKey{Library: "vllm-csrc", Variant: "_C.gptq_marlin_gemm"}

// marlinLinear is one launch of marlin_gemm (vLLM 93d8f834 csrc/libtorch_stable/quantization/marlin/marlin.cu:280-520): the
// first thread configuration whose tiles divide the weight and whose cache fits, or the smallest one where the launch has
// fewer tiles than a quarter of the SMs; one CTA to an SM, which takes all its shared memory.
func marlinLinear(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	refuse := func(err error) (dispatch.KernelChoice, error) {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %w", q.Row, err)
	}
	if q.Desc.Kind != dispatch.ProblemGEMM {
		return refuse(fmt.Errorf("runs no problem of kind %d", q.Desc.Kind))
	}
	bits, group, err := marlinBits(s)
	if err != nil {
		return refuse(err)
	}
	smem, err := optin(q)
	if err != nil {
		return dispatch.KernelChoice{}, err
	}
	tmb := min((s.M+blockRows-1)/blockRows, maxBlocks)
	fits := func(c ThreadConfig) bool {
		return s.K%c.K == 0 && s.N%c.N == 0 && cacheSize(c, tmb, bits, group)-tmb*blockRows*blockRows <= smem-smemReserve
	}
	cfgs := smallBatch
	if tmb > 1 {
		cfgs = largeBatch
	}
	for _, c := range cfgs {
		if !fits(c) {
			continue
		}
		few := ThreadConfig{K: 128, N: 64, Threads: 128}
		if s.N/c.N*((s.M+tmb*blockRows-1)/(tmb*blockRows))*4 <= int64(q.Ctx.SMs) && fits(few) {
			c = few
		}
		rows := tmb * blockRows
		if s.M <= blockRows/2 {
			rows = blockRows / 2
		}
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelMarlinLinear, Tile: [3]uint16{uint16(rows), uint16(c.N), uint16(c.K)},
			Stages: marlinStages, Warps: uint8(c.Threads / 32), Split: 1}), nil
	}
	return refuse(fmt.Errorf("no thread configuration fits n %d, k %d", s.N, s.K))
}

// maxBlocks is the most m-blocks of a launch's tiles (max_thread_m_blocks).
const maxBlocks = 4
