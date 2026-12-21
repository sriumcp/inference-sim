// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).
// SGLang c4af57ff's hidden-state all-reduce, by size and group:
//
//   - with the residual add+RMSNorm after it, FlashInfer's trtllm all-reduce fusion for a step of at
//     most FUSE_ALLREDUCE_MAX_BATCH_SIZE (2048) tokens on sm90 with the fusion backend set and DP
//     attention off (layers/layer_boundary/residual/add_norm.py:141-161);
//   - else GroupCoordinator.all_reduce (distributed/parallel_state.py:710-806): the custom
//     all-reduce when should_custom_ar holds, else pynccl. On CUDA the custom all-reduce is the JIT
//     v2 (device_communicators/custom_all_reduce.py:385-410, SGLANG_OPT_USE_CUSTOM_ALL_REDUCE_V2
//     default on, environ.py:1779), whose workspace caps a message at
//     SGLANG_CUSTOM_ALL_REDUCE_V2_MAX_SIZE_KB, 16 MiB by default (environ.py:1784, 261-266;
//     custom_all_reduce_v2.py:97, 213-244), 16-byte multiples only (:434-447). Its algorithm on sm90
//     with 8 ranks is 1shot_push to 128 KiB, then 2shot_pull (configs/custom_all_reduce_v2.py:300-
//     350; custom_all_reduce_v2.py:137-152); the multicast form of 2shot_pull depends on the
//     process's multicast lease, which code cannot read, and is priced as the plain one
//     (kernels/BASIS.md). The motif prices 1shot_push and 2shot_pull as the one-stage and
//     two-stage custom all-reduce (motif/coll CustomAR).
package dispatch

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/coll"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

const (
	kib = 1 << 10
	mib = 1 << 20
	// fuseMaxTokens is FUSE_ALLREDUCE_MAX_BATCH_SIZE (add_norm.py:144).
	fuseMaxTokens = 2048
	// customMaxBytes is the v2 workspace cap (environ.py:1784, the non-K31 default 16·1024 KiB).
	customMaxBytes = 16 * mib
	customAlign    = 16
)

// oneShotPush is the sm90 table's 1shot_push threshold by group (configs/custom_all_reduce_v2.py:
// 300-350, graph and eager rows); a group the table does not name runs NCCL.
func oneShotPush(n int64, graph bool) (int64, bool) {
	type row struct{ graph, eager int64 }
	t := map[int64]row{2: {16 * mib, 32 * mib}, 3: {1280 * kib, 3 * mib}, 4: {384 * kib, 896 * kib},
		5: {192 * kib, 384 * kib}, 6: {128 * kib, 192 * kib}, 7: {128 * kib, 128 * kib}, 8: {128 * kib, 128 * kib}}
	r, ok := t[n]
	if !ok {
		return 0, false
	}
	if graph {
		return r.graph, true
	}
	return r.eager, true
}

// fusedAlgo is FlashInfer v0.7.4's own one-shot/two-shot choice for trtllm_allreduce_fusion, which
// SGLang calls with use_oneshot None (flashinfer/comm/trtllm_ar.py:854-872): one-shot while the
// Lamport communication size, tokens x hidden x 2 x ranks x element bytes = 2nS, is at most the
// world size's MiB threshold (_use_oneshot_heuristics, :717-730, a dict lookup that raises for a
// world size it does not name) and at most MAX_COMM_SIZE (:382, MAX_INT32 rounded down to 2 MiB);
// else two-shot, which needs more tokens than ranks.
func fusedAlgo(n, S, tokens int64) (uint8, error) {
	t := map[int64]int64{2: 512, 4: 64, 8: 42}
	mb, ok := t[n]
	if !ok {
		return 0, fmt.Errorf("layer 4 (sglang all-reduce): FlashInfer's fusion names no one-shot threshold for %d ranks", n)
	}
	comm := 2 * n * S
	if comm <= mb*mib && comm <= maxCommSize {
		return 0, nil
	}
	if tokens <= n {
		return 0, fmt.Errorf("layer 4 (sglang all-reduce): FlashInfer's two-shot fusion needs more than %d tokens, got %d", n, tokens)
	}
	return coll.AlgoTwoShot, nil
}

// maxCommSize is FlashInfer's MAX_COMM_SIZE (trtllm_ar.py:382).
const maxCommSize = 2147483647 &^ (1<<21 - 1)

// AllReduce is SGLang's rule for a hidden-state all-reduce problem (motif/coll's Shape: M the
// tokens, Coll.Bytes the message). fused says the entry's row is FlashInfer's fusion; nccl prices
// what pynccl runs.
func AllReduce(fused bool, nccl rules.Rule) rules.Rule {
	return func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
		s := &q.Desc.Shape
		if q.Desc.Kind != dispatch.ProblemCollective {
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang all-reduce): problem kind %d is no collective", q.Desc.Kind)
		}
		if s.Flags&(coll.FlagAllGather|coll.FlagReduceScatter) != 0 {
			// The attention-DP MAX_LEN gather and combine, all_gather_into_tensor and
			// reduce_scatter_tensor, run on pynccl (parallel_state.py:1156-1176, 1327-1385).
			return nccl(q, env)
		}
		n, S := int64(s.Coll.Group), s.Coll.Bytes
		norm := s.Flags&coll.FlagNorm != 0
		switch {
		case n <= 1 && norm:
			return dispatch.NewKernelChoice(facts.Instance{Kernel: coll.KernelAddRMSNorm}), nil
		case n <= 1:
			return dispatch.KernelChoice{}, fmt.Errorf("layer 4 (sglang all-reduce): an all-reduce over %d ranks runs no kernel", n)
		case fused && norm && s.M > 0 && s.M <= fuseMaxTokens:
			a, err := fusedAlgo(n, S, int64(s.M))
			if err != nil {
				return dispatch.KernelChoice{}, err
			}
			return dispatch.NewKernelChoice(facts.Instance{Kernel: coll.KernelFusedARNorm, Algo: a}), nil
		}
		one, ok := oneShotPush(n, s.Flags&motifs.FlagGraph != 0)
		if ok && S <= customMaxBytes && S%customAlign == 0 {
			a := coll.AlgoTwoStage
			if S <= one {
				a = coll.AlgoOneStage
			}
			return dispatch.NewKernelChoice(facts.Instance{Kernel: coll.KernelCustomAR, Algo: a}), nil
		}
		return nccl(q, env)
	}
}

// The all-reduce rows: FlashInfer's fusion and the in-tree JIT (the custom all-reduce v2; the row
// also runs SGLang's other JIT kernels, answered by kind in Set).
var (
	RowARFusion = rules.RowKey{Library: "flashinfer", Variant: "trtllm_allreduce_fusion[jit]"}
	RowJIT      = rules.RowKey{Library: "sglang", Variant: "jit.csrc[jit]"}
)
