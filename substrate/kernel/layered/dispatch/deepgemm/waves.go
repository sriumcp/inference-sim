// Original to blis. EXPERIMENTAL (substrate/registry/experiments/invariance/DESIGN_R4.md §2.4, Layer 4).

package deepgemm

import (
	"fmt"
	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/memo"
)

// WavesVersion is the version a kernel row states for a DeepGEMM build whose Blackwell layout is SM100Waves. Such builds were
// not released on their own, so it names the wheel they came in.
const WavesVersion = "sglang-kernel 0.4.2"

// Integers of the older Blackwell kernel, sm100_fp8_gemm_1d1d.cuh of the DeepGEMM that wheel sglang-kernel 0.4.2 carries.
const (
	wideRows    = 128 // LAYOUT_AD_M, of which a tile's rows are a multiple (its static assertion)
	wideColStep = 32  // a tile's columns: 32, 64, ..., 256
	wideColMax  = 256
	wideStages  = 12  // the most stages, taken where the shared memory allows
	pairRows    = 512 // the fewest rows that two CTAs of a cluster share
)

// SM100Waves is the layout that DeepGEMM chose for a block-FP8 GEMM D[m, n] = A[m, k] B[n, k]^T on sms SMs of a Blackwell
// GPU before its release of 2026-04-26: the rule of its compiled library (deep_gemm_cpp.abi3.so, wheels sglang-kernel 0.4.1
// and 0.4.2). It takes the fewest waves of tiles, then the fullest last wave, then the smaller tile. No tile has fewer than
// 128 rows, so a decode step of a few tokens computes 128; the later release has tiles of 32 rows.
func SM100Waves(m, n, k, sms int64) (Config, error) {
	if m <= 0 || n <= 0 || k <= 0 || k%BlockK != 0 || sms <= 0 {
		return Config{}, fmt.Errorf("deepgemm sm100: m %d, n %d, k %d on %d SMs (k %% 128)", m, n, k, sms)
	}
	return waveChoices.Get([4]int64{align(m, wideRows), n, k, sms}, fewestWaves)
}

var waveChoices memo.Shared[[4]int64, Config]

func fewestWaves(q [4]int64) (Config, error) {
	m, n, k, sms := q[0], q[1], q[2], q[3]
	var bm, bn, waves, last int64
	for _, r := range [...]int64{wideRows, 2 * wideRows} {
		for c := int64(wideColStep); c <= wideColMax; c += wideColStep {
			tiles := cdiv(m, r) * cdiv(n, c)
			w, l := cdiv(tiles, sms), tiles%sms
			if l == 0 {
				l = sms
			}
			better := bm == 0 || w < waves || w == waves && l > last
			if !better && w == waves && l == last {
				switch {
				case r == bm:
					better = c < bn
				case c == bn:
					better = r < bm
				default:
					better = c > bn && c <= n && r <= m
				}
			}
			if better {
				bm, bn, waves, last = r, c, w, l
			}
		}
	}
	cfg := Config{BlockM: bm, BlockN: bn, ClusterM: 1, ClusterN: 1}
	if m >= pairRows && cdiv(m, bm)%2 == 0 && sms%2 == 0 {
		cfg.ClusterM = 2
	}
	cfg.Stages = min(Stages(bm, bn/cfg.ClusterM, k), wideStages)
	return cfg, nil
}

// SerialVersion is the version a row states for a release that leaves DeepGEMM's dependent launches off.
const SerialVersion = plan.NoDependentLaunch
