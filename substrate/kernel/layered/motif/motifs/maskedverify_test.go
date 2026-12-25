package motifs

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/facts"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
)

func maskedVerify(t *testing.T, b, width, ctx, hkv int64) motif.Work {
	t.Helper()
	ws, err := MaskedVerify(facts.Instance{Kernel: KernelMaskedVerify}, motif.Shape{Batch: b, M: width, K: ctx, N: 256,
		Groups: 4*hkv<<16 | hkv, In: plan.DtypeFP8, Flags: FlagMaskedVerify}, motif.Load{}, facts.KernelFacts{}, &motif.Env{SMs: 132}, nil)
	if err != nil || len(ws) != 1 {
		t.Fatalf("%d requests of width %d at %d tokens: %d launches, %v", b, width, ctx, len(ws), err)
	}
	return ws[0]
}

// GIVEN verifies over fixed CTAs WHEN the batch or the context doubles THEN the clocks every unit takes together at least
// keep pace with the cache tokens read, and never cover fewer tokens than there are.
func TestMaskedVerifyReadsEveryCacheTokenOfEveryRequest(t *testing.T) {
	for _, hkv := range []int64{1, 2} {
		for _, b := range []int64{1, 7, 64, 300} {
			var last float64
			for ctx := int64(100); ctx < 60_000; ctx = ctx*2 + 1 {
				w := maskedVerify(t, b, 3, ctx, hkv)
				clocks := w.Units * w.Clocks
				if covered := clocks / verifyClocks * verifyTileKV; covered < float64(b*hkv*ctx) {
					t.Fatalf("%d requests, %d heads, %d tokens: %v tokens covered", b, hkv, ctx, covered)
				}
				if clocks <= last {
					t.Fatalf("%d requests, %d heads, %d tokens: the work did not grow", b, hkv, ctx)
				}
				last = clocks
			}
		}
	}
}

// GIVEN one long context WHEN the kernel splits it THEN no unit is resident beyond the CTAs the SMs hold, and the split
// shortens the longest unit against a batch that fills the SMs unsplit.
func TestMaskedVerifySplitsALongContextOverIdleSMs(t *testing.T) {
	alone, full := maskedVerify(t, 1, 3, 32_768, 1), maskedVerify(t, 264, 3, 32_768, 1)
	if alone.Units > 2*132 || alone.Clocks >= full.Clocks {
		t.Fatalf("alone %v units of %v clocks, in a full batch %v", alone.Units, alone.Clocks, full.Clocks)
	}
}
