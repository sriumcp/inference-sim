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
	"strings"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/ncclsel"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
)

const mib = 1 << 20

// limits are vLLM's all-reduce ceilings on one compute capability, in KiB by group; a group a table does not
// name never takes that path.
type limits struct {
	// fused is FlashInfer's all-reduce+RMSNorm fusion, oneShot the part of it that runs the one-shot kernel
	// (compilation/passes/fusion/allreduce_rms_fusion.py:66-107 at v0.22.0).
	fused, oneShot map[int64]int64
	// custom and symm are custom all-reduce's and torch symmetric memory's (device_communicators/
	// all_reduce_utils.py:31-71 at v0.22.0), multimem the groups torch runs multimem_all_reduce_ for (symm_mem.py:25-30).
	custom, symm map[int64]int64
	multimem     map[int64]bool
}

const kib, mibK = 1 << 10, 1 << 10

var (
	limits90 = limits{
		fused:    map[int64]int64{2: 64 * mibK, 4: 2 * mibK, 8: mibK / 2},
		oneShot:  map[int64]int64{2: 32 * mibK, 4: 2 * mibK, 8: mibK / 2},
		custom:   map[int64]int64{2: 64 * mibK, 4: 32 * mibK, 6: mibK / 2, 8: mibK / 4},
		symm:     map[int64]int64{2: 64 * mibK, 4: 32 * mibK, 6: 64 * mibK, 8: 64 * mibK},
		multimem: map[int64]bool{4: true, 6: true, 8: true},
	}
	limits100 = limits{
		fused:    map[int64]int64{2: 64 * mibK, 4: 32 * mibK, 8: mibK},
		oneShot:  map[int64]int64{2: 32 * mibK, 4: 4 * mibK, 8: mibK},
		custom:   map[int64]int64{2: 2 * mibK, 4: 2 * mibK, 6: mibK, 8: mibK},
		symm:     map[int64]int64{2: 8 * mibK, 4: 32 * mibK, 6: 128 * mibK, 8: 128 * mibK},
		multimem: map[int64]bool{6: true, 8: true},
	}
	limits103 = limits{
		fused:    map[int64]int64{2: 64 * mibK, 4: 64 * mibK, 8: 2 * mibK},
		oneShot:  map[int64]int64{2: 32 * mibK, 4: 4 * mibK, 8: 2 * mibK},
		custom:   map[int64]int64{2: 4 * mibK, 4: 4 * mibK, 6: 8 * mibK, 8: 4 * mibK},
		symm:     map[int64]int64{2: 4 * mibK, 4: 32 * mibK, 6: 32 * mibK, 8: 64 * mibK},
		multimem: map[int64]bool{6: true, 8: true},
	}
)

// limitsOf is the ceilings of a row's architecture; one vLLM has no table for takes sm_90's.
func limitsOf(arch string) *limits {
	switch {
	case strings.HasPrefix(arch, "sm_103"):
		return &limits103
	case strings.HasPrefix(arch, "sm_100"):
		return &limits100
	}
	return &limits90
}

// customMax is custom all-reduce's ceiling with symmetric memory up: min(table[n], 8 MiB)
// (custom_all_reduce.py:116-133 at v0.22.0).
func (l *limits) customMax(n int64) int64 { return min(l.custom[n]*kib, 8*mib) }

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

// Choose is CudaCommunicator.all_reduce's backend on architecture arch for S bytes of dtype over n ranks
// (cuda_communicator.py:399-483 @3b3ffc97): custom AR below its ceiling and 16-B aligned, torch
// symmetric memory for bf16 to its ceiling and 4-B aligned, else pynccl.
func Choose(arch string, S, n int64, dtype plan.Dtype) Backend {
	l := limitsOf(arch)
	if S < l.customMax(n) && S%customAlign == 0 {
		return Custom
	}
	if dtype == plan.DtypeBF16 && S%symmAlign == 0 && S <= l.symm[n]*kib {
		return Symm
	}
	return NCCL
}

// Fused is whether the fusion pass folds the all-reduce and the following add+RMSNorm into
// FlashInfer's kernel on architecture arch.
func Fused(arch string, S, n int64) bool { return n > 1 && S <= limitsOf(arch).fused[n]*kib }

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
	case norm && Fused(q.Row.Arch, S, n):
		f := facts.Instance{Kernel: coll.KernelFusedARNorm}
		if S > limitsOf(q.Row.Arch).oneShot[n]*kib {
			f.Algo = coll.AlgoTwoShot
		}
		return choice(f)
	}
	switch Choose(q.Row.Arch, S, n, s.In) {
	case Custom: // custom_all_reduce.cuh: 1-stage for 2 ranks or small messages
		a := coll.AlgoTwoStage
		if n == 2 || (n <= 4 && S < oneStageSmall4) || (n <= 8 && S < oneStageSmall8) {
			a = coll.AlgoOneStage
		}
		return choice(facts.Instance{Kernel: coll.KernelCustomAR, Algo: a})
	case Symm:
		if limitsOf(q.Row.Arch).multimem[n] {
			ctas := min(multimemMaxCTAs, max(1, (S/bf16ElementBytes+n*multimemPerCTA*multimemPerVec-1)/(n*multimemPerCTA*multimemPerVec)))
			return choice(facts.Instance{Kernel: coll.KernelSymmAR, Algo: coll.AlgoMultimem, Split: uint16(ctas)})
		}
		if q.Ctx.SMs < 1 || q.Ctx.SMs > 0xffff {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm all-reduce): %d SMs", q.Ctx.SMs)
		}
		return choice(facts.Instance{Kernel: coll.KernelSymmAR, Algo: coll.AlgoTwoShot, Split: uint16(q.Ctx.SMs)})
	}
	c, err := ncclsel.Rule(q, env)
	if err != nil {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm all-reduce): %w", err)
	}
	return c, nil
}

// Lamport's ceilings at 8 ranks: a rank's part of a gather, and the whole input of a reduce-scatter
// (custom_all_reduce.py max_mnnvl_all_gather_size, max_mnnvl_reduce_scatter_size@3b3ffc97). No other group is read.
const (
	lamportRanks      = 8
	lamportGatherMax  = 2 * mib
	lamportScatterMax = 16 * mib
)

// lamportRule is CudaCommunicator's all-gather and reduce-scatter where a model asks for vLLM's own first
// (custom_all_gather, custom_reduce_scatter, else pynccl): the kernels over multicast symmetric memory up to their ceilings,
// 16-byte aligned a rank, and NCCL's above.
func lamportRule(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
	s := &q.Desc.Shape
	n, S := int64(s.Coll.Group), s.Coll.Bytes
	if q.Desc.Kind != dispatch.ProblemCollective || s.Flags&(coll.FlagAllGather|coll.FlagReduceScatter) == 0 || n != lamportRanks || s.Coll.CrossesNodes {
		return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (vllm symmetric-memory exchange): only an all-gather or reduce-scatter over %d ranks of one node is modelled (kind %d, %d ranks)", lamportRanks, q.Desc.Kind, n)
	}
	part, limit := S/n, int64(lamportGatherMax)
	if s.Flags&coll.FlagReduceScatter != 0 {
		limit = lamportScatterMax / n
	}
	if part > 0 && part <= limit && part%customAlign == 0 {
		return choice(facts.Instance{Kernel: coll.KernelLamport})
	}
	return ncclsel.Rule(q, env)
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
			{Library: "vllm-csrc", Variant: "_C.mnnvl_lamport"}:         lamportRule,
		},
		ByKind: map[dispatch.ProblemKind]rules.Rule{dispatch.ProblemCollective: Rule},
	}
}
