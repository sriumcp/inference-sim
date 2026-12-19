package latencykernel

import (
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
	"github.com/inference-sim/inference-sim/substrate/contracts/vocab"
)

// The fit coordinates of a step (VAL-10) count the decodes stated by totals: the longest context
// any request reads includes theirs, and the request count includes them. The catalog's registry
// ranges no term on context today, so the pricing law (TestDecodeTotalsPriceAsTheRequestsThemselves)
// cannot see this coordinate; this pins it directly.
func TestStepInputsCountDecodesStatedByTotals(t *testing.T) {
	s := stepShape{decodeContexts: []int{300}, decodeRequests: 3,
		decodes: kernel.DecodeTotals{Count: 2, Context: 900, Longest: 700}}
	in := s.inputs()
	if got := in[string(vocab.FitContextTokens)]; got != 700 {
		t.Errorf("longest context %v, want the totals' 700", got)
	}
	if got := in[string(vocab.FitRequests)]; got != 3 {
		t.Errorf("requests %v, want 3", got)
	}
}

// A kernel prices totals only when every summed term is a whole number: a decode-context shard
// is not, so DecodeBounds says no.
func TestDecodeBoundsRefuseShardedDecodes(t *testing.T) {
	k := &Kernel{}
	k.layout.DCP = 2
	k.initDecodeBounds()
	if _, ok := k.DecodeBounds(); ok {
		t.Fatal("a DCP kernel declared it prices decodes by totals")
	}
}
