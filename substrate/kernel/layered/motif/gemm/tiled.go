// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 3).

package gemm

import (
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// tiled is a dense product on compute capability 10, whichever library compiled it: a block an SM holds one rows x cols
// tile, walks the depth 128 at a time and writes the tile out. A step is the longest of its product, its reads from
// shared memory and its reads from L2, where every SM reads its whole tile (a cluster's blocks do not halve them).
// tiles is the grid's blocks, flops the tensor pipe's operations a clock, num/den the bytes of an operand's number.
type tiled struct {
	tiles, rows, cols int64
	flops             float64
	num, den          int64
	pad               int64    // rows the tensor core computes where a tile has fewer (0: the tile's own)
	in                [2]int64 // the rows and columns the operands have; a tile is as wide as its columns at most
	static            bool     // the grid is the tiles: every tile starts a block (else the SMs' blocks take tile after tile)
	paired            bool     // two CTAs compute the tile's columns together, and each reads half of them
	slices            int64    // the blocks that share a tile's depth, where it is split (else 0)
	step, tail        float64  // clocks of the CUDA cores' own loop over a depth step and of the final stage, where counted
}

const (
	tiledDepth = 128
	tiledRows  = 128 // the rows of a tensor-core instruction
)

// tiledClocks is what the blocks cost an SM: its waves, its steps over the depth, what a step reads, and its clocks.
type tiledClocks struct{ waves, steps, load, body, tail float64 }

func (t *tiled) clocks(k, sms int64) (c tiledClocks) {
	slices := max(t.slices, 1)
	c.waves = float64(motifs.Cdiv(t.tiles*slices, sms))
	c.steps = c.waves * float64(motifs.Cdiv(k, tiledDepth*slices))
	cols := min(t.cols, t.in[1])
	if t.paired {
		cols = motifs.Cdiv(cols, 2)
	}
	// The copy engine works through a tile's every row, those below the operand's last included ("smaller block M can avoid
	// TMA L2 OOB bound", DeepGEMM csrc/jit_kernels/heuristics/sm100.hpp:63@a6b593d2): a product of 128-row tiles takes as
	// long for 1 row as for 128, and its time grows with the depth at this rate.
	c.load = float64((t.rows+cols)*tiledDepth*t.num) / float64(t.den)
	c.body = c.steps * max(float64(2*max(t.rows, t.pad)*t.cols*tiledDepth)/t.flops, c.load/trtform.SharedBytes, t.step)
	area := float64(t.rows * t.cols)
	c.tail = c.waves * max(area*trtform.TileElement, t.tail)
	// The block that writes a split tile adds the others' sums, 4 bytes each, out of its shared memory.
	c.tail += c.waves * float64(4*(slices-1)) * area / trtform.SharedBytes
	return c
}

func (t *tiled) work(m, n, k int64, env *motif.Env, s *motif.Shape) motif.Work {
	sms := int64(env.SMs)
	c := t.clocks(k, sms)
	w := motif.NewWork()
	w.Grid, w.Units, w.Occ, w.Graph = float64(sms), float64(sms), 1, motifs.Graph(s)
	w.Clocks = c.body
	w.Load, w.Fetches = c.steps*c.load, c.steps
	w.Tail = c.tail
	if t.static {
		// A wave is a block an SM: it is launched, fetches its arguments and first tile, and writes its last.
		w.Grid = float64(t.tiles * max(t.slices, 1))
		w.Units = w.Grid
		w.Clocks, w.Load, w.Fetches, w.Tail = w.Clocks/c.waves, w.Load/c.waves, w.Fetches/c.waves, w.Tail/c.waves
		w.UGdep = tiledTrips
	} else {
		w.Dep = tiledTrips
	}
	if t.slices > 1 {
		w.Dep++ // the sums cross to the cluster's block that writes them
	}
	w.HBM = float64((m+n)*k*t.num)/float64(t.den) + float64(m*n*outBytes)
	w.Products = float64(2*t.tiles*max(t.rows, t.pad)*t.cols*motifs.Cdiv(k, tiledDepth)*tiledDepth) * trtform.ProductFlops / t.flops
	return w
}

// tiledTrips is a block's dependent round trips: its arguments and scales, its first tile, its last write.
const tiledTrips = 3
