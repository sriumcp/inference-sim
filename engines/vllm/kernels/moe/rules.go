// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports the launch configuration of vLLM 0.35.0's gpt-oss MoE kernels as open selectors, cited at the
// pins vLLM@3b3ffc97 builds with (round 3: breadth/lower_moe.py lower_oai, lower_marlin, _marlin_exec
// at 88021c79a).

// Package moe is Layer 4 for vLLM's routed-expert kernels: the rows
//
//   - triton_kernels matmul_ogs[jit]: the OAI path's routing, matmul_ogs and reduction;
//   - vllm-csrc _moe_C.moe_wna16_marlin_gemm[ptx-jit]: Marlin's grouped GEMM;
//   - vllm-csrc _moe_C.routing: topk_softmax and moe_align_block_size.
//
// Rules returns them as one rules.Set the engine composes into its chooser.
package moe

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/trt"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// The rows' identities (engines/vllm/kernel_impls_layered.json).
var (
	RowOAI     = rules.RowKey{Library: "triton_kernels", Variant: "matmul_ogs[jit]"}
	RowMarlin  = rules.RowKey{Library: "vllm-csrc", Variant: "_moe_C.moe_wna16_marlin_gemm[ptx-jit]"}
	RowRouting = rules.RowKey{Library: "vllm-csrc", Variant: "_moe_C.routing"}
	// RowDeepGEMM is DeepGEMM's grouped GEMM (DeepGemmExperts), lowered on compute capability 10, where it has one layout.
	RowDeepGEMM = rules.RowKey{Library: "deep_gemm", Variant: "m_grouped_fp8_gemm_nt_contiguous[jit]"}
	// RowHumming is the Humming kernels (HummingIndexedExperts), which a WNA16 MoE runs ahead of Marlin
	// on compute capability 9.0 (quantization/utils/humming/priority.py:11-49@3b3ffc97), from
	// humming-kernels 0.1.20 (requirements/cuda.txt:33): Humming's own selection (humming.go) and
	// scheduler (mm.Humming).
	RowHumming = rules.RowKey{Library: "humming-kernels", Variant: "humming[jit]"}
)

// Rules is the rule of each row. Within a row the problem kind names the kernel: on the OAI row a
// scan is the routing sequence, a grouped GEMM matmul_ogs and a reduction the top-k combine; on the
// routing row a reduction is topk_softmax and a scan moe_align_block_size.
func Rules() rules.Set {
	return rules.Set{ByRow: map[rules.RowKey]rules.Rule{
		RowOAI:          oai,
		RowMarlin:       marlin,
		RowHumming:      hummingRow,
		RowRouting:      tritonRouting, // routing, plus the Triton path's kernels (triton.go)
		RowTriton:       triton,
		RowTRTLLM:       trtllm,
		RowMarlinLinear: marlinLinear,
		RowDeepGEMM:     deepGEMM,
	}}
}

// HummingAsMarlin is round 3's stand-in for the Humming row (step/recipes/_arch_kimi.py:20-27,
// guessed): Marlin's configuration and motif. Off (the default): Humming's own selection and
// scheduler (humming.go, mm.Humming). The round-3 parity tests turn it on.
var HummingAsMarlin = hummingAsMarlinBuild == "1"

// hummingAsMarlinBuild turns HummingAsMarlin on in an experiment build (-ldflags
// "-X github.com/inference-sim/inference-sim/engines/vllm/kernels/moe.hummingAsMarlinBuild=1").
var hummingAsMarlinBuild string

func hummingRow(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if HummingAsMarlin {
		return marlin(q, env)
	}
	return humming(q, env)
}

func deepGEMM(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind != dispatch.ProblemGroupedGEMM || q.Ctx.Capability != 10 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs grouped GEMMs on compute capability 10, not problem kind %d on %d", q.Row, q.Desc.Kind, q.Ctx.Capability)
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelDeepGEMMContiguous}), nil
}

// smemOptin is cudaDevAttrMaxSharedMemoryPerBlockOptin by architecture: the shared memory a block
// may opt into, which Marlin's determine_exec_config and triton_kernels' compute_num_stages read
// (227 KB on compute capability 9.0, CUDA C Programming Guide, Compute Capabilities table).
var smemOptin = map[string]int64{"sm_90a": 232448, "sm_100a": 232448, "sm_103a": 232448}

func optin(q *dispatch.Query) (int64, error) {
	s, ok := smemOptin[q.Row.Arch]
	if !ok {
		return 0, fmt.Errorf("layer 4 (dispatch): %s: no shared-memory opt-in stated for %s", q.Row, q.Row.Arch)
	}
	return s, nil
}

