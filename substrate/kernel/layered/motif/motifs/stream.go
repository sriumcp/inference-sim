// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). Ports step/recipes/vllm-0.35.0.py ew()
// (= step/shared.py ew), breadth/lower_attention.py kv_store and the recipe's async_h2d_inputs
// launch at 3b3ffc97 (round 3, 88021c79a).

package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// Launch configuration of the streaming kernels round 3 lowered (threads per CTA, elements per
// thread, CTAs per SM): integers, as the kernels' launch code states them.
const (
	streamThreads int64 = 256
	streamVec     int64 = 8
	smThreads     int64 = 2048 // resident threads per SM, compute capability 9.0
	maxCTAsPerSM  int64 = 32
)

// Pipelined states a TMA-pipelined main loop's serial path and memory-level parallelism on w
// (DECODE_GAP §18): the first MMA waits on the first stage's arrival (one dependent round trip),
// and the producer keeps stages k-blocks of stageBytes (this CTA's A and B shares) in flight. A
// kernel whose Layer 4 choice states no stage count (stages 0) states no in-flight limit.
func Pipelined(w *motif.Work, stages, stageBytes int64) {
	if !motif.SerialPath {
		return
	}
	w.Dep = 1
	if stages > 0 {
		w.InFlight = float64(stages * stageBytes)
	}
}

// ReduceRounds is the shared-memory rounds of a CTA-wide sum (cub BlockReduce, Triton tl.sum over
// warps): the warps' partials are written and the CTA synchronises, then one warp's total is
// written and the CTA synchronises again before every thread reads it.
const ReduceRounds = 2

// Stream is a streaming elementwise kernel (KernelStream). Shape: M elements, N bytes read, K
// bytes written, Batch CUDA-core operations and Groups SFU operations per element; FlagGraph.
// One CTA of 256 threads covers 2048 elements; the CTA count is the grid and the units.
func Stream(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	elems := max(s.M, 1)
	grid := max(Cdiv(elems, streamThreads*streamVec), 1)
	w := motif.NewWork()
	w.Grid, w.Units = float64(grid), float64(grid)
	w.Occ = float64(min(maxCTAsPerSM, smThreads/streamThreads))
	w.CC = float64(s.Batch*elems) / float64(grid)
	w.SFU = float64(s.Groups*elems) / float64(grid)
	w.HBM = float64(s.N + s.K)
	w.L2 = w.HBM
	w.Graph = Graph(&s)
	if motif.SerialPath && s.N > 0 && s.K > 0 {
		w.Dep = 1 // each store waits on its load
	}
	return append(dst, w), nil
}

// KVStore is reshape_and_cache_flash (KernelKVStore): one CTA per token scattering the new keys
// and values into the paged cache. Shape: M tokens, Groups KV heads, N head dim (keys and values
// alike), K the cache element bytes; Batch the host's framework operations riding on
// the launch, HostViews its bindings and HostFrames its Python frames (the eager split op's, 0 inside a graph); FlagGraph.
func KVStore(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.Groups <= 0 || s.N <= 0 || s.K <= 0 {
		return dst, fmt.Errorf("kv store: heads %d, head dim %d, element bytes %d", s.Groups, s.N, s.K)
	}
	tok := max(s.M, 1)
	thr := min(s.Groups*s.N, 512)
	elems := s.Groups * 2 * s.N
	w := motif.NewWork()
	w.Grid, w.Units = float64(tok), float64(tok)
	w.Occ = float64(min(maxCTAsPerSM, smThreads/max(thr, 32)))
	w.CC = float64(2 * elems)
	w.HBM = float64(tok * (elems*(2+s.K) + 8))
	w.L2 = w.HBM
	w.Dep = 2
	w.Graph = Graph(&s)
	w.HostOps = float64(s.Batch)
	w.HostViews = float64(s.HostViews)
	w.HostFrames = float64(s.HostFrames)
	return append(dst, w), nil
}

// H2D is the step's asynchronous host-to-device input copy (KernelH2D): one CTA, Shape M bytes
// over PCIe in one step, the same bytes written to HBM; never in a graph.
func H2D(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	w := motif.NewWork()
	w.Units = w.Grid
	w.PCIeBytes, w.PCIeSteps, w.HBM, w.L2 = float64(s.M), 1, float64(s.M), float64(s.M)
	w.Graph = Graph(&s)
	return append(dst, w), nil
}

func init() {
	Register(KernelStream, Stream)
	Register(KernelKVStore, KVStore)
	Register(KernelH2D, H2D)
}
