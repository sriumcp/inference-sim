// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports breadth/lower_gemm.py gemm() for gemm_dtype fp8_block with kernel_source
// FlashInferFp8BlockScaledMMKernel, DeepGemmFp8BlockScaledMMKernel and CutlassFp8BlockScaledMMKernel (the main launch, _struct's ilp,
// promotion ops and multicast, and the act_quant launch from gemm_hw._lowered's quant_pass), with
// gemm_hw.py phi's U2, at round 3 (88021c79a), in the step context step/compose.py sets (cold weights:
// every byte from HBM, as for the cuBLAS motif in this package).

package gemm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The block-FP8 linear's kernels (range 11-19 and 50-54 of this family).
const (
	// KernelFP8SwapAB is FlashInfer's fp8_blockscale_gemm_sm90 swap-AB kernel (the TRT-LLM copy of
	// DeepGEMM's sm90 kernel, deep_gemm::fp8_gemm_kernel_swapAB). Instance: Tile {BM over the weight's
	// output features, BN over the tokens, 128}, Stages, Algo the TMA multicast factor (0 or 1: none).
	KernelFP8SwapAB facts.KernelID = 11
	// KernelFP8DeepGEMM is DeepGEMM's sm90_fp8_gemm_1d2d. Instance: Tile {BM, BN, 128}, Stages, Algo
	// the cluster: AlgoClusterM (2 x 1, B multicast) or AlgoClusterN (1 x 2, A multicast), else none.
	KernelFP8DeepGEMM facts.KernelID = 12
	// KernelFP8Quant1x128 is FlashInfer's scale_1x128_kernel, the swap-AB path's internal
	// activation quantization (one warp per 128-element group, grid SMs x 8).
	KernelFP8Quant1x128 facts.KernelID = 13
	// KernelFP8GroupQuant is vLLM's per_token_group_quant_8bit_register_kernel (group 128).
	KernelFP8GroupQuant facts.KernelID = 14
	// KernelFP8Blockwise is vLLM's CUTLASS 3.x sm90 blockwise GEMM, cutlass_3x_gemm_fp8_blockwise
	// (csrc/quantization/w8a8/cutlass/c3x/scaled_mm_blockwise_sm90_fp8_dispatch.cuh@3b3ffc97), with
	// 1 x 128 activation groups and 128 x 128 weight blocks. Instance: Tile {BM, BN, 128} as compiled,
	// Algo ScaledMMAlgo(cluster M, cluster N, swap AB).
	KernelFP8Blockwise facts.KernelID = 113
)

// FlagBlockScaled marks an fp8 GEMM problem on the _C.cutlass_scaled_mm row whose operands carry
// block scales (1 x 128 activation groups, 128 x 128 weight blocks): ops.cutlass_scaled_mm then runs
// the blockwise kernel, not the per-token one (csrc/quantization/w8a8/cutlass/scaled_mm_entry.cu and
// c3x/scaled_mm_sm90_fp8.cu: the scale shapes choose it).
const FlagBlockScaled uint32 = 1 << 8

// The cluster codes of KernelFP8DeepGEMM's Instance.Algo.
const (
	AlgoClusterM = 1
	AlgoClusterN = 2
	// AlgoPacked is added where the engine's activation quantization writes the kernel's packed exponent-only scales
	// itself, so that no launch repacks them.
	AlgoPacked = 1 << 4
	// AlgoTransposed is added where sm100_fp8_gemm_1d1d computes the transposed product (layout.swap_ab).
	AlgoTransposed = 1 << 5
	// AlgoLinked is added where the product is a dependent launch: DeepGEMM's with deep_gemm.set_pdl, FlashInfer's CuTe DSL one always: the product launches
	// behind the quantization it reads, whose own code triggers it.
	AlgoLinked = 1 << 6
)

// Integers of the block-FP8 kernels.
const (
	// FP8BK is the k-block (and activation group) of every kernel: 128 elements.
	FP8BK = 128
	// fp8Bytes is an fp8 element's bytes, scaleBytes an fp32 scale's, outBytes a bf16 element's.
	fp8Bytes   = 1
	scaleBytes = 4
	outBytes   = 2
	// promoOps is the CUDA-core work of the block-scale promotion: one FFMA (2 operations) per
	// accumulator element per k-block (lower_gemm.py _struct pops, from the DeepGEMM and FlashInfer
	// descriptors).
	promoOps = 2
	// quantThreads is both quant kernels' block (FIK:1459 <<<SMs*8, 256>>>; vLLM
	// per_token_group_quant.cu:396 REG_BLOCK_THREADS), quantGroupsPerBlock the register path's
	// groups per block (256 threads / 8 per group, :395-398), quantGridPerSM FlashInfer's grid per SM.
	quantThreads        = 256
	quantGroupsPerBlock = 32
	quantGridPerSM      = 8
	// residentThreads is sm_90's resident threads per SM (gemm_hw.py OCC_THREADS), over which round 3
	// takes the quant launch's occupancy.
	residentThreads = 2048
)

