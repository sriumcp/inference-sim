// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package csa

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelTopKSampled is FlashInfer's top-k under a sampled threshold (gvr_2, flashinfer/topk_varlen/kernels/gvr2_topk_decode.py
// and gvr2_topk_host.py at v0.7.6.post1): the programs of a row sample it, set a ladder of thresholds from the sample's
// histogram, and read it once, keeping what passes the ladder, from which they rank the k best.
const KernelTopKSampled facts.KernelID = 190

// What the kernel does with a score, a sample and a candidate, and its histogram.
const (
	sampledScoreOps     = 6   // the ordered key, two thresholds, the bin, its count and the slab's cursor
	sampledCandidateOps = 8   // a candidate's bin, its rank in the bin and its store
	sampledBins         = 256 // SNB
	sampledTrips        = 2   // the sample, then the row, whose thresholds the sample sets
	sampledFewRows      = 148 // at most these programs: one an SM
	sampledMidRows      = 296 // two of 512 threads; four of 256 above
	sampledAimNum       = 3   // the candidates kept, three halves of k (route_streaming's aim)
	sampledAimDen       = 2   //
	sampledLeast        = 256 // the fewest elements sampled
	sampledFactor       = 32  // else this many of every aim's worth of the row (sfac)
)

// TopKSampled (KernelTopKSampled). Shape: M rows, N top-k, Batch each row's length (float bits), Groups the programs a row is
// split over; FlagGraph. A row no longer than the top-k only writes its indices.
func TopKSampled(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	rows, k, parts, l := s.M, s.N, max(s.Groups, 1), Float(s.Batch)
	if rows <= 0 || k <= 0 || !(l > 0) {
		return dst, fmt.Errorf("sampled top-k: rows %d, top-k %d, length %g", rows, k, l)
	}
	var scoreOps, candidateOps, factor, least, bins, trips, width int64 = sampledScoreOps, sampledCandidateOps, sampledFactor, sampledLeast, sampledBins, sampledTrips, fp32Bytes
	w := motif.NewWork()
	programs := rows * parts
	w.Grid, w.Units = float64(programs), float64(programs)
	switch {
	case programs <= sampledFewRows:
		w.Occ = 1
	case programs <= sampledMidRows:
		w.Occ = 2
	default:
		w.Occ = 4
	}
	out := float64(rows * k * fp32Bytes)
	if l <= float64(k) {
		w.CC, w.HBM, w.L2, w.Dep = float64(k), out, out, 1
	} else {
		aim := float64(k * sampledAimNum / sampledAimDen)
		sample := math.Min(math.Max(float64(factor)*l/aim, float64(least)), l)
		each := ((l+sample)*float64(scoreOps) + math.Min(l, aim)*float64(candidateOps)) / float64(parts)
		w.CC = each + float64(bins*trips)
		w.HBM = float64(rows*width)*l + out
		w.L2 = w.HBM + float64(rows*width)*sample
		w.Dep = float64(trips)
	}
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

func init() { motifs.Register(KernelTopKSampled, TopKSampled) }