func oai(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	switch q.Desc.Kind {
	case dispatch.ProblemScan:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelTKRouting}), nil
	case dispatch.ProblemReduction:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelTKReduce}), nil
	case dispatch.ProblemGroupedGEMM:
		sm, err := optin(q)
		if err != nil {
			return dispatch.KernelChoice{}, err
		}
		f, err := OptFlags(s.M*s.Batch, s.Groups, s.N, s.In, sm, s.Flags&mm.FlagKernels36 != 0)
		if err != nil {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %w", q.Row, err)
		}
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelMatmulOGS,
			Tile: [3]uint16{uint16(f.BlockM), uint16(f.BlockN), uint16(f.BlockK)}, Stages: uint8(f.Stages), Warps: uint8(f.Warps), Split: 1}), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
}

// Flags is matmul_ogs's launch configuration.
type Flags struct {
	BlockM, BlockN, BlockK, Warps, Stages int64
}

// nextPow2 is triton.next_power_of_2.
func nextPow2(x int64) int64 {
	p := int64(1)
	for p < x {
		p <<= 1
	}
	return p
}

// OptFlags is triton_kernels v3.5.1 make_default_opt_flags_nvidia for vLLM's gpt-oss matmul_ogs on
// sm_90 (triton tag v3.5.1, python/triton_kernels/triton_kernels/matmul_ogs_details/):
//
//   - block_m: max(16, min(next_pow2(max(1, rows // experts)), 128)), rows the gathered token-expert
//     rows (opt_flags.py:150-164); v3.6.0 (v36) takes next_pow2(2 rows // experts) up to 64 while an expert has at most
//     64 rows (its opt_flags.py:201-209);
//   - block_n: 256 if n > 128 (HopperMXScaleLayout with num_warps 8, no imprecise accumulation),
//     else max(16, min(128, next_pow2(n))) (opt_flags_details/opt_flags_nvidia.py:18-26);
//   - block_k: 128 for 4-bit weights without native MX (compute capability < 10) (:29-43);
//   - warps: the scale layout's num_warps, 8 (vLLM@3b3ffc97 vllm/model_executor/layers/quantization/
//     utils/mxfp4_utils.py:63,104-111 _swizzle_mxfp4; opt_flags_nvidia.py compute_num_warps);
//   - not persistent (no TMA for 4-bit weights on sm_90), split_k 1 (mxfp4_utils.py:114-119 pins it
//     on capability 9.0);
//   - stages: min(4, smem_optin // (block_m·block_k·2 + block_k·block_n·weight bits/8))
//     (opt_flags_nvidia.py compute_num_stages, non-persistent, no native MX).
func OptFlags(rows, experts, n int64, weight plan.Dtype, smem int64, v36 bool) (Flags, error) {
	if experts <= 0 || n <= 0 || rows < 0 {
		return Flags{}, fmt.Errorf("matmul_ogs: rows %d, experts %d, n %d", rows, experts, n)
	}
	if weight.Bits() != 4 {
		return Flags{}, fmt.Errorf("matmul_ogs: weight %q: only 4-bit MX weights are lowered", weight)
	}
	f := Flags{BlockK: 128, Warps: 8}
	each := max(1, rows/experts)
	f.BlockM = max(16, min(nextPow2(each), 128))
	if v36 && each <= 64 {
		f.BlockM = max(16, min(nextPow2(2*each), 64))
	}
	if n > 128 {
		f.BlockN = 256
	} else {
		f.BlockN = max(16, min(128, nextPow2(n)))
	}
	f.Stages = min(4, smem/(f.BlockM*f.BlockK*2+f.BlockK*f.BlockN*int64(weight.Bits())/8))
	if f.Stages < 1 {
		return Flags{}, fmt.Errorf("matmul_ogs: no stage fits %d bytes of shared memory", smem)
	}
	return f, nil
}

func routing(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	switch q.Desc.Kind {
	case dispatch.ProblemReduction:
		if s.Flags&mm.FlagGroupedTopk != 0 {
			// use_grouped_topk: fused grouped_topk (grouped_topk_router.py:80-110@3b3ffc97)
			return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelGroupedTopk}), nil
		}
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelTopkSoftmax}), nil
	case dispatch.ProblemScan:
		b := BlockSizeM(blockTokens(s), s.Batch, s.Groups, s.Groups)
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelMoeAlign, Tile: [3]uint16{uint16(b), 0, 0}}), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
}

// blockTokens is the tokens the block size is picked at where they are not the problem's own (motif.Shape.Wide).
func blockTokens(s *motif.Shape) int64 {
	if s.Wide[0] > 0 {
		return s.Wide[0]
	}
	return s.M
}

