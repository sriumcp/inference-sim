// Original to blis-sglang.

package lower

import (
	"testing"

	"github.com/inference-sim/inference-sim/engines/sglang/config"
)

// GIVEN GLM-5, whose every layer ranks its cache by a 128-element key, GLM-5.2, most of whose layers read an earlier layer's
// choice, and DeepSeek-R1, whose attention reads its whole cache
// WHEN a token's index keys are counted as the pin keeps them and as v0.5.12 does, with and without the drafter's layer
// THEN a layer that ranks adds 128 bytes and one 4-byte scale, one that reuses a choice adds them in the older release alone,
// the drafter's adds them in both, and the dense model has none
func TestIndexKeysTakeCacheOnTheLayersThatRank(t *testing.T) {
	old, err := config.ReleaseOf("v0.5.12")
	if err != nil {
		t.Fatal(err)
	}
	pin, err := config.ReleaseOf("")
	if err != nil {
		t.Fatal(err)
	}
	const key = 128 + 4
	for _, c := range []struct {
		model string
		rel   config.Release
		draft bool
		want  int64
	}{
		{"glm-5", pin, false, 78 * key}, {"glm-5", old, false, 78 * key}, {"glm-5", old, true, 79 * key},
		{"glm-5.2-fp8", old, false, 78 * key}, {"glm-5.2-fp8", old, true, 79 * key},
		{"deepseek-r1-0528", old, true, 0},
	} {
		if got := DSAIndexCellBytes(catalogGraph(t, c.model), c.rel, c.draft); got != c.want {
			t.Errorf("%s, drafting %v: %d bytes a token, want %d", c.model, c.draft, got, c.want)
		}
	}
	g := catalogGraph(t, "glm-5.2-fp8")
	ranks := DSAIndexCellBytes(g, pin, false)
	if ranks <= 0 || ranks%key != 0 || ranks >= 40*key {
		t.Errorf("GLM-5.2 on the pin: %d bytes a token, want those of the fewer than half of its 78 layers that rank", ranks)
	}
	if with := DSAIndexCellBytes(g, pin, true); with != ranks+key {
		t.Errorf("GLM-5.2's drafter adds %d bytes on the pin, want %d", with-ranks, key)
	}
}
