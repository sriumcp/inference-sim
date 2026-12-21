// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// SGLang c4af57ff's WNA16 routed experts on Marlin (CompressedTensorsWNA16MoE on sm90 under
// moe_runner_backend auto, layers/quantization/compressed_tensors/compressed_tensors.py:1079-1080;
// compressed_tensors_wNa16_moe.py:458-509 -> fused_marlin_moe) as open selectors. The kernel is the
// in-tree JIT moe_wna16_marlin_gemm (python/sglang/kernels/jit/csrc/gemm/marlin_moe/
// moe_wna16_marlin.cuh, "SG" below), SGLang's port of vLLM's Marlin MoE; this file states where its
// host code differs from vLLM's (engines/vllm/kernels/moe rules.go):
//
//   - block_size_m: the first of 8, 16, 32, 48, 64 with M·topk/E/block < 0.9, else 64, E the local
//     experts with no rescaling to the global count (layers/moe/fused_moe_triton/fused_marlin_moe.py:
//     265-267);
//   - two thread configurations per table, {128,128,256},{64,128,128} for thread_m_blocks 1 and
//     {64,256,256},{64,128,128} above (SG :140-151);
//   - the kernel cache's block metadata is tb_m·4 bytes (SG :219);
//   - the cut of the resident CTAs to the work applies only when thread_m_blocks > 1 (SG :654-659);
//   - the kernel partitions its tiles by the classic Marlin stripes, not vLLM's DP + two-tile SK
//     (SG marlin_template.h:482-505): the template's MarlinClassicStripes bit;
//   - the rest is vLLM's: the 512 + 1024 reserves (SG :158-159), the 255·1024 register budget, caps 4
//     and 2, minimum tile 64 and 128 threads, the strict tie rule, 4 pipeline stages
//     (marlin/marlin.cuh:15-20).
//
// The same JIT kernel runs MXFP4 experts (float4_e2m1f weights, e8m0 scales in groups of 32) when the
// MXFP4 method selects Marlin: --moe-runner-backend marlin on SM90 or later (Mxfp4MoEMethod.use_marlin,
// layers/quantization/mxfp4.py:359; the SM90+ check and prepare_moe_mxfp4_layer_for_marlin, :610-635;
// _apply_marlin -> the MARLIN runner, :1488-1508, 1681-1683), its hidden size padded to 256 and its
// intermediate to 128 (:433-437, which op/forward/experts applies to an MXFP4 Marlin entry). The host
// code is the int4 path's: 4 bits, group 32, the scale cache at 2 bytes a scale whatever the type
// (SG get_scales_cache_size :162-195), the same thread tables and stripes; one shape has its own
// configuration on sm90 (SG :574-583, DeepSeek-V4.1's TP8 gate-up at one token: 2 CTAs of {128,64,128}).
//
// Routing (Kimi-K2.5: sigmoid scores with a correction bias, one expert group, 384 experts): the JIT
// route_warp kernel (topk.py:2166-2204 biased_grouped_topk_gpu -> kernels/ops/moe/moe_fused_gate.py,
// moe_route_warp.py:89-119), priced on the fused grouped top-k motif; alignment by the JIT
// moe_align_block_size (moe_runner/triton_utils/moe_align_block_size.py:146-188;
// kernels/jit/csrc/moe/moe_align_kernel.cu:585-647).
package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	mm "github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/moe"
)

// BlockSizeM is fused_marlin_moe's block_size_m over the local experts (as integers:
// 10·M·topk < 9·E·block).
func BlockSizeM(tokens, topk, experts int64) int64 {
	for _, b := range []int64{8, 16, 32, 48, 64} {
		if 10*tokens*topk < 9*experts*b {
			return b
		}
	}
	return 64
}

// ThreadConfig is one Marlin thread configuration (SG :140-151).
type ThreadConfig struct{ K, N, Threads int64 }

var (
	smallBatch = []ThreadConfig{{128, 128, 256}, {64, 128, 128}}
	largeBatch = []ThreadConfig{{64, 256, 256}, {64, 128, 128}}
)

const (
	marlinStages   = 4
	minThreadTile  = 64
	minThreads     = 128
	deviceRegBytes = 255 * 1024
	smemReserve    = 512
	blockReserve   = 1536
	// smemOptinSM90 is cudaDevAttrMaxSharedMemoryPerBlockOptin on compute capability 9.0 (227 KiB,
	// CUDA C Programming Guide, Compute Capabilities table).
	smemOptinSM90 = 232448
	// marlinRegsEstimated is the register count of every configuration: the kernel is compiled by
	// the JIT at run time, so no build of it is in the release to read (kernels/BASIS.md); round 3's
	// estimate for vLLM's Marlin (breadth/lower_moe.py:1305-1307, 88021c79a) stands in.
	marlinRegsEstimated = 201
)