// BlockSizeM is fused_marlin_moe's block_size_m (vLLM@3b3ffc97 vllm/model_executor/layers/fused_moe/
// experts/marlin_moe.py:309-319): with global experts given, M = ceil(M·local/global) first; then the
// first of 8, 16, 32, 48, 64 with M·topk/local/block < 0.9, else 64 (as integers:
// 10·M·topk < 9·local·block).
func BlockSizeM(tokens, topk, local, global int64) int64 {
	m := tokens
	if global > 0 && global != local {
		m = (tokens*local + global - 1) / global
	}
	for _, b := range []int64{8, 16, 32, 48, 64} {
		if 10*m*topk < 9*local*b {
			return b
		}
	}
	return 64
}

// ThreadConfig is one Marlin thread configuration (csrc/moe/marlin_moe_wna16/ops.cu:54-67@3b3ffc97).
type ThreadConfig struct{ K, N, Threads int64 }

var (
	smallBatch = []ThreadConfig{{128, 128, 256}, {64, 128, 128}, {128, 64, 128}}
	largeBatch = []ThreadConfig{{64, 256, 256}, {64, 128, 128}, {128, 64, 128}}
)

// The Marlin kernel's fixed launch parameters at the pin: 4 pipeline stages past Turing
// (ops.cu:298-301), minimum thread tile 64 (csrc/quantization/marlin/marlin.cuh:26-27), 128 threads
// at least (ops.cu:154), the register budget (ops.cu:197, 255·1024 bytes), the shared-memory reserve
// of the validity check (ops.cu:203, 512) and the per-block reserve of the count (ops.cu:224, 1536).
const (
	marlinStages   = 4
	minThreadTile  = 64
	minThreads     = 128
	deviceRegBytes = 255 * 1024
	smemReserve    = 512
	blockReserve   = 1536
)

// Exec is the configuration determine_exec_config picks: the thread tile and the CTAs resident per
// SM (the persistent grid is SMs x BlocksPerSM, ops.cu:328).
type Exec struct {
	Config      ThreadConfig
	BlocksPerSM int64
}

// cacheSize is get_kernel_cache_size (ops.cu:93-131) for no zero points: the pipeline's A and B
// stages, the reduction or B buffer with the bias, the scales and the block metadata.
func cacheSize(c ThreadConfig, tmb, bits, group int64) int64 {
	pack := 32 / bits
	tbm := tmb * 16
	shA := marlinStages * tbm * c.K * 2
	shB := marlinStages * (c.K * c.N / pack) * 4
	shRed := tbm * (c.N + 8) * 2
	tmp := max(max(shB, shRed), min(shB, shRed)+c.N*2)
	groups := int64(1)
	if group > 0 {
		groups = (c.K + group - 1) / group
	}
	shS := groups * c.N * 2 * marlinStages
	return tmp + shA + shS + tbm*16
}

// MarlinExec is determine_exec_config (csrc/moe/marlin_moe_wna16/ops.cu:181-241@3b3ffc97) for one
// GEMM: prob_m·top_k the routed rows (M·topk for w13; M·topk and top_k 1 for w2, marlin_moe.py:126-
// 145,177-197), n and k the GEMM's, block the block_size_m. Of the thread configurations valid for the
// shape and the shared memory, the one with the most resident CTAs wins (earlier on ties); the count
// is min(register file / (regs·threads·4), smem / (cache + 1536)), capped at 4 (thread_m_blocks 1)
// or 2, and cut to the work (n/thread_n·rows·4/SMs) where that is smaller. regs is the compiled
// register count of the candidate (cudaFuncGetAttributes numRegs, ops.cu:212-222): a Layer 2 fact.
// The kernel's num_bits and group come from the weight type (marlin_moe.py:293; MXFP4: 4 bits,
// e8m0 scales per 32).
func MarlinExec(rows, n, k, block, bits, group, sms, smem int64, regs func(ThreadConfig) (int64, error)) (Exec, error) {
	tmb := (block + 15) / 16
	cfgs := smallBatch
	if tmb > 1 {
		cfgs = largeBatch
	}
	var best Exec
	for _, c := range cfgs {
		if k%c.K != 0 || n%c.N != 0 || c.N < minThreadTile || c.K < minThreadTile || c.Threads < minThreads {
			continue
		}
		cache := cacheSize(c, tmb, bits, group)
		if cache > smem-smemReserve {
			continue
		}
		r, err := regs(c)
		if err != nil {
			return Exec{}, err
		}
		allow := min(deviceRegBytes/(max(r, 1)*c.Threads*4), smem/(cache+blockReserve))
		if tmb == 1 {
			allow = max(min(allow, 4), 1)
		} else {
			allow = max(min(allow, 2), 1)
		}
		if lim := n / c.N * rows * 4; lim < sms*allow {
			allow = max(lim/sms, 1)
		}
		if allow > best.BlocksPerSM {
			best = Exec{Config: c, BlocksPerSM: allow}
		}
	}
	if best.BlocksPerSM == 0 {
		return Exec{}, fmt.Errorf("marlin: no thread configuration fits n %d, k %d, block %d", n, k, block)
	}
	return best, nil
}

