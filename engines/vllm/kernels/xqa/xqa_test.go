package xqa

import (
	"math"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/engine/plan"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/dispatch"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif"
	"github.com/inference-sim/inference-sim/substrate/kernel/layered/motif/motifs"
)

// GIVEN the launcher's nbSubSeqPerSeq (mha_sm90.cu:2960-2972@FlashInfer 0.7.6.post1)
// WHEN it is evaluated over requests, KV heads, SMs and block-table tiles
// THEN (differential) it equals the C++ expression evaluated literally: the integer quotient
// SMs·3/(batch·Hkv), times 0.25f, rounded half away from zero, at least one, at most the tiles.
func TestSubSeqsIsTheLaunchersExpression(t *testing.T) {
	for _, sms := range []int64{78, 114, 132, 148} {
		for b := int64(1); b <= 300; b++ {
			for _, hkv := range []int64{1, 2, 4, 8} {
				for _, tiles := range []int64{1, 2, 36, 148} {
					x := uint32(sms*3) / uint32(b*hkv)
					want := min(max(1, int64(math.Round(float64(float32(x)*0.25)))), tiles)
					if got := SubSeqs(sms, b, hkv, tiles); got != want {
						t.Fatalf("SMs %d batch %d Hkv %d tiles %d: %d, want %d", sms, b, hkv, tiles, got, want)
					}
				}
			}
		}
	}
}

func query(m int64, opts uint64) *dispatch.Query {
	return &dispatch.Query{Desc: dispatch.ProblemDesc{Kind: dispatch.ProblemAttention, Shape: motif.Shape{
		Batch: 2, M: m, K: 1383, N: 128, Groups: 12<<16 | 2, In: plan.DtypeFP8, Wide: [3]int64{m, 1383, 2}}},
		Ctx: dispatch.Ctx{SMs: 132, Options: opts}}
}

// GIVEN the XQA row's rule
// WHEN it chooses for the decode group, for a prefill group of the same call, and without the block
// table's tiles
// THEN the decode runs mha_sm90 at the launcher's sub-sequences (MiniMax TP4, two requests: 25), the
// prefill rows run the FA4 stand-in, and a plan that states no tiles is refused.
func TestRuleSplitsTheDecodeAndHandsPrefillToTheStandIn(t *testing.T) {
	opts := uint64(148) << OptionTilesShift
	c, err := Rule(query(1, opts), nil)
	if err != nil || c.Instance().Kernel != motifs.KernelXQA || c.Instance().Split != 25 {
		t.Fatalf("decode: %+v, %v", c.Instance(), err)
	}
	if c, err := Rule(query(512, opts), nil); err != nil || c.Instance().Kernel != motifs.KernelFA4 {
		t.Fatalf("prefill: %+v, %v", c.Instance(), err)
	}
	if _, err := Rule(query(1, 0), nil); err == nil {
		t.Fatal("no tiles: chosen, want a refusal")
	}
}
