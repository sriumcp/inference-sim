// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package dispatch

import (
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gate"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// tinyMostRows is the token rows of a block of tiny_gemm.py's form on the CUDA cores (_SIMT_MAX_M_TILE).
const tinyMostRows = 16

// tinyGEMM is tiny_gemm.py's choice for a gate of n experts over k: the form on the CUDA cores up to the rows where its work an
// output passes the other's fixed sum, by the file's own model (_mma_min_m).
func tinyGEMM(q *dispatch.Query) dispatch.KernelChoice {
	m, n, k, sms := max(q.Desc.Shape.M, 1), q.Desc.Shape.N, q.Desc.Shape.K, int64(q.Ctx.SMs)
	outs := tinyOutputs(n, k, sms)
	if q.Desc.Shape.Flags&gate.FlagTinyTensor != 0 && n%gate.TinyTileN == 0 && k%tinyChunk == 0 {
		row := motifs.Ratio(k*(4+outs), 128)
		if m >= max(2, int64(math.RoundToEven(1+motifs.Ratio(gate.TinyReduction, 1)/row))) {
			cluster, warps := tinySplit(n, k, sms)
			tiles := int64(4)
			if most := cdiv(k/tinyChunk, cluster*warps); most*2*16*2 <= 128 {
				tiles = 8
			}
			return dispatch.NewKernelChoice(facts.Instance{Kernel: gate.KernelTinyTensor, Warps: uint8(warps), Tile: [3]uint16{uint16(cluster), uint16(tiles * gate.TinyTileM), 0}})
		}
	}
	return dispatch.NewKernelChoice(facts.Instance{Kernel: gate.KernelTinyCores, Tile: [3]uint16{uint16(outs), tinyMostRows, 0}})
}

// tinyOutputs is the experts of a block (_simt_schedule): the fewest that fit the launch on the SMs at once.
func tinyOutputs(n, k, sms int64) int64 {
	last := int64(1)
	for d := int64(1); d <= min(n, k/16/tinyMostRows); d++ {
		if n%d != 0 {
			continue
		}
		if last = d; n/d <= sms {
			break
		}
	}
	return last
}

// tinyChunk is the elements of K a warp of the tensor form takes at a time (_MMA_CHUNK_K).
const tinyChunk = 64

// tinySplit is the blocks of a cluster and the warps of a block that share K (_mma_schedule): near two chunks a warp, then an even
// split, then a block an SM, then the most blocks, then the fewest warps. The clusters a GPU runs at once are taken as its SMs
// over a cluster's.
func tinySplit(n, k, sms int64) (cluster, warps int64) {
	tiles, chunks := n/gate.TinyTileN, k/tinyChunk
	best := [5]int64{math.MinInt64}
	for c := int64(1); c <= min(8, chunks); c++ {
		most := int64(8)
		if c <= 2 {
			most = 16
		}
		for w := int64(1); w <= most && c*w <= chunks; w++ {
			each := int64(1)
			if gate.TinyTileN*k/c*2 <= 32<<10 && w <= 8 {
				each = 2
			}
			if c > 1 && tiles > sms*each/c {
				continue
			}
			s := [5]int64{-abs(cdiv(chunks, c*w) - 2), one(chunks%(c*w) == 0), one(tiles*c <= sms), tiles * c, -w}
			if after(s, best) {
				best, cluster, warps = s, c, w
			}
		}
	}
	return cluster, warps
}

func after(a, b [5]int64) bool {
	for i := range a {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func cdiv(a, b int64) int64 { return (a + b - 1) / b }

func abs(a int64) int64 { return max(a, -a) }

func one(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