// MarlinConfig is the compiled template a Marlin launch runs, as get_marlin_kernel selects it
// (ops.cu:165-179,210-215@3b3ffc97: thread_m_blocks, thread_n_blocks, thread_k_blocks, m_block_size_8;
// the thread count follows from the tile in both tables): the Layer 2 key of its compiled facts.
func MarlinConfig(block int64, c ThreadConfig) facts.ConfigID {
	m8 := uint32(0)
	if block == 8 {
		m8 = 1
	}
	return facts.ConfigID(m8<<24 | uint32((block+15)/16)<<16 | uint32(c.N/16)<<8 | uint32(c.K/16))
}

// configMXFP8 marks the instantiations over MXFP8 weights, whose registers were read (facts.MarlinMXFP8).
const configMXFP8 facts.ConfigID = 1 << 25

// mxGroup is the MXFP4 and MXFP8 scale group (32 elements).
const mxGroup = 32

// marlinBits is the num_bits and group_size Marlin's determine_exec_config reads for the weight
// (marlin_moe.py:293@3b3ffc97): MXFP4 4 bits in groups of 32; int4 with a 32-element scale group
// (compressed-tensors WNA16 group_size 32) 4 bits in groups of 32.
func marlinBits(s *motif.Shape) (int64, int64, error) {
	switch {
	case s.In == plan.DtypeMXFP4:
		return int64(plan.DtypeMXFP4.Bits()), mxGroup, nil
	case s.In == plan.DtypeINT4 && s.Flags&mm.FlagScaleG32 != 0:
		return int64(plan.DtypeINT4.Bits()), 32, nil
	case s.In == plan.DtypeFP8 && s.Flags&mm.FlagMicroscaled != 0:
		return int64(plan.DtypeFP8.Bits()), mxGroup, nil
	}
	return 0, 0, fmt.Errorf("weight %q (flags %#x) not lowered (MXFP4, MXFP8, int4 group 32)", s.In, s.Flags)
}

func marlin(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemGroupedGEMM {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
	}
	bits, group, err := marlinBits(s)
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %w", q.Row, err)
	}
	sm, err := optin(q)
	if err != nil {
		return dispatch.KernelChoice{}, err
	}
	if q.Ctx.SMs <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: no SM count in the step context", q.Row)
	}
	b := BlockSizeM(blockTokens(s), s.Batch, s.Groups, s.Groups)
	config := facts.ConfigID(0)
	if s.In == plan.DtypeFP8 {
		config = configMXFP8
	}
	inst := func(c ThreadConfig, bps int64) facts.Instance {
		return facts.Instance{Kernel: mm.KernelMarlin, Config: config | MarlinConfig(b, c),
			Tile: [3]uint16{uint16(b), uint16(c.N), uint16(c.K)}, Stages: marlinStages, Warps: uint8(c.Threads / 32),
			Split: 1, Algo: uint8(bps)}
	}
	regs := func(c ThreadConfig) (int64, error) {
		f, err := env.Facts(inst(c, 0))
		if err != nil {
			return 0, err
		}
		if f.Regs == 0 {
			return 0, fmt.Errorf("layer 4 (dispatch): %s: determine_exec_config reads the kernel's register count "+
				"(ops.cu:212-222@3b3ffc97); layer 2 states none for thread config %+v", q.Row, c)
		}
		return int64(f.Regs), nil
	}
	e, err := MarlinExec(s.M*s.Batch, s.N, s.K, b, bits, group, int64(q.Ctx.SMs), sm, regs)
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (dispatch): %s: %w", q.Row, err)
	}
	return dispatch.NewKernelChoice(inst(e.Config, e.BlocksPerSM)), nil
}

// trtllm is the generated kernel library's rule: a dense fp8 linear, or the fused experts.
func trtllm(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	if q.Desc.Kind == dispatch.ProblemGEMM {
		return trt.Linear(q, env)
	}
	return trt.Experts(q, env)
}

// RowTRTLLM is FlashInfer's TRT-LLM generated kernels on compute capability 10.
var RowTRTLLM = rules.RowKey{Library: "flashinfer", Variant: "trtllm_gen_bmm"}
