// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The Triton kernels of MiniMax-M3's block-sparse attention on compute capability 9.0 (vLLM 93d8f834 vllm/models/
// minimax_m3/common/ops/sparse_attn.py and index_topk.py), in the order of facts.BlockSparseCode. Shape: M the CTAs, K the
// loop steps they run together, Batch the bytes they read from the caches, Groups and N the instantiation
// (facts.BlockSparse), Wide[0] the steps of the CTA with most; FlagGraph.
const (
	KernelTritonAttend       facts.KernelID = 166
	KernelTritonAttendDecode facts.KernelID = 167
	KernelTritonAttendMerge  facts.KernelID = 168
	KernelTritonScore        facts.KernelID = 169
	KernelTritonScoreDecode  facts.KernelID = 170
	KernelTritonTopK         facts.KernelID = 171
	KernelTritonTopKPartial  facts.KernelID = 172
	KernelTritonTopKMerge    facts.KernelID = 173
)

// TritonTopKTile is the scores a step of the top-k kernels sorts (BLOCK_SIZE_K). Triton's autotuner picks it from at most
// six configurations by timing them; assumed here is the one that issues least where a step holds every score.
const TritonTopKTile = 64

// tritonLoads is what a kernel waits for: the dependent round trips outside its loop and in each step of it, and the bytes
// a step reads. A step reads the block's page, then its 128 keys (and values) of 128 bf16; the attention reads the
// block's index first.
type tritonLoads struct{ fixed, step, bytes int64 }

const (
	blockBytes = 128 * 128 * 2
	scoreBytes = 4
)

var tritonLoad = [...]tritonLoads{
	facts.CodeAttend:       {fixed: 2, step: 4, bytes: 2 * blockBytes},
	facts.CodeAttendDecode: {fixed: 1, step: 4, bytes: 2 * blockBytes},
	facts.CodeAttendMerge:  {fixed: 2},
	facts.CodeScore:        {fixed: 2, step: 2, bytes: blockBytes},
	facts.CodeScoreDecode:  {fixed: 2, step: 2, bytes: blockBytes},
	facts.CodeTopK:         {fixed: 1, step: 1, bytes: TritonTopKTile * scoreBytes},
	facts.CodeTopKPartial:  {fixed: 1, step: 1, bytes: TritonTopKTile * scoreBytes},
	facts.CodeTopKMerge:    {fixed: 1},
}

// The limits of an SM of compute capability 9.0 on its resident CTAs, and the shared memory each takes beyond its own.
const (
	smCTAs    = 32
	smThreads = 2048
	smRegs    = 65536
	smSmem    = 228 * 1024
	ctaSmem   = 1024
	lanes     = 32
	// issueOps is an issued instruction in operations per lane: the FP32 peak counts two per lane per cycle.
	issueOps = 2
)

// blockLoop is what a program with a loop does in steps steps: fixed outside it, one in the first and more in each later one.
func blockLoop(steps float64, fixed, one, more int64) float64 {
	first := min(steps, 1)
	return float64(fixed) + first*float64(one) + (steps-first)*float64(more)
}

// blockTriton is one launch of code. Every instruction a warp issues takes a slot of the SM's four schedulers, and no load
// is prefetched: a step waits for its own.
func blockTriton(code facts.BlockSparseCode) motifs.Func {
	return func(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
		k, err := facts.BlockSparse(code, s.Groups, s.N)
		if err != nil {
			return dst, err
		}
		if s.M <= 0 || s.K < 0 || env == nil || env.SMs <= 0 {
			return dst, fmt.Errorf("block-sparse Triton kernel %d: %d CTAs of %d steps", code, s.M, s.K)
		}
		w, ld, threads := motif.NewWork(), &tritonLoad[code], k.Warps*lanes
		units, steps := float64(s.M), float64(s.K)/float64(s.M)
		per := func(fixed, one, more int64) float64 { return blockLoop(steps, fixed, one, more) }
		w.Grid, w.Units = units, units
		w.Occ = float64(max(min(smCTAs, smThreads/threads, smRegs/(k.Regs*threads), smSmem/(k.Smem+ctaSmem)), 1))
		w.CC = float64(threads*issueOps) * per(k.Fixed, k.First, k.Step)
		w.UChain = per(k.FixedBars, k.FirstBars, k.StepBars)
		w.UGdep = per(ld.fixed, ld.step, ld.step)
		w.TCBF16, w.SFU, w.MMAV2 = float64(k.Tensor)*steps, float64(k.SFU*threads), float64(k.Sync)
		if k.First > 0 {
			w.SFU *= steps
			w.MemSerial = 1
		}
		w.HBM = float64(s.Batch)
		w.L2 = max(float64(s.K*ld.bytes), w.HBM)
		// The launch ends with its last CTA: the SMs' equal share, or the longest CTA where that is more.
		even := math.Ceil(units/(float64(env.SMs)*w.Occ)) * per(k.Fixed, k.First, k.Step)
		w.Skew = max(blockLoop(float64(s.Wide[0]), k.Fixed, k.First, k.Step)/even, 1)
		w.Graph = motifs.Graph(&s)
		return append(dst, w), nil
	}
}

func init() {
	for code := facts.CodeAttend; code <= facts.CodeTopKMerge; code++ {
		motifs.Register(KernelTritonAttend+facts.KernelID(code), blockTriton(code))
	}
}
