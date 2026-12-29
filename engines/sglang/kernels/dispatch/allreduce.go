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
//     custom_all_reduce_v2.py:97, 213-244), 16-byte multiples only (:434-447). It pushes small messages in one shot, on
//     Blackwell larger ones in two, and pulls the rest (configs/custom_all_reduce_v2.py). The multicast form of 2shot_pull
//     depends on the process's multicast lease, which code cannot read, and is priced as the plain one (kernels/BASIS.md).
//
// v2 became the default in SGLang v0.5.12; before it the custom all-reduce was the wheel's, vLLM's kernel, which opens and
// closes with a barrier. A row's version names the build whose choice it runs (ARWheel, ARTuned12, ARTuned16).
package dispatch

import (
	"fmt"
	"strings"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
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

// The versions a row states for an all-reduce of an older SGLang.
const (
	// ARWheel is sgl-kernel's CustomAllreduce, the default to v0.5.11.
	ARWheel = config.AllReduceWheel
	// ARTuned12 is v2 with the thresholds of v0.5.12 to v0.5.15 (THRESHOLD_2_SHOT_MAP, custom_all_reduce_v2.py:175-200).
	ARTuned12 = config.AllReduceV12
	// ARTuned16 is v2 with the thresholds of v0.5.16 to v0.5.22 (configs/custom_all_reduce_v2.py:113-165@v0.5.16).
	ARTuned16 = config.AllReduceV16
)

// pushMax is the most bytes v2 pushes in one shot and in two, for a CUDA graph and an eager call; a group no table names
// runs NCCL.
type pushMax struct{ graph, eager, two int64 }

var (
	push90 = map[int64]pushMax{2: {16 * mib, 32 * mib, 0}, 3: {1280 * kib, 3 * mib, 0}, 4: {384 * kib, 896 * kib, 0},
		5: {192 * kib, 384 * kib, 0}, 6: {128 * kib, 192 * kib, 0}, 7: {128 * kib, 128 * kib, 0}, 8: {128 * kib, 128 * kib, 0}}
	push100 = map[int64]pushMax{2: {8 * mib, 16 * mib, 0}, 3: {4 * mib, 8 * mib, 0}, 4: {640 * kib, 640 * kib, 8 * mib},
		5: {1536 * kib, 2 * mib, 0}, 6: {mib, 1280 * kib, 0}, 7: {640 * kib, mib, 0}, 8: {256 * kib, 256 * kib, 8 * mib}}
	push100v16 = map[int64]pushMax{2: {8 * mib, 16 * mib, 0}, 3: {4 * mib, 8 * mib, 0}, 4: {2304 * kib, 3 * mib, 0},
		5: {1536 * kib, 2 * mib, 0}, 6: {mib, 1280 * kib, 0}, 7: {640 * kib, mib, 0}, 8: {512 * kib, 768 * kib, 0}}
	push90v12 = map[int64]pushMax{2: {2 * mib, 2 * mib, 0}, 3: {512 * kib, 512 * kib, 0}, 4: {384 * kib, 384 * kib, 0},
		5: {256 * kib, 256 * kib, 0}, 6: {192 * kib, 192 * kib, 0}, 7: {192 * kib, 192 * kib, 0}, 8: {160 * kib, 160 * kib, 0}}
	push100v12 = map[int64]pushMax{2: {4 * mib, 4 * mib, 0}, 3: {4 * mib, 4 * mib, 0}, 4: {2 * mib, 2 * mib, 0},
		5: {2 * mib, 2 * mib, 0}, 6: {mib, mib, 0}, 7: {896 * kib, 896 * kib, 0}, 8: {720 * kib, 720 * kib, 0}}
)

// wheelMax and the one-stage bounds are the wheel's all-reduce's (custom_all_reduce.py max_size; custom_all_reduce.cuh).
const (
	wheelMax       = 8 * mib
	wheelOneStage4 = 512 * kib
	wheelOneStage8 = 256 * kib
)

// customAR is the algorithm of the custom all-reduce of S bytes over n ranks on row r, or false where NCCL runs instead.
func customAR(r facts.Row, n, S int64, graph bool) (uint8, bool) {
	if S%customAlign != 0 {
		return 0, false
	}
	if r.Version == ARWheel {
		if n != 2 && n != 4 && n != 6 && n != 8 || S >= wheelMax {
			return 0, false
		}
		if n == 2 || n <= 4 && S < wheelOneStage4 || S < wheelOneStage8 {
			return coll.AlgoOneStage, true
		}
		return coll.AlgoTwoStage, true
	}
	hopper := strings.HasPrefix(r.Arch, "sm_9")
	t := push100
	switch {
	case r.Version == ARTuned12 && hopper:
		t = push90v12
	case r.Version == ARTuned12:
		t = push100v12
	case hopper:
		t = push90
	case r.Version == ARTuned16:
		t = push100v16
	}
	m, ok := t[n]
	if !ok || S > customMaxBytes {
		return 0, false
	}
	one := m.eager
	if graph {
		one = m.graph
	}
	switch {
	case S <= one:
		return coll.AlgoPushOneShot, true
	case S <= m.two:
		return coll.AlgoPushTwoShot, true
	}
	return coll.AlgoPullTwoShot, true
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
		if s.K > 0 {
			return convolved(q)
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
		if a, ok := customAR(q.Row, n, S, s.Flags&motifs.FlagGraph != 0); ok {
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
