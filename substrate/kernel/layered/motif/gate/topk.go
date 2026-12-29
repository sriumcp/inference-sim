// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package gate

import (
	"fmt"
	"math/bits"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// KernelRowTopK is torch.topk over short rows: gatherTopK (aten/src/ATen/native/cuda/TensorTopK.cu sbtopk@pytorch v2.14.1),
// which a CUDA build runs at every size (TensorTopK.cpp should_use_sort).
const KernelRowTopK facts.KernelID = 241

// One block of up to 1024 threads takes a row. radixSelect (SortingRadixSelect.cuh) narrows the k-th score two bits a pass, each
// pass reading the whole row and counting four digits by warp votes between three barriers, until one score is left: the sign
// and exponent, then as many bits as tell the row's scores apart. It then finds that score, and two more passes gather the
// scores above it and equal to it, each behind a block-wide scan.
const (
	topKThreads            int64 = 1024
	topKRadixBits                = 2
	topKExponent                 = 9  // the sign and exponent bits of an fp32
	topKCountOps           int64 = 20 // of a score in a pass: the ordered key, the match, the digit, four votes, counts and sums
	topKGatherOps          int64 = 8  // of a score in a later pass: the ordered key, the comparison, the scan
	topKPassBars           int64 = 3
	topKLaterPasses        int64 = 3 // the search for the score, the two gathers
	topKLaterBars          int64 = 3 + 2*2
	topKIndex              int64 = 8 // bytes of an index
	smThreads, maxCTAsOfSM int64 = 2048, 32
)

// RowTopK (KernelRowTopK). Shape: M rows, N scores of a row, Batch the k; FlagGraph. The row stays in L1 after the first pass.
func RowTopK(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, _ *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	rows, n, k := max(s.M, 1), s.N, s.Batch
	if n <= 0 || k <= 0 || k > n || n > topKThreads {
		return dst, fmt.Errorf("row top-k: %d of %d scores (one block's threads take a row of at most %d)", k, n, topKThreads)
	}
	threads := motifs.Cdiv(n, 32) * 32
	passes := motifs.Cdiv(topKExponent+int64(bits.Len64(uint64(n-1))), topKRadixBits)
	w := motif.NewWork()
	w.Grid, w.Units = float64(rows), float64(rows)
	w.Occ = float64(min(smThreads/threads, maxCTAsOfSM))
	w.CC = float64(n * (passes*topKCountOps + topKLaterPasses*topKGatherOps))
	w.HBM = float64(rows * (n*fp32 + k*(fp32+topKIndex)))
	w.L2 = w.HBM
	w.UChain, w.UGdep = float64(passes*topKPassBars+topKLaterBars), 1
	w.Graph = motifs.Graph(&s)
	return append(dst, w), nil
}

func init() { motifs.Register(KernelRowTopK, RowTopK) }
