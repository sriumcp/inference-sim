// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).
// The small-M rule is recovered from the nvjet launches public profilers recorded under the pinned
// cuBLAS (substrate/registry/kernelfacts/candidates/cublas-13.4.0.1-nvjet.json.gz; the OperatorX
// H200 timelines, attrib/DECODE_GAP.md §16), not ported: cuBLAS is closed.

package cublas

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// Why small M is not the argmin at θ. At M <= 64 a bf16 GEMM streams its weights, and at θ every
// grid of more than a few CTAs reaches the HBM cap (bw_sm is 0.79 TB/s per SM, which
// COEFFICIENTS.md calls physically impossible, P7), so the argmin is indifferent to the CTA count
// and a split only adds its reduction launch: it never splits, and it runs ceil(N/64) CTAs. The
// pinned cuBLAS instead fills the SMs with split-K. Its nvjet kernels at small M have a token tile
// of M rounded up to 8, a weight tile of 64 to 512, one CTA per SM (168 registers x 384 threads),
// clusters of up to 4 CTAs along the weights, and as many K splits as the SMs hold while every
// split keeps more than 20 k-blocks. This rule is that heuristic, from the launches recorded for
// 1264 shapes at M <= 64 (testdata/nvjet_small_m.json.gz; DECODE_GAP.md §16): its grid is the
// recorded CTA count on 77% of the M <= 16 shapes and its split-K reduction runs when cuBLAS's did
// on 92%, against 13% and 73% for the round-3 argmin.

// SmallM is the largest M the nvjet small-M rule answers: the largest token tile of nvjetTiles.
const SmallM = 64

// nvjetTile is one nvjet configuration of the pinned cuBLAS's sm_90 bf16 (tst, TNT) family:
// the weight tile, the token tile and the pipeline stages, as the kernel name states them.
type nvjetTile struct{ W, T, Stages uint16 }

// nvjetTiles are the configurations with a token tile of 8 to 64 that the candidate set holds, by
// token tile and then weight tile, ascending (TestNvjetTilesAreInTheCandidateSet).
var nvjetTiles = [...]nvjetTile{
	{64, 8, 16}, {128, 8, 12}, {192, 8, 8}, {256, 8, 6}, {384, 8, 4}, {512, 8, 3},
	{64, 16, 16}, {128, 16, 11}, {192, 16, 8}, {256, 16, 6}, {384, 16, 4}, {512, 16, 3},
	{64, 24, 16}, {128, 24, 11}, {192, 24, 7}, {256, 24, 6}, {384, 24, 4}, {512, 24, 3},
	{64, 32, 16}, {128, 32, 10}, {192, 32, 7}, {256, 32, 5}, {384, 32, 4}, {512, 32, 3},
	{64, 40, 16}, {128, 40, 10}, {192, 40, 7}, {256, 40, 5}, {384, 40, 3}, {512, 40, 3},
	{64, 48, 15}, {128, 48, 9}, {192, 48, 7}, {256, 48, 5}, {384, 48, 3}, {512, 48, 3},
	{64, 56, 14}, {128, 56, 9}, {192, 56, 6}, {256, 56, 5}, {384, 56, 3}, {512, 56, 2},
	{64, 64, 13}, {128, 64, 8}, {192, 64, 6}, {256, 64, 5}, {320, 64, 4},
}

// The integers of the recovered heuristic (evidence: DECODE_GAP.md §16).
const (
	// tokenTileStep is the token tile's granularity: M rounds up to a multiple of 8.
	tokenTileStep = 8
	// minSplitKBlocks is the fewest k-blocks a K split keeps: the recorded splits keep 21.3 or
	// more, and every split that would keep 20 or fewer is absent.
	minSplitKBlocks = 21
	// maxCluster is the largest cluster along the weights at small M (4x1 or 2x1 or 1x1); a grid
	// of tiles rounds up to whole clusters.
	maxCluster = 4
	// nvjetConfig offsets the nvjet instances' Config past the round-3 space's indices.
	nvjetConfig = 1 << 12
)

// nvjetSmallM is the instance cuBLAS runs for an M x N x K bf16 GEMM with M in 1..SmallM on sms
// SMs: the token tile is M rounded up to 8; the weight tile is the smallest whose tiles fit on
// the SMs in one wave (else the largest, persistent); the tiles round up to whole clusters of up
// to 4; and K splits as many times as the SMs hold the split tiles while each split keeps at
// least minSplitKBlocks k-blocks.
func nvjetSmallM(m, n, k int64, sms int64) facts.Instance {
	m = max(m, 1) // M below 1 runs as 1 (gemm.Cublas)
	t := uint16(motifs.Cdiv(m, tokenTileStep) * tokenTileStep)
	first, last := -1, -1
	for i, c := range nvjetTiles {
		if c.T == t {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	pick, algo := last, gemm.AlgoPersistentGrid
	for i := first; i <= last; i++ {
		if motifs.Cdiv(n, int64(nvjetTiles[i].W))*motifs.Cdiv(m, int64(t)) <= sms {
			pick, algo = i, 0
			break
		}
	}
	c := nvjetTiles[pick]
	wt := motifs.Cdiv(n, int64(c.W))
	cl := int64(1)
	for cl*2 <= min(wt, maxCluster) {
		cl *= 2
	}
	grid := motifs.Cdiv(wt, cl) * cl * motifs.Cdiv(m, int64(t))
	split := int64(1)
	if grid < sms {
		split = max(1, min(motifs.Cdiv(k, gemm.BK)/minSplitKBlocks, sms/grid))
	}
	return facts.Instance{Kernel: gemm.KernelCublas, Config: facts.ConfigID(nvjetConfig + pick),
		Tile: [3]uint16{c.T, c.W, gemm.BK}, Stages: uint8(c.Stages), Split: uint16(split), Algo: algo | gemm.ClusterAlgo(cl)}
}
