package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// jitted is a Triton kernel as Triton 3.6.0 compiles it: the instructions of a warp, the clocks one warp's wait counts
// and scoreboards take beside its loads, and the loads it waits for one after another.
type jitted struct{ instructions, clocks, trips float64 }

const (
	jitThreads    = 128 // four warps
	jitResident   = 8   // blocks an SM holds
	gatherWorkers = 128 // NUM_WORKERS, cache_utils.py
)

// run states n passes of k by each of w's units, one after another, in a fraction of the steps.
func (k jitted) run(w *motif.Work, n, fraction float64, env *motif.Env) {
	n *= fraction
	w.Occ = jitResident
	w.CC = n * k.instructions * jitThreads
	w.Tail, w.TailTrips = n*k.clocks, n*k.trips
	if env != nil && env.Chip != nil {
		if major, ok := env.Chip.CapabilityMajor(); ok && major == 10 {
			w.Tail += w.TailTrips * halfFar
		}
	}
}

// tritonCompress is CompressStore's Triton kernel: a program a token, which returns at once unless the token ends a
// window. The step waits for one that does not, so what counts is whether any does (Shape.Coll.Bytes, float bits).
func tritonCompress(s *motif.Shape, coff int64, emit float64, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	k, ok := compressWindow[s.Groups]
	if !ok {
		return dst, fmt.Errorf("compress store: no Triton kernel at ratio %d", s.Groups)
	}
	chance := Float(s.Coll.Bytes)
	w := motif.NewWork()
	w.Grid = math.Max(emit, 1)
	w.Units = w.Grid
	k.run(&w, 1, chance, env)
	w.HBM = emit*float64(s.K+coff*s.Groups*s.N*8) + float64(max(s.M, 1)*16)
	w.L2 = w.HBM
	w.Graph = motifs.Graph(s)
	return append(dst, w), nil
}

// tritonGather is ChunkStream's Triton kernel for the cache's rows: 128 workers a request, each taking every 128th row, one
// row at a time. Shape as ChunkStream's, with Batch the requests of a chunk and Groups the rows a request gathers.
func tritonGather(s *motif.Shape, bytes float64, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.Batch <= 0 || s.Groups < 0 {
		return dst, fmt.Errorf("triton gather: requests %d, rows %d", s.Batch, s.Groups)
	}
	w := motif.NewWork()
	w.Grid = float64(s.Batch * gatherWorkers)
	w.Units = w.Grid
	gatherRow.run(&w, math.Ceil(float64(s.Groups)/gatherWorkers), 1, env)
	w.HBM, w.L2 = bytes, bytes
	w.Graph = motifs.Graph(s)
	for range s.M {
		dst = append(dst, w)
	}
	return dst, nil
}
