package cmd

import "testing"

// GIVEN GLM-5, whose sparse attention picks 2,048 cache rows for each decoded row, on the releases around the change of the
// kernel that picks them
// WHEN one request decodes at a short and at a long context
// THEN v0.5.14, which scans a row in one CTA, pays far more for the longer context than v0.5.15, which shares a row between CTAs;
// the prefill picks alike on both, and faster from v0.5.19; and a longer context never makes a step cheaper.
func TestTheSparseAttentionsTopKFollowsTheRelease(t *testing.T) {
	builds := []string{"v0.5.14", "v0.5.15", "v0.5.18", "v0.5.19", "v0.5.22"}
	growth, chunk := map[string]float64{}, map[string]float64{}
	for _, b := range builds {
		price := mtpPrice(t, mtpPools["glm-5-nvfp4 b200"], sglangBuildKey+": "+b+", ")
		last := 0.0
		for _, ctx := range []int{4000, 40000, 160000} {
			ms := price(decodeBatch(1, ctx))
			if ms < last {
				t.Errorf("%s: a decode at %d tokens of context takes %.4f ms, a shorter one %.4f", b, ctx, ms, last)
			}
			last = ms
		}
		growth[b] = last - price(decodeBatch(1, 4000))
		chunk[b] = price(chunkBatch(4096, 100000)) - price(chunkBatch(4096, 8000))
	}
	if growth["v0.5.14"] < 1.5*growth["v0.5.15"] {
		t.Errorf("from 4,000 to 160,000 tokens of context a decode gains %.4f ms at v0.5.14, %.4f at v0.5.15", growth["v0.5.14"], growth["v0.5.15"])
	}
	for _, same := range [][2]string{{"v0.5.15", "v0.5.18"}, {"v0.5.19", "v0.5.22"}} {
		if a, b := growth[same[0]], growth[same[1]]; a < 0.98*b || a > 1.02*b {
			t.Errorf("a decode gains %.4f ms at %s, %.4f at %s", a, same[0], b, same[1])
		}
	}
	if chunk["v0.5.18"] <= chunk["v0.5.19"] {
		t.Errorf("a prefill of 4,096 tokens gains %.4f ms at v0.5.18, %.4f at v0.5.19", chunk["v0.5.18"], chunk["v0.5.19"])
	}
}
