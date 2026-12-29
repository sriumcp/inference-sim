package dispatch

import "testing"

// GIVEN HPC-Ops's choice of a configuration (src/gemm/sm90/entry.cc select_config@ab1a4027)
// WHEN the tokens of LongCat-Flash-Lite's router (384 scores, 3,072 deep) grow
// THEN each count takes the source's configuration at its equal work: tokens x 384/192 x 4096/3072 of the reference shape.
func TestHalvesTakesTheSourcesConfiguration(t *testing.T) {
	for _, c := range []struct {
		m    int64
		want halvesConfig
	}{
		{1, halvesConfig{8, 1, 16}},    // equal work 3: split 8, 24 tiles of two groups, so one
		{16, halvesConfig{8, 1, 16}},   // 43
		{48, halvesConfig{4, 1, 16}},   // 128: 36 tiles
		{100, halvesConfig{2, 1, 16}},  // 267: 42 tiles
		{128, halvesConfig{1, 1, 16}},  // 342: 24 tiles
		{256, halvesConfig{2, 1, 64}},  // 683
		{320, halvesConfig{2, 2, 16}},  // 854
		{336, halvesConfig{2, 2, 16}},  // 896, the last of its band
		{400, halvesConfig{1, 2, 16}},  // 1067
		{420, halvesConfig{4, 1, 64}},  // 1120
		{512, halvesConfig{1, 1, 64}},  // 1366
		{704, halvesConfig{4, 1, 64}},  // 1878
		{8192, halvesConfig{1, 1, 64}}, // 21846
	} {
		if got := halvesOf(c.m, 384, 3072); got != c.want {
			t.Errorf("%d tokens: %+v, want %+v", c.m, got, c.want)
		}
	}
}
