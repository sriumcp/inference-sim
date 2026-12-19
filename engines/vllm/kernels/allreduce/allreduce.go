// Original to blis-vllm. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// Ports round 3's vLLM all-reduce backend choice at 3b3ffc97 (88021c79a): step/shared.py ar_norm,
// ar_choice, allreduce and breadth/lower_comm_misc.py ca_vllm_kernel, read at vLLM 3b3ffc97 and
// torch 2.14.0.

// Package allreduce is vLLM's all-reduce dispatch as Layer 4 rules: which kernel a hidden-state
// all-reduce runs by its size and group (FlashInfer's fused AR+RMSNorm under the fusion pass's
// ceiling, else CudaCommunicator's order: custom AR, torch symmetric memory, pynccl), and what
// each picks below that (custom AR's 1-stage/2-stage, symmetric memory's multimem/two-shot and its
// CTAs, NCCL's algorithm, protocol, channels and loops through ncclsel).
//
// A problem follows motif/coll's Shape convention. With coll.FlagNorm the residual add+RMSNorm
// follows the all-reduce and the fusion pass may fold it into FlashInfer's kernel; a group of one
// runs the norm alone.
package allreduce

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/ncclsel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

const mib = 1 << 20

// fusedMax is the FlashInfer AR+RMSNorm fusion's ceiling in bytes on sm90 by group
// (vllm/config/vllm.py:232-255,3017-3037; compilation/passes/fusion/allreduce_rms_fusion.py:996-1001,
// 1093-1105 @3b3ffc97). A group it does not name is never fused.
func fusedMax(n int64) int64 {
	switch n {
	case 2:
		return 64 * mib
	case 4:
		return 2 * mib
	case 8:
		return mib / 2
	}
	return 0
}

// customMax is custom AR's ceiling with symmetric memory up: min(table[n], 8 MiB)
// (device_communicators/custom_all_reduce.py:141,249-263, all_reduce_utils.py:31-37 @3b3ffc97).
func customMax(n int64) int64 {
	var t int64
	switch n {
	case 2:
		t = 64 * mib
	case 4:
		t = 32 * mib
	case 6:
		t = mib / 2
	case 8:
		t = mib / 4
	}
	return min(t, 8*mib)
}

// symmMax is torch symmetric memory's ceiling on sm90 (all_reduce_utils.py:58-64 @3b3ffc97).
func symmMax(n int64) int64 {
	switch n {
	case 2, 6, 8:
		return 64 * mib
	case 4:
		return 32 * mib
	}
	return 0
}

// multimem: groups torch runs multimem_all_reduce_ for on sm90 (symm_mem.py:25-29 @3b3ffc97).
func multimem(n int64) bool { return n == 4 || n == 6 || n == 8 }

// Launch constants of the kernels' host code (integers).
const (
	multimemMaxCTAs  = 8    // CUDASymmetricMemoryOps.cu multimem launch: <= 8 blocks
	multimemPerCTA   = 1024 // threads per block
	multimemPerVec   = 8    // bf16 elements per 16-B vector
	oneStageSmall4   = 512 << 10
	oneStageSmall8   = 256 << 10
	customAlign      = 16
	symmAlign        = 4
	bf16ElementBytes = 2
)

// Backend names a CudaCommunicator backend.
type Backend uint8

// The backends, in CudaCommunicator's order.
const (
	Custom Backend = iota
	Symm
	NCCL
)

// Choose is CudaCommunicator.all_reduce's backend for S bytes of dtype over n ranks
// (cuda_communicator.py:399-483 @3b3ffc97): custom AR below its ceiling and 16-B aligned, torch
// symmetric memory for bf16 to its ceiling and 4-B aligned, else pynccl.
func Choose(S, n int64, dtype plan.Dtype) Backend {
	if S < customMax(n) && S%customAlign == 0 {
		return Custom
	}
	if dtype == plan.DtypeBF16 && S%symmAlign == 0 && S <= symmMax(n) {
		return Symm
	}
	return NCCL
}

// Fused is whether the fusion pass folds the all-reduce and the following add+RMSNorm into
// FlashInfer's kernel.
func Fused(S, n int64) bool { return n > 1 && S <= fusedMax(n) }

// Rule is vLLM's all-reduce rule for a collective problem.
func Rule(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	if q.Desc.Kind != dispatch.ProblemCollective {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm all-reduce): problem kind %d is no collective", q.Desc.Kind)
	}
	if s.Flags&coll.FlagAllGather != 0 { // pynccl all_gather
		return ncclsel.Rule(q, env)
	}
	n, S := int64(s.Coll.Group), s.Coll.Bytes
	norm := s.Flags&coll.FlagNorm != 0
	switch {
	case n <= 1 && norm:
		return choice(facts.Instance{Kernel: coll.KernelAddRMSNorm})
	case n <= 1:
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm all-reduce): an all-reduce over %d ranks runs no kernel", n)
	case norm && Fused(S, n):
		return choice(facts.Instance{Kernel: coll.KernelFusedARNorm})
	}
	switch Choose(S, n, s.In) {
	case Custom: // custom_all_reduce.cuh: 1-stage for 2 ranks or small messages
		a := coll.AlgoTwoStage
		if n == 2 || (n <= 4 && S < oneStageSmall4) || (n <= 8 && S < oneStageSmall8) {
			a = coll.AlgoOneStage
		}
		return choice(facts.Instance{Kernel: coll.KernelCustomAR, Algo: a})
	case Symm:
		if multimem(n) {
			ctas := min(multimemMaxCTAs, max(1, (S/bf16ElementBytes+n*multimemPerCTA*multimemPerVec-1)/(n*multimemPerCTA*multimemPerVec)))
			return choice(facts.Instance{Kernel: coll.KernelSymmAR, Algo: coll.AlgoMultimem, Split: uint16(ctas)})
		}
		if q.Ctx.SMs < 1 || q.Ctx.SMs > 0xffff {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm all-reduce): %d SMs", q.Ctx.SMs)
		}
		return choice(facts.Instance{Kernel: coll.KernelSymmAR, Algo: coll.AlgoTwoShot, Split: uint16(q.Ctx.SMs)})
	}
	c, err := ncclsel.Choose(ncclsel.AllReduce, int(n), S, s.Flags&motifs.FlagGraph != 0)
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm all-reduce): %w", err)
	}
	inst, err := c.Instance()
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm all-reduce): %w", err)
	}
	return dispatch.NewKernelChoice(inst), nil
}

func choice(inst facts.Instance) (dispatch.KernelChoice, error) {
	return dispatch.NewKernelChoice(inst), nil
}

// Set is vLLM's all-reduce rules: the rows a hidden-state all-reduce runs on (custom AR, FlashInfer's
// fusion, torch symmetric memory) and any collective problem whose row has no rule of its own
// (a group of one: the add+RMSNorm alone). Compose it before ncclsel.Set.
func Set() rules.Set {
	return rules.Set{
		ByRow: map[rules.RowKey]rules.Rule{
			{Library: "vllm-csrc", Variant: "_C.custom_all_reduce"}:     Rule,
			{Library: "flashinfer", Variant: "trtllm_allreduce_fusion"}: Rule,
			{Library: "pytorch", Variant: "symmetric_memory"}:           Rule,
		},
		ByKind: map[dispatch.ProblemKind]rules.Rule{dispatch.ProblemCollective: Rule},
	}
}