// fp8U2 is gemm_hw.py phi's compulsory bytes U for fp8_block: A, B (one byte each), D (bf16), the
// activation scales (one per row and 128-group) and the weight scales (one per 128 x 128 block).
func fp8U2(m, n, k int64) int64 {
	g := motifs.Cdiv(k, FP8BK)
	return (m*k+k*n)*fp8Bytes + m*n*outBytes + scaleBytes*(m*g+motifs.Cdiv(n, FP8BK)*g)
}

func fp8Shape(s *motif.Shape) (m, n, k int64, err error) {
	if s.In != plan.DtypeFP8 || s.Out != plan.DtypeBF16 {
		return 0, 0, 0, fmt.Errorf("layer 3 (cost): block-FP8 GEMM prices fp8 -> bf16, not %q -> %q", s.In, s.Out)
	}
	m, n, k = max(s.M, 1), s.N, s.K
	if n <= 0 || k <= 0 {
		return 0, 0, 0, fmt.Errorf("layer 3 (cost): block-FP8 GEMM N %d, K %d", n, k)
	}
	return m, n, k, nil
}

// fp8Main is the GEMM launch of lower_gemm.py for a source-lowered block-FP8 kernel: tiles (one
// unit each, no split-K), the tensor-pipe work per tile, the promotion per tile, one dependent step
// per k-block (wait<0> before each promotion), HBM all of U2 (cold weights) and L2 the tiles' A and B
// stage bytes (their multicast share) plus D, at least U2. Round 3 takes the grid as the tile count,
// not the persistent grid of SMs (lower_gemm.py: grid=units), and occupancy 1.
func fp8Main(tiles, bm, bn, nk, mcA, mcB, ilp, m, n, u2, stages int64, s *motif.Shape) motif.Work {
	w := motif.NewWork()
	w.Grid, w.Units, w.ILP = float64(tiles), float64(tiles), float64(ilp)
	w.TCFP8 = float64(2 * bm * bn * FP8BK * nk)
	w.CC = float64(promoOps * bm * bn * nk)
	w.UChain = float64(nk)
	w.HBM = float64(u2)
	stage := float64(bm)/float64(mcA) + float64(bn)/float64(mcB)
	w.L2 = max(float64(tiles)*stage*float64(FP8BK*nk*fp8Bytes)+float64(m*n*outBytes), float64(u2))
	w.Graph = motifs.Graph(s)
	motifs.Pipelined(&w, stages, (bm/mcA+bn/mcB)*FP8BK*fp8Bytes)
	return w
}

// SwapAB is KernelFP8SwapAB for Shape {M tokens, N output features, K input features, In fp8, Out
// bf16, Flags FlagGraph}: the kernel computes D^T = W X^T, so the tiles are ceil(N/BM) x ceil(M/BN)
// (vllm_fp8_linear.py flashinfer_fp8_block_configs: kernel_m N, kernel_n M); ilp BM/64, one stream per
// math warp-group (lower_gemm.py _struct); the multicast cluster shares the B tile (mcB = cluster).
func SwapAB(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, err := fp8Shape(&s)
	if err != nil {
		return dst, err
	}
	bm, bn := int64(inst.Tile[0]), int64(inst.Tile[1])
	if bm <= 0 || bn <= 0 || inst.Tile[2] != FP8BK {
		return dst, fmt.Errorf("layer 3 (cost): swap-AB tile %v", inst.Tile)
	}
	tiles := motifs.Cdiv(n, bm) * motifs.Cdiv(m, bn)
	mc := int64(max(inst.Algo, 1))
	return append(dst, fp8Main(tiles, bm, bn, motifs.Cdiv(k, FP8BK), 1, mc, max(bm/64, 1), m, n, fp8U2(m, n, k), int64(inst.Stages), &s)), nil
}

