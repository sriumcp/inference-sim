// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).
// Ports round 3's lowering/deepgemm_fp8_block.py configs() (88021c79a), re-cited at the DeepGEMM
// commit vLLM@3b3ffc97 builds: vllm-project/DeepGEMM e9ba7349966c8fb96d89a2d3475d36d7b62feb7c
// (cmake/external_projects/deepgemm.cmake:53@3b3ffc97, _DEEPGEMM_UPSTREAM_TAG). Line numbers below are
// csrc/jit_kernels/heuristics/sm90.hpp and common.hpp at e9ba7349.

// Package deepgemm is Layer 4 for DeepGEMM's dense fp8 GEMM on sm_90 (fp8_gemm_nt with fp32 scales and
// the (1, 128, 128) recipe, which lands in sm90_fp8_gemm_1d2d): an open selector, the library's own
// layout heuristic ported exactly. Engine-neutral: vLLM and SGLang both call it.
package deepgemm

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
)

// Config is the layout get_best_config picks: the block (BK is always 128 for fp8), the cluster
// (multicast factor 2 along M or N, or none) and the pipeline's stage count.
type Config struct {
	BlockM, BlockN     int64
	ClusterM, ClusterN int64
	Stages             int64
	Swap               bool // the tensor core computes D^T (SM100 only)
}

// MathThreads is the math warp-groups' threads (sm90.hpp:192: 128 when block_m <= 64, else 256).
func (c Config) MathThreads() int64 {
	if c.BlockM <= 64 {
		return 128
	}
	return 256
}

// Integers of SM90ArchSpec.
const (
	smemCapacity  = 232448 // sm90.hpp:14
	maxStages     = 16     // sm90.hpp:149 kNumMaxStages
	BlockK        = 128    // sm90.hpp:60: 128 * 8 / 8 bits (fp8)
	wgmmaM        = 64     // sm90.hpp:214
	elemAB        = 1      // fp8 e4m3
	elemCD        = 2      // bf16 D (sm90_fp8_gemm_1d2d asserts bf16, no C)
	blockNEnd1D2D = 192    // sm90.hpp:49-52: "Register spills", Kernel1D2D
)

func cdiv(a, b int64) int64  { return (a + b - 1) / b }
func align(a, b int64) int64 { return cdiv(a, b) * b }

// layout is one candidate of get_layout_candidates.
type layout struct{ bm, bn, cm, cn int64 }

// candidates is get_layout_candidates (sm90.hpp:16-116) for a Normal GEMM, Kernel1D2D, bf16 D, m
// rows: cluster (1,1), (1,2), (2,1) (sm90.hpp:71-80, multicast enabled for Normal); block_m 64, 128,
// then 16 if m <= 16, 32 if m <= 32, then 256 for a non-fp32 D (sm90.hpp:23-30); block_n 16..192 step 16
// (sm90.hpp:39-55, block_n_multiple_of 1); the 1D2D unroll rule (sm90.hpp:83-85); one dim at most 128
// (sm90.hpp:94); swizzle 128 B for K-major fp8 A and B, never filtered; the stage filter
// (sm90.hpp:106-108).
func candidates(m, k, sms int64, dst []layout) []layout {
	bms := []int64{64, 128}
	if m <= 16 {
		bms = append(bms, 16)
	}
	if m <= 32 {
		bms = append(bms, 32)
	}
	bms = append(bms, 256)
	for cm := int64(1); cm <= 2; cm++ {
		for cn := int64(1); cn <= 2; cn++ {
			if cm*cn > 2 || sms%(cm*cn) != 0 {
				continue
			}
			for _, bm := range bms {
				for bn := int64(16); bn <= blockNEnd1D2D; bn += 16 {
					if bn > BlockK && bn%(bn-BlockK) != 0 && BlockK%(bn-BlockK) != 0 {
						continue
					}
					if bm > 128 && bn > 128 {
						continue
					}
					st := Stages(bm, bn, k)
					if st < 3 || (bm*bn < 128*192 && st < 4) {
						continue
					}
					dst = append(dst, layout{bm, bn, cm, cn})
				}
			}
		}
	}
	return dst
}

