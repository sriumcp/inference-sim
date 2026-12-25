// EXPERIMENTAL (DESIGN_R4 §2): Muse Spark on Blackwell under SGLang's layered core.

package cmd

import (
	"strings"
	"testing"

	"github.com/inference-sim/inference-sim/substrate/contracts/kernel"
)

func museDoc(chip string, tp int, eng string) string {
	doc := strings.Replace(sglDoc("muse-spark-open-816b-a42b-nvfp4", tp, "trust_remote_code: true, mem_fraction_static: 0.85, "+eng), "h200", chip, 1)
	return strings.Replace(doc, "parallel: {", "parallel: {enable_expert_parallel: true, ", 1)
}

func museOn(t *testing.T, chip string, tp int, eng string) func(kernel.Batch) float64 {
	t.Helper()
	l, err := sglangLayeredOfDoc(museDoc(chip, tp, eng))
	if err != nil {
		t.Fatalf("%s tp %d %s: %v", chip, tp, eng, err)
	}
	return func(b kernel.Batch) float64 { return l.StepTime(b).Overlap.Seconds() }
}

// GIVEN Muse Spark on B200 and B300 over four and eight ranks
// WHEN its prefills and decodes grow in tokens, requests or context
// THEN no larger step costs less, and eight ranks prefill sooner than four.
func TestSGLangMuseSparkStepsGrowWithTheirWork(t *testing.T) {
	for _, chip := range []string{"b200", "b300"} {
		prefill := map[int]float64{}
		for _, tp := range []int{4, 8} {
			price := museOn(t, chip, tp, "")
			grows := func(what string, bs ...kernel.Batch) {
				last := 0.0
				for i, b := range bs {
					if c := price(b); c < last || c <= 0 {
						t.Errorf("%s tp %d: %s %d costs %v s, the one before %v", chip, tp, what, i, c, last)
					} else {
						last = c
					}
				}
			}
			grows("prefill", prefills(1, 256), prefills(1, 2048), prefills(1, 8192), prefills(2, 8192))
			grows("context", decodeBatch(8, 1024), decodeBatch(8, 32768), decodeBatch(8, 131072))
			grows("batch", decodeBatch(1, 4096), decodeBatch(16, 4096), decodeBatch(64, 4096))
			prefill[tp] = price(prefills(1, 16384))
		}
		if prefill[8] >= prefill[4] {
			t.Errorf("%s: a prefill over eight ranks costs %v s, over four %v", chip, prefill[8], prefill[4])
		}
	}
}

// GIVEN Muse Spark with and without its sequence-sharded prefill
// WHEN the same steps run
// THEN a long prefill is cheaper sharded, since each rank norms, routes and projects its share of the rows, and a decode,
// which is never sharded, costs the same.
func TestSGLangMuseSparkShardsItsPrefillAlone(t *testing.T) {
	whole, sharded := museOn(t, "b200", 8, ""), museOn(t, "b200", 8, "enable_layernorm_sp: true")
	if w, s := whole(prefills(1, 16384)), sharded(prefills(1, 16384)); s >= w {
		t.Errorf("a prefill costs %v s sharded and %v whole", s, w)
	}
	for _, b := range []int{1, 32, 256} {
		if w, s := whole(decodeBatch(b, 4096)), sharded(decodeBatch(b, 4096)); s != w {
			t.Errorf("%d decodes cost %v s beside a sharded prefill and %v beside a whole one", b, s, w)
		}
	}
}

// GIVEN settings SGLang or the lowering does not serve
// WHEN the pool is built
// THEN each is refused by name.
func TestSGLangMuseSparkRefusesWhatItDoesNotServe(t *testing.T) {
	for _, c := range []struct{ chip, eng, want string }{
		{"h200", "", "Muse Spark"},
		{"b200", "enable_megamoe_for_layernorm_sp: true", "requires --enable-layernorm-sp"},
		{"b200", "enable_layernorm_sp: true, enable_megamoe_for_layernorm_sp: false", "flashinfer_nvlink_one_sided"},
	} {
		if _, err := sglangLayeredOfDoc(museDoc(c.chip, 8, c.eng)); err == nil || c.want != "Muse Spark" && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %q: %v, want a refusal naming %q", c.chip, c.eng, err, c.want)
		}
	}
	doc := strings.Replace(sglDoc("glm-5", 8, "enable_layernorm_sp: true"), "h200", "b200", 1)
	if _, err := sglangLayeredOfDoc(doc); err == nil || !strings.Contains(err.Error(), "enable_layernorm_sp") {
		t.Errorf("sequence-sharded layer norms on GLM-5: %v, want a refusal by name", err)
	}
}
