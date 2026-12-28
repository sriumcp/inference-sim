// Original to blis-sglang. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2, Layer 4).

package dispatch

import (
	"math"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch/rules"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/gemm"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// size is a weight's outputs by its depth; split a tile of the split product: outputs, tokens and blocks over the depth.
type (
	size  struct{ n, k int64 }
	split struct{ rows, cols, blocks uint16 }
)

// splitsV19 and splitsV20 are the split product's shapes by their tokens, as SGLang tuned them on GB300 and B300
// (layers/quantization/unquant.py _FLASHINFER_PR4266_TUNED_TACTICS@v0.5.19, _BF16_SPLITK_TUNED_TACTICS@v0.5.20).
var splitsV19 = map[size]map[int64]split{
	{256, 8192}:  {1: {64, 8, 4}, 2: {64, 8, 4}, 4: {64, 8, 4}, 8: {64, 8, 4}, 16: {64, 8, 4}, 24: {64, 8, 4}, 32: {64, 8, 4}},
	{512, 8192}:  {1: {64, 8, 4}, 2: {64, 8, 4}, 4: {64, 8, 4}, 8: {64, 8, 4}, 16: {64, 8, 4}, 24: {64, 8, 4}, 32: {64, 16, 4}},
	{2304, 8192}: {1: {128, 8, 4}, 2: {64, 8, 2}, 4: {128, 8, 4}, 8: {64, 8, 4}, 16: {64, 16, 4}, 24: {64, 32, 2}, 32: {64, 32, 2}},
	{2560, 8192}: {1: {64, 8, 2}, 2: {64, 8, 2}, 4: {64, 8, 2}, 8: {64, 8, 2}, 16: {64, 16, 2}, 24: {64, 32, 2}, 32: {64, 32, 2}},
}

var splitsV20 = map[size]map[int64]split{
	{2560, 1536}: {1: {64, 8, 2}, 2: {64, 8, 2}, 3: {64, 8, 2}, 4: {64, 8, 2}, 8: {64, 8, 2}},
	{320, 2560}:  {1: {64, 8, 4}, 2: {64, 8, 4}, 3: {64, 8, 4}, 4: {64, 8, 4}, 8: {64, 8, 4}},
	{512, 2560}:  {1: {64, 8, 4}, 2: {64, 8, 4}, 3: {64, 8, 4}, 4: {64, 8, 4}, 8: {64, 8, 4}},
	{640, 2560}:  {1: {64, 8, 4}, 2: {64, 8, 4}, 3: {64, 8, 4}, 4: {64, 8, 4}, 8: {64, 8, 4}},
	{2560, 2560}: {1: {64, 8, 2}, 2: {64, 8, 2}, 3: {64, 8, 2}, 4: {64, 8, 2}, 8: {64, 8, 2}},
	{3584, 2560}: {1: {64, 8, 2}, 2: {64, 8, 2}, 3: {64, 8, 2}, 4: {64, 8, 2}, 8: {64, 8, 2}},
	{4096, 2560}: {1: {64, 8, 2}, 2: {64, 8, 2}, 3: {64, 8, 2}, 4: {64, 8, 2}, 8: {64, 8, 2}},
	{4120, 2560}: {1: {64, 8, 2}, 2: {64, 8, 2}, 3: {64, 8, 2}, 4: {64, 8, 2}, 8: {64, 8, 2}},
}

// bf16Products is the kernel SGLang runs a bf16 product of m tokens on where it is not cuBLAS's, in the build a row's version
// names (config.Release.SmallProducts): _bf16_gemm_dispatch_impl, layers/quantization/unquant.py@v0.5.19.
func bf16Products(build string, m, n, k int64) (facts.Instance, bool) {
	if r, ok := ringOf(build, m, n, k); ok {
		return r.instance(), true
	}
	t, tuned := splitOf(build, m, n, k)
	switch {
	case tuned && direct(m, n, k):
		return facts.Instance{Kernel: gemm.KernelBF16Direct, Tile: [3]uint16{2, uint16(m), 0}}, true
	case tuned:
		return facts.Instance{Kernel: gemm.KernelBF16Tile, Tile: [3]uint16{t.rows, t.cols, 0}, Split: t.blocks}, true
	case tiledWins(build, m, n, k):
		return tileOf(m, n), true
	}
	return facts.Instance{}, false
}

// splitOf is the build's tuned tile for a product whose depth the blocks share; false where it has none.
func splitOf(build string, m, n, k int64) (split, bool) {
	var t split
	ok := false
	switch build {
	case config.SmallProductsV20, config.SmallProductsV23, config.SmallProductsV100:
		if t, ok = splitsV20[size{n, k}][m]; ok {
			return t, ok
		}
		fallthrough
	case config.SmallProductsV19:
		t, ok = splitsV19[size{n, k}][m]
	}
	return t, ok
}

// direct is prefer_direct_bf16_gemm_sm100.
func direct(m, n, k int64) bool {
	return k == 8192 && (m == 1 && n <= 4608 || m <= 4 && n <= 512 || m <= 8 && n <= 256)
}

// measured are the shapes SGLang timed apart, up to 8 tokens (_K3_TGV_WIN_SHAPES).
var measured = map[size]bool{{6144, 7168}: true, {6016, 7168}: true, {7168, 1536}: true, {1536, 7168}: true, {2304, 1536}: true,
	{3584, 7168}: true, {7168, 3584}: true, {7168, 768}: true}

// tiledWins is use_cutedsl_bf16_gemm (kernels/ops/gemm/cutedsl_bf16_gemm.py@v0.5.17, unchanged to v0.5.22).
// v0.5.16's has no shapes timed apart.
func tiledWins(build string, m, n, k int64) bool {
	switch build { // a row of cuBLAS's carries the library's version instead
	case config.SmallProductsV16, config.SmallProductsV17, config.SmallProductsV19, config.SmallProductsV20, config.SmallProductsV23, config.SmallProductsV100:
	default:
		return false
	}
	ragged := m%16 != 0
	switch {
	case m <= 0 || k%8 != 0:
		return false
	case build != config.SmallProductsV16 && m <= 8 && measured[size{n, k}]:
		return true
	case n < 1024 || k < 2048 || k > 6144:
		return false
	case n <= 1024:
		return m <= 512 && (m >= 48 || m%16 >= 9)
	case n <= 2624:
		return m <= 128 && k >= 4096
	case n <= 4096:
		return m <= 64
	case k < 4096:
		return k >= 3072 && 25 <= m && m <= 48 && ragged
	case n <= 6144 && m <= 64:
		return m <= 32 || k >= 6144 || ragged
	case n <= 6144:
		return m <= 72 && k >= 6144 && ragged
	case n <= 8192:
		return m <= 48 || m <= 63 && ragged
	}
	return n <= 12288 && k >= 6144 && (m <= 32 || m <= 48 && ragged)
}

// tileOf is _pick_tactic: the first tile whose blocks run in one wave on 148 SMs, or the one of the fewest.
func tileOf(m, n int64) facts.Instance {
	const sms = 148
	var best facts.Instance
	least := int64(math.MaxInt64)
	for _, t := range [...]struct {
		rows, cols uint16
		algo       uint8
	}{{64, 16, gemm.AlgoPaired}, {64, 32, gemm.AlgoPaired}, {64, 64, gemm.AlgoPaired}, {64, 128, gemm.AlgoPaired},
		{128, 16, 0}, {128, 32, gemm.AlgoPaired}, {128, 64, gemm.AlgoPaired}} {
		i := facts.Instance{Kernel: gemm.KernelBF16Tile, Tile: [3]uint16{t.rows, t.cols, 0}, Algo: t.algo}
		blocks := gemm.BF16Blocks(m, n, int64(t.rows), int64(t.cols), t.algo == gemm.AlgoPaired)
		if blocks <= sms {
			return i
		}
		if blocks < least {
			best, least = i, blocks
		}
	}
	return best
}

// OwnUpTo is the most tokens up to which every captured step's product of an n x k weight runs on SGLang's own kernels in a build; 0
// where one token's does not.
func OwnUpTo(build string, n, k int64) int {
	m := int64(1)
	for ; m <= mostOwn; m++ {
		if _, own := bf16Products(build, m, n, k); !own && !captured(build, m, n, k) {
			break
		}
	}
	return int(m - 1)
}

// mostOwn is a number of tokens above any at which the rule takes its own kernel.
const mostOwn = 513

// bf16Rule answers a bf16 product with SGLang's own kernel where its rule takes one, and any other problem with cublas.
func bf16Rule(cublas rules.Rule) rules.Rule {
	return func(q *dispatch.Query, env dispatch.Env) (dispatch.KernelChoice, error) {
		if s := &q.Desc.Shape; q.Row.Version != "" && q.Desc.Kind == dispatch.ProblemGEMM && s.In == plan.DtypeBF16 && s.Out == plan.DtypeBF16 {
			if s.Flags&motifs.FlagGraph != 0 && captured(q.Row.Version, s.M, s.N, s.K) {
				return dispatch.NewKernelChoice(defaultRing(s.M, s.N, s.K, int64(q.Ctx.SMs)).instance()), nil
			}
			if i, ok := bf16Products(q.Row.Version, s.M, s.N, s.K); ok {
				return dispatch.NewKernelChoice(i), nil
			}
		}
		return cublas(q, env)
	}
}
