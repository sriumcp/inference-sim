// Original to blis. EXPERIMENTAL (DESIGN_R4 §2, Layer 3).

package motifs

import (
	"fmt"

	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

// KernelMaskedVerify is FlashInfer's BatchPrefillWithPagedKVCacheKernel under a full custom mask (before 0.6.16), on an
// fp8 cache and a bf16 query: a speculative verify's few rows against the request's whole context.
const KernelMaskedVerify facts.KernelID = 163

// FlagMaskedVerify marks an attention problem whose every request is a verify under a full custom mask.
const FlagMaskedVerify uint32 = 1 << 9

// The kernel's launch (attention/scheduler.cuh, prefill.cuh@v0.6.12): 64 query rows a CTA, 128 cache tokens an iteration
// (NUM_MMA_KV 8), two CTAs an SM. No public timing exists, so an iteration's work is counted in the kernel compiled for
// sm_90a (nvcc 13.0.88): the scheduler's stall counts of one warp's loop body, where the fp8 keys and values become bf16
// in registers, and one dependent byte load of the mask for each score a lane holds. The kernel of v0.6.3 has the same
// loop within 1%.
const (
	verifyTileQ, verifyTileKV = 64, 128
	verifyPerSM               = 2
	verifyClocks              = 24328
	verifyMaskLoads           = 64
	verifyMaskBits            = 8
	verifyQueryBytes          = 2
)

// MaskedVerify (KernelMaskedVerify). Shape as FA3's. The contexts are split so that the chunks times the key-value heads
// fill the CTAs the SMs hold, and a chunk is no shorter than an iteration.
func MaskedVerify(_ facts.Instance, s motif.Shape, _ motif.Load, _ facts.KernelFacts, env *motif.Env, dst []motif.Work) ([]motif.Work, error) {
	b, sq, sk, d := s.Batch, s.M, s.K, s.N
	hq, hkv := Heads(&s)
	if b <= 0 || sq <= 0 || sk <= 0 || d <= 0 || hkv <= 0 || hq%hkv != 0 {
		return dst, fmt.Errorf("masked verify: rows %d, queries %d, keys %d, head dim %d, heads %d/%d", b, sq, sk, d, hq, hkv)
	}
	tiles := b * Cdiv(sq*hq/hkv, verifyTileQ)
	chunks := min(max(int64(env.SMs)*verifyPerSM/hkv/tiles, 1), Cdiv(sk, verifyTileKV))
	iters := Cdiv(Cdiv(sk, chunks), verifyTileKV)
	kv := b * hkv * sk * 2 * d * int64(s.In.Bits()) / 8
	rows := b * sq * hq * d * verifyQueryBytes
	w := motif.NewWork()
	w.Units, w.Occ, w.Graph = float64(tiles*chunks*hkv), verifyPerSM, Graph(&s)
	w.Grid = w.Units
	w.TCBF16 = float64(4 * verifyTileQ * verifyTileKV * d * iters)
	w.Clocks, w.UGdep = float64(verifyClocks*iters), float64(verifyMaskLoads*iters)
	w.HBM = float64(kv + 2*rows + b*sq*sk/verifyMaskBits)
	w.L2 = w.HBM
	return append(dst, w), nil
}

func init() { Register(KernelMaskedVerify, MaskedVerify) }