// Exec is the configuration determine_exec_config picks: the thread tile and the CTAs per SM.
type Exec struct {
	Config      ThreadConfig
	BlocksPerSM int64
}

// cacheSize is get_kernel_cache_size (SG :197-243) for no zero points and no act-order.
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
	return tmp + shA + shS + tbm*4
}

// MarlinExec is SG's determine_exec_config for one GEMM: rows the routed rows (M·topk), n and k the
// GEMM's, block the block_size_m; regs the compiled register count of a configuration.
func MarlinExec(rows, n, k, block, bits, group, sms, smem int64, regs func(ThreadConfig) int64) (Exec, error) {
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
		allow := min(deviceRegBytes/(max(regs(c), 1)*c.Threads*4), smem/(cache+blockReserve))
		if tmb == 1 {
			allow = max(min(allow, 4), 1)
		} else {
			allow = max(min(allow, 2), 1)
			if lim := n / c.N * rows * 4; lim < sms*allow {
				allow = max(lim/sms, 1)
			}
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

// marlinGroup is the scale group of both weights (int4 group 32, MXFP4's e8m0 block); the
// fp4OneToken* constants are the shape of SG's sm90 special case (:578: prob_n 640, prob_k 5120, top_k 6).
const (
	marlinGroup     = 32
	fp4OneTokenN    = 640
	fp4OneTokenK    = 5120
	fp4OneTokenTopk = 6
)

// marlinConfig is the compiled template a launch runs (SG get_marlin_kernel :512-555): the Layer 2
// key of its facts, with the classic-stripes bit of the SGLang template.
func marlinConfig(block int64, c ThreadConfig) facts.ConfigID {
	m8 := uint32(0)
	if block == 8 {
		m8 = 1
	}
	return facts.ConfigID(m8<<24|uint32((block+15)/16)<<16|uint32(c.N/16)<<8|uint32(c.K/16)) | mm.MarlinClassicStripes
}

// marlin answers the JIT row's grouped GEMM: int4 with 32-element scale groups, or MXFP4.
func marlin(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	int4 := s.In == plan.DtypeINT4 && s.Flags&mm.FlagScaleG32 != 0
	if !int4 && s.In != plan.DtypeMXFP4 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang marlin): %s: weight %q (flags %#x) is not lowered (int4 group 32, MXFP4)", q.Row, s.In, s.Flags)
	}
	if q.Row.Arch != "sm_90a" {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang marlin): %s: no shared-memory opt-in stated for %s", q.Row, q.Row.Arch)
	}
	if q.Ctx.SMs <= 0 {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang marlin): %s: no SM count in the step context", q.Row)
	}
	b := BlockSizeM(s.M, s.Batch, s.Groups)
	e, err := MarlinExec(s.M*s.Batch, s.N, s.K, b, int64(s.In.Bits()), marlinGroup, int64(q.Ctx.SMs), smemOptinSM90,
		func(ThreadConfig) int64 { return marlinRegsEstimated })
	if s.In == plan.DtypeMXFP4 && s.M == 1 && s.N == fp4OneTokenN && s.K == fp4OneTokenK && s.Batch == fp4OneTokenTopk && b == 8 {
		e, err = Exec{Config: ThreadConfig{K: 128, N: 64, Threads: 128}, BlocksPerSM: 2}, nil // SG :578-582
	}
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang marlin): %s: %w", q.Row, err)
	}
	c := e.Config
	return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelMarlin, Config: marlinConfig(b, c),
		Tile: [3]uint16{uint16(b), uint16(c.N), uint16(c.K)}, Stages: marlinStages, Warps: uint8(c.Threads / 32),
		Split: 1, Algo: uint8(e.BlocksPerSM)}), nil
}

// routing answers the routing problems of the JIT row: a reduction is route_warp (the fused
// grouped top-k motif), a scan moe_align_block_size at fused_marlin_moe's block size.
func routing(q *dispatch.Query, _ dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	switch q.Desc.Kind {
	case dispatch.ProblemReduction:
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelGroupedTopk}), nil
	case dispatch.ProblemScan:
		b := BlockSizeM(s.M, s.Batch, s.Groups)
		return dispatch.NewKernelChoice(facts.Instance{Kernel: mm.KernelMoeAlign, Tile: [3]uint16{uint16(b), 0, 0}}), nil
	}
	return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang routing): %s runs no problem of kind %d", q.Row, q.Desc.Kind)
}
