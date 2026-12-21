// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).
// Ports round 3's tensor-parallel q/k RMSNorm launches (step/shared.py qknorm_tp, 88021c79a) to
// motifs. Kernel sources at vLLM 3b3ffc97: the Lamport all-reduce + RMSNorm
// (csrc/minimax_reduce_rms_kernel.cu:650-806, built into _C_stable_libtorch, CMakeLists.txt:569-574)
// and the two Triton kernels of the fallback (vllm/model_executor/layers/minimax_rms_norm/
// rms_norm_tp.py:45-125,153-207: one program per token).

// Package norm is the per-token normalisation motif family (KernelIDs 61-62): kernels that run
// one CTA per token row. Counts only, no θ, no time.
package norm

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// The family's kernels.
const (
	// KernelLamportARRMS is minimax_allreduce_rms_qk: the q and k variance all-reduce over the
	// tensor-parallel group through Lamport buffers, and the norm, in one launch.
	KernelLamportARRMS facts.KernelID = 61
	// KernelRowNorm is a row kernel: one CTA per token row.
	KernelRowNorm facts.KernelID = 62
)

// Launch geometry round 3 states for these kernels (shared.qknorm_tp; guessed: the launchers'
// grid and block are not read there). The Lamport kernel at the pin sizes its grid by occupancy
// (minimax_reduce_rms_kernel.cu:653-666), a refinement that waits for its kernel rows.
const (
	lamportTokensPerCTA int64 = 4
	lamportOcc                = 4
	lamportCCPerElem    int64 = 6 // square, accumulate, scale, weight, convert, store per element
	rowOcc                    = 8
	varBytesPerToken    int64 = 8 // the fp32 [q, k] variance pair each rank contributes per token
	bf16                int64 = 2
)

// LamportARRMS (KernelLamportARRMS). Shape: M tokens, N the per-rank q+k width, Coll.Group the
// ranks; FlagGraph. Each CTA normalises lamportTokensPerCTA tokens; each rank reads and writes its
// q and k slices (bf16), writes its variance pair to every rank's Lamport buffer and reads all of
// them; (ranks-1) pairs per token cross NVLink in one step.
func LamportARRMS(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	t, w, n := max(s.M, 1), s.N, int64(s.Coll.Group)
	if w <= 0 || n < 2 {
		return dst, fmt.Errorf("lamport all-reduce rmsnorm: width %d over %d ranks", w, n)
	}
	grid := motifs.Cdiv(t, lamportTokensPerCTA)
	wk := motif.NewWork()
	wk.Grid, wk.Units = float64(grid), float64(grid)
	wk.Occ = lamportOcc
	wk.CC = float64(lamportCCPerElem * w * lamportTokensPerCTA)
	wk.HBM = float64(t*w*2*bf16 + n*t*varBytesPerToken)
	wk.L2 = wk.HBM
	wk.LinkBytes = float64((n - 1) * t * varBytesPerToken)
	wk.LinkSteps = 1
	wk.CommSMs = float64(min(int64(env.SMs), grid))
	wk.Graph = motifs.Graph(&s)
	return append(dst, wk), nil
}

// RowNorm (KernelRowNorm). Shape: M rows (one CTA each), N elements per row, Batch CUDA-core
// operations per element, K the launch's total HBM bytes; FlagGraph.
func RowNorm(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.N <= 0 || s.K < 0 {
		return dst, fmt.Errorf("row norm: width %d, bytes %d", s.N, s.K)
	}
	rows := max(s.M, 1)
	wk := motif.NewWork()
	wk.Grid, wk.Units = float64(rows), float64(rows)
	wk.Occ = rowOcc
	wk.CC = float64(s.Batch * s.N)
	wk.HBM, wk.L2 = float64(s.K), float64(s.K)
	wk.Graph = motifs.Graph(&s)
	if motif.SerialPath {
		// rms_norm_tp.py: the row's sum of squares waits on its load and is a CTA-wide sum.
		wk.Dep, wk.UChain = 1, motifs.ReduceRounds
	}
	return append(dst, wk), nil
}

func init() {
	motifs.Register(KernelLamportARRMS, LamportARRMS)
	motifs.Register(KernelRowNorm, RowNorm)
}
