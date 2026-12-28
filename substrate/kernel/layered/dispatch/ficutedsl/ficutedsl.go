// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).

// Package ficutedsl is Layer 4 for FlashInfer's CuTe DSL NVFP4 and MXFP8 linear on compute capability 10: the library's
// own tile rule in each of its releases, ported from gemm/kernels/utils.py (_compute_tactic_for_m,
// _select_sm100_mm_fp4_cute_dsl_tactic), and the choice its autotuner has for MXFP8 (gemm_base.py, CuteDSLMxfp8GemmRunner).
// Engine-neutral: vLLM and SGLang both call it.
package ficutedsl

import (
	"fmt"
	"math"
	"math/bits"
	"regexp"

	"golang.org/x/mod/semver"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// Tile is a layout: the rows and columns of a block's output tile, how many blocks along the columns share a cluster, and
// whether the operands are swapped, so that the rows are the output features.
type Tile struct {
	Rows, Cols, ClusterCols int64
	Swap                    bool
}

// candidate is a tile the rule may choose, and its speed at each depth class where the whole launch is full of such tiles.
type candidate struct {
	rows, cols int64
	speed      [3]float64
}

// The depth classes, by which a large tile is marked down.
const (
	deep = iota
	middling
	flat
)

var candidates = func() (cs [11]candidate) {
	for i, c := range [len(cs)][2]int64{{128, 8}, {128, 16}, {128, 32}, {128, 64}, {256, 64}, {128, 128}, {256, 128}, {128, 192}, {256, 192}, {128, 256}, {256, 256}} {
		cs[i].rows, cs[i].cols = c[0], c[1]
		for class, large := range [...]int64{deep: 10, middling: 8, flat: 5} { // tenths of a large tile's score that count
			share, area := int64(10), c[0]*c[1]
			if area > unit*unit {
				share = large
			}
			cs[i].speed[class] = float64(share) * math.Sqrt(float64(area)) * math.Sqrt(math.Sqrt(float64(min(c[0], c[1]))/float64(max(c[0], c[1]))))
		}
	}
	return cs
}()

const (
	align       = 8
	swapMin     = 8 // up to 0.6.13, m from here to swapMax swaps the operands, where it is a multiple of align
	swapMax     = 16
	swapNextMax = 32 // from 0.6.14, m up to here swaps them whatever it is
	maxCols     = 256
	fullCols    = 64 // a narrower tile only covers all the columns
	maxBucket   = 4096
	unit        = 128  // the default tile, and the rows an SM holds
	shallow     = 1024 // the last flat depth, and the last middling one
	lessShallow = 2048
	wideCols    = 10 // more blocks than this along the columns always cluster by four
)

// Build is what a FlashInfer release does with that linear.
type Build struct {
	rule pick
	// linked: the product is a dependent launch behind the quantization, as the CuTe DSL one is
	// (gemm/kernels/dense_blockscaled_gemm_sm100.py, use_pdl) and the CUTLASS one is not (fp4_gemm_cutlass.cu and
	// fp8_gemm_cutlass.cu launch no dependents).
	linked bool
	// anyRows: the operands swap whatever the tokens. Up to 0.6.13 only a multiple of 8 of them could be the columns.
	anyRows bool
	// split: MXFP8 has the product split over the depth (gemm/kernels/dense_blockscaled_gemm_sm100_splitk.py).
	split bool
}

// pick is a release's tile rule for D[m, n] = A[m, k] B[k, n] on sms SMs.
type pick func(m, n, k, sms int64) Tile

// Cutlass names FlashInfer's CUTLASS build of the linear, which the engines' older releases ran.
const Cutlass = "cutlass"

// builds are the releases that differ from the one the engines pin, by the version an engine's row states: the last release that
// does so.
var builds = map[string]Build{
	Cutlass:  {rule: pickLast(0)},
	"0.6.12": {rule: pickLast(fullCols), linked: true},
	"0.6.13": {rule: pickLast(0), linked: true},
	"0.6.14": {rule: pickNext, linked: true, anyRows: true},
	"0.6.15": {rule: pickNext, linked: true, anyRows: true, split: true},
}

var pinned = Build{rule: pickScored, linked: true, anyRows: true, split: true}

// release is the three numbers a version leads with; what follows them, as .post1, is no semantic version.
var release = regexp.MustCompile(`^\d+\.\d+\.\d+`)

// pinnedFrom is the first release that runs the rule of the ones the engines pin.
const pinnedFrom = "0.6.16"

// AtLeast is whether version is first or a later release; Cutlass is none.
func AtLeast(version, first string) bool {
	return semver.Compare("v"+release.FindString(version), "v"+first) >= 0
}

// BuildOf is the build an engine's row states, which a release from pinnedFrom on shares with the engines' pins.
func BuildOf(version string) (Build, error) {
	b, ok := builds[version]
	if !ok && AtLeast(version, pinnedFrom) {
		return pinned, nil
	}
	if !ok {
		return b, fmt.Errorf("layer 4 (flashinfer gemm): no tile rule is recorded for the build %q", version)
	}
	return b, nil
}

// pickLast is the rule up to 0.6.13: it chooses by m's largest power of two, and swaps the operands where m is a multiple of 8
// from 8 to 16. narrowest is the narrowest tile the release has.
func pickLast(narrowest int64) pick {
	return func(m, n, k, sms int64) Tile {
		aligned := m%align == 0
		m = min(int64(1)<<(bits.Len64(uint64(max(m, 1)))-1), maxBucket)
		return best(m, n, k, sms, narrowest, aligned && (m >= swapMin && m <= swapMax && n > m || n%align != 0))
	}
}

// pickNext is the rule of 0.6.14 and 0.6.15: it chooses by the next power of two, and swaps the operands up to 32 tokens.
func pickNext(m, n, k, sms int64) Tile {
	m = nextBucket(m)
	return best(m, n, k, sms, 0, swaps(m, n))
}

func nextBucket(m int64) int64 {
	return min(int64(1)<<bits.Len64(uint64(max(m, 1)-1)), maxBucket)
}

func swaps(m, n int64) bool { return n%align == 0 && m <= swapNextMax && n > m }

// best is the tile of the highest score up to 0.6.15.
func best(m, n, k, sms, narrowest int64, swap bool) Tile {
	pm, pn := m, n
	if swap {
		pm, pn = n, m
	}
	class := deep
	switch {
	case k <= shallow:
		class = flat
	case k <= lessShallow:
		class = middling
	}
	t, high := Tile{Rows: unit, Cols: unit, ClusterCols: 1, Swap: swap}, 0.0
	for i := range candidates {
		c := &candidates[i]
		if c.cols < narrowest || c.cols < fullCols && pn > c.cols {
			continue
		}
		cols := (pn + c.cols - 1) / c.cols
		blocks := (pm + c.rows - 1) / c.rows * cols
		waves := (blocks + sms - 1) / sms
		score := float64(pm*blocks) * (float64(pn) / float64(cols*c.cols) * c.speed[class]) / float64(c.rows*waves*sms)
		if score > high {
			high, t.Rows, t.Cols = score, c.rows, c.cols
		}
	}
	if cols := (pn + t.Cols - 1) / t.Cols; pm <= t.Rows {
		switch {
		case cols%4 == 0 || cols > wideCols:
			t.ClusterCols = 4
		case cols%2 == 0:
			t.ClusterCols = 2
		}
	}
	return t
}

// pickScored is the rule from 0.6.16 on (_score_sm100_mm_fp4_tactic): the tile, cluster and order of the operands of the highest
// score together, by the next power of two of m.
func pickScored(m, n, k, sms int64) Tile {
	m = nextBucket(m)
	rule, t, high := swaps(m, n), Tile{}, -1.0
	for i := range candidates {
		c := &candidates[i]
		speed := math.Sqrt(float64(c.cols) / maxCols)
		if c.cols > unit {
			switch {
			case k <= shallow:
				speed *= 0.50
			case k <= lessShallow:
				speed *= 0.80
			}
		}
		for _, clusterRows := range [...]int64{1, 2, 4} {
			if c.rows > unit && clusterRows < 2 {
				continue // two SMs compute a tile of 256 rows, in one cluster
			}
			for _, clusterCols := range [...]int64{1, 2, 4} {
				if c.cols < fullCols && clusterCols > 1 {
					continue
				}
				for _, swap := range [...]bool{false, true} {
					pm, pn := m, n
					if swap {
						pm, pn = n, m
					}
					if swap && n%align != 0 || c.cols < fullCols && pn > c.cols {
						continue
					}
					rows, cols := (pm+c.rows-1)/c.rows, (pn+c.cols-1)/c.cols
					blocks := roundUp(rows*c.rows/unit, clusterRows) * roundUp(cols, clusterCols)
					score := float64(pm) / float64(rows*c.rows) * (float64(pn) / float64(cols*c.cols)) * speed / float64((blocks+sms-1)/sms*c.cols)
					if c.rows > unit {
						score *= 1.05
					}
					if pm > c.rows {
						score *= halvings(0.95, clusterCols) * halvings(0.99, clusterRows)
					}
					if swap != rule {
						score *= 0.95
					}
					if score > high {
						high, t = score, Tile{Rows: c.rows, Cols: c.cols, ClusterCols: clusterCols, Swap: swap}
					}
				}
			}
		}
	}
	return t
}

func roundUp(a, b int64) int64 { return (a + b - 1) / b * b }

// halvings is f to the power of log2(n), for a cluster of 1, 2 or 4.
func halvings(f float64, n int64) float64 {
	p := 1.0
	for ; n > 1; n /= 2 {
		p *= f
	}
	return p
}

// tuned is the autotuner's choice for MXFP8, which times every tile at engine start-up and keeps the fastest: here the one that
// takes the fewest clocks (gemm.TileClocks). slices is the parts of the depth, 1 where the product is whole.
func (b *Build) tuned(m, n, k, sms int64) (t Tile, slices int64) {
	least := math.Inf(1)
	try := func(c *candidate, swap bool, s int64) {
		pm, pn := m, n
		if swap {
			pm, pn = n, m
		}
		if c.cols < fullCols && pn > c.cols {
			return
		}
		if x := gemm.TileClocks(pm, pn, k, c.rows, c.cols, s, sms); x < least {
			least, slices, t = x, s, Tile{Rows: c.rows, Cols: c.cols, ClusterCols: 1, Swap: swap}
		}
	}
	for i := range candidates {
		try(&candidates[i], false, 1)
		if n%align == 0 && (b.anyRows || m%align == 0) {
			try(&candidates[i], true, 1)
		}
	}
	if b.split && m <= swapNextMax {
		for i := range candidates {
			if c := &candidates[i]; c.rows == unit && c.cols == max(nextBucket(m), align) {
				for _, s := range [...]int64{2, 4} {
					if k%(unit*s) == 0 {
						try(c, true, s)
					}
				}
			}
		}
	}
	return t, slices
}

// Choice is the instance of that linear for a GEMM problem in an engine that runs FlashInfer's autotuner at start-up. The
// autotuner's own pick matters for MXFP8 alone, whose untuned default is no rule but one tile; NVFP4's rule is what its tuner
// comes to.
func Choice(s *motif.Shape, sms int64, b Build) facts.Instance {
	i := facts.Instance{Kernel: gemm.KernelFP4Linear}
	m, slices := max(s.M, 1), int64(1)
	var t Tile
	if s.In == plan.DtypeFP8 {
		t, slices = b.tuned(m, s.N, s.K, sms)
	} else {
		t = b.rule(m, s.N, s.K, sms)
	}
	return b.instance(i, t, slices)
}

// Untuned is that instance for MXFP8 in an engine that keeps the autotuner from it: one tile, or from 0.6.15 the narrow one with the
// operands swapped up to 32 tokens.
func Untuned(s *motif.Shape, b Build) facts.Instance {
	t := Tile{Rows: unit, Cols: unit, ClusterCols: 1}
	if m := max(s.M, 1); b.split && m <= swapNextMax {
		t.Cols, t.Swap = max(nextBucket(m), align), true
	}
	return b.instance(facts.Instance{Kernel: gemm.KernelFP4Linear}, t, 1)
}

func (b *Build) instance(i facts.Instance, t Tile, slices int64) facts.Instance {
	i.Tile = [3]uint16{uint16(t.Rows), uint16(t.Cols), uint16(t.ClusterCols)}
	if t.Swap {
		i.Algo = gemm.AlgoSwapped
	}
	if b.linked {
		i.Algo |= gemm.AlgoLinked
	}
	switch slices {
	case 2:
		i.Algo |= gemm.AlgoSplit2
	case 4:
		i.Algo |= gemm.AlgoSplit4
	}
	return i
}
