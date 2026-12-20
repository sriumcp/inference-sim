// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).
// Ports round 3's lowering/vllm_fp8_linear.py section (c), _fi_best_config and _fi_smem (88021c79a),
// re-cited at the FlashInfer release vLLM@3b3ffc97 pins (requirements/cuda.txt:13, flashinfer-python
// 0.7.6.post1, commit f0f9df2bc4f0f8115cc128a6ea15891b2cd152bd). FIJ is
// csrc/nv_internal/tensorrt_llm/deep_gemm/jit_utils.cuh, FIK
// csrc/nv_internal/tensorrt_llm/kernels/cutlass_kernels/fp8_blockscale_gemm/fp8_blockscale_gemm_kernel.cuh,
// both at f0f9df2bc.

// Package fiblockscale is Layer 4 for FlashInfer's fp8_blockscale_gemm_sm90: the TRT-LLM copy of the
// DeepGEMM sm90 kernel FlashInfer JIT-compiles, and its configuration rule (get_best_gemm_config), an
// open selector ported exactly. gemm_dispatch (FIK:1344-1384) takes the swap-AB branch below 32 rows
// (FIK:1354) with the weight as the kernel's M; engine-neutral.
package fiblockscale

import "fmt"

// Config is get_best_gemm_config's answer: the kernel's block (BK 128) in the kernel's own M and N
// (for swap-AB, BlockM tiles the weight's output features and BlockN the tokens), the stage count and
// the TMA multicast factor (the cluster, FIG fp8_gemm.cuh:261).
type Config struct {
	BlockM, BlockN, Stages, Multicast int64
}

// SwapThreshold is gemm_dispatch's m_threshold (FIK:1354): fewer rows take the swap-AB kernel.
const SwapThreshold = 32

// BlockK is the k-block of every configuration (FIK:1351).
const BlockK = 128

// smemCapacity is FIJ:196's sm90_capacity.
const smemCapacity = 232448

func cdiv(a, b int64) int64 { return (a + b - 1) / b }

// Smem is get_smem_size (FIJ:91-130), block_k 128.
func Smem(stages, k, bm, bn int64, swap bool) int64 {
	g := cdiv(k, BlockK)
	barrier := stages * 8 * 2
	if !swap {
		u := int64(2)
		if BlockK%bn == 0 {
			u = 1
		}
		return bm*bn*2 + stages*bm*BlockK + stages*bm*4 + stages*bn*BlockK + cdiv(g*4*u, 8)*8 + barrier
	}
	return bn*bm*2 + stages*bm*BlockK + stages*cdiv(bn*4, 128)*128 + stages*bn*BlockK + cdiv(g*4, 8)*8 + barrier
}

// Best is get_best_gemm_config(shape_m, shape_n, k, 1 problem, sms, not grouped, swap) (FIJ:137-231):
// block_m 64 when shape_m <= 64, else 128 (FIJ:142); block_n 16..128 step 8 (FIJ:146), keeping the
// first and replacing it on fewer waves or, at equal waves, higher last-wave utilization (the
// smaller-block_n tie-break never fires in increasing order, FIJ:167-191); stages the first of
// {8,7,6,5,4} ({6,5,4} when 128 % block_n != 0) that fits (FIJ:197-212); multicast 2 when the
// token extent is at least 1024 and the other extent divides into 2 blocks (FIJ:215-227). For
// swap-AB, shape_m is the weight's N and shape_n the tokens (FIK:1371-1373).
func Best(shapeM, shapeN, k, sms int64, swap bool) (Config, error) {
	return BestGrouped(shapeM, shapeN, k, 1, sms, swap)
}

// BestGrouped is get_best_gemm_config for num_groups problems (FIJ:137-231): the waves count every group's
// blocks (FIJ:153-162), and TMA multicast needs one group (FIJ:216-226). The grouped MoE GEMM calls it with the
// rank's local experts (FIK:1483-1485, 1497-1499).
func BestGrouped(shapeM, shapeN, k, groups, sms int64, swap bool) (Config, error) {
	if shapeM <= 0 || shapeN <= 0 || k <= 0 || sms <= 0 || groups <= 0 {
		return Config{}, fmt.Errorf("fp8_blockscale_gemm: shape %d x %d, k %d, %d groups on %d SMs", shapeM, shapeN, k, groups, sms)
	}
	bm := int64(128)
	if shapeM <= 64 {
		bm = 64
	}
	var bestN, bestWaves, bestUtil int64
	for bn := int64(16); bn <= 128; bn += 8 {
		blocks := cdiv(shapeM, bm) * cdiv(shapeN, bn) * groups
		waves := cdiv(blocks, sms)
		util := blocks % sms
		if util == 0 {
			util = sms
		}
		if bestN == 0 || waves < bestWaves || (waves == bestWaves && util > bestUtil) {
			bestN, bestWaves, bestUtil = bn, waves, util
		}
	}
	cands := []int64{8, 7, 6, 5, 4}
	if 128%bestN != 0 {
		cands = cands[2:]
	}
	c := Config{BlockM: bm, BlockN: bestN, Multicast: 1}
	for _, s := range cands {
		if Smem(s, k, bm, bestN, swap) <= smemCapacity {
			c.Stages = s
			break
		}
	}
	if c.Stages == 0 {
		return Config{}, fmt.Errorf("fp8_blockscale_gemm: no stage count fits k %d with block %d x %d", k, bm, bestN)
	}
	if groups != 1 {
		return c, nil
	}
	if !swap {
		if shapeM >= 1024 && shapeN%(bestN*2) == 0 && sms%2 == 0 {
			c.Multicast = 2
		}
	} else if shapeN >= 1024 && shapeM%(bm*2) == 0 && sms%2 == 0 {
		c.Multicast = 2
	}
	return c, nil
}
