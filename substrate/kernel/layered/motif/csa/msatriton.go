// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// The Triton kernels of MiniMax-M3's block-sparse attention (vLLM 93d8f834 vllm/models/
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

// FlagLinked marks a launch its launcher makes dependent on the kernel before it (motif.Work.Linked).
const FlagLinked = 1 << 9

// TritonTopKTile is the scores a step of the top-k kernels sorts (BLOCK_SIZE_K). Triton's autotuner picks it from at most
// six configurations by timing them; assumed here is the one that issues least where a step holds every score.
const TritonTopKTile = 64

const (
	blockBytes = 128 * 128 * 2
	scoreBytes = 4
)

// stepLoads is the bytes a step of each kernel reads: a block's 128 keys (and values) of 128 bf16, or the scores it sorts.
var stepLoads = [...]float64{
	facts.CodeAttend:       2 * blockBytes,
	facts.CodeAttendDecode: 2 * blockBytes,
	facts.CodeAttendMerge:  0,
	facts.CodeScore:        blockBytes,
	facts.CodeScoreDecode:  blockBytes,
	facts.CodeTopK:         TritonTopKTile * scoreBytes,
	facts.CodeTopKPartial:  TritonTopKTile * scoreBytes,
	facts.CodeTopKMerge:    0,
}

// The limits of an SM on its resident CTAs, and the shared memory each takes beyond its own.
const (
	smCTAs    = 32
	smThreads = 2048
	smRegs    = 65536
	smSmem    = 228 * 1024
	ctaSmem   = 1024
	lanes     = 32
)

// blockLoop is what a program with a loop does in steps steps: fixed outside it, one in the first and more in each later one.
func blockLoop(steps float64, fixed, one, more int64) float64 {
	first := min(steps, 1)
	return float64(fixed) + first*float64(one) + (steps-first)*float64(more)
}

// blockTriton is one launch of code: an SM takes the longer of the dependent chains of the programs it holds, once for each
// time it fills and the last time that of the program with most steps, and of all of its programs' issue slots.
func blockTriton(code facts.BlockSparseCode) motifs.Func {
	return func(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
		if env == nil || env.Chip == nil {
			return dst, fmt.Errorf("block-sparse Triton kernel %d: no chip", code)
		}
		major, ok := env.Chip.CapabilityMajor()
		cc10 := ok && major == 10
		k, err := facts.BlockSparse(code, s.Groups, s.N, cc10)
		if err != nil {
			return dst, err
		}
		if s.M <= 0 || s.K < 0 || env.SMs <= 0 {
			return dst, fmt.Errorf("block-sparse Triton kernel %d: %d CTAs of %d steps", code, s.M, s.K)
		}
		threads := k.Warps * lanes
		held := float64(max(min(smCTAs, smThreads/threads, smRegs/(k.Regs*threads), smSmem/(k.Smem+ctaSmem)), 1))
		each, steps := math.Ceil(float64(s.M)/float64(env.SMs)), float64(s.K)/float64(s.M)
		wait := float64(k.Products) * trtform.ProductLatency
		if cc10 {
			wait += trtform.FarDie
		}
		chain := func(steps float64) float64 {
			return blockLoop(steps, k.Chain, k.FirstChain, k.StepChain) + max(steps, 1)*wait
		}
		bits := int64(16)
		if code == facts.CodeAttendDecode && s.N == facts.CacheFP8 || s.N&facts.IndexFP8 != 0 {
			bits = 8
		}
		load := stepLoads[code] * motifs.Ratio(bits, 16)
		fills := math.Ceil(each / held)
		w := motif.NewWork()
		w.Grid, w.Occ = float64(min(s.M, int64(env.SMs))), 1
		w.Units = w.Grid * fills // a wave is what the SMs hold together
		w.HBM = float64(s.Batch)
		w.L2 = max(float64(s.K)*load, w.HBM)
		w.Graph, w.Linked = motifs.Graph(&s), s.Flags&FlagLinked != 0
		long := (fills-1)*chain(steps) + chain(max(float64(s.Wide[0]), steps))
		if issue := each * blockLoop(steps, k.Issue, k.FirstIssue, k.StepIssue); issue > long {
			w.Clocks = issue / fills
		} else {
			w.Tail, w.TailLoad = long/fills, min(each, held)*steps*load
		}
		return append(dst, w), nil
	}
}

func init() {
	for code := facts.CodeAttend; code <= facts.CodeTopKMerge; code++ {
		motifs.Register(KernelTritonAttend+facts.KernelID(code), blockTriton(code))
	}
}