// DeepGEMM is KernelFP8DeepGEMM for the same Shape: tiles ceil(M/BM) x ceil(N/BN); ilp the math
// warp-groups (num_math_threads / 128: 1 for BM <= 64, else 2; deepgemm_fp8_block.py, DeepGEMM
// sm90.hpp:192); a cluster along N multicasts A (kIsTMAMulticastOnA), along M multicasts B.
//
// On compute capability 10 the kernel reads exponent-only scales, four to a word, so a call given fp32
// activation scales (no AlgoPacked) first repacks them (packScales); the weight's are packed once, when it is loaded.
func DeepGEMM(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, err := fp8Shape(&s)
	if err != nil {
		return dst, err
	}
	bm, bn := int64(inst.Tile[0]), int64(inst.Tile[1])
	if bm <= 0 || bn <= 0 || inst.Tile[2] != FP8BK {
		return dst, fmt.Errorf("layer 3 (cost): DeepGEMM tile %v", inst.Tile)
	}
	mcA, mcB := int64(1), int64(1)
	switch inst.Algo &^ (AlgoPacked | AlgoTransposed | AlgoLinked) {
	case AlgoClusterM:
		mcB = 2
	case AlgoClusterN:
		mcA = 2
	}
	ilp := int64(1)
	if bm > 64 {
		ilp = 2
	}
	tiles := motifs.Cdiv(m, bm) * motifs.Cdiv(n, bn)
	if env != nil && env.Chip != nil {
		if major, ok := env.Chip.CapabilityMajor(); ok && major == 10 {
			if inst.Algo&AlgoPacked == 0 {
				dst = packScales(m, motifs.Cdiv(k, FP8BK), &s, dst)
			}
			t := tiled{tiles: tiles, rows: bm, cols: bn, flops: trtform.FP8Flops, num: block8Num, den: block8Den, pad: tiledRows, in: [2]int64{m, n}}
			if inst.Algo&AlgoTransposed != 0 {
				t.pad = 0
			}
			w := t.work(m, n, k, env, &s)
			w.Linked = inst.Algo&AlgoLinked != 0
			return append(dst, w), nil
		}
	}
	return append(dst, fp8Main(tiles, bm, bn, motifs.Cdiv(k, FP8BK), mcA, mcB, ilp, m, n, fp8U2(m, n, k), int64(inst.Stages), &s)), nil
}

// The tile of DeepGEMM's grouped GEMMs on compute capability 10, whatever the shape: swapped, 128 rows by 128 columns, in
// clusters of two along N where N has an even number of tiles (heuristics/sm100.hpp get_layout_candidates@88965b0).
const groupedTile = 128

// DeepGEMMContiguous is DeepGEMM's grouped product on compute capability 10 over rows token rows laid end to end, each expert's
// padded to 128 (m_grouped_fp8_fp4_gemm_nt_contiguous, impls/sm100_fp8_fp4_gemm_1d1d.cuh@88965b0), with a scale to 32
// elements. Its scheduler walks every tile of the buffer: the test for a row that belongs to no expert is Hopper's
// (scheduler/gemm.cuh is_computation_valid, "For SM90 only"), so tiles that hold no token are multiplied with expert 0's
// weights. experts is the experts whose weights are read.
func DeepGEMMContiguous(rows int64, experts float64, s *motif.Shape, env *motif.Env) motif.Work {
	n, k := s.N, s.K
	t := tiled{tiles: motifs.Cdiv(rows, groupedTile) * motifs.Cdiv(n, groupedTile), rows: groupedTile, cols: groupedTile,
		flops: trtform.FP8Flops, num: block8Num, den: block8Den, in: [2]int64{rows, n}}
	w := t.work(rows, n, k, env, s)
	w.HBM = (float64(rows)+experts*float64(n))*float64(k*block8Num)/float64(block8Den) + float64(rows*n*outBytes)
	return w
}

// The launch of DeepGEMM's pack_fp32_into_ue8m0 (csrc/jit_kernels/impls/smxx_layout.hpp:233-262@891d57b,
// DeepGEMM): blocks of 128 rows by 16 packed words, 512 threads. Rows that are no multiple of 4 leave the
// column-major scales unaligned, and PyTorch does the work instead (:155-184: a shift, a cast, a fill
// and two copies).
const (
	packRows, packWords, packThreads = 128, 16, 512
	packAlign                        = 4
	packTorchLaunches                = 5
)

// packScales appends the repacking of m rows of g fp32 scales.
func packScales(m, g int64, s *motif.Shape, dst []motif.Work) []motif.Work {
	words := motifs.Cdiv(g, 4)
	w := motif.NewWork()
	w.Graph = motifs.Graph(s)
	if m%packAlign == 0 || m == 1 {
		grid := motifs.Cdiv(m, packRows) * motifs.Cdiv(words, packWords)
		w.Grid, w.Units, w.Occ = float64(grid), float64(grid), residentThreads/packThreads
		w.HBM = float64(scaleBytes * m * (g + words))
		w.L2, w.Dep = w.HBM, 1
		return append(dst, w)
	}
	w.Grid = float64(max(motifs.Cdiv(m*g, 512), 1)) // one 128-thread, 4-element block per 512 scales
	w.Units, w.Occ = w.Grid, 16
	w.HBM = float64(scaleBytes * m * g)
	w.L2, w.Dep = w.HBM, 1
	for range packTorchLaunches {
		dst = append(dst, w)
	}
	return dst
}

