// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package mla

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/csa"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelPlannedFA2 is FlashInfer's latent attention on its FA2 path (include/flashinfer/attention/mla.cuh
// BatchMLAPagedAttentionKernel, planned by scheduler.cuh MLAPlan; v0.7.4), the one its planned wrapper runs on compute
// capability 10 for a query and a cache handed over as split views (flashinfer/mla/_batch_mla/_wrapper.py: a flat plan's layouts
// are "split", which every other backend refuses).
//
// A persistent program an SM, or a pair of them, walks a list of works the host balanced: each a tile of 64 query rows (tokens
// times heads, packed) by a program against the cached rows up to its own, 64 at a time. Two warpgroups share a step's scores
// (QK_SHARD) and its sums, with mma.sync; the step after is the only one loading meanwhile (NUM_STAGES 2).
const KernelPlannedFA2 facts.KernelID = 230

const (
	fa2Tile     = 64 // CTA_TILE_Q and, where an SM has 221,696 bytes of shared memory, CTA_TILE_KV
	fa2Warps    = 8
	fa2StepBars = 5 // __syncthreads of a step: the wait, m's exchange, p's two sides, the next load
	fa2WorkBars = 4 // and of a work around its steps
	fa2Threads  = 2 // the query rows' side of an mma.sync is reused for a warp's two tiles of keys
	fa2ScoreCC  = 4 // operations a score, as the family's other kernels
)

// PlannedFA2 (KernelPlannedFA2). Shape as Absorbed: Batch requests, M query rows a request, K keys, N the latent width, Groups
// Hq<<16 | 1, In the cache type (bf16 alone: an fp8 cache takes other tiles and a repack), the rope dim in Flags; FlagGraph.
func PlannedFA2(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	hq, hk := heads(&s)
	dv, rope := s.N, Dim(&s)
	if hk != 1 || hq <= 0 || dv <= 0 || rope <= 0 || s.Batch <= 0 || s.M <= 0 || s.K < s.M || elemBytes(&s) != bf16 || env == nil || env.SMs <= 1 {
		return dst, fmt.Errorf("mla planned fa2: heads %d/%d, latent %d, rope %d, requests %d, queries %d, keys %d, cache %s", hq, hk, dv, rope, s.Batch, s.M, s.K, s.In)
	}
	pair := int64(1)
	if hq*s.M > fa2Tile {
		pair = 2
	}
	clusters := int64(env.SMs) / pair
	steps, works, total, tiles := fa2Schedule(s.Batch, s.M, s.K, hq, pair*fa2Tile, clusters)
	w := motif.NewWork()
	w.Grid, w.Occ = float64(pair*min(works, clusters)), 1
	w.Units = w.Grid
	dqk := dv + rope
	w.MMAV2 = 1
	w.TCBF16 = float64(steps) * float64(2*fa2Tile*fa2Tile*(dqk+dv))
	w.CC, w.SFU = float64(steps)*float64(fa2Tile*fa2Tile*fa2ScoreCC), float64(steps)*float64(fa2Tile*fa2Tile)
	// Shared memory read a step: each warp the queries it scores, each its keys and values.
	const warpRows = 16
	w.Smem = float64(steps) * float64(bf16*warpRows*fa2Warps*(dqk+fa2Threads*dqk+fa2Tile/warpRows*(dv/2+warpRows)))
	each := motifs.Cdiv(works, clusters)
	w.UChain = float64(fa2StepBars*steps + fa2WorkBars*each)
	w.UGdep = float64(each) // a work's first load
	queries := s.Batch * s.M * hq * dqk * bf16
	keys := s.Batch * s.K * dqk * bf16
	out := s.Batch * s.M * hq * dv * bf16
	w.HBM = float64(queries + keys + out)
	w.L2 = float64(queries+out) + float64(total*pair*fa2Tile*dqk*bf16)
	if works > tiles { // the parts of a cut tile, written and added up
		parts := works * pair * fa2Tile * (dv*bf16 + fp32)
		w.HBM += float64(2 * parts)
		w.L2 += float64(2 * parts)
		w.UGdep++
	}
	w.L2 = math.Max(w.L2, w.HBM)
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

// fa2Schedule is MLAPlan's schedule (scheduler.cuh): every tile of query rows, a request's last first, cut at the limit where its
// keys pass it, each work to the cluster with the least cost so far. It returns the 64-key steps of the busiest cluster, the
// works, the steps of all of them, and the tiles.
func fa2Schedule(requests, q, keys, heads, tile, clusters int64) (busiest, works, total, tiles int64) {
	perRequest := motifs.Cdiv(q*heads, tile)
	end := func(t int64) int64 { return min(keys, keys-q+motifs.Cdiv((t+1)*tile, heads)) }
	for t := range perRequest {
		total += end(t)
	}
	limit := csa.PlannedLimit(motifs.Cdiv(requests*total, clusters))
	type cluster struct{ cost, steps int64 }
	heap := make([]cluster, clusters) // the least cost first
	total = 0
	for range requests {
		for t := perRequest - 1; t >= 0; t-- {
			for left := end(t); left > 0; left -= limit {
				part := min(left, limit)
				c := heap[0]
				c.cost, c.steps = c.cost+2*tile+part, c.steps+motifs.Cdiv(part, fa2Tile)
				busiest, total, works = max(busiest, c.steps), total+motifs.Cdiv(part, fa2Tile), works+1
				at := 0
				for next := 1; next < len(heap); next = 2*at + 1 {
					if next+1 < len(heap) && heap[next+1].cost < heap[next].cost {
						next++
					}
					if heap[next].cost >= c.cost {
						break
					}
					heap[at], at = heap[next], next
				}
				heap[at] = c
			}
		}
	}
	return busiest, works, total, requests * perRequest
}

func init() { motifs.Register(KernelPlannedFA2, PlannedFA2) }
