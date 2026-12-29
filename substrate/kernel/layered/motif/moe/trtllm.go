// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3). FlashInfer's TRT-LLM generated routed experts on compute
// capability 10, cited at flashinfer v0.7.6.post1.

package moe

import (
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/trtform"
)

// trtTileM is the output rows of a work tile (the cubins' t128xNx256).
const trtTileM = 128

// scaledRows is the rows and columns of a block of fp8 weights that share an fp32 scale.
const scaledRows = 128

// scaledBytes is n fp8 numbers with an fp32 scale per scaledRows of them, as activations are stored.
func scaledBytes(n int64) float64 { return motifs.Ratio(n*(scaledRows+scaleBytes), scaledRows) }

// trtFormat is the counted kernels of s's formats. False with no error is fp8 weights with block scales.
func trtFormat(s *motif.Shape) (*trtform.ExpertFormat, bool, error) {
	if s.Flags&FlagMegaMoE != 0 {
		return &trtform.ExpertsMXFP48, true, nil // the tile is DeepGEMM's own choice (megaRowsOf), whatever the activations
	}
	switch [2]plan.Dtype{s.In, s.Out} {
	case [2]plan.Dtype{plan.DtypeMXFP4, plan.DtypeBF16}:
		return &trtform.ExpertsMXFP4, true, nil
	case [2]plan.Dtype{plan.DtypeMXFP4, plan.DtypeFP8}:
		return &trtform.ExpertsMXFP48, true, nil
	case [2]plan.Dtype{plan.DtypeNVFP4, plan.DtypeNVFP4}:
		return &trtform.ExpertsNVFP4, true, nil
	case [2]plan.Dtype{plan.DtypeINT4, plan.DtypeBF16}:
		return &trtform.ExpertsINT4, true, nil
	case [2]plan.Dtype{plan.DtypeBF16, plan.DtypeBF16}:
		return &trtform.ExpertsBF16, true, nil
	case [2]plan.Dtype{plan.DtypeFP8, plan.DtypeFP8}:
		if s.Flags&FlagMicroscaled != 0 {
			return &trtform.ExpertsMXFP8, true, nil
		}
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("trtllm experts: no kernel takes %q weights with %q activations", s.In, s.Out)
}

// TRTLargest is the token rows of the largest tile FlashInfer has for s's formats.
func TRTLargest(s *motif.Shape) (int64, error) {
	f, native, err := trtFormat(s)
	if err != nil || !native {
		return trtScaledLargest, err
	}
	return f.Largest, nil
}

// trtScaledLargest is TRTLargest of block-scaled fp8.
const trtScaledLargest = 128

// trtProduct is one of the two grouped products: Rows output rows by Depth, n token rows a tile.
type trtProduct struct {
	rows, depth, n, pair      int64
	step, load, once          float64 // clocks and bytes of a tile's products, clocks before a block's first
	tail, trips               float64
	serial                    bool
	weight, activation, wrote float64 // bytes in HBM: an active expert's weights, a token row read, a token row written
	flops                     float64 // the tensor operations an SM runs a clock
}

// trtProducts are the gate-up and the down product of s at the i-th tile.
func trtProducts(s *motif.Shape, i int) ([2]trtProduct, error) {
	f, native, err := trtFormat(s)
	if err != nil {
		return [2]trtProduct{}, err
	}
	n := trtform.ExpertRows[i]
	rows, tileM := float64(n), int64(trtTileM)
	if !native {
		if s.Flags&FlagNonGated != 0 {
			return [2]trtProduct{}, errors.New("trtllm experts: FlashInfer activates block-scaled fp8 experts with SwiGLU alone")
		}
		half := func(out, in int64) trtProduct {
			steps := float64(motifs.Cdiv(in, scaledRows))
			load := scaledBytes((scaledRows + n) * scaledRows)
			mma := float64(2*trtTileM*scaledRows*max(n, scaledRows)) / trtform.FP8Flops
			return trtProduct{rows: out, depth: in, n: n, pair: 1, load: steps * load, tail: trtform.ScaledTail[i], trips: trtform.ScaledTrips,
				step:   steps * max(trtform.ScaledStep[i], mma, motifs.Ratio(scaledRows, trtform.ScaledDeep)*trtform.ProductClocks, load/trtform.SharedBytes),
				weight: motifs.Ratio(out*in*(scaledRows*scaledRows+scaleBytes), scaledRows*scaledRows), activation: scaledBytes(in), wrote: float64(out * bf16), flops: trtform.FP8Flops}
		}
		inter := s.N
		if s.Flags&FlagPaddedToTile != 0 {
			inter = roundUpTo(inter, trtTileM)
		}
		return [2]trtProduct{half(2*inter, s.K), half(s.K, inter)}, nil
	}
	pad := f.Inter
	if s.Flags&FlagPaddedToTile != 0 {
		pad = trtTileM
	}
	inter, hidden := roundUpTo(s.N, pad), roundUpTo(s.K, f.Hidden)
	half := func(k *trtform.ExpertKernel, out, in int64, wrote float64) trtProduct {
		p := trtProduct{rows: out, depth: roundUpTo(in, k.Depth), n: n, pair: k.Pair, tail: k.Tail, trips: k.Trips, serial: k.Serial, flops: f.Flops}
		d := float64(p.depth)
		// An SM's loads stream by the bytes they put in shared memory, which for unpacked weights are more than L2 sends.
		p.load = d * (rows*f.Activation + float64(tileM)*max(f.Weight, f.Streamed))
		smem := p.load / trtform.SharedBytes
		if f.Wait > 0 {
			// Four warps read the stored weights, convert them and write bf16 to shared memory beside the activations.
			smem = d * rows * f.Activation / trtform.SharedBytes
			convertDepth := int64(trtform.ConvertDepth)
			depth := float64(convertDepth)
			pass := f.Wait + depth*f.Weight + float64(tileM*convertDepth*bf16)/trtform.TensorMemBytes + rows*depth*f.Activation/trtform.SharedBytes
			convert := d / depth * pass
			p.once, smem = convert/(d/float64(k.Depth)), max(smem, convert)
		}
		p.step = max(float64(2*trtTileM*n)*d/f.Flops, smem, d/float64(f.Deep)*trtform.ProductClocks)
		p.weight, p.activation, p.wrote = float64(out*in)*f.Weight, float64(in)*f.Activation, wrote
		return p
	}
	up, gates := &f.Up[i], int64(2)
	if s.Flags&FlagNonGated != 0 {
		up, gates = &f.Ungated[i], 1
	}
	if up.Depth == 0 {
		return [2]trtProduct{}, fmt.Errorf("trtllm experts: the non-gated kernel for %q weights with %q activations is not counted", s.In, s.Out)
	}
	return [2]trtProduct{
		half(up, gates*inter, hidden, float64(inter)*f.Written),
		half(&f.Down[i], hidden, inter, float64(hidden*bf16)),
	}, nil
}

// trtBlocks is the tiles of the busiest SM, and the SMs that hold one, for tiles token tiles of p.
func trtBlocks(p *trtProduct, tiles float64, whole bool, sms int) (deep, wide float64) {
	units := tiles * float64(motifs.Cdiv(p.rows, trtTileM*p.pair))
	deep, _ = trtBlocksOf(units, whole, float64(int64(sms)/p.pair))
	return deep, max(min(units*float64(p.pair), float64(sms)), 1)
}

// trtBlocksOf is trtBlocks of units over groups of SMs that run one each.
func trtBlocksOf(units float64, whole bool, groups float64) (deep, wide float64) {
	deep = units / groups
	if whole {
		deep = math.Ceil(deep)
	} else if deep > 1 {
		deep += motifs.Ratio(1, 2) // an average count of tiles: its last wave is half full on average
	}
	return max(deep, 1), max(min(units, groups), 1)
}

// TRTTile is the index in trtform.ExpertRows of the tile FlashInfer's autotuner finds fastest among candidates from lo to hi
// (exclusive): the least clocks of the busiest SM's two products, which are all the tile changes.
func TRTTile(s *motif.Shape, sms, lo, hi int) (int, error) {
	r := trtRoutingOf(s)
	best, least := lo, math.Inf(1)
	for i := lo; i < hi; i++ {
		ps, err := trtProducts(s, i)
		if err != nil {
			return 0, err
		}
		tiles, c := r.Tiles(trtform.ExpertRows[i]), 0.0
		for k := range ps {
			p := &ps[k]
			deep, _ := trtBlocks(p, tiles, r.Balanced, sms)
			c += p.once + deep*max(p.step, p.tail) + p.tail
		}
		if c < least {
			best, least = i, c
		}
	}
	return best, nil
}

func roundUpTo(x, m int64) int64 {
	if m <= 1 {
		return x
	}
	return (x + m - 1) / m * m
}

// The token counts at which FlashInfer's routing changes its launches (trtllm_fused_moe_routing_custom.cu), the blocks of
// its middle form's cluster, the SMs its widest form leaves free, and the experts from which the middle form takes two launches.
const (
	trtRouteOne, trtRouteCluster = 16, 256
	trtApartCluster              = 1024
	trtClusterBlocks             = 8
	trtSortTrips                 = 4 // the dependent round trips of the sort over the whole GPU
	trtTwoLaunchExperts          = 160
)

// trtRouting is the launches that pick and sort the experts of r's tokens.
func trtRouting(r Routing, sms int, graph float64) (motif.Work, int) {
	w, launches, on, trips := motif.NewWork(), 1, 1, 2
	switch {
	case r.T > trtRouteCluster:
		launches, on, trips = 3, sms-trtClusterBlocks, 4
	case r.T > trtRouteOne:
		on = trtClusterBlocks
		if r.E >= trtTwoLaunchExperts {
			launches = 2
		}
	}
	w.Grid, w.Units, w.Dep, w.Graph = float64(on), float64(on), float64(trips)/float64(launches), graph
	w.Clocks = float64(r.T) * trtTopK(r) / float64(on*launches)
	return w, launches
}

// trtTopK is the clocks of a token's choice of experts: k reductions of a warp over E/32 values a lane, four warps issuing at once.
func trtTopK(r Routing) float64 {
	const lanes, warps = 32, 4
	return motifs.Ratio(r.K*(2*r.E+lanes*(lanes/2-1)), lanes*warps)
}

// trtRoutingApart is the same work in FlashInfer up to 0.6.7 (trtllm_fused_moe_routing_deepseek.cu run): a block a token chooses
// its experts, then one cluster, or the whole GPU above trtApartCluster tokens, sorts them.
func trtRoutingApart(r Routing, sms int, graph float64, dst []motif.Work) []motif.Work {
	choose, sort := motif.NewWork(), motif.NewWork()
	units := float64(min(r.T, int64(sms)))
	choose.Grid, choose.Units, choose.Dep, choose.Graph = float64(r.T), units, 1, graph
	choose.Clocks = math.Ceil(motifs.Ratio(r.T, int64(sms))) * trtTopK(r)
	on, trips := trtClusterBlocks, 2
	if r.T > trtApartCluster {
		on, trips = sms-trtClusterBlocks, trtSortTrips
	}
	sort.Grid, sort.Units, sort.Dep, sort.Graph = float64(on), float64(on), float64(trips), graph
	return append(dst, choose, sort)
}

// TRTLLM is the routed experts as FlashInfer launches them (csrc/trtllm_fused_moe_runner.cu Runner::run): routing,
// the gate-up GEMM, the down GEMM, the reduction. Shape: M tokens, N the per-rank intermediate, K the hidden size,
// Batch top_k, Groups experts, In the weight type, Out the activation type. Instance: Tile[1] the token rows of a
// work tile. A tile rereads its expert's weights through L2; HBM is read once per active expert.
//
// Every count is the compiled kernels' own (trtform's counted.go): a product's block is a pipeline whose stream is the
// longest of the tensor cores, the shared memory, the loop that converts or scales, and the loads.
func TRTLLM(inst facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	if s.Flags&FlagMegaMoE != 0 {
		return megaMoE(&s, env, dst)
	}
	i := slices.Index(trtform.ExpertRows[:], int64(inst.Tile[1]))
	if i < 0 || s.N <= 0 || s.K <= 0 || s.Batch <= 0 || s.Groups <= 0 {
		return dst, fmt.Errorf("trtllm experts: tile %d, weight %q, activation %q, shape %+v", inst.Tile[1], s.In, s.Out, s)
	}
	products, err := trtProducts(&s, i)
	if err != nil {
		return dst, err
	}
	r := trtRoutingOf(&s)
	graph, sms := motifs.Graph(&s), float64(env.SMs)
	if s.Flags&FlagRoutesApart != 0 {
		dst = trtRoutingApart(r, env.SMs, graph, dst)
	} else {
		route, launches := trtRouting(r, env.SMs, graph)
		for range launches {
			dst = append(dst, route)
		}
	}
	tiles, active, pairs := r.Tiles(trtform.ExpertRows[i]), r.Active(), r.LocalPairs()
	for k := range products {
		p := &products[k]
		deep, wide := trtBlocks(p, tiles, r.Balanced, env.SMs)
		w := motif.NewWork()
		w.Grid, w.Units, w.Dep, w.Graph = wide, wide, 2, graph
		w.Tiles, w.Clocks, w.Load, w.Tail, w.TailTrips, w.Once = deep, p.step, p.load, p.tail, p.trips, p.once
		if p.serial {
			w.Tiles, w.Clocks, w.Load, w.Tail, w.TailTrips = 1, deep*p.step, deep*p.load, deep*p.tail, deep*p.trips
		}
		w.HBM = active*p.weight + pairs*(p.activation+p.wrote) // L2's traffic is each block's Load
		w.Products = 2 * tiles * float64(p.rows*p.depth*p.n) * trtform.ProductFlops / p.flops
		dst = append(dst, w)
		if k == 0 && s.In == plan.DtypeFP8 && s.Flags&FlagMicroscaled == 0 {
			// Block-scaled fp8 writes both gates as bf16; a launch of its own multiplies them and quantizes the product.
			a := motif.NewWork()
			units := max(min(pairs, sms), 1)
			a.Grid, a.Units, a.Dep, a.Graph = units, units, 1, graph
			a.Clocks = max(pairs/sms, 1) * float64(s.N) * trtform.ActivationClock
			a.HBM = pairs * (float64(2*s.N*bf16) + scaledBytes(s.N))
			dst = append(dst, a)
		}
	}
	if s.Flags&FlagHandsOverRows != 0 {
		return dst, nil
	}
	// The reduction, a block a token: its rows read and added in fp32, and one row written.
	t, h, mine := float64(r.T), float64(s.K), pairs/float64(r.T)
	units := max(min(t, sms), 1)
	w := motif.NewWork()
	w.Grid, w.Units, w.Dep, w.Graph = units, units, 1, graph
	w.Clocks = math.Ceil(t/sms) * h * (mine/trtform.FromBF16 + mine/trtform.Adds + 1/trtform.ToBF16)
	w.HBM = (pairs + t) * float64(s.K*bf16)
	return append(dst, w), nil
}

// trtRoutingOf is the routing s states.
func trtRoutingOf(s *motif.Shape) Routing {
	return Routing{T: max(s.M, 1), E: s.Groups, L: s.Groups / max(EPOf(s.Flags), 1), K: s.Batch, A: s.Alike, Picks: s.AlikePicks, Spread: s.Spread, Growth: s.SpreadGrowth, Fresh: s.Fresh, Busy: s.Busy, Balanced: BalancedRouting}
}
