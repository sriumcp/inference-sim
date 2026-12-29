// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package dispatch

import (
	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
)

// ring is a tile of the ring product: outputs, tokens, depth of a stage and stages.
type ring struct{ outs, tokens, depth, stages uint16 }

func (r ring) instance() facts.Instance {
	return facts.Instance{Kernel: gemm.KernelBF16Ring, Tile: [3]uint16{r.outs, r.tokens, r.depth}, Split: r.stages}
}

// ringsV23 and ringsV100 are the ring product's shapes by their tokens, as SGLang tuned them on GB300
// (layers/quantization/unquant.py _BF16_WARP_SPLITK_TUNED_TACTICS@v0.5.23, and what @c4af57ff adds).
var ringsV23 = map[size]map[int64]ring{
	{4608, 8192}: {1: {32, 8, 256, 10}, 2: {32, 8, 256, 10}, 4: {32, 8, 256, 10}, 8: {32, 8, 256, 10}, 12: {32, 16, 256, 9}, 16: {32, 16, 256, 9}},
	{8192, 2048}: {1: {16, 8, 256, 4}, 2: {16, 8, 256, 4}, 4: {16, 8, 256, 4}, 8: {16, 8, 256, 4}, 12: {32, 16, 256, 4}, 16: {32, 16, 256, 4}},
	{2048, 4096}: {1: {16, 8, 256, 15}, 2: {16, 8, 256, 15}, 4: {16, 8, 256, 15}, 8: {16, 8, 256, 15}, 12: {16, 16, 256, 12}, 16: {16, 16, 256, 12}, 24: {32, 16, 256, 9}, 32: {32, 16, 256, 9}},
	{2304, 8192}: {1: {16, 8, 256, 16}, 2: {16, 8, 256, 16}, 4: {16, 8, 256, 16}, 8: {16, 8, 256, 16}, 12: {16, 16, 256, 13}, 16: {16, 16, 256, 13}},
	{8192, 1024}: {1: {32, 8, 128, 8}, 2: {32, 8, 128, 8}, 4: {32, 8, 128, 8}, 8: {32, 8, 128, 8}, 12: {32, 16, 256, 4}, 16: {32, 16, 256, 4}},
	{1024, 4096}: {1: {16, 8, 256, 16}, 2: {16, 8, 256, 16}, 24: {16, 16, 256, 10}, 32: {16, 16, 256, 10}},
}

var ringsV100 = map[size]map[int64]ring{
	{2048, 8192}:  {8: {16, 8, 256, 16}, 16: {16, 16, 256, 13}, 24: {16, 32, 256, 9}, 32: {32, 16, 256, 8}},
	{14336, 8192}: {8: {16, 8, 128, 12}, 16: {32, 16, 256, 9}},
	{8192, 7168}:  {8: {32, 8, 128, 10}, 16: {32, 16, 256, 4}},
	{2560, 8192}:  {8: {32, 8, 256, 11}, 16: {32, 16, 256, 9}},
	{50512, 8192}: {7: {16, 8, 256, 9}, 14: {16, 16, 256, 4}},
	{7168, 8192}:  {8: {16, 8, 256, 6}, 16: {16, 16, 256, 4}},
	{8192, 3584}:  {8: {32, 8, 256, 5}, 16: {32, 16, 128, 8}},
	{1280, 8192}:  {8: {16, 8, 256, 11}, 16: {16, 16, 256, 13}, 24: {32, 8, 256, 9}, 32: {32, 16, 256, 9}},
}

// ringOf is the build's tuned ring for a product; false where it has none.
func ringOf(build string, m, n, k int64) (ring, bool) {
	if build != config.SmallProductsV23 && build != config.SmallProductsV100 {
		return ring{}, false
	}
	r, ok := ringsV23[size{n, k}][m]
	if !ok && build == config.SmallProductsV100 {
		r, ok = ringsV100[size{n, k}][m]
	}
	return r, ok
}

// mostCaptured is the most tokens at which a captured pass runs every bf16 product FlashInfer takes on the ring product
// (_BF16_LOW_M_AUTOTUNE_MAX_M), from v1.0.0.
const mostCaptured = 16

// captured is whether a captured pass of the build runs a product on it (unquant.py _bf16_low_m_autotune).
func captured(build string, m, n, k int64) bool {
	return build == config.SmallProductsV100 && m > 0 && m <= mostCaptured && n%16 == 0 && k%128 == 0 && k/ringDepth(k) <= 64
}

func ringDepth(k int64) int64 {
	if k <= 512 || k%256 != 0 {
		return 128
	}
	return 256
}

// defaultRing is the tile FlashInfer takes for a product it has not timed (default_tactic): the output tile with the least work
// in waves, the wider one on a tie; the token tile that holds the tokens, or half of it where twice the blocks still run at
// once; and the deepest ring that leaves room for the blocks an SM has to hold.
func defaultRing(m, n, k, sms int64) ring {
	depth := ringDepth(k)
	outs, least := int64(0), int64(0)
	for _, t := range [...]int64{32, 16} {
		if work := cdiv(n/t, sms) * t; n%t == 0 && (outs == 0 || work < least) {
			outs, least = t, work
		}
	}
	tokens := int64(8)
	for tokens < m {
		tokens *= 2
	}
	if tokens > 8 && 2*(n/outs) <= sms {
		tokens /= 2
	}
	blocks := int64(1)
	if n/outs*cdiv(m, tokens) > sms {
		blocks = 2
	}
	stages := int64(1)
	for s := int64(1); s <= min(16, k/depth); s++ {
		if b := gemm.RingBytes(outs, tokens, depth, s); b <= gemm.RingSmem && (s < 2 || blocks*(b+gemm.RingReserved) <= gemm.RingSmem+gemm.RingReserved) {
			stages = s
		}
	}
	return ring{uint16(outs), uint16(tokens), uint16(depth), uint16(stages)}
}
