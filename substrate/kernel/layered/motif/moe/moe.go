// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports round 3's MoE lowering of gpt-oss (breadth/lower_moe.py lower_oai, lower_marlin, _marlin_exec's
// cost side, _router, _align, gemm, small, ew; step/recipes/vllm-0.35.0.py and _vdiff.py at 88021c79a) to
// motifs. The kernels' sources are cited at the pins vLLM 3b3ffc97 builds with.

// Package moe is the MoE motif family (KernelIDs 20-39): the routing, alignment, grouped-GEMM and
// reduction kernels of vLLM's OAI triton_kernels path (OAITritonMxfp4ExpertsMonolithic) and its
// Marlin MXFP4 path (MarlinExperts). Each motif turns the instance Layer 4 chose and the problem's
// shape into launch work vectors; counts only, no θ, no time.
//
// Routing statistics (how many experts a step's tokens reach and how many row tiles they fill) are
// the closed-form expectations of uniform routing (Expected), not draws.
package moe

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The family's kernels.
const (
	// KernelTKRouting is triton_kernels' routing sequence (row triton_kernels matmul_ogs[jit]).
	KernelTKRouting facts.KernelID = 20
	// KernelMatmulOGS is triton_kernels' matmul_ogs grouped GEMM.
	KernelMatmulOGS facts.KernelID = 21
	// KernelTKReduce is the top-k combine after matmul_ogs.
	KernelTKReduce facts.KernelID = 22
	// KernelTopkSoftmax is vLLM's topk_softmax (row vllm-csrc _moe_C.routing).
	KernelTopkSoftmax facts.KernelID = 23
	// KernelMoeAlign is vLLM's moe_align_block_size (row vllm-csrc _moe_C.routing).
	KernelMoeAlign facts.KernelID = 24
	// KernelMarlin is moe_wna16_marlin_gemm (row vllm-csrc _moe_C.moe_wna16_marlin_gemm[ptx-jit]).
	KernelMarlin facts.KernelID = 25
	// KernelTRTLLM is FlashInfer's TRT-LLM generated routed experts on compute capability 10 (trtllm.go).
	KernelTRTLLM facts.KernelID = 97
)

// FlagDown marks the second (down, w2) grouped GEMM of an expert MLP: it reads the gathered
// token-expert rows, where the first (gate-up, w13) reads the tokens once each.
const FlagDown uint32 = 1 << 8

// FlagLibrary36 marks a matmul_ogs launch of triton_kernels v3.6.0; without it the launch is v3.5.1's.
const FlagLibrary36 uint32 = 1 << 15

// FlagStepRate marks a tuned TRT-LLM launch of a FlashInfer whose tuned configurations run at the untuned rows' rate per
// step (vLLM before v0.22.0); without it they run at the tensor pipe's.
const FlagStepRate uint32 = 1 << 17

// FlagMicroscaled marks fp8 weights and activations with an 8-bit scale per 32 elements (MXFP8), which the tensor cores
// apply themselves. Without it fp8 weights have one fp32 scale per block, which the kernel applies.
const FlagMicroscaled uint32 = 1 << 18

// FlagRebuild marks the routing of vLLM v0.20 and v0.21, which takes triton_kernels' top-k and then makes its routing data
// again: casts of the ids, a new bitmatrix and its column sums and sort (make_routing_data).
const FlagRebuild uint32 = 1 << 16

// MarlinBlock8Rows is attribution A9: Marlin with block_size_m 8 runs mma_trans
// (csrc/moe/marlin_moe_wna16/marlin_template.h:270,1144-1146@3b3ffc97: moe_block_size 8, the
// transposed m16n8k16 issue), so a tile's tensor work is 8 token rows, not the 16 its thread_m_blocks
// states. SGLang's JIT template does the same (jit/csrc/gemm/marlin_moe/marlin_template.h:424,1539-1541:
// moe_block_size 8 iff m_block_size_8). On since PREREG4 amendment N; off is round 3's pricing (16 rows per tile).
var MarlinBlock8Rows = marlinBlock8Build != "0"

// marlinBlock8Build turns MarlinBlock8Rows off in an experiment build (-ldflags
// "-X github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe.marlinBlock8Build=0").
var marlinBlock8Build string

// SM limits of compute capability 9.0 (round 3's hopper_facts.yaml: occupancy's three limits and the
// per-CTA shared-memory reserve), integers as the occupancy calculator states them.
const (
	smThreads     = 2048
	smRegs        = 65536
	smSmem        = 228 * 1024
	ctaSmemRsv    = 1024
	maxCTAsPerSM  = 32
	ewThreads     = 256
	ewVec         = 8
	bf16          = 2
	idx           = 4 // int32 expert ids and fp32 weights
	idx64         = 8
	rowBytesTopk  = 8 // per routed pair: int32 id + fp32 weight (topk outputs)
	rowBytesMeta  = 16
	expertRowMeta = 8
)

// occ is CTAs per SM from the three limits (lower_moe.py occ_of): threads, registers (0: not
// stated, no limit) and shared memory, clamped to [1, 32].
func occ(threads, smem, regs int64) int64 {
	o := min(smThreads/threads, int64(maxCTAsPerSM))
	if regs > 0 {
		o = min(o, smRegs/(threads*regs))
	}
	o = min(o, smSmem/(smem+ctaSmemRsv))
	return max(o, 1)
}

// small is one launch of a small kernel (lower_moe.py small): grid CTAs of threads, total CUDA-core
// and SFU operations, HBM (and L2) bytes, dependent round trips.
func small(grid, threads, cc, sfu, hbm, dep int64, graph float64) motif.Work {
	g := max(grid, 1)
	w := motif.NewWork()
	w.Grid, w.Units = float64(g), float64(g)
	w.Occ = float64(min(int64(maxCTAsPerSM), smThreads/threads))
	w.CC = float64(cc) / float64(g)
	w.SFU = float64(sfu) / float64(g)
	w.HBM, w.L2 = float64(hbm), float64(hbm)
	w.Dep = float64(dep)
	w.Graph = graph
	return w
}

// ew is a streaming elementwise launch (lower_moe.py ew): one CTA of 256 threads per 2048
// elements, cc and sfu operations per element, one dependent round trip.
func ew(elems, rd, wr, cc, sfu int64, graph float64) motif.Work {
	e := max(elems, 1)
	return small(motifs.Cdiv(e, ewThreads*ewVec), ewThreads, cc*e, sfu*e, rd+wr, 1, graph)
}

func init() {
	motifs.Register(KernelTKRouting, TKRouting)
	motifs.Register(KernelMatmulOGS, MatmulOGS)
	motifs.Register(KernelTKReduce, TKReduce)
	motifs.Register(KernelTopkSoftmax, TopkSoftmax)
	motifs.Register(KernelMoeAlign, MoeAlign)
	motifs.Register(KernelMarlin, Marlin)
	motifs.Register(KernelHumming, Humming)
	motifs.Register(KernelTRTLLM, TRTLLM)
}
