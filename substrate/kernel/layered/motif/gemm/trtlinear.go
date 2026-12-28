// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package gemm

import (
	"fmt"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// KernelTRTLinear is a block-FP8 GEMM on FlashInfer's TRT-LLM generated kernels at compute capability 10
// (gemm_fp8_nt_groupwise, backend "trtllm"; csrc/trtllm_gemm_runner.cu at flashinfer v0.7.6.post1). Its instance states the
// work tile: Tile[0] output rows by Tile[1] tokens, one CTA and no multicast.
const KernelTRTLinear facts.KernelID = 118

// TRTLinear (KernelTRTLinear). Shape: M tokens, N, K, In fp8, Out bf16; FlagGraph. After each depth step of 128 the CUDA
// cores apply the block scales to the partial products, in the loop that the block-scaled fp8 experts run
// (trtform.ScaledStep; Gemm_Bfloat16_E4m3E4m3_Fp32_t128x<tokens>x128u2_..._dsFp8 in FlashInfer's wheel).
func TRTLinear(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k := max(s.M, 1), s.N, s.K
	tn, tm := int64(inst.Tile[0]), int64(inst.Tile[1])
	if s.In != plan.DtypeFP8 || s.Out != plan.DtypeBF16 || n <= 0 || k <= 0 || tn <= 0 || tm <= 0 || env == nil || env.SMs <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): TRT-LLM fp8 linear tile %v, shape %+v", inst.Tile, s)
	}
	i := slices.Index(trtform.ExpertRows[:], tm)
	if i < 0 {
		return dst, fmt.Errorf("layer 3 (cost): TRT-LLM fp8 linear of %d tokens a tile: no count", tm)
	}
	t := tiled{tiles: motifs.Cdiv(n, tn) * motifs.Cdiv(m, tm), rows: tn, cols: tm, flops: trtform.FP8Flops, num: block8Num, den: block8Den,
		in: [2]int64{n, m}, pad: tiledRows, static: tm != 8 && n < trtPersistentN, step: trtform.ScaledStep[i], tail: trtform.ScaledTail[i]}
	return append(dst, t.work(m, n, k, env, &s)), nil
}

// trtPersistentN is the output size from which the tile of 32 tokens, and at any size the tile of 8, is a persistent kernel
// (schPd2x2x1x3; the others are schedS, a block a tile: csrc/trtllm_gemm_runner.cu select_kernel_fp8).
const trtPersistentN = 20000

// A block-FP8 number: 8 bits and its share of a 32-bit scale per 128.
const block8Num, block8Den = 33, 32

func init() { motifs.Register(KernelTRTLinear, TRTLinear) }
