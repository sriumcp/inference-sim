// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelPlannedMLA is FlashInfer's latent attention on compute capability 9 (BatchMLAPagedAttention on its FA3 path,
// include/flashinfer/attention/mla_hopper.cuh and scheduler.cuh MLAPlan at v0.7.6.post1), where each row lists the cached
// rows it reads: a persistent kernel, a program or a pair of them an SM, over a list of works the host balanced.
const KernelPlannedMLA facts.KernelID = 195

const (
	plannedTile  = 64 // cta_tile_q: a row's heads are packed as tokens and padded to it
	plannedPiece = 256
)

// PlannedLimit is the most cached rows of one work (MLAPlan's f of the mean load of a cluster).
func PlannedLimit(load int64) int64 {
	switch {
	case load <= 8:
		return 32
	case load <= 16:
		return 64
	case load <= 32:
		return 128
	case load <= 64:
		return 192
	}
	return cdiv(load, plannedPiece) * plannedPiece
}

// plannedLoad is the blocks of 64 cached rows and the works of the cluster that has most, where the heap gives n tiles of
// keys cached rows, cut at limit, to the least loaded of clusters; and the works in all.
func plannedLoad(n, keys, limit, clusters int64) (blocks, works, all int64) {
	if keys <= limit {
		works = cdiv(n, clusters)
		return works * cdiv(keys, fmlaBlock), works, n
	}
	whole, rest := n*(keys/limit), keys%limit
	works = cdiv(whole, clusters)
	blocks = works * cdiv(limit, fmlaBlock)
	if rest == 0 {
		return blocks, works, whole
	}
	all = whole + n
	if room := (works*clusters - whole) * (limit / rest); n > room { // the short ends that no idle cluster takes
		more := cdiv(n-room, clusters)
		blocks, works = blocks+more*cdiv(rest, fmlaBlock), works+more
	}
	return blocks, works, all
}

// PlannedMLA (KernelPlannedMLA). Shape: M rows, N the cached rows each reads, K the query's width, Groups the heads, Batch a
// cached row's bytes, Coll.Bytes the cached rows the launch reads that differ; FlagGraph.
func PlannedMLA(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	rows, keys, dqk, heads, record, distinct := s.M, s.N, s.K, s.Groups, s.Batch, s.Coll.Bytes
	if rows <= 0 || keys <= 0 || dqk < fmlaDV || heads <= 0 || record <= 0 || env == nil || env.SMs <= 1 {
		return dst, fmt.Errorf("planned latent attention: %d rows of %d cached ones, width %d, %d heads, %d bytes", rows, keys, dqk, heads, record)
	}
	pair := int64(1)
	if heads > plannedTile {
		pair = 2
	}
	clusters := int64(env.SMs) / pair
	tiles := rows * cdiv(heads, pair*plannedTile)
	limit := PlannedLimit(cdiv(tiles*keys, clusters))
	blocks, works, all := plannedLoad(tiles, keys, limit, clusters)
	w := motif.NewWork()
	w.Grid = float64(pair * min(all, clusters))
	w.Units = w.Grid
	load := float64(blocks)
	w.TCBF16 = float64(blocks * 2 * fmlaBlock * fmlaBlock * (dqk + fmlaDV))
	w.CC = float64(blocks * fmlaBlock * fmlaBlock * fmlaDecodeCC)
	w.SFU = float64(blocks * fmlaBlock * fmlaBlock)
	w.ILP = float64(dqk+fmlaDV) / float64(dqk+fmlaDV/2)
	w.UChain = load + float64(works) // the pipelines drain between two works
	gathered := tiles * keys * record
	w.HBM = float64(min(gathered, distinct*record) + rows*heads*(dqk+fmlaDV)*bf16Elem)
	if all > tiles { // the parts of a cut row, written and added up
		parts := all * pair * plannedTile * (fmlaDV + 1) * fp32Bytes
		w.HBM += float64(2 * parts)
		w.UGdep = 1
	}
	w.L2 = math.Max(float64(gathered), w.HBM)
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

const bf16Elem = 2

func init() { motifs.Register(KernelPlannedMLA, PlannedMLA) }
