// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 2).

package moe

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// marlinRegsEstimated is the register count of every Marlin thread configuration on sm_90a as round 3
// states it (breadth/lower_moe.py:1305-1307, 88021c79a: the pin ships Marlin MoE as sm_80 SASS and
// compute_80 PTX only, so the H200 build is a driver JIT with no extractable facts; guessed). The
// registry's sm_80 proxy (substrate/registry/kernelfacts/vllm-csrc-3b3ffc97-marlin-moe-sm80.json.gz)
// is the next source to read here.
const marlinRegsEstimated = 201

// blockRows is the rows of one of Marlin's m-blocks and the unit of its tiles (MarlinConfig).
const blockRows = 16

// Facts is a Layer 2 source for the Marlin row: the estimated register count for every Marlin
// configuration; every other key goes to next.
type Facts struct{ Next facts.Source }

// Facts answers k.
func (f Facts) Facts(k facts.Key) (facts.KernelFacts, error) {
	if k.Kernel == moe.KernelMarlin && (k.Row.Library == "vllm-csrc" && k.Row.Variant == "_moe_C.moe_wna16_marlin_gemm[ptx-jit]" ||
		HummingAsMarlin && k.Row.Library == RowHumming.Library && k.Row.Variant == RowHumming.Variant) {
		if k.Config&configMXFP8 != 0 {
			tile := func(shift uint) int64 { return int64(k.Config>>shift&0xff) * blockRows }
			c := ThreadConfig{K: tile(0), N: tile(8), Threads: 128}
			rows := tile(16)
			if k.Config>>24&1 != 0 {
				rows = blockRows / 2
			}
			for _, x := range append(smallBatch, largeBatch...) {
				if x.K == c.K && x.N == c.N {
					c.Threads = x.Threads
				}
			}
			_, _, r, err := facts.MarlinMXFP8(c.Threads, c.N, c.K, rows, false)
			return facts.KernelFacts{Regs: uint32(r)}, err
		}
		// Under HummingAsMarlin the Humming row runs Marlin's configuration, with Marlin's estimate.
		return facts.KernelFacts{Regs: marlinRegsEstimated}, nil
	}
	if k.Kernel == moe.KernelHumming && k.Row.Library == RowHumming.Library && k.Row.Variant == RowHumming.Variant {
		// Humming 0.1.20 ships no compiled GEMM (NVRTC JIT at first use), so there are no facts to
		// read. Its residency is the launch bound __launch_bounds__(kNumThreads, kNumCtasPerSm)
		// (include/humming/kernel/humming.cuh:32), which the instance's CTAs per SM carry.
		return facts.KernelFacts{}, nil
	}
	if k.Kernel == moe.KernelFusedMoE && k.Row.Library == RowTriton.Library && k.Row.Variant == RowTriton.Variant {
		return tritonFacts(k), nil
	}
	return f.Next.Facts(k)
}