// Blockwise is KernelFP8Blockwise for Shape {M tokens, N, K, In fp8, Out bf16, Flags FlagGraph |
// FlagBlockScaled}: with swap AB the kernel computes D^T, so the tiles are ceil(N/BM) x ceil(M/BN)
// (lowering/vllm_fp8_linear.py cutlass_fp8_block_configs: kernel_m N, kernel_n M); ilp 1 (both the
// cooperative and the ping-pong mainloop wait<0> then promote, lower_gemm.py _struct and its header),
// two promotion operations per accumulator element and k-block (pops 2), and the cluster's A share
// along N, B share along M (mcA = cluster N, mcB = cluster M). Occupancy is one CTA per SM, as round 3
// takes it; the shipped Layer 2 facts of both instances agree (384 threads at 168 registers, 64512 of
// the SM's 65536: substrate/registry/kernelfacts/vllm-csrc-3b3ffc977c2acdaebfd3b02ac61ad88584266408.json.gz,
// _C.cutlass_scaled_mm sm_90a; the vLLM engine's scaledmm kernel table checks it), so the motif reads no facts.
func Blockwise(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, n, k, err := fp8Shape(&s)
	if err != nil {
		return dst, err
	}
	bm, bn := int64(inst.Tile[0]), int64(inst.Tile[1])
	if bm <= 0 || bn <= 0 || inst.Tile[2] != FP8BK {
		return dst, fmt.Errorf("layer 3 (cost): blockwise tile %v", inst.Tile)
	}
	cm, cn, swap := scaledMMAlgo(inst.Algo)
	km, kn := m, n
	if swap {
		km, kn = n, m
	}
	tiles := motifs.Cdiv(km, bm) * motifs.Cdiv(kn, bn)
	return append(dst, fp8Main(tiles, bm, bn, motifs.Cdiv(k, FP8BK), cn, cm, 1, m, n, fp8U2(m, n, k), int64(inst.Stages), &s)), nil
}

// quantShape is a quant problem's rows and depth: Shape {M rows, K the row's elements, In bf16, Out
// fp8, Flags FlagGraph}; K a multiple of the group.
func quantShape(s *motif.Shape) (m, k int64, err error) {
	if s.In != plan.DtypeBF16 || s.Out != plan.DtypeFP8 {
		return 0, 0, fmt.Errorf("layer 3 (cost): group-128 quant prices bf16 -> fp8, not %q -> %q", s.In, s.Out)
	}
	if s.K <= 0 || s.K%FP8BK != 0 {
		return 0, 0, fmt.Errorf("layer 3 (cost): group-128 quant over K %d", s.K)
	}
	return max(s.M, 1), s.K, nil
}

// quant is the act_quant launch of lower_gemm.py: grid ctas of 256 threads (occupancy 2048 / 256),
// HBM and L2 the bf16 read plus the fp8 write and one fp32 scale per group (vllm_fp8_linear.py
// quant_pass: bytes_read M·K·2, bytes_written M·K + 4·M·G).
func quant(grid, m, k int64, s *motif.Shape) motif.Work {
	w := motif.NewWork()
	w.Grid, w.Units = float64(grid), float64(grid)
	occ := int64(residentThreads / quantThreads)
	w.Occ = float64(occ)
	b := m*k*outBytes + m*k*fp8Bytes + scaleBytes*m*(k/FP8BK)
	w.HBM, w.L2 = float64(b), float64(b)
	w.Graph = motifs.Graph(s)
	return w
}

// Quant1x128 is KernelFP8Quant1x128: a fixed grid of the device's SMs x 8 (FIK:1459, kNumDeviceSMs
// from getMultiProcessorCount: the chip's count, not the step's SM budget).
func Quant1x128(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, k, err := quantShape(&s)
	if err != nil {
		return dst, err
	}
	if env == nil || env.Chip == nil || env.Chip.SMCount <= 0 {
		return dst, fmt.Errorf("layer 3 (cost): scale_1x128 grid needs the chip's SM count")
	}
	return append(dst, quant(int64(env.Chip.SMCount)*quantGridPerSM, m, k, &s)), nil
}

// GroupQuant is KernelFP8GroupQuant: the register path's grid of ceil(groups / 32) blocks
// (per_token_group_quant.cu:393-400@3b3ffc97; the path is taken for group 128, bf16, contiguous and
// 16-byte aligned tensors, :307-320).
func GroupQuant(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	m, k, err := quantShape(&s)
	if err != nil {
		return dst, err
	}
	return append(dst, quant(motifs.Cdiv(m*(k/FP8BK), quantGroupsPerBlock), m, k, &s)), nil
}

func init() {
	motifs.Register(KernelFP8SwapAB, SwapAB)
	motifs.Register(KernelFP8DeepGEMM, DeepGEMM)
	motifs.Register(KernelFP8Quant1x128, Quant1x128)
	motifs.Register(KernelFP8GroupQuant, GroupQuant)
	motifs.Register(KernelFP8Blockwise, Blockwise)
}