// Stages is get_pipeline_config's stage count for Kernel1D2D, Normal, bf16 D (sm90.hpp:148-187).
func Stages(bm, bn, k int64) int64 {
	smemCD := align(bm*bn*elemCD, 1024)
	barriers := int64(maxStages * 8 * 2)
	a, b := bm*BlockK*elemAB, bn*BlockK*elemAB
	sfa := align(bm*4, 128)
	uniform := int64(2)
	if BlockK%bn == 0 {
		uniform = 1
	}
	extraSFB := align(cdiv(k, BlockK)*4*uniform, 8)
	extra := smemCD + barriers + extraSFB
	return min((smemCapacity-extra)/(a+b+sfa), maxStages)
}

// cycles is get_layout_info's num_cycles (sm90.hpp:202-238), in the C++ arithmetic: the integer
// byte and cycle counts in int64, the wave efficiency in float32, and the int64 / float division in
// float32 truncated back to int64. Multicast with one wave scores the int64 maximum.
func cycles(l layout, m, n, k, sms int64) int64 { return groupedCycles(l, m, n, k, 1, sms) }

// groupedCycles is cycles over groups problems of m rows each (get_expected_num_groups).
func groupedCycles(l layout, m, n, k, groups, sms int64) int64 {
	blocks := cdiv(m, l.bm) * cdiv(n, l.bn) * groups
	waves := cdiv(blocks, sms)
	// sm90.hpp:212: int(min(64. * num_sms, 8e6 / 1.3e3)), 8e6 / 1.3e3 = 6153.8 truncated
	l2bw := min(64*sms, 8000000/1300)
	l1bw := 128 * sms
	l2ab := k * (l.bm/l.cn + l.bn/l.cm) * elemAB
	l1ab := k * (l.bm + l.bn) * elemAB
	l1tc := k*(max(wgmmaM, l.bm)+l.bn)*elemAB + l.bm*l.bn*elemCD
	cd := l.bm * l.bn * elemCD // no accumulation
	l2c := (l2ab + cd) * blocks / l2bw
	l1c := (l1ab + l1tc + cd) * blocks / l1bw
	we := float32(blocks) / float32(waves*sms)
	c := int64(float32(max(l1c, l2c)) / we)
	if l.cm*l.cn > 1 && waves <= 1 {
		return math.MaxInt64
	}
	return c
}

// SM90 is get_best_config (common.hpp:18-30) for D[m, n] = A[m, k] B[n, k]^T on sms SMs: the first
// candidate, replaced only by a strictly smaller cycle count, so ties keep the earliest. DeepGEMM
// reads the device's SM count unless set_num_sms is called (neither vLLM's fp8 linear nor SGLang's
// dense path calls it). n % 64 and k % 128 are the callers' preconditions
// (vllm/utils/deep_gemm.py:1175-1193@3b3ffc97).
func SM90(m, n, k, sms int64) (Config, error) {
	if m <= 0 || n <= 0 || k <= 0 || n%64 != 0 || k%BlockK != 0 || sms <= 0 || sms%2 != 0 {
		return Config{}, fmt.Errorf("deepgemm sm90: m %d, n %d, k %d on %d SMs (n %% 64, k %% 128, even SMs)", m, n, k, sms)
	}
	if m > smallestM {
		m = align(m, smallestM)
	}
	return choices.Get([4]int64{m, n, k, sms}, best)
}

// smallestM is the least block_m past the small-M candidates (m <= 32 adds 16 and 32). Above it every
// candidate's block_m is a multiple, and the heuristic reads m only as ⌈m / block_m⌉, so every m of
// one multiple of it has one configuration.
const smallestM = 64

// choices remembers SM90 by (m, n, k, sms), m rounded up as above: a weight's choices are at most a
// step's tokens over smallestM.
var choices memo.Shared[[4]int64, Config]

func best(q [4]int64) (Config, error) {
	m, n, k, sms := q[0], q[1], q[2], q[3]
	var buf [3 * 5 * 12]layout
	cs := candidates(m, k, sms, buf[:0])
	if len(cs) == 0 {
		return Config{}, fmt.Errorf("deepgemm sm90: no layout for k %d", k)
	}
	best, bestC := cs[0], cycles(cs[0], m, n, k, sms)
	for _, c := range cs[1:] {
		if v := cycles(c, m, n, k, sms); v < bestC {
			best, bestC = c, v
		}
	}
	return Config{BlockM: best.bm, BlockN: best.bn, ClusterM: best.cm, ClusterN: best.cn, Stages: Stages(best.bm, best.bn, k)}, nil
}
