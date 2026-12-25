// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).

package deepgemm

import (
	"fmt"
	"math"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
)

// SM90Masked is get_best_config for the masked grouped GEMM, m_grouped_fp8_gemm_nt_masked on sm_90
// (csrc/jit_kernels/impls/sm90_fp8_gemm_1d2d.hpp:231-255 and heuristics/sm90.hpp at sgl-deep-gemm v0.2.9): groups problems
// D[m_g, n] = A[m_g, k] B[g][n, k]^T, of which the caller only states the rows it expects in each. The candidates are
// SM90's with 64 or 128 rows a tile (sm90.hpp:51-53), and two tiles of a cluster must lie in one group, so a cluster needs an
// even count of tiles along N (sm90.hpp:104-106).
func SM90Masked(expected, n, k, groups, sms int64) (Config, error) {
	if expected <= 0 || groups <= 0 || n <= 0 || k <= 0 || n%64 != 0 || k%BlockK != 0 || sms <= 0 || sms%2 != 0 {
		return Config{}, fmt.Errorf("deepgemm sm90 masked: %d groups of %d x %d x %d on %d SMs (n %% 64, k %% 128, even SMs)", groups, expected, n, k, sms)
	}
	return maskedChoices.Get([5]int64{align(expected, smallestM), n, k, groups, sms}, bestMasked)
}

// maskedChoices remembers SM90Masked, the rows rounded up as SM90's are.
var maskedChoices memo.Shared[[5]int64, Config]

func bestMasked(q [5]int64) (Config, error) {
	m, n, k, groups, sms := q[0], q[1], q[2], q[3], q[4]
	var buf [3 * 5 * 12]layout
	best, bestC := layout{}, int64(math.MaxInt64)
	for _, c := range candidates(max(m, smallestM), k, sms, buf[:0]) {
		if c.bm > 128 || cdiv(n, c.bn)%(c.cm*c.cn) != 0 {
			continue
		}
		if v := groupedCycles(c, m, n, k, groups, sms); best.bm == 0 || v < bestC {
			best, bestC = c, v
		}
	}
	if best.bm == 0 {
		return Config{}, fmt.Errorf("deepgemm sm90 masked: no layout for k %d", k)
	}
	return Config{BlockM: best.bm, BlockN: best.bn, ClusterM: best.cm, ClusterN: best.cn, Stages: Stages(best.bm, best.bn, k)}, nil
}
